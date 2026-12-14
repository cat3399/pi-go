import type { SessionStatsInfo, TokenUsageInfo } from "../contracts";

// Native message usage is per request; external ACP receipts are per user turn.
// Only a measured request may populate the latest-request display for external
// sessions. Missing data must not fall back to the turn aggregate or a replayed
// assistant message carrying that aggregate.
export function reportedUsage(stats: SessionStatsInfo | null, usage: TokenUsageInfo | null, tps: number | null) {
  const turn = stats?.latestTurn;
  const coverage = stats?.usageCoverage;
  const external = !!turn || !!coverage;
  const request = turn?.requests?.at(-1);
  const complete = !coverage || (coverage.reported > 0 && coverage.reported === coverage.turns);
  return {
    latestUsage: external ? request?.usage ?? null : usage,
    latestTokensPerSecond: external ? request?.tokensPerSecond ?? null : tps,
    total: complete ? stats?.tokens : null,
  };
}

export function formatCost(value: number | null, currency = "USD"): string {
  if (value === null || !Number.isFinite(value) || value < 0) return "—";
  return currency === "USD" ? `$${value.toFixed(4)}` : `${value.toFixed(4)} ${currency}`;
}

export function needsExternalMeasurementRetry(stats: SessionStatsInfo | null): boolean {
  const turn = stats?.latestTurn;
  if (!turn) return false;
  const output = turn.usage?.output ?? 0;
  return output > 0 && !(turn.requests && turn.requests.length > 0);
}
