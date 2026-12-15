import assert from "node:assert/strict";
import test from "node:test";
import { formatCost, reportedUsage } from "../src/primitives/session-usage.ts";

test("unified latestRequest populates both native and external usage and TPS", () => {
  const total = { input: 25542, output: 4963, cacheRead: 196299, cacheWrite: 0, total: 226804 };
  const last = { input: 2988, output: 2147, cacheRead: 37101, cacheWrite: 0 };
  const stats = {
    tokens: total,
    latestRequest: { usage: last, generationSeconds: 21.47, tokensPerSecond: 100 },
  };
  assert.deepEqual(reportedUsage(stats), {
    latestUsage: last,
    latestTokensPerSecond: 100,
    total,
  });
});

test("falls back to legacy latestTurn.requests when latestRequest is absent", () => {
  const total = { input: 25542, output: 4963, cacheRead: 196299, cacheWrite: 0 };
  const last = { input: 2988, output: 2147, cacheRead: 37101, cacheWrite: 0 };
  const stats = {
    tokens: total,
    usageCoverage: { reported: 1, turns: 1 },
    latestTurn: {
      usage: total,
      tokensPerSecond: 187.8,
      averageTokensPerSecond: 18.7,
      requests: [
        { usage: { input: 2122, output: 344, cacheRead: 21306, cacheWrite: 0 }, tokensPerSecond: 45 },
        { usage: last, tokensPerSecond: 100 },
      ],
    },
  };
  assert.deepEqual(reportedUsage(stats), {
    latestUsage: last,
    latestTokensPerSecond: 100,
    total,
  });
});

test("unknown latestRequest never falls back to turn aggregate", () => {
  const total = { input: 20, output: 5, cacheRead: 30, cacheWrite: 0 };
  for (const stats of [
    null,
    { tokens: total, latestTurn: { usage: total, tokensPerSecond: 15 } },
    { tokens: total, latestRequest: null },
    { tokens: total, latestRequest: { usage: null, generationSeconds: null, tokensPerSecond: null } },
  ]) {
    const shown = reportedUsage(stats);
    assert.equal(shown.latestUsage, null);
    assert.equal(shown.latestTokensPerSecond, null);
  }
});

test("cumulative totals stay visible whenever at least one turn reported usage", () => {
  const total = { input: 20, output: 5, cacheRead: 30, cacheWrite: 0 };
  const last = { input: 5, output: 2, cacheRead: 0, cacheWrite: 0 };
  // In-flight turn (1 reported out of 2 user messages) keeps settled cumulative totals visible.
  assert.deepEqual(reportedUsage({
    tokens: total,
    usageCoverage: { reported: 1, turns: 2 },
    latestRequest: { usage: last, generationSeconds: 0.2, tokensPerSecond: 10 },
  }), {
    latestUsage: last,
    latestTokensPerSecond: 10,
    total,
  });
  // Zero reported turns hides empty cumulative totals.
  assert.deepEqual(reportedUsage({
    tokens: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    usageCoverage: { reported: 0, turns: 1 },
    latestRequest: { usage: last, generationSeconds: 0.2, tokensPerSecond: 10 },
  }), {
    latestUsage: last,
    latestTokensPerSecond: 10,
    total: null,
  });
});

test("unknown cost and explicitly reported zero have distinct values", () => {
  assert.equal(formatCost(null), "—");
  assert.equal(formatCost(0), "$0.0000");
  assert.equal(formatCost(0.5, "credits"), "0.5000 credits");
});
