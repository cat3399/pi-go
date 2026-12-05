import assert from "node:assert/strict";
import test from "node:test";
import { formatCost, reportedUsage } from "../src/primitives/session-usage.ts";

test("TPS always belongs to the same turn as the output; native measurements pass through", () => {
  const native = { input: 5, output: 2, cacheRead: 0, cacheWrite: 0 };
  const stats = { tokens: native };
  assert.deepEqual(reportedUsage(stats, native, 15), { latestUsage: native, latestTokensPerSecond: 15, total: native });

  stats.latestTurn = { usage: { ...native, output: 545 }, tokensPerSecond: 187.8, averageTokensPerSecond: 18.7 };
  assert.equal(reportedUsage(stats, native, 15).latestUsage.output, 545);
  assert.equal(reportedUsage(stats, native, 15).latestTokensPerSecond, 187.8);
  stats.latestTurn.tokensPerSecond = null;
  assert.equal(reportedUsage(stats, native, 15).latestTokensPerSecond, null);
  stats.latestTurn.usage = null;
  stats.usageCoverage = { reported: 1, turns: 2 };
  assert.deepEqual(reportedUsage(stats, native, 15), { latestUsage: null, latestTokensPerSecond: null, total: null });
});

test("unknown cost and explicitly reported zero have distinct values", () => {
  assert.equal(formatCost(null), "—");
  assert.equal(formatCost(0), "$0.0000");
  assert.equal(formatCost(0.5, "credits"), "0.5000 credits");
});
