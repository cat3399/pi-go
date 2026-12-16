package application

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/llm"
)

func reportedCost(raw json.RawMessage) *SessionCost {
	var c struct {
		Amount   *float64
		Currency string
	}
	if json.Unmarshal(raw, &c) != nil || c.Amount == nil || *c.Amount < 0 || strings.TrimSpace(c.Currency) == "" {
		return nil
	}
	return &SessionCost{Amount: *c.Amount, Currency: strings.TrimSpace(c.Currency)}
}

func rate(output uint64, d time.Duration) *float64 {
	if output == 0 || d <= 0 {
		return nil
	}
	speed := float64(output) / d.Seconds()
	return &speed
}

func tokenTotals(u llm.Usage) *agent.SessionTokenTotals {
	return &agent.SessionTokenTotals{
		Input:      u.Input(),
		Output:     u.Output(),
		CacheRead:  u.CacheRead(),
		CacheWrite: u.CacheWrite(),
		Total:      u.TotalTokens(),
	}
}

func latestRequestFromUsage(u llm.Usage) *LatestRequestStats {
	req := &LatestRequestStats{Usage: tokenTotals(u)}
	if ms, ok := u.GenerationMs(); ok && ms > 0 {
		d := time.Duration(ms) * time.Millisecond
		req.Generation = &d
		req.TokensPerSecond = rate(u.Output(), d)
	}
	return req
}

func latestRequestFromTiming(req acp.RequestTiming) *LatestRequestStats {
	out := &LatestRequestStats{}
	if req.Usage != nil {
		out.Usage = tokenTotals(*req.Usage)
	}
	if req.Generation > 0 {
		d := req.Generation
		out.Generation = &d
		out.TokensPerSecond = rate(req.Output, d)
	}
	if out.Usage == nil && out.TokensPerSecond == nil {
		return nil
	}
	return out
}

// Count each locally observed prompt once, even if session/load splits an
// answer across messages or omits the assistant after cancellation.
func account(receipts []backendReceipt, stats *agent.SessionStats) (*SessionAccounting, error) {
	a := &SessionAccounting{Turns: max(len(receipts), int(stats.UserMessages))}
	for i, r := range receipts {
		u, err := llm.NewUsage(r.Usage)
		if err != nil {
			return nil, err
		}
		// Older receipts recorded zero both for missing usage and explicit zero.
		if r.UsageReported == nil && u.TotalTokens() == 0 || r.UsageReported != nil && !*r.UsageReported {
			continue
		}
		a.Reported++
		if u.TotalTokens() > math.MaxUint64-stats.Tokens.Total {
			return nil, llm.ErrUsageOverflow
		}
		stats.Tokens.Input += u.Input()
		stats.Tokens.Output += u.Output()
		stats.Tokens.CacheRead += u.CacheRead()
		stats.Tokens.CacheWrite += u.CacheWrite()
		stats.Tokens.Total += u.TotalTokens()
		if i == len(receipts)-1 {
			a.Latest = tokenTotals(u)
			if !r.Started.IsZero() {
				a.TurnTPS = rate(u.Output(), r.Ended.Sub(r.Started))
			}
		}
	}
	return a, nil
}

// Supplementary per-request usage from full-turn measurements is usable only
// when it agrees with the authoritative ACP receipt for the entire turn.
func requestUsageMatches(requests []acp.RequestTiming, total agent.SessionTokenTotals) bool {
	if len(requests) == 0 {
		return false
	}
	for _, req := range requests {
		u := req.Usage
		if u == nil || u.Output() != req.Output || u.Input() > total.Input || u.Output() > total.Output ||
			u.CacheRead() > total.CacheRead || u.CacheWrite() > total.CacheWrite {
			return false
		}
		total.Input -= u.Input()
		total.Output -= u.Output()
		total.CacheRead -= u.CacheRead()
		total.CacheWrite -= u.CacheWrite()
	}
	return total.Input == 0 && total.Output == 0 && total.CacheRead == 0 && total.CacheWrite == 0
}

// Share one local measurement per settled turn. Optional export work must
// never hold the session lock or block streaming, admission or cancellation.
type turnMeasurement struct {
	mu    sync.Mutex
	value *acp.Measurement
}

