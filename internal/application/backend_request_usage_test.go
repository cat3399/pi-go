package application

import (
	"context"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/llm"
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

func TestExternalStatsExcludeInFlightPromptFromSettledTurns(t *testing.T) {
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
	yes := true
	x.mu.Lock()
	x.view.history.counts.UserMessages = 2 // 1 settled turn + 1 in-flight prompt
	x.view.history.receipts = []backendReceipt{{
		Started:       time.Unix(1, 0),
		Ended:         time.Unix(4, 0),
		Usage:         llm.UsageSpec{Input: 5, CacheRead: 15, Output: 3},
		UsageReported: &yes,
	}}
	x.view.measurement = nil
	x.view.history.local.Measure = func(_ context.Context, _ acp.TurnRef, output uint64) acp.Measurement {
		return acp.Measurement{
			Generation: time.Second / 2,
			Requests:   []acp.RequestTiming{{Output: output, Generation: time.Second / 2, Usage: &u}},
		}
	}
	x.active = &externalRun{
		view:    x.view,
		prompts: []*externalPromptCall{{committed: true}},
	}
	x.mu.Unlock()

	result, err := x.stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Stats.UserMessages != 2 {
		t.Fatalf("expected raw UserMessages=2, got %d", result.Stats.UserMessages)
	}
	if result.Accounting == nil || result.Accounting.Reported != 1 || result.Accounting.Turns != 1 {
		t.Fatalf("in-flight prompt inflated settled turns: %+v", result.Accounting)
	}
	if len(result.Accounting.Requests) != 1 || result.Accounting.Requests[0].TokensPerSecond == nil || *result.Accounting.Requests[0].TokensPerSecond != 6 {
		t.Fatalf("missing last settled request timing while active: %+v", result.Accounting)
	}
}
