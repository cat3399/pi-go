package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

const controlToolName = "pi-go"

// EnvironmentChangeResult describes the outcome of switching the active
// execution environment on an AgentSession.
type EnvironmentChangeResult struct {
	State         string `json:"state"` // "completed", "accepted", "failed", "cancelled"
	EnvironmentID string `json:"environmentId"`
	CWD           string `json:"cwd"`
	Error         string `json:"error,omitempty"`
}

// EnvironmentSwitchTarget contains the validated target environment metadata
// and rebuilt execution runtime returned by an EnvironmentSwitcher.
type EnvironmentSwitchTarget struct {
	EnvironmentID  string
	CWD            string
	PathStyle      env.PathStyle
	Executor       ToolExecutor
	StandaloneBash StandaloneBashExecutor
	// OnCommit is invoked only after the environment change has been committed
	// to the session transcript and published to the live runtime.
	OnCommit func()
}

// EnvironmentSwitcher resolves, validates, and rebuilds the tool execution
// backend for a target execution environment and working directory without
// altering the primary session's static SystemPrompt or resource anchors.
type EnvironmentSwitcher func(ctx context.Context, envID, cwd string) (EnvironmentSwitchTarget, error)

// EnvironmentPreflight validates that a target environment and working
// directory are reachable and valid before queuing a mid-turn switch,
// returning the resolved working directory when available.
type EnvironmentPreflight func(ctx context.Context, envID, cwd string) (resolvedCWD string, err error)

type pendingEnvironmentChange struct {
	envID   string
	cwd     string
	run     *sessionRun
	started bool
}

// EnvironmentID returns the session header's primary environment identifier,
// defaulting to env.LocalID ("local").
func (s *AgentSession) EnvironmentID() string {
	if s == nil || s.sessionManager == nil {
		return env.LocalID
	}
	return s.sessionManager.EnvironmentID()
}

// ActiveEnvironment returns the currently active execution environment ID and
// working directory for this session.
func (s *AgentSession) ActiveEnvironment() (envID string, cwd string) {
	if s == nil {
		return env.LocalID, ""
	}
	s.mu.RLock()
	envID = s.activeEnvID
	cwd = s.activeCWD
	s.mu.RUnlock()
	if envID == "" {
		return env.LocalID, cwd
	}
	return envID, cwd
}

// AddCloser registers a cleanup closer invoked when the AgentSession shuts down.
// If the session is already closed, the closer is closed immediately.
func (s *AgentSession) AddCloser(closer io.Closer) {
	if s == nil || closer == nil {
		return
	}
	s.lifecycleMu.Lock()
	if s.closed {
		s.unlockLifecycle()
		_ = closer.Close()
		return
	}
	s.closers = append(s.closers, closer)
	s.unlockLifecycle()
}

