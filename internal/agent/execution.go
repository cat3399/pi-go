package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

// EnvironmentRegistry supplies cached facts and invalidation events. It does
// not grant access or initiate a connection.
type EnvironmentRegistry interface {
	GetInfo(string) (env.Info, bool)
	Subscribe(func(env.Event)) func()
}

// ExecutionState is the single live projection shared by control, surfaces and
// tool admission. The volatile binding is never serialized into the transcript.
type ExecutionState struct {
	env.Target
	Interrupted bool
	Reason      string
	binding     env.Binding
}

func (s *AgentSession) ExecutionState() ExecutionState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := s.execution
	if !v.binding.Valid() {
		v.Interrupted = true
		if v.Reason == "" {
			v.Reason = "execution environment disconnected or replaced"
		}
	}
	return v
}

func (v ExecutionState) Admit(ctx context.Context) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if v.Interrupted || !v.binding.Valid() {
		reason := v.Reason
		if reason == "" {
			reason = "connection lost"
		}
		return ctx, fmt.Errorf("%w: execution environment %q disconnected (cwd %q, %s). Execution suspended. Explicitly select an environment with env use to resume, even after reconnecting", env.ErrOffline, v.EnvironmentID, v.CWD, reason)
	}
	return env.WithTarget(v.binding.Context(ctx), v.Target), nil
}

func (s *AgentSession) AdmitExecution(ctx context.Context) (context.Context, error) {
	s.checkEnvironment()
	return s.ExecutionState().Admit(ctx)
}

// An event may arrive after a reconnect or an explicit switch. Inspect the
// session's binding, never the event's cached status alone.
func (s *AgentSession) checkEnvironment() {
	before := s.ExecutionState()
	reason := before.Reason
	if !before.Interrupted {
		if s.environments != nil || s.resolveExecutionEnv == nil {
			return
		}
		info := s.resolveExecutionEnv()
		if !isExecutionEnvLiveOffline(info) {
			return
		}
		reason = info.OfflineReason
	}
	s.environmentMu.Lock()
	var entry session.Entry
	current := s.ExecutionState()
	if !s.environmentClosed && (current.Interrupted || (!before.Interrupted && before.Target.SameLocation(current.Target))) {
		if current.Interrupted {
			reason = current.Reason
		}
		entry = s.markInterruptedLocked(reason)
	}
	s.environmentMu.Unlock()
	if entry.ID() != "" {
		s.emitEntryAppended(context.Background(), entry)
	}
}

// Called with mu held. A successful explicit selection is the only
// operation that can clear an interrupted session.
func (s *AgentSession) suspendExecutionLocked(reason string) {
	if s.execution.Interrupted {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "execution environment disconnected"
	}
	s.execution.Interrupted = true
	s.execution.Reason = reason
	s.envGeneration++
	s.interruptionPending = true
	s.notifyReadChange("controls")
}

// The caller holds environmentMu through the durable checkpoint.
func (s *AgentSession) markInterruptedLocked(reason string) session.Entry {
	s.mu.Lock()
	s.suspendExecutionLocked(reason)
	pending, id := s.interruptionPending, s.execution.EnvironmentID
	reason = s.execution.Reason
	s.mu.Unlock()
	if !pending {
		return session.Entry{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.settlementTimeout)
	defer cancel()
	entry, err := s.sessionManager.InterruptEnvironment(ctx, id, reason)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.execution.Reason = fmt.Sprintf("execution suspended, failed to persist interruption: %v", err)
		return session.Entry{}
	}
	s.interruptionPending = false
	return entry
}

func (s *AgentSession) stopExecution() error {
	s.environmentMu.Lock()
	defer s.environmentMu.Unlock()
	if state := s.ExecutionState(); state.Interrupted {
		s.markInterruptedLocked(state.Reason)
	}
	s.environmentClosed = true
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.interruptionPending {
		return fmt.Errorf("%w: %s", ErrTranscriptCommit, s.execution.Reason)
	}
	return nil
}
