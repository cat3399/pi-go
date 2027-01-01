import assert from "node:assert/strict";
import test from "node:test";
import { ResourceCache } from "../src/workbench/resource-cache.ts";
import { TimelineArchive, presentationBudget } from "../src/workbench/timeline-archive.ts";
import { makeRunWindow, makeWindow, trimInterval } from "../src/workbench/timeline-window.ts";

function page(start, end, anchor = "one", generation = "g") {
  const run = { id: "r", lastEntryId: anchor, start: 0, end: 100 };
  return { sessionId: "s", version: { generation, log: 100, view: 1 }, anchorId: anchor,
    start, end, total: 100, run, connected: true, older: start ? `older-${start}` : undefined,
    newer: end < 100 ? `newer-${end}` : undefined,
    items: Array.from({ length: end - start }, (_, i) => ({ node: { id: `n${start + i}` }, message: { role: "assistant", content: anchor } })) };
}

function archiveWith(cache) {
  const archive = new TimelineArchive(cache);
  const keep = (key, page, afterId) => { cache.put(key, page); archive.remember(key, page, afterId); };
  return { archive, keep };
}

test("the page index releases references on eviction, replacement, invalidation and removal", () => {
  for (const discard of [c => c.put("pressure", "x".repeat(3900)), c => c.put("a", 1), c => c.invalidate("a"), c => c.forget("a")]) {
    const cache = new ResourceCache(8192);
    const { archive, keep } = archiveWith(cache);
    const window = makeRunWindow([page(12, 18)], false);
    const old = page(7, 12);
    keep("a", old);
    archive.remember("a", old); // another waiter for the same read
    assert.ok(archive.covers(window, "older"));
    discard(cache);
    assert.equal(archive.covers(window, "older"), false);
    assert.equal(archive.message("s", "g", "n8"), undefined);
    assert.equal(archive.adjacent(window, "older"), undefined);
  }
});

test("expiring a cached response detaches its interval before revalidation", async () => {
  const cache = new ResourceCache();
  const { archive, keep } = archiveWith(cache);
  const window = makeRunWindow([page(12, 18)], false);
  keep("a", page(7, 12));
  const result = await cache.read("a", async () => {
    assert.equal(archive.covers(window, "older"), false);
    return { token: "new", data: page(18, 24) };
  }, { maxAge: 0 });
  archive.remember("a", result.data);
  assert.equal(archive.covers(window, "older"), false);
  assert.equal(archive.covers(window, "newer"), true);
});

test("a sliced page never carries an opaque cursor for the wrong offset", () => {
  const { archive, keep } = archiveWith(new ResourceCache());
  keep("page", page(20, 40));
  const left = archive.adjacent(makeRunWindow([page(32, 48)], false), "older");
  const right = archive.adjacent(makeRunWindow([page(14, 28)], false), "newer");
  assert.deepEqual([left.start, left.end, left.older, left.newer], [20, 32, "older-20", undefined]);
  assert.deepEqual([right.start, right.end, right.older, right.newer], [28, 40, undefined, "newer-40"]);
});

test("position alone cannot cross a session, generation, run or branch", () => {
  const { archive, keep } = archiveWith(new ResourceCache());
  keep("a", page(0, 10));
  for (const target of [page(10, 15, "different-tip"), page(10, 15, "one", "other"),
    { ...page(10, 15), sessionId: "other" }, { ...page(10, 15), run: { id: "other", lastEntryId: "one" } }]) {
    assert.equal(archive.adjacent(makeRunWindow([target], false), "older"), undefined);
  }
});

test("only a connected successor extends a path, not a sibling from the same ancestor", () => {
  const { archive, keep } = archiveWith(new ResourceCache());
  const overview = (anchorId, connected) => ({ ...page(0, 1, anchorId), run: undefined, connected,
    runs: [{ id: "r", header: { id: "r" }, lastEntryId: anchorId }] });
  keep("first", page(0, 10));
  keep("head", overview("two", true), "one");
  keep("fork", overview("three", true), "one");
  keep("detached", overview("four", false), "two");
  const lookup = id => archive.adjacent(makeRunWindow([page(10, 20, id)], false), "older");
  assert.equal(lookup("two").run.lastEntryId, "two");
  assert.equal(lookup("three"), undefined);
  assert.equal(lookup("four"), undefined);
});

test("a stale final overview is not reused when the same run's answer changes", () => {
  const { archive, keep } = archiveWith(new ResourceCache());
  const overview = (start, end, anchorId) => ({ ...page(start, end, anchorId), run: undefined, total: 3,
    runs: Array.from({length:end-start}, (_, i) => ({id:`n${start+i}`, header:{id:`n${start+i}`}, lastEntryId:anchorId})) });
  keep("old", overview(0, 3, "before"));
  keep("latest", overview(2, 3, "after"), "before");
  const window = makeWindow([overview(0, 2, "after")], false);
  const next = archive.adjacent(window, "newer");
  assert.equal(next.runs[0].lastEntryId, "after");
  assert.deepEqual(next.items.map(item => item.node.id), ["n2"]);
});

test("a measured viewport releases distant DOM pages without dropping cached source data", () => {
  const { archive, keep } = archiveWith(new ResourceCache());
  const pages = Array.from({length:10}, (_, i) => page(i * 10, (i + 1) * 10));
  pages.forEach((p, i) => keep(String(i), p));
  const mounted = trimInterval(pages, "older", new Set(["n11", "n22"]), "viewport");
  assert.deepEqual(mounted, pages.slice(0, 3));
  assert.equal(archive.adjacent(makeRunWindow(mounted, false), "newer").start, 30);
});

test("host budgets are soft limits, not preallocated memory", () => {
  assert.equal(presentationBudget("mobile"), 128 * 1024 * 1024);
  assert.equal(presentationBudget("desktop"), 256 * 1024 * 1024);
  assert.equal(new ResourceCache(presentationBudget("mobile")).retainedBytes, 0);
});