// SwitchEnvironment switches the session's active execution environment and
// working directory. When the session is idle it executes immediately under the
// session run admission lock. When a prompt run is active, it queues the change
// to commit cleanly at the next turn boundary (after the current tool batch
// results are persisted) and returns State "accepted".
func (s *AgentSession) SwitchEnvironment(ctx context.Context, envID, cwd string) (EnvironmentChangeResult, error) {
	if s == nil {
		return EnvironmentChangeResult{}, fmt.Errorf("%w: nil agent session", ErrInvalidRun)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	normalizedID := env.NormalizeID(envID)
	if cause := context.Cause(ctx); cause != nil {
		return EnvironmentChangeResult{
			State:         "cancelled",
			EnvironmentID: normalizedID,
			CWD:           cwd,
			Error:         cause.Error(),
		}, cause
	}
	if err := env.ValidateID(normalizedID); err != nil {
		return EnvironmentChangeResult{
			State:         "failed",
			EnvironmentID: normalizedID,
			CWD:           cwd,
			Error:         err.Error(),
		}, err
	}
	s.mu.RLock()
	switcher := s.envSwitcher
	preflight := s.envPreflight
	s.mu.RUnlock()
	if switcher == nil {
		err := fmt.Errorf("%w: environment switching is not configured", ErrInvalidConfig)
		return EnvironmentChangeResult{
			State:         "failed",
			EnvironmentID: normalizedID,
			CWD:           cwd,
			Error:         err.Error(),
		}, err
	}
	if err := s.rejectIfClosed(); err != nil {
		return EnvironmentChangeResult{}, err
	}

	s.lifecycleMu.Lock()
	if s.closed || s.closing {
		s.unlockLifecycle()
		return EnvironmentChangeResult{}, session.ErrClosed
	}
	if pending := s.pendingEnvChange; pending != nil {
		s.unlockLifecycle()
		if pending.envID == normalizedID && (pending.cwd == cwd || cwd == "") {
			return EnvironmentChangeResult{
				State:         "accepted",
				EnvironmentID: normalizedID,
				CWD:           pending.cwd,
			}, nil
		}
		return EnvironmentChangeResult{}, fmt.Errorf("%w: another environment change is pending", ErrBusy)
	}
	effectiveCWD := cwd
	if run := s.run; run != nil {
		if !run.agentPipeline || !run.acceptingQueues || context.Cause(run.ctx) != nil {
			s.unlockLifecycle()
			return EnvironmentChangeResult{}, ErrBusy
		}
		if preflight != nil {
			// Run preflight reachability + CWD validation outside lifecycle locks
			// so offline/invalid switches fail inside the tool call rather than
			// aborting AgentLoop at the turn boundary.
			s.unlockLifecycle()
			resolvedCWD, err := preflight(ctx, normalizedID, cwd)
			if err != nil {
				state := "failed"
				if context.Cause(ctx) != nil {
					state = "cancelled"
				}
				return EnvironmentChangeResult{
					State:         state,
					EnvironmentID: normalizedID,
					CWD:           cwd,
					Error:         err.Error(),
				}, err
			}
			if strings.TrimSpace(resolvedCWD) != "" {
				effectiveCWD = resolvedCWD
			}
			s.lifecycleMu.Lock()
			if s.closed || s.closing {
				s.unlockLifecycle()
				return EnvironmentChangeResult{}, session.ErrClosed
			}
			if pending := s.pendingEnvChange; pending != nil {
				s.unlockLifecycle()
				if pending.envID == normalizedID && (pending.cwd == cwd || pending.cwd == effectiveCWD || cwd == "") {
					return EnvironmentChangeResult{
						State:         "accepted",
						EnvironmentID: normalizedID,
						CWD:           pending.cwd,
					}, nil
				}
				return EnvironmentChangeResult{}, fmt.Errorf("%w: another environment change is pending", ErrBusy)
			}
			if curRun := s.run; curRun != nil {
				if !curRun.agentPipeline || !curRun.acceptingQueues || context.Cause(curRun.ctx) != nil {
					s.unlockLifecycle()
					return EnvironmentChangeResult{}, ErrBusy
				}
				s.pendingEnvChange = &pendingEnvironmentChange{
					envID: normalizedID,
					cwd:   effectiveCWD,
					run:   curRun,
				}
				s.unlockLifecycle()
				return EnvironmentChangeResult{
					State:         "accepted",
					EnvironmentID: normalizedID,
					CWD:           effectiveCWD,
				}, nil
			}
			// Run finished while preflight was executing; fall through to idle execution.
		} else {
			s.pendingEnvChange = &pendingEnvironmentChange{
				envID: normalizedID,
				cwd:   effectiveCWD,
				run:   run,
			}
			s.unlockLifecycle()
			return EnvironmentChangeResult{
				State:         "accepted",
				EnvironmentID: normalizedID,
				CWD:           effectiveCWD,
			}, nil
		}
	}
	if s.standaloneMutation {
		s.unlockLifecycle()
		return EnvironmentChangeResult{}, ErrBusy
	}
	run := s.admitSessionRunLocked(ctx, false)
	pending := &pendingEnvironmentChange{
		envID:   normalizedID,
		cwd:     effectiveCWD,
		run:     run,
		started: true,
	}
	s.pendingEnvChange = pending
	s.unlockLifecycle()
	defer s.finishSessionRun(run)
	return s.executeEnvironmentChange(ctx, pending)
}

func (s *AgentSession) prepareNextTurn(ctx context.Context, turn AgentLoopTurnContext) (*AgentLoopTurnUpdate, error) {
	if _, err := s.prepareEnvironmentChange(ctx, turn); err != nil {
		return nil, err
	}
	return s.prepareContextChange(ctx, turn)
}

func (s *AgentSession) prepareEnvironmentChange(ctx context.Context, _ AgentLoopTurnContext) (*AgentLoopTurnUpdate, error) {
	s.lifecycleMu.Lock()
	pending := s.pendingEnvChange
	if pending == nil || pending.started || pending.run != s.run || context.Cause(ctx) != nil {
		s.unlockLifecycle()
		return nil, nil
	}
	pending.started = true
	s.unlockLifecycle()
	if _, err := s.executeEnvironmentChange(ctx, pending); err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *AgentSession) executeEnvironmentChange(ctx context.Context, pending *pendingEnvironmentChange) (result EnvironmentChangeResult, resultErr error) {
	result = EnvironmentChangeResult{
		State:         "accepted",
		EnvironmentID: pending.envID,
		CWD:           pending.cwd,
	}
	defer func() {
		if resultErr != nil {
			result.State = "failed"
			result.Error = resultErr.Error()
			if context.Cause(ctx) != nil {
				result.State = "cancelled"
			}
		}
		s.lifecycleMu.Lock()
		if s.pendingEnvChange == pending {
			s.pendingEnvChange = nil
		}
		s.unlockLifecycle()
	}()

	s.mu.RLock()
	switcher := s.envSwitcher
	s.mu.RUnlock()
	if switcher == nil {
		return result, fmt.Errorf("%w: environment switching is not configured", ErrInvalidConfig)
	}
	target, err := switcher(ctx, pending.envID, pending.cwd)
	if err != nil {
		return result, err
	}
	targetEnvID := env.NormalizeID(target.EnvironmentID)
	if strings.TrimSpace(target.EnvironmentID) == "" {
		targetEnvID = pending.envID
	}
	targetCWD := strings.TrimSpace(target.CWD)
	if targetCWD == "" {
		return result, fmt.Errorf("%w: environment switch resolved empty working directory", ErrInvalidConfig)
	}
	result.EnvironmentID = targetEnvID
	result.CWD = targetCWD

	if cause := context.Cause(ctx); cause != nil {
		return result, cause
	}
	entry, err := s.sessionManager.AppendEnvironmentChangeContext(ctx, targetEnvID, targetCWD, target.PathStyle)
	if err != nil {
		return result, fmt.Errorf("%w: environment change: %w", ErrTranscriptCommit, err)
	}
	if err := s.publishEnvironmentRuntime(targetEnvID, targetCWD, target.PathStyle, target.Executor, target.StandaloneBash, false); err != nil {
		return result, err
	}
	if target.OnCommit != nil {
		target.OnCommit()
	}

	result.State = "completed"
	s.mu.RLock()
	var observers []SessionObserver
	for _, observer := range s.observers {
		if observer.observer != nil {
			observers = append(observers, observer.observer)
		}
	}
	s.mu.RUnlock()
	s.emitToObservers(ctx, observers, EntryAppendedEvent{Entry: entry})
	return result, nil
}

func (s *AgentSession) publishEnvironmentRuntime(
	envID, cwd string,
	pathStyle env.PathStyle,
	executor ToolExecutor,
	standaloneBash StandaloneBashExecutor,
	offline bool,
) error {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	s.lifecycleMu.Lock()
	defer s.unlockLifecycle()
	if s.closed || s.closing {
		return fmt.Errorf("%w: session is closed", ErrInvalidRun)
	}
	s.selectionMu.Lock()
	defer s.selectionMu.Unlock()

	if !isNilInterface(executor) {
		activeTools := s.loop.State().Tools()
		// Preserve static SystemPrompt and active tool definitions; only swap the
		// underlying executor and emit configuration change notification.
		if err := s.loop.SetTools(s.toolsWithSessionContext(executor), activeTools); err != nil {
			return err
		}
	} else {
		s.loop.notifyConfigurationChange()
	}

	s.mu.Lock()
	s.activeEnvID = env.NormalizeID(envID)
	s.activeCWD = cwd
	s.activePathStyle = pathStyle
	s.activeEnvOffline = offline
	if !isNilInterface(executor) {
		s.toolExecutor = executor
	}
	if !isNilInterface(standaloneBash) {
		s.standaloneBash = standaloneBash
	}
	s.notifyReadChange("controls")
	s.mu.Unlock()
	return nil
}

func (s *AgentSession) cancelEnvironmentChangeLocked(run *sessionRun) {
	if pending := s.pendingEnvChange; pending != nil && pending.run == run {
		s.pendingEnvChange = nil
	}
}

func (s *AgentSession) syncEnvironmentAfterTreeNavigation(ctx context.Context) {
	if s == nil || s.sessionManager == nil {
		return
	}
	targetEnvID, targetCWD, targetPathStyle := s.sessionManager.ActiveEnvironment()
	targetEnvID = env.NormalizeID(targetEnvID)
	s.mu.RLock()
	curEnvID := s.activeEnvID
	curCWD := s.activeCWD
	curOffline := s.activeEnvOffline
	switcher := s.envSwitcher
	onOffline := s.onEnvOffline
	curExec := s.toolExecutor
	knownTools := make(map[string]struct{}, len(s.toolRegistry))
	for name := range s.toolRegistry {
		knownTools[name] = struct{}{}
	}
	s.mu.RUnlock()
	if curEnvID == "" {
		curEnvID = env.LocalID
	}
	if !curOffline && targetEnvID == curEnvID && targetCWD == curCWD {
		return
	}

	var (
		executor       ToolExecutor
		standaloneBash StandaloneBashExecutor
		onCommit       func()
		offlineErr     error
	)
	if switcher != nil {
		target, err := switcher(ctx, targetEnvID, targetCWD)
		if err == nil {
			if strings.TrimSpace(target.EnvironmentID) != "" {
				targetEnvID = env.NormalizeID(target.EnvironmentID)
			}
			if strings.TrimSpace(target.CWD) != "" {
				targetCWD = target.CWD
			}
			if target.PathStyle != "" {
				targetPathStyle = target.PathStyle
			}
			executor = target.Executor
			standaloneBash = target.StandaloneBash
			onCommit = target.OnCommit
		} else {
			// Target branch's environment is offline or unavailable: NEVER leave
			// the old environment's executor/standaloneBash attached. Publish a
			// fail-closed executor that keeps the "pi-go" control tool functional
			// while returning env.ErrOffline for all workspace tools.
			offlineErr = err
			executor = NewOfflineEnvironmentToolExecutor(targetEnvID, targetCWD, err, curExec, knownTools)
			standaloneBash = NewOfflineStandaloneBashExecutor(targetEnvID, err)
		}
	}
	if err := s.publishEnvironmentRuntime(targetEnvID, targetCWD, targetPathStyle, executor, standaloneBash, offlineErr != nil); err == nil {
		if offlineErr != nil {
			if onOffline != nil {
				onOffline(targetEnvID, targetCWD, offlineErr)
			}
		} else if onCommit != nil {
			onCommit()
		}
	}
}

type offlineEnvironmentToolExecutor struct {
	envID       string
	cwd         string
	cause       error
	controlExec ToolExecutor
	knownTools  map[string]struct{}
}

// NewOfflineEnvironmentToolExecutor creates a fail-closed ToolExecutor for an
// offline/unavailable execution environment. The "pi-go" control tool remains
// functional via controlExec so the model or user can switch to an online
// environment; all workspace tools fail with env.ErrOffline.
func NewOfflineEnvironmentToolExecutor(
	envID, cwd string,
	cause error,
	controlExec ToolExecutor,
	knownTools map[string]struct{},
) ToolExecutor {
	toolsCopy := make(map[string]struct{}, len(knownTools))
	for name := range knownTools {
		toolsCopy[name] = struct{}{}
	}
	return &offlineEnvironmentToolExecutor{
		envID:       env.NormalizeID(envID),
		cwd:         cwd,
		cause:       cause,
		controlExec: unwrapOfflineControlExecutor(controlExec),
		knownTools:  toolsCopy,
	}
}

func unwrapOfflineControlExecutor(exec ToolExecutor) ToolExecutor {
	for {
		offline, ok := exec.(*offlineEnvironmentToolExecutor)
		if !ok {
			return exec
		}
		exec = offline.controlExec
	}
}

func (e *offlineEnvironmentToolExecutor) Name() string { return "offline-environment" }

func (e *offlineEnvironmentToolExecutor) Supports(name string) bool {
	if e == nil || name == "" {
		return false
	}
	if name == controlToolName {
		supported, err := supportsToolCall(e.controlExec, controlToolName)
		return err == nil && supported
	}
	if len(e.knownTools) > 0 {
		_, ok := e.knownTools[name]
		return ok
	}
	return true
}

func (e *offlineEnvironmentToolExecutor) PrepareArguments(name string, arguments any) (any, error) {
	if e != nil && name == controlToolName && !isNilInterface(e.controlExec) {
		if preparer, ok := e.controlExec.(NamedToolArgumentPreparer); ok {
			return preparer.PrepareArguments(name, arguments)
		}
	}
	return arguments, nil
}

func (e *offlineEnvironmentToolExecutor) ToolExecutionMode(name string) (ToolExecutionMode, bool) {
	if e != nil && name == controlToolName && !isNilInterface(e.controlExec) {
		if override, ok := e.controlExec.(ToolExecutionOverride); ok {
			return override.ToolExecutionMode(name)
		}
	}
	return ToolExecutionParallel, true
}

func (e *offlineEnvironmentToolExecutor) Execute(_ context.Context, _ string, _ []byte, _ func(ToolUpdate)) (ToolOutput, error) {
	err := e.offlineError("tool")
	return ToolOutput{Text: err.Error()}, err
}

func (e *offlineEnvironmentToolExecutor) ExecuteNamed(
	ctx context.Context,
	id, name string,
	arguments []byte,
	report func(ToolUpdate),
) (ToolOutput, error) {
	if e == nil {
		err := fmt.Errorf("%w: environment is offline", env.ErrOffline)
		return ToolOutput{Text: err.Error()}, err
	}
	if name == controlToolName {
		supported, err := supportsToolCall(e.controlExec, controlToolName)
		if err == nil && supported {
			if named, ok := e.controlExec.(NamedToolExecutor); ok {
				return named.ExecuteNamed(ctx, id, name, arguments, report)
			}
			return e.controlExec.Execute(ctx, id, arguments, report)
		}
		return ToolOutput{Text: fmt.Sprintf("Tool %s not found", name)}, fmt.Errorf("%w: %s", ErrToolNotFound, name)
	}
	err := e.offlineError(name)
	return ToolOutput{Text: err.Error()}, err
}

func (e *offlineEnvironmentToolExecutor) offlineError(toolName string) error {
	target := fmt.Sprintf("environment %q", e.envID)
	if e.cwd != "" {
		target += fmt.Sprintf(" (cwd %q)", e.cwd)
	}
	if e.cause != nil && errors.Is(e.cause, env.ErrOffline) {
		return fmt.Errorf("cannot run %s: %s is unavailable (%w); switch environments with the pi-go tool (`env use ...`)", toolName, target, e.cause)
	}
	if e.cause != nil {
		return fmt.Errorf("%w: cannot run %s: %s is unavailable (%v); switch environments with the pi-go tool (`env use ...`)", env.ErrOffline, toolName, target, e.cause)
	}
	return fmt.Errorf("%w: cannot run %s: %s is unavailable; switch environments with the pi-go tool (`env use ...`)", env.ErrOffline, toolName, target)
}

type offlineStandaloneBashExecutor struct {
	envID string
	cause error
}

// NewOfflineStandaloneBashExecutor creates a fail-closed StandaloneBashExecutor
// that always returns env.ErrOffline for an unavailable environment.
func NewOfflineStandaloneBashExecutor(envID string, cause error) StandaloneBashExecutor {
	return &offlineStandaloneBashExecutor{
		envID: env.NormalizeID(envID),
		cause: cause,
	}
}

func (e *offlineStandaloneBashExecutor) ExecuteBash(_ context.Context, _ string, _ func(string)) (BashResult, error) {
	if e.cause != nil && errors.Is(e.cause, env.ErrOffline) {
		return BashResult{}, fmt.Errorf("environment %q is unavailable: %w", e.envID, e.cause)
	}
	if e.cause != nil {
		return BashResult{}, fmt.Errorf("%w: environment %q is unavailable: %v", env.ErrOffline, e.envID, e.cause)
	}
	return BashResult{}, fmt.Errorf("%w: environment %q is unavailable", env.ErrOffline, e.envID)
}