func (x *externalSession) stats(ctx context.Context) (GetSessionStatsResult, error) {
	x.mu.Lock()
	v := x.view
	stats := v.history.counts
	stats.SessionID, stats.ContextUsage = x.id, v.usage
	stats.TotalMessages = stats.UserMessages + stats.AssistantMessages + stats.ToolResults
	name, cost := v.binding.Info.Name, v.cost
	// Settled receipts are append-only.
	receipts := v.history.receipts
	latestRequest, measure := v.history.local.LatestRequest, v.history.local.Measure
	currentModel := v.config.Option("model").Current()
	var readBudget func(context.Context, string) uint64
	if v.reportedUsage != nil && currentModel != "" && v.contextBudgetLocked(currentModel) == 0 {
		readBudget = v.history.local.ContextWindow
	}
	if v.measurement == nil {
		v.measurement = &turnMeasurement{}
	}
	cached := v.measurement
	x.mu.Unlock()

	a, err := account(receipts, &stats)
	if err != nil {
		return GetSessionStatsResult{}, err
	}
	a.Cost = cost
	var latest *LatestRequestStats
	if latestRequest != nil && ctx.Err() == nil {
		if req := latestRequest(ctx); req != nil {
			latest = latestRequestFromTiming(*req)
			a.Requests = []RequestTiming{{
				Output:          req.Output,
				Generation:      req.Generation,
				TokensPerSecond: rate(req.Output, req.Generation),
				Usage:           req.Usage,
			}}
		}
	} else if n := len(receipts); n > 0 && measure != nil {
		last := receipts[n-1]
		cached.mu.Lock()
		m := cached.value
		if m == nil && ctx.Err() == nil {
			result := measure(ctx, last.ref(), last.Usage.Output)
			m = &result
			// A local writer may not have committed the timing yet.
			// Do not make an unavailable measurement permanent.
			if ctx.Err() == nil && m.Generation > 0 {
				cached.value = m
			}
		}
		cached.mu.Unlock()
		if m != nil {
			if m.ContextWindow > 0 && last.Model != "" {
				x.mu.Lock()
				if x.view == v && !x.closed {
					changed := v.setContextBudgetLocked(last.Model, m.ContextWindow)
					if v.config.Option("model").Current() == last.Model && v.usage != nil {
						stats.ContextUsage = v.usage
					}
					if changed {
						x.changedLocked()
					}
				}
				x.mu.Unlock()
			}
			if a.Latest != nil {
				a.GenerationTPS = rate(a.Latest.Output, m.Generation)
				usageMatches := requestUsageMatches(m.Requests, *a.Latest)
				for _, req := range m.Requests {
					r := RequestTiming{Output: req.Output, Generation: req.Generation, TokensPerSecond: rate(req.Output, req.Generation)}
					if usageMatches {
						r.Usage = req.Usage
					}
					a.Requests = append(a.Requests, r)
				}
				if len(a.Requests) > 0 {
					lastReq := a.Requests[len(a.Requests)-1]
					latest = latestRequestFromTiming(acp.RequestTiming{Output: lastReq.Output, Generation: lastReq.Generation, Usage: lastReq.Usage})
				}
			}
			if a.Cost == nil && m.SessionUSD != nil {
				a.Cost = &SessionCost{Amount: *m.SessionUSD, Currency: "USD"}
			}
		}
	}
	if readBudget != nil && ctx.Err() == nil {
		x.mu.Lock()
		needBudget := false
		if x.view == v && !x.closed && v.config.Option("model").Current() == currentModel {
			if v.usage != nil {
				stats.ContextUsage = v.usage
			}
			needBudget = v.reportedUsage != nil && v.contextBudgetLocked(currentModel) == 0
		}
		x.mu.Unlock()
		if needBudget {
			if budget := readBudget(ctx, currentModel); budget > 0 {
				x.mu.Lock()
				if x.view == v && !x.closed {
					changed := v.setContextBudgetLocked(currentModel, budget)
					if v.config.Option("model").Current() == currentModel && v.usage != nil {
						stats.ContextUsage = v.usage
					}
					if changed {
						x.changedLocked()
					}
				}
				x.mu.Unlock()
			}
		}
	}
	if a.Cost != nil && a.Cost.Currency == "USD" {
		stats.Cost = a.Cost.Amount
	}
	result := GetSessionStatsResult{Stats: stats, Accounting: a, LatestRequest: latest}
	if name != "" {
		result.SessionName = &name
	}
	return result, ctx.Err()
}
