// Package control implements the transport-neutral, in-process pi control
// command dispatcher and built-in "pi-go" tool adapter for execution environments,
// session context/history, Core docs/skills, and overflow artifacts.
package control

import (
	"context"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

// EnvironmentAccess is the narrow environment registry contract consumed by
// control commands. *env.Manager satisfies it directly.
type EnvironmentAccess interface {
	List() []env.Info
	GetInfo(id string) (env.Info, bool)
	Acquire(ctx context.Context, id string) (env.Driver, error)
}

// SessionLiveInfo is the live projection returned by `pi session info`.
type SessionLiveInfo struct {
	SessionID           string              `json:"sessionId"`
	EnvironmentID       string              `json:"environmentId,omitempty"`
	ActiveEnvironmentID string              `json:"activeEnvironmentId,omitempty"`
	ActiveCWD           string              `json:"activeCwd,omitempty"`
	Provider            string              `json:"provider,omitempty"`
	Model               string              `json:"model,omitempty"`
	ThinkingLevel       string              `json:"thinkingLevel,omitempty"`
	SessionName         string              `json:"sessionName,omitempty"`
	Phase               string              `json:"phase,omitempty"`
	MessageCount        int                 `json:"messageCount"`
	ContextUsage        *agent.ContextUsage `json:"contextUsage,omitempty"`
}

// SessionAccess is the narrow live session contract consumed by control commands.
type SessionAccess interface {
	SessionID() string
	EnvironmentID() string
	ActiveEnvironment() (envID string, cwd string)
	SwitchEnvironment(ctx context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error)
	ContextStatus() (agent.ContextStatus, error)
	RequestContextChange(ctx context.Context, req agent.ContextChangeRequest) (agent.ContextChangeResult, error)
	ReadHistoryView(query session.HistoryViewQuery) (session.HistoryView, error)
	LiveInfo() SessionLiveInfo
}

// CoreAssetAccess exposes Core-host-local directories for docs, global skills,
// and centralized overflow artifacts.
type CoreAssetAccess interface {
	AgentDir() string
	DocsDir() string
	ReadmePath() string
	ArtifactDir() string
}

// Deps supplies the narrow, transport-free dependencies for Execute and NewTool.
type Deps struct {
	Envs            EnvironmentAccess
	Session         SessionAccess
	Assets          CoreAssetAccess
	ListSessions    func() ([]session.SessionInfo, error)
	ReadHistoryByID func(id string, q session.HistoryViewQuery) (session.HistoryView, error)
}
