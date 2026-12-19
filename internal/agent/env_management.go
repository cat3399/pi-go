package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

const (
	controlToolName            = "pi-go"
	executionContextCustomType = "pi-go.execution-context"
)

// ExecutionEnvironmentInfo describes the live active execution environment
// signaled dynamically in conversation context before a provider turn.
type ExecutionEnvironmentInfo struct {
	ID            string         // e.g. "local", "oci"
	Driver        env.DriverKind // "local", "ssh", "docker", "worker"
	OS            string
	Arch          string
	PathStyle     env.PathStyle
	CWD           string
	Status        env.Status
	Offline       bool
	OfflineReason string
}

func isExecutionEnvLiveOffline(info ExecutionEnvironmentInfo) bool {
	return info.Offline || info.Status == env.StatusOffline || info.Status == env.StatusError
}

func isExecutionEnvLiveOnline(info ExecutionEnvironmentInfo) bool {
	return !info.Offline && (info.Status == env.StatusOnline || info.Status == env.StatusReady)
}

type executionContextFingerprint struct {
	ID        string         `json:"id"`
	Driver    env.DriverKind `json:"driver,omitempty"`
	OS        string         `json:"os,omitempty"`
	Arch      string         `json:"arch,omitempty"`
	PathStyle env.PathStyle  `json:"pathStyle,omitempty"`
	CWD       string         `json:"cwd,omitempty"`
	Offline   bool           `json:"offline"`
}

type skipExecutionEnvNoticeKey struct{}

func withSkipExecutionEnvNotice(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, skipExecutionEnvNoticeKey{}, true)
}

func isSkipExecutionEnvNotice(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	skip, _ := ctx.Value(skipExecutionEnvNoticeKey{}).(bool)
	return skip
}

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
	source  string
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

// ActiveEnvironmentOffline reports whether the session's active execution
// environment is currently in fail-closed offline mode and, if so, the reason.
func (s *AgentSession) ActiveEnvironmentOffline() (offline bool, reason string) {
	if s == nil {
		return false, ""
	}
	s.mu.RLock()
	offline = s.activeEnvOffline
	reason = s.activeEnvOfflineReason
	s.mu.RUnlock()
	return offline, reason
}

func (s *AgentSession) currentEnvGeneration() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	gen := s.envGeneration
	s.mu.RUnlock()
	return gen
}

func (s *AgentSession) liveExecutionEnvironment() (ExecutionEnvironmentInfo, bool) {
	if s == nil {
		return ExecutionEnvironmentInfo{}, false
	}
	s.mu.RLock()
	resolver := s.resolveExecutionEnv
	activeID := s.activeEnvID
	activeCWD := s.activeCWD
	activeStyle := s.activePathStyle
	offline := s.activeEnvOffline
	offlineReason := s.activeEnvOfflineReason
	s.mu.RUnlock()
	if resolver == nil {
		return ExecutionEnvironmentInfo{}, false
	}
	info := resolver()
	if activeID != "" {
		info.ID = env.NormalizeID(activeID)
	} else {
		info.ID = env.NormalizeID(info.ID)
	}
	if activeCWD != "" {
		info.CWD = activeCWD
	}
	info.OS = strings.TrimSpace(info.OS)
	info.Arch = strings.TrimSpace(info.Arch)
	if info.PathStyle == "" && activeStyle != "" {
		info.PathStyle = activeStyle
	}
	if info.PathStyle == "" && info.ID == env.LocalID {
		info.PathStyle = env.LocalPathStyle()
	}
	liveOffline := isExecutionEnvLiveOffline(info)
	if liveOffline || offline {
		info.Offline = true
		reason := ""
		if liveOffline {
			reason = strings.TrimSpace(info.OfflineReason)
		}
		if reason == "" {
			reason = strings.TrimSpace(offlineReason)
		}
		if reason == "" {
			reason = strings.TrimSpace(info.OfflineReason)
		}
		info.OfflineReason = reason
	} else {
		info.Offline = false
		info.OfflineReason = ""
	}
	return info, true
}

