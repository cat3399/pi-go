package application

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/llm"
)

func TestOptionalAccounting(t *testing.T) {
	now := time.Now()
	yes, no := true, false
	old := backendReceipt{Usage: llm.UsageSpec{Input: 20, CacheRead: 8, CacheWrite: 2, Output: 10}, Started: now, Ended: now.Add(time.Second)}
	var stats agent.SessionStats
	a, err := account([]backendReceipt{old, {UsageReported: &yes}, {UsageReported: &no}}, &stats)
	if err != nil || a.Reported != 2 || a.Turns != 3 || stats.Tokens.Total != 40 || a.Latest != nil || a.TurnTPS != nil || a.GenerationTPS != nil {
		t.Fatalf("unreported usage: %v %+v %v", stats, a, err)
	}
	if _, err := account([]backendReceipt{{Usage: llm.UsageSpec{Output: math.MaxUint64}}, old}, &agent.SessionStats{}); err == nil {
		t.Fatal("unchecked overflow")
	}
	for _, s := range []string{`null`, `{}`, `{"amount":0}`, `{"currency":"USD"}`, `{"amount":-1,"currency":"USD"}`} {
		if reportedCost([]byte(s)) != nil {
			t.Fatal(s)
		}
	}
}

func TestReadToolOutputIsEntryScopedAndNeverReplacesACPData(t *testing.T) {
	s, _ := fixtureBackend(t)
	ctx := t.Context()
	st, err := s.NewSession(ctx, NewSessionOptions{Backend: "opencode", CWD: s.DefaultCWD()})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.open(ctx, st.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	x := m.external
	var calls int
	func() {
		x.mu.Lock()
		defer x.mu.Unlock()
		h := x.view.history
		h.local.SearchOutput = func(_ context.Context, ref acp.SearchRef) string {
			calls++
			if !ref.Ambiguous || ref.CallID != "c2" || ref.Query != "test" {
				t.Errorf("unexpected lookup %+v", ref)
			}
			return "recovered text"
		}
		user := acp.Update{SessionUpdate: "user_message_chunk", Content: json.RawMessage(`{"type":"text","text":"ask"}`)}
		search := acp.Update{SessionUpdate: "tool_call", ToolCallID: "c1", Name: "search_web", Status: "completed", RawInput: json.RawMessage(`{"query":"test"}`), RawOutput: json.RawMessage(`"inline"`)}
		for _, update := range []acp.Update{user, search} {
			if err := h.update(update, true); err != nil {
				t.Fatal(err)
			}
		}
		search.ToolCallID, search.RawOutput = "c2", nil
		if err := h.update(search, true); err != nil {
			t.Fatal(err)
		}
		if err := h.finish(llm.Usage{}); err != nil {
			t.Fatal(err)
		}
	}()
	view, err := s.ReadSessionMetadata(st.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	gen := view.Version.Generation
	if calls != 0 {
		t.Fatal("eager access")
	}
	if _, err = s.ReadToolOutput(ctx, st.SessionID, "m5", "other"); err == nil {
		t.Fatal("accepted stale generation")
	}
	if v, err := s.ReadToolOutput(ctx, st.SessionID, "m3", gen); err != nil || v != "" || calls != 0 {
		t.Fatal("replaced inline data", err)
	}
	if v, err := s.ReadToolOutput(ctx, st.SessionID, "m5", gen); err != nil || v != "recovered text" || calls != 1 {
		t.Fatal("missing deferred data", err)
	}
	entry, err := s.ReadEntry(st.SessionID, "m5", gen)
	if err != nil || !strings.Contains(string(entry.Entry.RawJSON()), `"deferredOutput":true`) || !strings.Contains(string(entry.Entry.RawJSON()), `"outputFormat":"markdown"`) || strings.Contains(string(entry.Entry.RawJSON()), "recovered text") {
		t.Fatal("changed history", err)
	}
}
