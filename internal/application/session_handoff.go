package application

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/resource"
	"github.com/cat3399/pi-go/internal/session"
)

// SessionHandoff requests a new session seeded with a reference to an existing
// native or external session without mutating or pre-inlining the source history.
type SessionHandoff struct {
	SourceSessionID string `json:"sourceSessionId"`
	SourceEntryID   string `json:"sourceEntryId,omitempty"`
	Position        string `json:"position,omitempty"` // "at" (default) or "before"
	Note            string `json:"note,omitempty"`
}

type resolvedHandoff struct {
	SourceSessionID string `json:"sourceSessionId"`
	SourceBackend   string `json:"sourceBackend,omitempty"`
	CutoffEntryID   string `json:"cutoffEntryId,omitempty"`
	Note            string `json:"note,omitempty"`
}

func (h *resolvedHandoff) promptData() *resource.ExternalHandoffPrompt {
	if h == nil {
		return nil
	}
	return &resource.ExternalHandoffPrompt{
		SourceSessionID: h.SourceSessionID,
		SourceBackend:   h.SourceBackend,
		CutoffEntryID:   h.CutoffEntryID,
		Note:            h.Note,
	}
}

func (s *Service) resolveHandoff(ctx context.Context, input *SessionHandoff) (*resolvedHandoff, error) {
	if input == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sourceID := strings.TrimSpace(input.SourceSessionID)
	if sourceID == "" {
		return nil, errors.New("sourceSessionId is required for handoff")
	}
	entryID := strings.TrimSpace(input.SourceEntryID)
	position := strings.TrimSpace(input.Position)
	if position == "" {
		position = string(agent.ForkAt)
	}
	if position != string(agent.ForkAt) && position != string(agent.ForkBefore) {
		return nil, fmt.Errorf("invalid handoff position %q", input.Position)
	}
	note := strings.TrimSpace(input.Note)
	if strings.ContainsRune(note, 0) {
		return nil, errors.New("handoff note contains invalid null byte")
	}
	var sourceBackend string
	if backendID(sourceID) {
		b, err := s.binding(sourceID)
		if err != nil {
			return nil, err
		}
		sourceBackend = b.Info.Backend
	}
	var cutoff string
	err := s.readSessionResource(sourceID, func(reader sessionResourceReader) (string, error) {
		if entryID == "" {
			snap, err := reader.ReadSnapshot(session.SnapshotOptions{})
			if err != nil {
				return "", err
			}
			if snap.LeafID != nil {
				cutoff = *snap.LeafID
			}
			return snap.Info.ID, nil
		}
		snap, err := reader.ReadEntry(entryID, "")
		if err != nil {
			if errors.Is(err, session.ErrEntryNotFound) {
				return "", ErrSessionEntryNotFound
			}
			return "", err
		}
		if position == string(agent.ForkBefore) {
			parentID, ok := snap.Entry.ParentID()
			if !ok || parentID == "" {
				return "", errors.New("该消息之前没有可交接的历史")
			}
			cutoff = parentID
		} else {
			cutoff = entryID
		}
		return snap.SessionID, nil
	})
	if err != nil {
		return nil, err
	}
	return &resolvedHandoff{
		SourceSessionID: sourceID,
		SourceBackend:   sourceBackend,
		CutoffEntryID:   cutoff,
		Note:            note,
	}, nil
}

func (s *Service) applyNativeHandoff(ctx context.Context, target *agent.AgentSession, handoff *resolvedHandoff) error {
	text := resource.FormatHandoffReference(handoff.SourceSessionID, handoff.SourceBackend, handoff.CutoffEntryID, handoff.Note)
	_, err := BorrowSessionContext(target).Dispatch(ctx, ContextChangeCommand{
		Request: agent.ContextChangeRequest{
			Mode:    "handoff",
			ID:      "handoff-" + rand.Text(),
			Handoff: text,
		},
	})
	return err
}