// recoverOfflineEnvironmentIfReconnected automatically rebuilds live tool
// executors before a turn when the session is in fail-closed offline mode but
// the live execution environment resolver now reports the environment online or
// ready. It is guarded by envGeneration against concurrent SwitchEnvironment.
func (s *AgentSession) recoverOfflineEnvironmentIfReconnected(ctx context.Context, snapshot *TurnSnapshot) error {
	if s == nil || s.loop == nil || isSkipExecutionEnvNotice(ctx) {
		return nil
	}
	s.mu.RLock()
	offline := s.activeEnvOffline
	resolver := s.resolveExecutionEnv
	reloadTools := s.reloadTools
	s.mu.RUnlock()
	if !offline || resolver == nil || reloadTools == nil {
		return nil
	}
	if !isExecutionEnvLiveOnline(resolver()) {
		return nil
	}
	const maxToolReloadAttempts = 4
	refreshed := false
	for attempt := 0; attempt < maxToolReloadAttempts; attempt++ {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		beforeGen := s.currentEnvGeneration()
		rebuilt, err := reloadTools(ctx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			// Recovery could not re-acquire the environment; keep fail-closed
			// offline executors installed so the turn can still proceed (e.g.
			// to switch environments via the pi-go control tool).
			return nil
		}
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if !rebuilt.HasEnvAvailability {
			if _, stillOfflineExec := rebuilt.Executor.(*offlineEnvironmentToolExecutor); !stillOfflineExec {
				rebuilt.HasEnvAvailability = true
				rebuilt.ActiveEnvOffline = false
				rebuilt.ActiveEnvOfflineReason = ""
			}
		}
		s.controlMu.Lock()
		if s.currentEnvGeneration() != beforeGen {
			s.controlMu.Unlock()
			s.mu.RLock()
			stillOffline := s.activeEnvOffline
			s.mu.RUnlock()
			if !stillOffline {
				refreshed = true
				break
			}
			if !isExecutionEnvLiveOnline(resolver()) {
				return nil
			}
			continue
		}
		s.mu.RLock()
		stillOffline := s.activeEnvOffline
		s.mu.RUnlock()
		if !stillOffline {
			s.controlMu.Unlock()
			refreshed = true
			break
		}
		activeToolNames := s.ActiveToolNames()
		pubErr := s.replaceToolRuntime(rebuilt, activeToolNames)
		s.controlMu.Unlock()
		if pubErr != nil {
			if errors.Is(pubErr, ErrInvalidRun) {
				return pubErr
			}
			return nil
		}
		refreshed = true
		break
	}
	if !refreshed || snapshot == nil {
		return nil
	}
	s.selectionMu.RLock()
	state, executor := s.loop.runtimeSnapshot()
	s.selectionMu.RUnlock()
	snapshot.Tool = executor
	snapshot.Tools = state.Tools()
	snapshot.SystemPrompt = state.SystemPrompt()
	s.lifecycleMu.Lock()
	if s.run != nil && s.run.extensionSystemPrompt != nil {
		snapshot.SystemPrompt = *s.run.extensionSystemPrompt
	}
	s.unlockLifecycle()
	return nil
}

func (s *AgentSession) isPlainUntouchedLocalSession(info ExecutionEnvironmentInfo) bool {
	if s == nil || info.Offline || info.ID != env.LocalID {
		return false
	}
	if s.sessionManager == nil {
		return false
	}
	if s.sessionManager.EnvironmentID() != env.LocalID {
		return false
	}
	primaryCWD := strings.TrimSpace(s.sessionManager.Cwd())
	if primaryCWD != "" && info.CWD != "" && primaryCWD != info.CWD {
		return false
	}
	path, err := s.sessionManager.BranchPath("")
	if err != nil {
		return false
	}
	for _, entry := range path {
		if _, ok := entry.EnvironmentChange(); ok {
			return false
		}
	}
	return true
}

func lastExecutionContextFingerprint(messages []agentmsg.Message) (executionContextFingerprint, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		custom, ok := messages[i].(agentmsg.Custom)
		if !ok || custom.CustomType() != executionContextCustomType {
			continue
		}
		var fp executionContextFingerprint
		if err := json.Unmarshal(custom.Details(), &fp); err != nil {
			return executionContextFingerprint{}, false
		}
		return fp, true
	}
	return executionContextFingerprint{}, false
}

