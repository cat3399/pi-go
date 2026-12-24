package application

import (
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/env"
)

type LiveSnapshot struct {
	Backend             *State
	Revision            uint64
	SessionID           string
	EnvironmentID       string
	ActiveEnvironmentID string
	ActiveCWD           string
	PromptRunning       bool
	State               agent.SessionReadSnapshot
}

// ReadLiveSession does not open an inactive Runtime or copy historical
// messages. Its owners supply current draft identities and resource versions.
func (s *Service) ReadLiveSession(id string) (LiveSnapshot, bool, error) {
	if !s.nativeOnly && backendID(id) {
		m, err := s.open(s.ctx, id)
		if err != nil {
			return LiveSnapshot{}, false, err
		}
		return m.external.live()
	}
	revision := s.CurrentRevision()
	managed, active := s.active(id)
	if !active {
		return LiveSnapshot{Revision: revision, SessionID: id}, false, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		current, binding, err := managed.session.currentSession()
		if err != nil {
			return LiveSnapshot{}, false, err
		}
		state, err := current.ReadSnapshot()
		promptRunning := managed.session.promptRunning()
		headerEnvID := env.NormalizeID(current.EnvironmentID())
		activeEnvID, activeCWD := state.Execution.EnvironmentID, state.Execution.CWD
		activeEnvID = env.NormalizeID(activeEnvID)
		if activeCWD == "" {
			activeCWD = state.History.Info.Cwd
		}
		if !managed.session.sameBinding(current, binding) {
			continue
		}
		if err != nil {
			return LiveSnapshot{}, false, err
		}
		if state.History.Info.ID != id {
			return LiveSnapshot{}, false, ErrSessionChanged
		}
		return LiveSnapshot{
			Revision:            revision,
			SessionID:           id,
			EnvironmentID:       headerEnvID,
			ActiveEnvironmentID: activeEnvID,
			ActiveCWD:           activeCWD,
			PromptRunning:       promptRunning,
			State:               state,
		}, true, nil
	}
	return LiveSnapshot{}, false, ErrSessionChanged
}
