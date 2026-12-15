import type { SessionStatsInfo } from "../contracts";

export function reportedUsage(stats: SessionStatsInfo | null) {
  const request = stats?.latestRequest ?? stats?.latestTurn?.requests?.at(-1) ?? null;
  const coverage = stats?.usageCoverage;
  const hasTotal = stats?.tokens != null && (!coverage || coverage.reported > 0);
  return {
    latestUsage: request?.usage ?? null,
    latestTokensPerSecond: request?.tokensPerSecond ?? null,
    total: hasTotal ? stats.tokens : null,
  };
}

export function formatCost(value: number | null, currency = "USD"): string {
  if (value === null || !Number.isFinite(value) || value < 0) return "—";
  return currency === "USD" ? `$${value.toFixed(4)}` : `${value.toFixed(4)} ${currency}`;
}
