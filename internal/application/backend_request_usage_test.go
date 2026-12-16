package application

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/llm"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestExternalStatsKeepRequestUsageSeparateFromTurnTotals(t *testing.T) {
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
	usage := func(input, cache, output uint64) *llm.Usage {
		u, err := llm.NewUsage(llm.UsageSpec{Input: input, CacheRead: cache, Output: output})
		if err != nil {
			t.Fatal(err)
		}
		return &u
	}
	// A two-request turn: 30 input tokens cumulatively, but only 20 in
	// the last request. Each request has its own output and generation time.
	requests := []acp.RequestTiming{
		{Output: 2, Generation: time.Second, Usage: usage(4, 6, 2)},
		{Output: 3, Generation: time.Second / 2, Usage: usage(5, 15, 3)},
	}
	x := m.external
	calls := 0
	x.mu.Lock()
	x.view.history.receipts = []backendReceipt{{
		Started: time.Unix(1, 0), Ended: time.Unix(4, 0),
		Usage: llm.UsageSpec{Input: 9, CacheRead: 21, Output: 5},
	}}
	x.view.measurement = nil
	x.view.history.local.Measure = func(_ context.Context, _ acp.TurnRef, output uint64) acp.Measurement {
		calls++
		if output != 5 {
			t.Errorf("wrong turn output: %d", output)
		}
		return acp.Measurement{Requests: requests, Generation: 1500 * time.Millisecond}
	}
	x.mu.Unlock()
	for i := 0; i < 2; i++ {
		result, err := x.stats(ctx)
		if err != nil {
			t.Fatal(err)
		}
		a := result.Accounting
		if a.Latest == nil || a.Latest.Input != 9 || a.Latest.CacheRead != 21 || a.Latest.Output != 5 || result.Stats.Tokens.Total != 35 {
			t.Fatalf("changed turn/session totals: %+v %+v", a, result.Stats)
		}
		if len(a.Requests) != 2 {
			t.Fatal(a.Requests)
		}
		last := a.Requests[1]
		if last.Usage == nil || last.Usage.Input()+last.Usage.CacheRead() != 20 || last.Usage.Output() != 3 ||
			last.TokensPerSecond == nil || *last.TokensPerSecond != 6 {
			t.Fatalf("lost last request: %+v", last)
		}
	}
	if calls != 1 {
		t.Fatalf("repeated local DB/export work: %d", calls)
	}
	// Local format changes or unavailable usage must not fall back to the
	// aggregate. Timing and cumulative accounting remain independently valid.
	x.mu.Lock()
	x.view.measurement = nil
	x.mu.Unlock()
	requests[1].Usage = usage(6, 15, 3)
	result, err := x.stats(ctx)
	if err != nil || result.Accounting.Requests[1].Usage != nil || result.Accounting.Requests[1].TokensPerSecond == nil || result.Stats.Tokens.Total != 35 {
		t.Fatalf("mismatched local usage was exposed: %+v %v", result, err)
	}
}

func TestRequestUsageReconciliation(t *testing.T) {
	u, err := llm.NewUsage(llm.UsageSpec{Input: 2988, CacheRead: 37101, Output: 2147})
	if err != nil {
		t.Fatal(err)
	}
	requests := []acp.RequestTiming{{Output: 2147, Usage: &u}}
	total := agent.SessionTokenTotals{Input: 2988, CacheRead: 37101, Output: 2147, Total: 42236}
	if !requestUsageMatches(requests, total) {
		t.Fatal("rejected matching request")
	}
	for _, bad := range []agent.SessionTokenTotals{
		{Input: 2987, CacheRead: 37101, Output: 2147},
		{Input: 2989, CacheRead: 37101, Output: 2147},
		{Input: 2988, CacheRead: 37100, Output: 2147},
		{Input: 2988, CacheRead: 37101, Output: 2148},
		{Input: 2988, CacheRead: 37101, Output: 2147, CacheWrite: 1},
	} {
		if requestUsageMatches(requests, bad) {
			t.Fatal("accepted mismatched totals", bad)
		}
	}
	if requestUsageMatches(nil, total) || requestUsageMatches([]acp.RequestTiming{{Output: 2147}}, total) ||
		requestUsageMatches([]acp.RequestTiming{{Output: 2146, Usage: &u}}, total) {
		t.Fatal("accepted absent or inconsistent usage")
	}
}

