import assert from "node:assert/strict";
import test from "node:test";
import { TimelineController, nearestGap } from "../src/workbench/timeline-controller.ts";
import { hasNewer, trimInterval } from "../src/workbench/timeline-window.ts";

// Recorded on a 412 x 915 viewport: after a forward load dropped the leading
// page, the browser clamped scrollTop by 608px. This must not page backwards.
test("one swipe cannot loop through cached gaps or reverse on a scroll clamp", async () => {
  const c = new TimelineController();
  c.positioned(192460);
  c.input("newer", true);
  assert.equal(c.observe(192508, 0, false), "newer");
  const loads = [];
  await c.request({ direction: "newer", runId: "run" }, async () => { loads.push("newer"); });
  c.positioned(192686);
  c.input("newer");
  assert.equal(c.observe(192701, 0, false), undefined, "same touch sequence");
  c.endInput();
  assert.equal(c.observe(192078, 0, false), undefined, "programmatic clamp");
  assert.equal(c.following, false);
  c.input("older", true);
  assert.equal(c.observe(192003, 75, false), "older", "a new reverse gesture is allowed");
  assert.deepEqual(loads, ["newer"]);
});

test("input and programmatic movement are independent of data continuity", () => {
  const c = new TimelineController();
  c.positioned(500);
  assert.equal(c.observe(210, 290, true), undefined);
  assert.equal(c.following, true, "a layout change did not detach the reader");
  c.input("older");
  c.observe(200, 300, true);
  assert.equal(c.following, false);
  c.input("newer");
  c.observe(500, 0, false);
  assert.equal(c.following, false, "local end isn't the live end");
  c.observe(510, 0, true);
  assert.equal(c.following, true, "manual return resumes streaming");
});

test("overview and inline gaps share one request lane, including explicit retries", async () => {
  const c = new TimelineController();
  let release;
  const first = c.request({ direction: "older", runId: "r" }, () => new Promise(resolve => { release = resolve; }));
  await c.request({ direction: "older" }, async () => assert.fail("concurrent overview"));
  c.cancel();
  let finish;
  const fresh = c.request({ direction: "newer" }, () => new Promise(resolve => { finish = resolve; }));
  release(); await first;
  c.input("newer", true);
  assert.equal(c.demand, undefined, "stale completion cannot release another request");
  finish(); await fresh;
  c.reconcile(false, 0);
  assert.equal(c.following, false);
  c.reconcile(true, 0);
  assert.equal(c.following, true, "a tool-only page closed the last gap without growing");
  await assert.rejects(c.request({direction: "older"}, async () => { throw Error("offline"); }), /offline/);
  let retried = false;
  await c.request({direction: "older"}, async () => { retried = true; });
  assert.equal(retried, true);
});

test("loading an inline gap above a visible answer does not re-pin the user when the spinner appears", async () => {
  const c = new TimelineController();
  c.reconcile(true, 0);
  await c.request({ direction: "newer", runId: "previous" }, async () => {
    c.reconcile(true, 0);
    assert.equal(c.following, false);
  });
  c.reconcile(true, 392);
  assert.equal(c.following, false);
});

test("choose the closest directional gap using readable bounds, not the composer", () => {
  const older = { direction: "older", top: 46, bottom: 78 };
  const run = { direction: "newer", runId: "r", top: 720, bottom: 752 };
  const after = { direction: "newer", top: 898, bottom: 930 };
  const rows = [older, after, run];
  assert.equal(nearestGap(rows, "older", 46, 771), older);
  assert.equal(nearestGap(rows, "newer", 46, 771), run);
  assert.equal(nearestGap([run], "newer", 46, 590), run, "start before reaching the edge");
  assert.equal(nearestGap([{ ...run, top: 1700, bottom: 1732 }], "newer", 46, 590), undefined);
  assert.equal(nearestGap([older], "newer", 46, 771), undefined);
});

test("automatic fills require measurable cursor progress, stop at the budget and never switch edges", async () => {
  const controller = new TimelineController();
  const older = { runId: "one", direction: "older" };
  let edge = 100, reads = 0;
  await controller.request(older, async () => { edge--; reads++; }, () => edge, true);
  assert.equal(reads, 4, "short pages fill the screen within a bounded request budget");
  assert.equal(controller.following, true, "priming cannot change following intent");
  await controller.request(older, async () => { reads++; }, () => edge);
  assert.equal(reads, 5, "no progress stops the fill");
  await controller.request(older, async () => { edge--; reads++; controller.input("newer"); }, () => edge);
  assert.equal(reads, 6, "a reversal cancels the remainder of a fill");
  await controller.request(older, async () => { edge--; reads++; });
  assert.equal(reads, 7, "manual clicks still load once");
});

test("detaching or synchronizing the live end is not a forward pagination gap", () => {
  const tail = { end: 110, total: 110, following: false, latestAvailable: false };
  assert.equal(hasNewer(tail), false);
  assert.equal(hasNewer({ ...tail, following: true, latestAvailable: true }), false);
  assert.equal(hasNewer({ ...tail, latestAvailable: true }), true);
  assert.equal(hasNewer({ ...tail, latestAvailable: true, preview: true }), false);
  assert.equal(hasNewer({ ...tail, end: 107 }), true, "cursor-less gap after trimming an older snapshot");
});

test("byte-limited pages don't evict a visible tool and don't block forward progress", () => {
  const page = (start, end) => ({start, end, items: [{node: {id:`m${start}`}, message:{content:"x".repeat(240000)}}]});
  const pages = [page(89,91), page(91,93), page(93,102), page(102,122)];
  const visible = new Set(["m89"]);
  assert.equal(trimInterval(pages, "newer", visible), pages);
  assert.equal(trimInterval(pages, "newer", visible, "defer"), null);
  const trimmed = trimInterval(pages, "newer", new Set(["m93"]));
  assert.equal(trimmed[0].start, 91);
  assert.equal(trimmed.at(-1).end, 122);
  const small = Array.from({ length: 12 }, (_, i) => ({ start: i, end: i + 1, items: [] }));
  assert.equal(trimInterval(small, "older", new Set()), small, "pagination count is not a size limit");
});