func formatExecutionEnvironmentNotice(info ExecutionEnvironmentInfo) string {
	var b strings.Builder
	b.WriteString("[Execution environment]\n")
	if info.Offline {
		if info.OfflineReason != "" {
			fmt.Fprintf(&b, "Active: %s (offline: %s)", info.ID, info.OfflineReason)
		} else {
			fmt.Fprintf(&b, "Active: %s (offline)", info.ID)
		}
		if info.CWD != "" {
			fmt.Fprintf(&b, "\nWorking directory: %s", info.CWD)
		}
		b.WriteString("\nWorkspace tools are currently unavailable; use the pi-go tool ([\"env\", \"list\"] / [\"env\", \"use\", ...]) to switch environments.")
		return b.String()
	}
	var meta []string
	if info.Driver != "" {
		meta = append(meta, string(info.Driver))
	}
	if info.OS != "" && info.Arch != "" {
		meta = append(meta, info.OS+"/"+info.Arch)
	} else if info.OS != "" {
		meta = append(meta, info.OS)
	} else if info.Arch != "" {
		meta = append(meta, info.Arch)
	}
	if info.PathStyle != "" {
		meta = append(meta, string(info.PathStyle))
	}
	if len(meta) > 0 {
		fmt.Fprintf(&b, "Active: %s (%s)", info.ID, strings.Join(meta, ", "))
	} else {
		fmt.Fprintf(&b, "Active: %s", info.ID)
	}
	if info.CWD != "" {
		fmt.Fprintf(&b, "\nWorking directory: %s", info.CWD)
	}
	return b.String()
}

// prepareExecutionEnvironmentNotice appends a concise, hidden execution-context
// message when the active context window has not yet signaled the live
// execution environment (first turn, post-handoff/compaction, reopen, fork) or
// when the live environment differs from the last signaled state.
func (s *AgentSession) prepareExecutionEnvironmentNotice(ctx context.Context, snapshot *TurnSnapshot, messages []agentmsg.Message) error {
	if isSkipExecutionEnvNotice(ctx) {
		return nil
	}
	info, ok := s.liveExecutionEnvironment()
	if !ok {
		return nil
	}
	if snapshot.Messages != nil {
		messages = snapshot.Messages
	}
	current := executionContextFingerprint{
		ID:        info.ID,
		Driver:    info.Driver,
		OS:        info.OS,
		Arch:      info.Arch,
		PathStyle: info.PathStyle,
		CWD:       info.CWD,
		Offline:   info.Offline,
	}
	if last, found := lastExecutionContextFingerprint(messages); found {
		if last == current {
			return nil
		}
	} else if s.isPlainUntouchedLocalSession(info) {
		// Plain single-machine local sessions that have never switched
		// environments already have their working directory in the static
		// prompt and stay zero-overhead / zero-degradation (no extra Turn-1
		// user message). Any remote start, offline state, CWD change, or prior
		// environment switch on the branch emits the unified dynamic notice.
		return nil
	}
	details, err := json.Marshal(current)
	if err != nil {
		return err
	}
	text := formatExecutionEnvironmentNotice(info)
	now := time.Now
	if s.loop != nil && s.loop.config.now != nil {
		now = s.loop.config.now
	}
	notice, err := agentmsg.NewCustom(agentmsg.CustomSpec{
		CustomType:    executionContextCustomType,
		StringContent: &text,
		Display:       false,
		Details:       details,
		At:            now(),
	})
	if err != nil {
		return err
	}
	updated := append(agentmsg.Clone(messages), notice)
	snapshot.Messages = updated
	return s.loop.SetMessages(updated)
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
	return s.SwitchEnvironmentWithSource(ctx, envID, cwd, "")
}

// SwitchEnvironmentWithSource behaves like SwitchEnvironment while recording an
// optional origin source (e.g. "user", "agent") on the persisted
// EnvironmentChange entry.
func (s *AgentSession) SwitchEnvironmentWithSource(ctx context.Context, envID, cwd, source string) (EnvironmentChangeResult, error) {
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
					envID:  normalizedID,
					cwd:    effectiveCWD,
					source: source,
					run:    curRun,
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
				envID:  normalizedID,
				cwd:    effectiveCWD,
				source: source,
				run:    run,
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
		source:  source,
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
	entry, err := s.sessionManager.AppendEnvironmentChangeWithSource(ctx, targetEnvID, targetCWD, target.PathStyle, pending.source)
	if err != nil {
		return result, fmt.Errorf("%w: environment change: %w", ErrTranscriptCommit, err)
	}
	if err := s.publishEnvironmentRuntime(targetEnvID, targetCWD, target.PathStyle, target.Executor, target.StandaloneBash, false, ""); err != nil {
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
	offlineReason string,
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
	if offline {
		s.activeEnvOfflineReason = strings.TrimSpace(offlineReason)
	} else {
		s.activeEnvOfflineReason = ""
	}
	s.envGeneration++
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
	offlineReason := ""
	if offlineErr != nil {
		offlineReason = offlineErr.Error()
	}
	if err := s.publishEnvironmentRuntime(targetEnvID, targetCWD, targetPathStyle, executor, standaloneBash, offlineErr != nil, offlineReason); err == nil {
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