func TestExternalStatsLatestRequestWorksLiveWithoutReceipts(t *testing.T) {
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
	u, err := llm.NewUsage(llm.UsageSpec{Input: 5, CacheRead: 15, Output: 3})
	if err != nil {
		t.Fatal(err)
	}
	x := m.external
	x.mu.Lock()
	x.view.history.counts.UserMessages = 1
	x.view.history.receipts = nil // turn still running, no receipt yet
	x.view.history.local.LatestRequest = func(_ context.Context) *acp.RequestTiming {
		return &acp.RequestTiming{Output: 3, Generation: time.Second / 2, Usage: &u}
	}
	x.mu.Unlock()

	result, err := x.stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.LatestRequest == nil || result.LatestRequest.Usage == nil || result.LatestRequest.Usage.Input != 5 ||
		result.LatestRequest.Usage.CacheRead != 15 || result.LatestRequest.Usage.Output != 3 ||
		result.LatestRequest.TokensPerSecond == nil || *result.LatestRequest.TokensPerSecond != 6 {
		t.Fatalf("missing live LatestRequest: %+v", result.LatestRequest)
	}
}

func TestNativeStatsPopulateUnifiedLatestRequest(t *testing.T) {
	ms := uint64(500)
	u, err := llm.NewUsage(llm.UsageSpec{Input: 120, Output: 40, CacheRead: 380, GenerationMs: &ms})
	if err != nil {
		t.Fatal(err)
	}
	got := latestRequestFromUsage(u)
	if got == nil || got.Usage == nil || got.Usage.Input != 120 || got.Usage.CacheRead != 380 || got.Usage.Output != 40 || got.Usage.Total != 540 {
		t.Fatalf("unexpected LatestRequest usage: %+v", got)
	}
	if got.Generation == nil || *got.Generation != 500*time.Millisecond || got.TokensPerSecond == nil || *got.TokensPerSecond != 80 {
		t.Fatalf("unexpected LatestRequest timing: %+v", got)
	}
}

