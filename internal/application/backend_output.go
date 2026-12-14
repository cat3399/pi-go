package application

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/cat3399/pi-go/internal/acp"
)

func emptyToolData(data json.RawMessage) bool {
	switch string(bytes.TrimSpace(data)) {
	case "", "null", "{}", "[]", `""`:
		return true
	default:
		return false
	}
}

func (r backendReceipt) ref() acp.TurnRef {
	return acp.TurnRef{InputHash: r.InputHash, TextHash: r.TextHash, Started: r.Started, Ended: r.Ended, Model: r.Model}
}

// Keep only references in the volatile projection. Wait until the prompt
// ends so a later search with the same query cannot be silently misattributed.
func (h *backendHistory) indexOutputs() {
	if h.local.SearchOutput == nil {
		return
	}
	counts := map[string]int{}
	for _, t := range h.tools {
		if t.searchQuery != "" {
			counts[t.searchQuery]++
		}
	}
	for id, t := range h.tools {
		if t.outputEntry == "" {
			continue
		}
		if h.outputs == nil {
			h.outputs = make(map[string]acp.SearchRef)
		}
		h.outputs[t.outputEntry] = acp.SearchRef{CallID: id, Turn: h.receipt.ref(), Query: t.searchQuery, Ambiguous: counts[t.searchQuery] != 1}
	}
}

func (s *Service) ReadToolOutput(ctx context.Context, id, entryID, generation string) (string, error) {
	ctx = normalizeContext(ctx)
	if generation == "" || entryID == "" || !backendID(id) || s.nativeOnly {
		return "", ErrSessionChanged
	}
	m, err := s.open(ctx, id)
	if err != nil {
		return "", err
	}
	x := m.external
	x.mu.Lock()
	h := x.view.history
	_, err = h.manager.ReadEntry(entryID, generation)
	ref, ok := h.outputs[entryID]
	read := h.local.SearchOutput
	x.mu.Unlock()
	if err != nil || !ok || read == nil {
		return "", err
	}
	return read(ctx, ref), ctx.Err()
}
