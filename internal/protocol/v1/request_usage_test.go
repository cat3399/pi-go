package protocolv1

import (
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/llm"
)

func TestStatsWireSeparatesRequestUsageFromTurnAggregate(t *testing.T) {
	u, err := llm.NewUsage(llm.UsageSpec{Input: 2988, CacheRead: 37101, Output: 2147})
	if err != nil {
		t.Fatal(err)
	}
	total := agent.SessionTokenTotals{Input: 25542, CacheRead: 196299, Output: 4963, Total: 226804}
	result := statsWire(application.GetSessionStatsResult{
		Stats: agent.SessionStats{Tokens: total},
		Accounting: &application.SessionAccounting{
			Latest: &total, Turns: 1, Reported: 1,
			Requests: []application.RequestTiming{{Output: 2147, Generation: time.Second, Usage: &u}},
		},
	})
	turn := result["latestTurn"].(map[string]any)
	turnUsage := turn["usage"].(map[string]uint64)
	requests := turn["requests"].([]map[string]any)
	last := requests[len(requests)-1]["usage"].(map[string]uint64)
	if turnUsage["input"]+turnUsage["cacheRead"] != 221841 || turnUsage["output"] != 4963 ||
		last["input"]+last["cacheRead"] != 40089 || last["output"] != 2147 || last["totalTokens"] != 42236 {
		t.Fatal(result)
	}
	result = statsWire(application.GetSessionStatsResult{Accounting: &application.SessionAccounting{
		Latest: &total, Requests: []application.RequestTiming{{Output: 2147, Generation: time.Second}},
	}})
	turn = result["latestTurn"].(map[string]any)
	requests = turn["requests"].([]map[string]any)
	if usage, ok := requests[0]["usage"]; !ok || usage != nil {
		t.Fatal("unknown usage must be null, not the turn aggregate", result)
	}
}

func TestStatsWireEncodesUnifiedLatestRequest(t *testing.T) {
	gen := 500 * time.Millisecond
	tps := 100.0
	result := statsWire(application.GetSessionStatsResult{
		LatestRequest: &application.LatestRequestStats{
			Usage:           &agent.SessionTokenTotals{Input: 100, Output: 50, CacheRead: 400, Total: 550},
			Generation:      &gen,
			TokensPerSecond: &tps,
		},
	})
	lr := result["latestRequest"].(map[string]any)
	u := lr["usage"].(map[string]uint64)
	if u["input"] != 100 || u["output"] != 50 || u["cacheRead"] != 400 || u["totalTokens"] != 550 {
		t.Fatalf("unexpected latestRequest usage: %+v", lr)
	}
	if lr["generationSeconds"] != 0.5 || *(lr["tokensPerSecond"].(*float64)) != 100.0 {
		t.Fatalf("unexpected latestRequest timing: %+v", lr)
	}
}