func TestExternalContextWindowBudgetLiveModelSwitchAndStats(t *testing.T) {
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

	var lookups atomic.Int32
	x.mu.Lock()
	v := x.view
	v.history.local.ContextWindow = func(_ context.Context, model string) uint64 {
		lookups.Add(1)
		switch model {
		case "test/b":
			return 512_000
		case "test/a":
			return 840_000
		default:
			return 0
		}
	}
	remoteID := v.binding.RemoteID
	x.mu.Unlock()

	waitContextWindow := func(wantWindow, wantTokens uint64, wantPct float64) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			live, active, err := s.ReadLiveSession(st.SessionID)
			if err != nil || !active {
				t.Fatalf("ReadLiveSession: active=%v err=%v", active, err)
			}
			cu := live.Backend.ContextUsage
			if cu != nil && cu.ContextWindow == wantWindow && cu.Tokens != nil && *cu.Tokens == wantTokens &&
				cu.Percent != nil && math.Abs(*cu.Percent-wantPct) < 0.01 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for context usage (%d / %d, %.1f%%), got %+v", wantTokens, wantWindow, wantPct, cu)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// 1) First usage_update on test/b triggers async lookup and clamps 1M -> 512k.
	if err := x.update(v, remoteID, acp.Update{SessionUpdate: "usage_update", Used: 256_000, Size: 1_048_576}); err != nil {
		t.Fatal(err)
	}
	waitContextWindow(512_000, 256_000, 50.0)
	if got := lookups.Load(); got != 1 {
		t.Fatalf("expected 1 lookup for test/b, got %d", got)
	}

	// 2) Subsequent usage_update on same model uses in-memory cache (no extra lookup).
	if err := x.update(v, remoteID, acp.Update{SessionUpdate: "usage_update", Used: 384_000, Size: 1_048_576}); err != nil {
		t.Fatal(err)
	}
	waitContextWindow(512_000, 384_000, 75.0)
	if got := lookups.Load(); got != 1 {
		t.Fatalf("unexpected extra lookup on cached model: %d", got)
	}

	// 3) Model switch clears old usage and resolves new model's budget (840k).
	if err := x.update(v, remoteID, acp.Update{
		SessionUpdate: "config_option_update",
		ConfigOptions: []acp.Option{{
			ID:           "model",
			Category:     "model",
			CurrentValue: json.RawMessage(`"test/a"`),
			Options:      []acp.Choice{{Value: "test/a", Name: "A"}, {Value: "test/b", Name: "B"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if live, active, err := s.ReadLiveSession(st.SessionID); err != nil || !active || live.Backend.ContextUsage != nil {
		t.Fatalf("expected usage cleared after model switch, got %+v active=%v err=%v", live, active, err)
	}
	if err := x.update(v, remoteID, acp.Update{SessionUpdate: "usage_update", Used: 420_000, Size: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	waitContextWindow(840_000, 420_000, 50.0)
	if got := lookups.Load(); got != 2 {
		t.Fatalf("expected 2 lookups across two models, got %d", got)
	}

	// 4) Budget must never inflate a smaller ACP-reported window.
	if err := x.update(v, remoteID, acp.Update{SessionUpdate: "usage_update", Used: 100_000, Size: 200_000}); err != nil {
		t.Fatal(err)
	}
	waitContextWindow(200_000, 100_000, 50.0)

	// 5) Delayed stats() measurement carrying ContextWindow updates uncached view usage.
	u, err := llm.NewUsage(llm.UsageSpec{Input: 5, CacheRead: 15, Output: 3})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	x.mu.Lock()
	v.contextBudgets = nil
	v.reportedUsage = newContextUsage(256_000, 1_048_576)
	v.usage = cloneContextUsage(v.reportedUsage)
	v.history.receipts = []backendReceipt{{
		Started:       time.Unix(1, 0),
		Ended:         time.Unix(2, 0),
		Model:         "test/a",
		Usage:         llm.UsageSpec{Input: 5, CacheRead: 15, Output: 3},
		UsageReported: &yes,
	}}
	v.measurement = nil
	v.history.local.Measure = func(_ context.Context, _ acp.TurnRef, output uint64) acp.Measurement {
		return acp.Measurement{
			Generation:    time.Second / 2,
			Requests:      []acp.RequestTiming{{Output: output, Generation: time.Second / 2, Usage: &u}},
			ContextWindow: 512_000,
		}
	}
	x.mu.Unlock()

	statsRes, err := x.stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cu := statsRes.Stats.ContextUsage
	if cu == nil || cu.ContextWindow != 512_000 || cu.Tokens == nil || *cu.Tokens != 256_000 ||
		cu.Percent == nil || math.Abs(*cu.Percent-50.0) >= 0.01 {
		t.Fatalf("stats() did not apply Measurement.ContextWindow: %+v", cu)
	}

	// 6) Delayed stats() with LatestRequest (Antigravity path) resolves uncached ContextWindow.
	x.mu.Lock()
	v.contextBudgets = nil
	v.reportedUsage = newContextUsage(420_000, 1_000_000)
	v.usage = cloneContextUsage(v.reportedUsage)
	v.history.local.LatestRequest = func(_ context.Context) *acp.RequestTiming {
		return &acp.RequestTiming{Output: 3, Generation: time.Second / 2, Usage: &u}
	}
	x.mu.Unlock()

	statsRes, err = x.stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cu = statsRes.Stats.ContextUsage
	if cu == nil || cu.ContextWindow != 840_000 || cu.Tokens == nil || *cu.Tokens != 420_000 ||
		cu.Percent == nil || math.Abs(*cu.Percent-50.0) >= 0.01 {
		t.Fatalf("stats() with LatestRequest did not resolve ContextWindow: %+v", cu)
	}
	if statsRes.LatestRequest == nil || statsRes.LatestRequest.TokensPerSecond == nil || *statsRes.LatestRequest.TokensPerSecond != 6 {
		t.Fatalf("stats() lost LatestRequest when resolving ContextWindow: %+v", statsRes.LatestRequest)
	}
}

func TestExternalAntigravityReloadCorrectsStaleReceiptContextWindow(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("SQLite CLI unavailable")
	}
	convID := "33333333-4444-5555-6666-777777777777"
	geminiDir := t.TempDir()
	appDir := filepath.Join(geminiDir, "agy-budget-reload")
	if err := os.MkdirAll(filepath.Join(appDir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a real Antigravity SQLite gen_metadata row with effective budget = 512,000.
	appendVarint := func(b []byte, field protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, field, protowire.VarintType), v)
	}
	appendBytes := func(b []byte, field protowire.Number, v []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(b, field, protowire.BytesType), v)
	}
	kv := func(k, v string) []byte {
		var b []byte
		b = appendBytes(b, 1, []byte(k))
		b = appendBytes(b, 2, []byte(v))
		return b
	}
	var cwm, start, chat, planner, gen []byte
	cwm = appendVarint(cwm, 1, 256_000)
	cwm = appendVarint(cwm, 4, 512_000)
	start = appendBytes(start, 10, cwm)
	chat = appendBytes(chat, 9, start)
	chat = appendBytes(chat, 19, []byte("test-model-r"))
	chat = appendBytes(chat, 20, kv("cascade_id", convID))
	planner = appendBytes(planner, 28, []byte("test-model-high"))
	gen = appendBytes(gen, 1, chat)
	gen = appendBytes(gen, 3, planner)

	dbPath := filepath.Join(appDir, "conversations", convID+".db")
	stmt := fmt.Sprintf(`CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB);
INSERT INTO gen_metadata VALUES(0, x'%x');`, gen)
	if err := exec.Command(cli, "-init", os.DevNull, dbPath, stmt).Run(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PI_ACP_FIXTURE_SESSION_ID", convID)
	s, settings := fixtureBackendNamed(t, "antigravity", "agy", "test-model")
	settings.Arguments = []string{"--gemini-dir", geminiDir, "--app-data-dir", appDir}
	if err := s.SaveBackend("antigravity", settings); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	st, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	id := st.SessionID

	// Simulate a pre-upgrade .receipts file that persisted the raw 1M window.
	tokens := uint64(256_000)
	stalePct := float64(tokens) / float64(1_048_576) * 100
	yes := true
	staleReceipts := []backendReceipt{{
		Started:       time.Unix(1, 0),
		Ended:         time.Unix(2, 0),
		Model:         "test-model",
		StopReason:    "end_turn",
		Usage:         llm.UsageSpec{Input: 20, Output: 5},
		UsageReported: &yes,
		Context:       &agent.ContextUsage{Tokens: &tokens, ContextWindow: 1_048_576, Percent: &stalePct},
	}}
	if err := saveBackendJSON(s.bindingPath(id)+".receipts", staleReceipts); err != nil {
		t.Fatal(err)
	}

	// Reopen in a fresh Service instance; open() must normalize stale 1M -> 512k immediately.
	s2 := backendService(t, s.production, false)
	live, active, err := s2.ReadLiveSession(id)
	if err != nil || !active {
		t.Fatalf("ReadLiveSession after reload: active=%v err=%v", active, err)
	}
	cu := live.Backend.ContextUsage
	if cu == nil || cu.ContextWindow != 512_000 || cu.Tokens == nil || *cu.Tokens != 256_000 ||
		cu.Percent == nil || math.Abs(*cu.Percent-50.0) >= 0.01 {
		t.Fatalf("reloaded live contextUsage = %+v, want 256000 / 512000 (50.0%%)", cu)
	}
	res, err := s2.Dispatch(ctx, id, GetSessionStatsCommand{})
	if err != nil {
		t.Fatal(err)
	}
	statsCU := res.(GetSessionStatsResult).Stats.ContextUsage
	if statsCU == nil || statsCU.ContextWindow != 512_000 || statsCU.Percent == nil || math.Abs(*statsCU.Percent-50.0) >= 0.01 {
		t.Fatalf("reloaded stats contextUsage = %+v, want 512000 (50.0%%)", statsCU)
	}
}

func TestExternalContextWindowBudgetSettlingPatchesReceipt(t *testing.T) {
	s, _ := fixtureBackend(t)
	ctx := t.Context()
	st, err := s.NewSession(ctx, NewSessionOptions{Backend: "opencode", CWD: s.DefaultCWD()})
	if err != nil {
		t.Fatal(err)
	}
	id := st.SessionID
	m, err := s.open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	x := m.external

	// First call (async on live usage_update) returns 0 to simulate delayed WAL commit;
	// second call (at turn settling) returns 500 (< fixture's reported size 1000).
	var calls atomic.Int32
	x.mu.Lock()
	x.view.history.local.ContextWindow = func(_ context.Context, model string) uint64 {
		if model != "test/b" {
			return 0
		}
		if calls.Add(1) == 1 {
			return 0
		}
		return 500
	}
	x.mu.Unlock()

	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "first"}); err != nil {
		t.Fatal(err)
	}
	waitExternalIdle(t, s, id)

	live, active, err := s.ReadLiveSession(id)
	if err != nil || !active {
		t.Fatalf("ReadLiveSession: active=%v err=%v", active, err)
	}
	cu := live.Backend.ContextUsage
	wantPct := float64(26) / float64(500) * 100
	if cu == nil || cu.ContextWindow != 500 || cu.Tokens == nil || *cu.Tokens != 26 ||
		cu.Percent == nil || math.Abs(*cu.Percent-wantPct) >= 0.01 {
		t.Fatalf("settled live contextUsage = %+v, want 26 / 500 (%.1f%%)", cu, wantPct)
	}

	receipts, err := x.receipts()
	if err != nil || len(receipts) != 1 || receipts[0].Context == nil || receipts[0].Context.ContextWindow != 500 ||
		receipts[0].Context.Percent == nil || math.Abs(*receipts[0].Context.Percent-wantPct) >= 0.01 {
		t.Fatalf("persisted receipt Context not patched at settling: %+v err=%v", receipts, err)
	}
}
