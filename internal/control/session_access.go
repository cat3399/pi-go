package control

import (
	"context"
	"errors"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

type environmentSwitchWithSource interface {
	SwitchEnvironmentWithSource(ctx context.Context, envID, cwd, source string) (agent.EnvironmentChangeResult, error)
}

type environmentOfflineReporter interface {
	ActiveEnvironmentOffline() (bool, string)
}

type agentSessionAccess struct {
	loadSession     func() *agent.AgentSession
	fallbackManager *session.SessionManager
}

// NewAgentSessionAccess returns a shared SessionAccess adapter backed by a live
// AgentSession loader and an optional fallback SessionManager (used before an
// AgentSession is bound).
func NewAgentSessionAccess(
	loadSession func() *agent.AgentSession,
	fallbackManager *session.SessionManager,
) SessionAccess {
	return &agentSessionAccess{
		loadSession:     loadSession,
		fallbackManager: fallbackManager,
	}
}

func (a *agentSessionAccess) current() *agent.AgentSession {
	if a == nil || a.loadSession == nil {
		return nil
	}
	return a.loadSession()
}

func (a *agentSessionAccess) manager() *session.SessionManager {
	if current := a.current(); current != nil {
		if mgr := current.SessionManager(); mgr != nil {
			return mgr
		}
	}
	if a != nil {
		return a.fallbackManager
	}
	return nil
}

func (a *agentSessionAccess) SessionID() string {
	if mgr := a.manager(); mgr != nil {
		return mgr.SessionID()
	}
	return ""
}

func (a *agentSessionAccess) EnvironmentID() string {
	if current := a.current(); current != nil {
		return env.NormalizeID(current.EnvironmentID())
	}
	if mgr := a.manager(); mgr != nil {
		return env.NormalizeID(mgr.EnvironmentID())
	}
	return env.LocalID
}

func (a *agentSessionAccess) ActiveEnvironment() (string, string) {
	if current := a.current(); current != nil {
		envID, cwd := current.ActiveEnvironment()
		if cwd == "" {
			if mgr := current.SessionManager(); mgr != nil {
				cwd = mgr.Cwd()
			}
		}
		return env.NormalizeID(envID), cwd
	}
	if mgr := a.manager(); mgr != nil {
		envID, cwd, _ := mgr.ActiveEnvironment()
		if cwd == "" {
			cwd = mgr.Cwd()
		}
		return env.NormalizeID(envID), cwd
	}
	return env.LocalID, ""
}

func (a *agentSessionAccess) SwitchEnvironment(ctx context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error) {
	current := a.current()
	if current == nil {
		return agent.EnvironmentChangeResult{}, errors.New("session is not initialized")
	}
	return switchSessionEnvironment(ctx, current, envID, cwd)
}

func switchSessionEnvironment(ctx context.Context, target any, envID, cwd string) (agent.EnvironmentChangeResult, error) {
	if switcher, ok := target.(environmentSwitchWithSource); ok {
		return switcher.SwitchEnvironmentWithSource(ctx, envID, cwd, "agent")
	}
	type basicSwitcher interface {
		SwitchEnvironment(ctx context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error)
	}
	if switcher, ok := target.(basicSwitcher); ok {
		return switcher.SwitchEnvironment(ctx, envID, cwd)
	}
	return agent.EnvironmentChangeResult{}, errors.New("session does not support environment switching")
}

func (a *agentSessionAccess) ContextStatus() (agent.ContextStatus, error) {
	current := a.current()
	if current == nil {
		return agent.ContextStatus{}, errors.New("session is not initialized")
	}
	return current.ContextStatus()
}

func (a *agentSessionAccess) RequestContextChange(ctx context.Context, req agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
	current := a.current()
	if current == nil {
		return agent.ContextChangeResult{}, errors.New("session is not initialized")
	}
	return current.RequestContextChange(ctx, req)
}

func (a *agentSessionAccess) ReadHistoryView(query session.HistoryViewQuery) (session.HistoryView, error) {
	if mgr := a.manager(); mgr != nil {
		return mgr.ReadHistoryView(query)
	}
	return session.HistoryView{}, errors.New("session manager is not initialized")
}

func (a *agentSessionAccess) LiveInfo() SessionLiveInfo {
	current := a.current()
	if current == nil {
		mgr := a.manager()
		if mgr == nil {
			return SessionLiveInfo{
				EnvironmentID:       env.LocalID,
				ActiveEnvironmentID: env.LocalID,
			}
		}
		envID, cwd, style := mgr.ActiveEnvironment()
		if cwd == "" {
			cwd = mgr.Cwd()
		}
		name, _ := mgr.SessionName()
		return SessionLiveInfo{
			SessionID:           mgr.SessionID(),
			EnvironmentID:       env.NormalizeID(mgr.EnvironmentID()),
			ActiveEnvironmentID: env.NormalizeID(envID),
			ActiveCWD:           cwd,
			ActivePathStyle:     string(style),
			SessionName:         name,
		}
	}
	state := current.State()
	activeEnvID, activeCWD := a.ActiveEnvironment()
	var (
		sessionID string
		name      string
		pathStyle env.PathStyle
	)
	if mgr := current.SessionManager(); mgr != nil {
		sessionID = mgr.SessionID()
		name, _ = mgr.SessionName()
		mgrEnvID, _, mgrStyle := mgr.ActiveEnvironment()
		if env.NormalizeID(mgrEnvID) == activeEnvID {
			pathStyle = mgrStyle
		}
	}
	info := SessionLiveInfo{
		SessionID:           sessionID,
		EnvironmentID:       env.NormalizeID(current.EnvironmentID()),
		ActiveEnvironmentID: activeEnvID,
		ActiveCWD:           activeCWD,
		ActivePathStyle:     string(pathStyle),
		ThinkingLevel:       string(state.ThinkingLevel),
		SessionName:         name,
		Phase:               string(current.Activity().Phase),
		MessageCount:        len(state.Active.Messages()),
	}
	if state.HasModel {
		info.Provider = state.Model.Provider()
		info.Model = state.Model.ID()
	}
	if reporter, ok := any(current).(environmentOfflineReporter); ok {
		info.ActiveOffline, info.ActiveOfflineReason = reporter.ActiveEnvironmentOffline()
	}
	if usage, ok, err := current.GetContextUsage(); err == nil && ok {
		copyUsage := usage
		info.ContextUsage = &copyUsage
	}
	return info
}
