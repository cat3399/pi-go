import type { SessionStatsInfo, TokenUsageInfo } from "../contracts";

// The accounting snapshot owns both the token count and speed of its turn.
// An unreported turn must not inherit an earlier message's measurements.
export function reportedUsage(stats: SessionStatsInfo | null, usage: TokenUsageInfo | null, tps: number | null) {
  const turn = stats?.latestTurn;
  const coverage = stats?.usageCoverage;
  const complete = !coverage || (coverage.reported > 0 && coverage.reported === coverage.turns);
  return {
    latestUsage: turn ? turn.usage : usage,
    latestTokensPerSecond: turn ? turn.tokensPerSecond : tps,
    total: complete ? stats?.tokens : null,
  };
}

export function formatCost(value: number | null, currency = "USD"): string {
  if (value === null || !Number.isFinite(value) || value < 0) return "—";
  return currency === "USD" ? `$${value.toFixed(4)}` : `${value.toFixed(4)} ${currency}`;
}
