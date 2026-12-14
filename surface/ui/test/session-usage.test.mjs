import assert from "node:assert/strict";
import test from "node:test";
import { formatCost, needsExternalMeasurementRetry, reportedUsage } from "../src/primitives/session-usage.ts";

test("native per-request usage and speed pass through", () => {
  const native = { input: 5, output: 2, cacheRead: 0, cacheWrite: 0 };
  assert.deepEqual(reportedUsage({ tokens: native }, native, 15), {
    latestUsage: native, latestTokensPerSecond: 15, total: native,
  });
});

test("external latest request is not the sum of requests in the last user turn", () => {
  const total = { input: 25542, output: 4963, cacheRead: 196299, cacheWrite: 0 };
  const last = { input: 2988, output: 2147, cacheRead: 37101, cacheWrite: 0 };
  const stats = {
    tokens: total,
    usageCoverage: { reported: 1, turns: 1 },
    latestTurn: {
      usage: total, tokensPerSecond: 187.8, averageTokensPerSecond: 18.7,
      requests: [
        { usage: { input: 2122, output: 344, cacheRead: 21306, cacheWrite: 0 }, tokensPerSecond: 45 },
        { usage: last, tokensPerSecond: 100 },
      ],
    },
  };
  assert.deepEqual(reportedUsage(stats, total, 187.8), {
    latestUsage: last, latestTokensPerSecond: 100, total,
  });
  const shown = reportedUsage(stats, total, 187.8).latestUsage;
  assert.equal(shown.input + shown.cacheRead, 40089);
  assert.equal(shown.input + shown.cacheRead + shown.output, 42236);
  stats.latestTurn.requests[1].tokensPerSecond = null;
  assert.equal(reportedUsage(stats, total, 187.8).latestTokensPerSecond, null);
});

test("unknown request usage never inherits aggregate or earlier request usage", () => {
  const total = { input: 20, output: 5, cacheRead: 30, cacheWrite: 0 };
  for (const requests of [
    undefined, [],
    [{ output: 5, tokensPerSecond: null }], // Older core or unsupported local reader.
    [{ usage: total, tokensPerSecond: 15 }, { usage: null, tokensPerSecond: null }],
  ]) {
    const stats = { tokens: total, latestTurn: { usage: total, tokensPerSecond: 15, requests } };
    assert.deepEqual(reportedUsage(stats, total, 15), {
      latestUsage: null, latestTokensPerSecond: null, total,
    });
  }
  assert.deepEqual(reportedUsage({ tokens: total, usageCoverage: { reported: 1, turns: 2 } }, total, 15), {
    latestUsage: null, latestTokensPerSecond: null, total: null,
  });
  // The workbench does not pass replayed external assistant aggregates while
  // the accounting snapshot is still loading.
  assert.equal(reportedUsage(null, null, null).latestUsage, null);
});

test("request timing remains usable when its input breakdown is unavailable", () => {
  const stats = { latestTurn: { requests: [{ output: 25, tokensPerSecond: 50, usage: null }] } };
  const shown = reportedUsage(stats, null, 100);
  assert.equal(shown.latestUsage, null);
  assert.equal(shown.latestTokensPerSecond, 50);
});

test("incomplete cumulative coverage does not hide a known latest request", () => {
  const last = { input: 5, output: 2, cacheRead: 0, cacheWrite: 0 };
  const stats = {
    tokens: last, usageCoverage: { reported: 1, turns: 2 },
    latestTurn: { usage: last, requests: [{ usage: last, tokensPerSecond: 10 }] },
  };
  assert.deepEqual(reportedUsage(stats, null, null), {
    latestUsage: last, latestTokensPerSecond: 10, total: null,
  });
});

test("unknown cost and explicitly reported zero have distinct values", () => {
  assert.equal(formatCost(null), "—");
  assert.equal(formatCost(0), "$0.0000");
  assert.equal(formatCost(0.5, "credits"), "0.5000 credits");
});

test("external measurement retry triggers only when output was reported without per-request timings", () => {
  assert.equal(needsExternalMeasurementRetry(null), false);
  assert.equal(needsExternalMeasurementRetry({ tokens: { input: 5, output: 2, cacheRead: 0, cacheWrite: 0 } }), false);
  assert.equal(needsExternalMeasurementRetry({ latestTurn: { usage: { input: 5, output: 0, cacheRead: 0, cacheWrite: 0 } } }), false);
  assert.equal(needsExternalMeasurementRetry({ latestTurn: { usage: { input: 5, output: 12, cacheRead: 0, cacheWrite: 0 } } }), true);
  assert.equal(needsExternalMeasurementRetry({ latestTurn: { usage: { input: 5, output: 12, cacheRead: 0, cacheWrite: 0 }, requests: [] } }), true);
  assert.equal(needsExternalMeasurementRetry({
    latestTurn: {
      usage: { input: 5, output: 12, cacheRead: 0, cacheWrite: 0 },
      requests: [{ output: 12, tokensPerSecond: 24, usage: null }],
    },
  }), false);
});
