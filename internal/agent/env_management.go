package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

const (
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
// and optional executor overrides for embedded sessions.
type EnvironmentSwitchTarget struct {
	Binding        env.Binding
	EnvironmentID  string
	CWD            string
	PathStyle      env.PathStyle
	Executor       ToolExecutor
	StandaloneBash StandaloneBashExecutor
	// OnCommit is invoked only after the environment change has been committed
	// to the session transcript and published to the live runtime.
	OnCommit func()
}

// EnvironmentSwitcher validates an execution target once, before queuing or
// committing it. Only OnCommit may publish changes to the live session.
type EnvironmentSwitcher func(ctx context.Context, envID, cwd string) (EnvironmentSwitchTarget, error)

type envTransitionRecord struct {
	source  string // "user", "agent", "fork", ""
	fromID  string
	fromCWD string
	toID    string
	toCWD   string
}

type pendingEnvironmentChange struct {
	envID   string
	cwd     string
	source  string
	run     *sessionRun
	started bool
	target  EnvironmentSwitchTarget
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
	state := s.ExecutionState()
	return state.EnvironmentID, state.CWD
}

// ActiveEnvironmentOffline includes suspended sessions even when a new
// connection to the same environment is already available.
func (s *AgentSession) ActiveEnvironmentOffline() (bool, string) {
	if s == nil {
		return false, ""
	}
	state := s.ExecutionState()
	return state.Interrupted, state.Reason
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
	resolver := s.resolveExecutionEnv
	state := s.ExecutionState()
	activeID, activeCWD, activeStyle := state.EnvironmentID, state.CWD, state.PathStyle
	offline, offlineReason := state.Interrupted, state.Reason
	var info ExecutionEnvironmentInfo
	if s.environments != nil {
		snap, ok := s.environments.GetInfo(activeID)
		info = ExecutionEnvironmentInfo{Driver: snap.Driver, OS: snap.OS, Arch: snap.Arch, PathStyle: snap.PathStyle, Status: snap.Status, OfflineReason: snap.LastError}
		if !ok {
			info.Offline = true
			info.OfflineReason = "environment is not configured"
		}
	} else if resolver != nil {
		info = resolver()
	} else {
		return ExecutionEnvironmentInfo{}, false
	}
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

func (s *AgentSession) isPlainUntouchedLocalSession(info ExecutionEnvironmentInfo) bool {
	return !info.Offline && info.ID == env.LocalID && s.EnvironmentID() == env.LocalID &&
		!s.sessionManager.Execution().Changed && s.sessionManager.Cwd() == info.CWD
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

func formatEnvMeta(info ExecutionEnvironmentInfo) string {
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
	return strings.Join(meta, ", ")
}

func formatEnvEndpoint(id, cwd string) string {
	id = env.NormalizeID(id)
	cwd = strings.TrimSpace(cwd)
	if cwd != "" {
		return fmt.Sprintf("%s (%s)", id, cwd)
	}
	return id
}

func formatExecutionEnvironmentNotice(
	info ExecutionEnvironmentInfo,
	prev executionContextFingerprint,
	hasPrev bool,
	transition *envTransitionRecord,
) string {
	var b strings.Builder
	b.WriteString("[Execution environment]\n")
	if info.Offline {
		if info.Status == env.StatusReady || info.Status == env.StatusOnline {
			fmt.Fprintf(&b, "Execution is suspended for %s. Explicitly select the environment again to resume.", info.ID)
		} else if info.OfflineReason != "" {
			fmt.Fprintf(&b, "%s is currently offline (%s)", info.ID, info.OfflineReason)
		} else {
			fmt.Fprintf(&b, "%s is currently offline", info.ID)
		}
		if info.CWD != "" {
			fmt.Fprintf(&b, "\nWorking directory: %s", info.CWD)
		}
		b.WriteString("\nWorkspace tools are currently unavailable; use the pi-go tool ([\"env\", \"list\"] / [\"env\", \"use\", ...]) to switch environments.")
		return b.String()
	}
	meta := formatEnvMeta(info)
	if transition != nil && transition.source == "user" && transition.toID == info.ID && transition.toCWD == info.CWD {
		toStr := formatEnvEndpoint(transition.toID, transition.toCWD)
		if transition.fromID != "" && (transition.fromID != transition.toID || transition.fromCWD != transition.toCWD) {
			fromStr := formatEnvEndpoint(transition.fromID, transition.fromCWD)
			if meta != "" {
				fmt.Fprintf(&b, "User switched execution environment: %s -> %s [%s]", fromStr, toStr, meta)
			} else {
				fmt.Fprintf(&b, "User switched execution environment: %s -> %s", fromStr, toStr)
			}
			return b.String()
		}
		if meta != "" {
			fmt.Fprintf(&b, "User selected execution environment: %s [%s]", toStr, meta)
		} else {
			fmt.Fprintf(&b, "User selected execution environment: %s", toStr)
		}
		return b.String()
	}
	if hasPrev && prev.Offline && !info.Offline && prev.ID == info.ID {
		if meta != "" {
			fmt.Fprintf(&b, "%s is back online (%s)", info.ID, meta)
		} else {
			fmt.Fprintf(&b, "%s is back online", info.ID)
		}
		if info.CWD != "" {
			fmt.Fprintf(&b, "\nWorking directory: %s", info.CWD)
		}
		return b.String()
	}
	if meta != "" {
		fmt.Fprintf(&b, "Current: %s (%s)", info.ID, meta)
	} else {
		fmt.Fprintf(&b, "Current: %s", info.ID)
	}
	if info.CWD != "" {
		fmt.Fprintf(&b, "\nWorking directory: %s", info.CWD)
	}
	return b.String()
}

func insertBeforeTrailingUserMessages(messages []agentmsg.Message, notice agentmsg.Message) []agentmsg.Message {
	insertAt := len(messages)
	for insertAt > 0 && messages[insertAt-1].Role() == agentmsg.RoleUser {
		insertAt--
	}
	cloned := agentmsg.Clone(messages)
	updated := make([]agentmsg.Message, 0, len(cloned)+1)
	updated = append(updated, cloned[:insertAt]...)
	updated = append(updated, notice)
	updated = append(updated, cloned[insertAt:]...)
	return updated
}

func (s *AgentSession) currentContextWindowID() string {
	if s == nil || s.sessionManager == nil {
		return ""
	}
	windowID, err := s.sessionManager.CurrentContextWindow()
	if err != nil {
		return ""
	}
	return windowID
}

// prepareExecutionEnvironmentNotice injects a concise, hidden execution-context
// message ahead of trailing user messages (or after tool results mid-run) when
// the active context window has not yet signaled the live execution environment
// or when the live environment / user selection / offline status changed.
// Agent-initiated mid-run switches (`env use`) already carry full target
// metadata in the tool result and do not emit a duplicate notice in the same
// context window.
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
	windowID := s.currentContextWindowID()

	s.mu.Lock()
	if current.Offline {
		s.agentAcknowledgedEnv = nil
		s.agentAcknowledgedWindowID = ""
	}
	ack := s.agentAcknowledgedEnv
	ackWindow := s.agentAcknowledgedWindowID
	var transition *envTransitionRecord
	if s.lastEnvTransition != nil {
		copied := *s.lastEnvTransition
		transition = &copied
	}
	s.mu.Unlock()

	if !current.Offline && ack != nil && *ack == current && ackWindow == windowID {
		return nil
	}
	last, hasLast := lastExecutionContextFingerprint(messages)
	hasExplicitUserSwitch := transition != nil && transition.source == "user" &&
		transition.toID == current.ID && transition.toCWD == current.CWD &&
		(transition.fromID != transition.toID || transition.fromCWD != transition.toCWD)
	if hasLast && last == current && !hasExplicitUserSwitch {
		if transition != nil {
			s.mu.Lock()
			if s.lastEnvTransition != nil && s.lastEnvTransition.toID == current.ID && s.lastEnvTransition.toCWD == current.CWD {
				s.lastEnvTransition = nil
			}
			s.mu.Unlock()
		}
		return nil
	}
	if !hasLast && s.isPlainUntouchedLocalSession(info) {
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
	text := formatExecutionEnvironmentNotice(info, last, hasLast, transition)
	now := time.Now
	if s.loop != nil && s.loop.config.now != nil {
		now = s.loop.config.now
	}
	noticeTime := now()
	insertAt := len(messages)
	for insertAt > 0 && messages[insertAt-1].Role() == agentmsg.RoleUser {
		insertAt--
	}
	if insertAt < len(messages) {
		if ts := messages[insertAt].Timestamp(); !ts.IsZero() && ts.Before(noticeTime) {
			noticeTime = ts
		}
	}
	notice, err := agentmsg.NewCustom(agentmsg.CustomSpec{
		CustomType:    executionContextCustomType,
		StringContent: &text,
		Display:       false,
		Details:       details,
		At:            noticeTime,
	})
	if err != nil {
		return err
	}
	updated := insertBeforeTrailingUserMessages(messages, notice)
	snapshot.Messages = updated
	if err := s.loop.SetMessages(updated); err != nil {
		return err
	}
	s.mu.Lock()
	if s.lastEnvTransition != nil && s.lastEnvTransition.toID == current.ID && s.lastEnvTransition.toCWD == current.CWD {
		s.lastEnvTransition = nil
	}
	s.mu.Unlock()
	return nil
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
	normalizedID := strings.TrimSpace(envID)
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
		ready := pending.target.CWD != ""
		requestedID, requestedCWD := pending.envID, pending.cwd
		s.unlockLifecycle()
		if ready && requestedID == normalizedID && (requestedCWD == cwd || cwd == "") {
			return EnvironmentChangeResult{
				State:         "accepted",
				EnvironmentID: normalizedID,
				CWD:           requestedCWD,
			}, nil
		}
		return EnvironmentChangeResult{}, fmt.Errorf("%w: another environment change is pending", ErrBusy)
	}
	run := s.run
	if s.standaloneMutation || (run != nil && (!run.agentPipeline || !run.acceptingQueues || context.Cause(run.ctx) != nil)) {
		s.unlockLifecycle()
		return EnvironmentChangeResult{}, ErrBusy
	}
	// Reserve this request before I/O. Sibling tools still see the current
	// target, and no competing request can replace a selection in flight.
	idle := run == nil
	if idle {
		run = s.admitSessionRunLocked(ctx, false)
	}
	pending := &pendingEnvironmentChange{envID: normalizedID, cwd: cwd, source: source, run: run, started: true}
	s.pendingEnvChange = pending
	s.unlockLifecycle()
	if idle {
		defer s.finishSessionRun(run)
	}

	target, err := switcher(ctx, normalizedID, cwd)
	if err == nil {
		target.CWD = strings.TrimSpace(target.CWD)
		switch {
		case context.Cause(ctx) != nil:
			err = context.Cause(ctx)
		case target.EnvironmentID != "" && target.EnvironmentID != normalizedID:
			err = fmt.Errorf("%w: environment switch resolved a different ID", ErrInvalidConfig)
		case target.CWD == "":
			err = fmt.Errorf("%w: environment switch resolved empty working directory", ErrInvalidConfig)
		case !target.Binding.Valid():
			err = env.ErrOffline
		}
	}
	s.lifecycleMu.Lock()
	if err == nil && (s.pendingEnvChange != pending || s.run != run || s.closed || s.closing) {
		err = ErrBusy
	}
	if err != nil {
		if s.pendingEnvChange == pending {
			s.pendingEnvChange = nil
		}
		s.unlockLifecycle()
		state := "failed"
		if context.Cause(ctx) != nil {
			state = "cancelled"
		}
		return EnvironmentChangeResult{State: state, EnvironmentID: normalizedID, CWD: cwd, Error: err.Error()}, err
	}
	pending.target = target
	pending.cwd = target.CWD
	pending.started = idle
	s.unlockLifecycle()
	if !idle {
		return EnvironmentChangeResult{State: "accepted", EnvironmentID: normalizedID, CWD: target.CWD}, nil
	}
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

	target := pending.target
	targetEnvID, targetCWD := pending.envID, pending.cwd
	if cause := context.Cause(ctx); cause != nil {
		return result, cause
	}
	prevEnvID, prevCWD := s.ActiveEnvironment()
	s.environmentMu.Lock()
	if !target.Binding.Valid() {
		s.environmentMu.Unlock()
		return result, env.ErrOffline
	}
	entry, err := s.sessionManager.AppendEnvironmentChangeWithSource(ctx, targetEnvID, targetCWD, target.PathStyle, pending.source)
	if err != nil {
		s.environmentMu.Unlock()
		return result, fmt.Errorf("%w: environment change: %w", ErrTranscriptCommit, err)
	}
	if err := s.publishEnvironmentRuntime(targetEnvID, targetCWD, target.PathStyle, target.Executor, target.StandaloneBash, target.Binding, false, ""); err != nil {
		s.markInterruptedLocked("could not publish execution target")
		s.environmentMu.Unlock()
		return result, err
	}
	s.environmentMu.Unlock()
	if pending.source == "agent" && pending.run != nil && pending.run.agentPipeline {
		if liveInfo, hasLive := s.liveExecutionEnvironment(); hasLive {
			ack := executionContextFingerprint{
				ID:        liveInfo.ID,
				Driver:    liveInfo.Driver,
				OS:        liveInfo.OS,
				Arch:      liveInfo.Arch,
				PathStyle: liveInfo.PathStyle,
				CWD:       liveInfo.CWD,
				Offline:   false,
			}
			windowID := s.currentContextWindowID()
			s.mu.Lock()
			s.lastEnvTransition = nil
			s.agentAcknowledgedEnv = &ack
			s.agentAcknowledgedWindowID = windowID
			s.mu.Unlock()
		}
	} else {
		s.mu.Lock()
		s.agentAcknowledgedEnv = nil
		s.agentAcknowledgedWindowID = ""
		fromID, fromCWD := prevEnvID, prevCWD
		if s.lastEnvTransition != nil && s.lastEnvTransition.fromID != "" {
			fromID = s.lastEnvTransition.fromID
			fromCWD = s.lastEnvTransition.fromCWD
		}
		s.lastEnvTransition = &envTransitionRecord{
			source:  pending.source,
			fromID:  env.NormalizeID(fromID),
			fromCWD: fromCWD,
			toID:    targetEnvID,
			toCWD:   targetCWD,
		}
		s.mu.Unlock()
	}
	if target.OnCommit != nil {
		target.OnCommit()
	}

	result.State = "completed"
	s.emitEntryAppended(ctx, entry)
	return result, nil
}

func (s *AgentSession) publishEnvironmentRuntime(
	envID, cwd string,
	pathStyle env.PathStyle,
	executor ToolExecutor,
	standaloneBash StandaloneBashExecutor,
	binding env.Binding,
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
	s.execution = ExecutionState{
		Target:  env.Target{EnvironmentID: envID, CWD: cwd, PathStyle: pathStyle},
		binding: binding, Interrupted: offline, Reason: strings.TrimSpace(offlineReason),
	}
	if !offline {
		s.interruptionPending = false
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
	s.mu.Lock()
	s.lastEnvTransition = nil
	s.agentAcknowledgedEnv = nil
	s.agentAcknowledgedWindowID = ""
	s.mu.Unlock()
	targetEnvID, targetCWD, targetPathStyle := s.sessionManager.ActiveEnvironment()
	targetEnvID = env.NormalizeID(targetEnvID)
	cur := s.ExecutionState()
	switcher, onOffline := s.envSwitcher, s.onEnvOffline
	if cur.Target.SameLocation(env.Target{EnvironmentID: targetEnvID, CWD: targetCWD, PathStyle: targetPathStyle}) {
		s.checkEnvironment()
		return
	}
	var target EnvironmentSwitchTarget
	var err error
	if !cur.Interrupted {
		if switcher == nil {
			err = fmt.Errorf("%w: no environment resolver", env.ErrOffline)
		} else {
			target, err = switcher(ctx, targetEnvID, targetCWD)
		}
	}
	s.environmentMu.Lock()
	// The historical position is branch-local. Suspension belongs to the
	// session, even if navigation selects a healthy local branch.
	if !cur.binding.Valid() || !target.Binding.Valid() {
		err = env.ErrOffline
	}
	suspended, reason := s.ActiveEnvironmentOffline()
	if err != nil && !suspended {
		suspended, reason = true, err.Error()
		s.mu.Lock()
		s.interruptionPending = true
		s.mu.Unlock()
	}
	if suspended {
		target = EnvironmentSwitchTarget{}
	}
	if target.PathStyle != "" {
		targetPathStyle = target.PathStyle
	}
	pubErr := s.publishEnvironmentRuntime(targetEnvID, targetCWD, targetPathStyle, target.Executor, target.StandaloneBash, target.Binding, suspended, reason)
	var entry session.Entry
	if suspended {
		entry = s.markInterruptedLocked(reason)
	}
	s.environmentMu.Unlock()
	if entry.ID() != "" {
		s.emitEntryAppended(ctx, entry)
	}
	if pubErr == nil {
		if err != nil && onOffline != nil {
			onOffline(targetEnvID, targetCWD, err)
		} else if target.OnCommit != nil {
			target.OnCommit()
		}
	}
}
