import assert from "node:assert/strict";
import test from "node:test";
import { ResourceCache } from "../src/workbench/resource-cache.ts";
import { ApplicationDataStore } from "../src/workbench/application-data.ts";
import { hasNewer } from "../src/workbench/timeline-window.ts";
import { projectTimeline } from "../src/workbench/timeline-projection.ts";

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

const tick = () => new Promise((resolve) => setImmediate(resolve));
async function until(check) {
  for (let i = 0; i < 100; i++) { if (check()) return; await new Promise((resolve) => setTimeout(resolve, 5)); }
  assert.fail("condition was not reached");
}

test("identical reads singleflight, and invalidation rejects an in-flight old response", async () => {
  const cache = new ResourceCache();
  const old = deferred(), fresh = deferred();
  let count = 0;
  const load = () => (++count === 1 ? old.promise : fresh.promise);
  const one = cache.read("history", load), two = cache.read("history", load);
  await tick();
  assert.equal(count, 1);
  cache.invalidate("history");
  const three = cache.read("history", load);
  old.resolve({ token: "old", data: ["old"] });
  await tick();
  assert.equal(count, 2);
  assert.equal(cache.peek("history"), undefined);
  fresh.resolve({ token: "new", data: ["new"] });
  assert.deepEqual((await Promise.all([one, two, three])).map((result) => result.data), [["new"], ["new"], ["new"]]);
  assert.deepEqual((await cache.read("history", load)).data, ["new"]);
  assert.equal(count, 2, "validated cached range needs no read");
});

test("failed requests retain successful data and byte eviction does not evict pinned working data", async () => {
  const cache = new ResourceCache(3000);
  cache.put("one", { text: "a".repeat(500) });
  const unpin = cache.pin("one");
  cache.put("two", { text: "b".repeat(500) });
  cache.put("three", { text: "c".repeat(500) });
  assert.ok(cache.peek("one"));
  assert.equal(cache.peek("two"), undefined);
  assert.ok(cache.retainedBytes <= cache.budget);
  cache.invalidate("one");
  await assert.rejects(cache.read("one", () => Promise.reject(new Error("offline"))), /offline/);
  assert.equal(cache.peek("one").text.length, 500);
  assert.equal(cache.isFresh("one"), false);
  unpin();
});

function fakeClient() {
  let sequence = 0, epoch = "EpochA", generation = "SourceA", log = 1, state = 5, payloadVersion = 0;
  let streaming = { id: "AgentA/2", message: { role: "assistant", content: [{ type: "text", text: "partial" }] } };
  const calls = [], subscriptions = [];
  const info = { id: "one", cwd: "/project", projectRoot: "/project", path: "/one.jsonl", created: "2026-01-01T00:00:00Z", modified: "2026-01-02T00:00:00Z", messageCount: 1, firstMessage: "question" };
  const version = () => ({ generation, log, view: log });
  const record = (index) => ({ node: { id: `n${index}`, parentId: index > 1 ? `n${index - 1}` : null, type: "message", role: (index - 1) % (client.runSize ?? 4) === 0 ? "user" : "assistant", timestamp: "2026-01-01T00:00:00Z", preview: `entry ${index}`, hasChildren: false, rawBytes: 100, contentToken: `entry-${index}-${payloadVersion}` }, message: { role: (index - 1) % (client.runSize ?? 4) === 0 ? "user" : "assistant", content: `entry ${index}` } });
  const live = () => ({ sessionId: "one", active: !client.inactive, version: { generation: "AgentA", state, configuration: 1, queue: 1 },
    activityVersion: { generation: "ActivityA", revision: 3 }, bashVersion: { generation: "ActivityA", revision: 1 },
    state: { cwd: "/project", phase: "provider", isStreaming: true, queuedMessages: { steering: [], followUp: [] }, ...client.runtimeState },
    history: { ...version(), leafId: `n${log}` }, latestUsage: client.latestUsage ?? null, streaming, pending: [], toolsRunning: [] });
  const client = {
    kind: "remote", endpoint: "https://fixture.invalid", calls, subscriptions, info,
    delayLive: null,
    snapshot() { throw new Error("whole application snapshot is forbidden in paged reads"); },
    sessionView() { throw new Error("whole session projection is forbidden in paged reads"); },
    async readApplicationResource(kind, query, known) {
      calls.push({ kind, query, known });
      const data = kind === "overview" ? { agentDir: "/agent", defaultCwd: "/project", projects: [{ path: "/project", modified: info.modified, sessionCount: 1 }], sessionCount: 1, runningSessionIds: client.runningSessionIds ?? ["one"] }
        : { version: "DirectoryA", sessions: [info], total: 1, start: 0 };
      return { token: JSON.stringify(data), data: structuredClone(data), cursor: `${epoch}:${sequence}` };
    },
    async readResource(id, kind, query = {}, known) {
      calls.push({ id, kind, query, known });
      let data;
      if (client.deleted) throw Object.assign(new Error("session not found"), { status: 404 });
      if (kind === "entry") data = { sessionId: id, generation, entryId: query.entryId, contentToken: record(Number(query.entryId.slice(1))).node.contentToken, message: record(Number(query.entryId.slice(1))).message };
      if (kind === "metadata") data = { sessionId: id, version: version(), info, filePath: info.path, leafId: `n${log}`, latestUsage: client.latestUsage ?? null };
      if (kind === "live") { data = live(); if (client.delayLive) { const wait = client.delayLive; client.delayLive = null; await wait.promise; } }
      if (kind === "runs" || kind === "history") {
        if (query.cursor) assert.ok(!query.at && !query.aroundId && !query.afterId && !query.direction, "fixed cursors cannot be combined with a fresh position query");
        const cursor = query.cursor ? JSON.parse(query.cursor) : null;
        const at = cursor?.at ?? query.at ?? version();
        const rawTotal = cursor?.rawTotal ?? Number((query.leafId ?? `n${at.log}`).slice(1));
        const size = client.runSize ?? 4;
        const run = (index) => {
          const start = index * size, end = Math.min(rawTotal, start + size), header = { ...record(start + 1).node, position: start };
          return { id: header.id, header, result: end > start + 1 ? { ...record(end).node, position: end - 1 } : undefined,
            start, end, lastEntryId: `n${end}`, lastActivity: record(end).node.timestamp, processCount: Math.max(0, end - start - 2), resultHasProcess: false, anchors: [header] };
        };
        const runId = cursor?.runId ?? query.runId;
        const scoped = runId ? run(Math.floor((Number(runId.slice(1)) - 1) / size)) : undefined;
        const floor = kind === "history" ? scoped?.start ?? 0 : 0;
        const total = kind === "runs" ? Math.ceil(rawTotal / size) : (scoped?.end ?? rawTotal) - floor;
        const afterRaw = query.afterId ? Number(query.afterId.slice(1)) : 0;
        const after = kind === "runs" ? Math.floor(afterRaw / size) : Math.max(0, afterRaw - floor);
        const connected = afterRaw <= rawTotal;
        const lower = connected ? Math.min(total, after) : 0;
        const newer = cursor?.direction === "newer" || query.direction === "newer";
        const position = query.aroundId ? (kind === "runs" ? Math.ceil(Number(query.aroundId.slice(1)) / size) : Number(query.aroundId.slice(1)) - floor)
          : cursor ? cursor.position : newer ? lower : total;
        const start = newer ? position : Math.max(lower, position - (query.limit ?? 128));
        const end = newer ? Math.min(total, position + (query.limit ?? 128)) : position;
        const runs = kind === "runs" ? Array.from({ length: end - start }, (_, index) => run(start + index)) : undefined;
        const metadataOnly = cursor?.metadataOnly ?? query.metadataOnly;
        const items = runs ? metadataOnly ? [] : runs.flatMap((run) => [record(run.start + 1), ...(run.result ? [{ ...record(run.end), projection: "answer" }] : [])])
          : Array.from({ length: end - start }, (_, index) => record(floor + start + index + 1));
        const token = (direction, position) => JSON.stringify({ at, rawTotal, direction, position, metadataOnly, runId });
        data = { sessionId: id, version: at, anchorId: `n${rawTotal}`, items, start, end, total, connected, runs, run: scoped,
          ...(start ? { older: token("older", start) } : {}), ...(end < total ? { newer: token("newer", end) } : {}) };
      }
      if (kind === "nodes") {
        const encoded = query.cursor ? JSON.parse(query.cursor) : null;
        const at = encoded?.at ?? query.at ?? version();
        const total = Number((query.leafId ?? `n${at.log}`).slice(1));
        const after = query.afterId ? Number(query.afterId.slice(1)) : 0;
        const connected = after <= total;
        const floor = connected ? after : 0;
        const matching = Array.from({ length: total - floor }, (_, index) => floor + index + 1)
          .filter((index) => query.entryType !== "compaction" && (!query.role || record(index).node.role === query.role));
        const offset = encoded?.offset ?? 0, end = Math.min(matching.length, offset + (query.limit ?? 80));
        data = { sessionId: id, version: at, connected,
          items: matching.slice(offset, end).map((index) => ({ ...record(index).node, position: index - 1 })),
          ...(end < matching.length ? { next: JSON.stringify({ at, offset: end }) } : {}) };
      }
      if (!data) throw new Error(`unexpected resource ${kind}`);
      return { token: JSON.stringify(data), data: structuredClone(data) };
    },
    subscribe(after, observer, sessions) {
      const subscription = { after, observer, sessions, closed: false, ready: Promise.resolve(), close() { this.closed = true; } };
      subscriptions.push(subscription);
      return subscription;
    },
    emit(event, id = "one") {
      const envelope = { sessionId: id, sequence: ++sequence, cursor: `${epoch}:${sequence}`, event };
      const subscription = subscriptions.at(-1);
      if (subscription && !subscription.closed) subscription.observer.onEvent(envelope);
    },
    advance() { log = 2; state = 8; streaming = null; },
    restart() { epoch = "EpochB"; sequence = 1; generation = "SourceB"; state = 1; streaming = null; },
    setLog(value) { log = value; },
    setStreaming(value) { state++; streaming = value; },
    changeEntry() { payloadVersion++; },
  };
  return client;
}

test("background completion updates the sidebar summary and leaves the new reply unread", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runningSessionIds = [];
  client.info.lastAssistantMessageId = "old";
  client.info.messageCount = 2;
  await store.start();
  await store.loadDirectory("/project");
  assert.deepEqual(store.unreadSessionIds, [], "existing history starts without unread badges");
  client.emit({ type: "agent_start", activityVersion: { generation: "ActivityA", revision: 4 }, activity: { phase: "provider", isStreaming: true } });
  assert.deepEqual(store.snapshot.runningSessionIds, ["one"]);
  client.info.lastAssistantMessageId = "n4";
  client.info.messageCount = 4;
  client.setLog(4);
  client.emit({ type: "agent_settled", activityVersion: { generation: "ActivityA", revision: 5 }, activity: { phase: "idle", isStreaming: false } });
  await until(() => store.unreadSessionIds.includes("one"));
  assert.deepEqual(store.snapshot.runningSessionIds, []);
  assert.equal(client.calls.some((call) => call.kind === "runs" || call.kind === "history"), false, "background badges need no transcript reads");
  client.runtimeState = { phase: "idle", isStreaming: false };
  await store.loadSession("one");
  store.markRead("one");
  assert.deepEqual(store.unreadSessionIds, []);
  store.stop();
});

test("local submission activity survives stale idle reads and clears after rejection or reconciliation", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runningSessionIds = [];
  client.runtimeState = { phase: "idle", isStreaming: false };
  await store.start();
  const finish = store.beginLocalActivity("one");
  assert.deepEqual(store.snapshot.runningSessionIds, ["one"]);
  await store.loadSession("one");
  assert.deepEqual(store.snapshot.runningSessionIds, ["one"]);
  finish();
  assert.deepEqual(store.snapshot.runningSessionIds, []);
  const accepted = store.beginLocalActivity("one");
  client.runtimeState = { phase: "provider", isStreaming: true };
  await store.loadSession("one", true);
  accepted();
  assert.deepEqual(store.snapshot.runningSessionIds, ["one"]);
  client.runtimeState = { phase: "idle", isStreaming: false };
  await store.loadSession("one", true);
  assert.deepEqual(store.snapshot.runningSessionIds, []);
  store.stop();
});

test("latest usage survives receipt handoff, history paging, compaction and reconnect without process reads", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  const usage = { input: 20, output: 8, cacheRead: 100, cacheWrite: 0, totalTokens: 128 };
  const source = { entryId: "n2", timestamp: 1790000000000, provider: "test", api: "test", model: "test", usage };
  client.latestUsage = source;
  client.setLog(1600);
  await store.start();
  await store.loadSession("one");
  store.select("test", "one");
  const expected = store.latestUsage("one");
  assert.deepEqual(expected.usage, usage);
  await store.pageHistory("one", "older");
  assert.deepEqual(store.latestUsage("one"), expected, "scrolling history cannot select another response's statistics");
  const completed = { role: "assistant", ...source, timestamp: source.timestamp + 1, usage: { ...usage, output: 12, totalTokens: 132 }, stopReason: "toolUse" };
  client.emit({ type: "message_end", readVersion: { generation: "AgentA", state: 6, configuration: 1, queue: 1 }, messageId: "AgentA/next", message: completed });
  const next = store.latestUsage("one");
  assert.equal(next.usage.output, 12);
  client.latestUsage = { ...completed, entryId: "n1601" };
  client.setLog(1601);
  client.advance(); client.setLog(1601);
  client.emit({ type: "message_receipt", accepted: true, messageId: "AgentA/next", entryId: "n1601", generation: "SourceA" });
  await store.loadSession("one", true);
  assert.equal(store.session("one").pending.length, 0);
  assert.deepEqual(store.latestUsage("one"), next, "persisted tool-call assistants need no overview message");
  client.emit({ type: "message_start", readVersion: { generation: "AgentA", state: 9, configuration: 1, queue: 1 }, messageId: "AgentA/new", message: { role: "assistant", usage: { ...usage, output: 0 }, timestamp: source.timestamp + 2 } });
  assert.deepEqual(store.latestUsage("one"), next, "unfinished usage must not clear or replace the last completed response");
  client.emit({ type: "compaction_end" });
  await store.loadSession("one", true);
  assert.deepEqual(store.latestUsage("one"), next);
  store.stop();
  const reopened = new ApplicationDataStore(client);
  client.inactive = true;
  await reopened.loadSession("one");
  assert.deepEqual(reopened.latestUsage("one"), next, "inactive metadata restores usage without admitting a runtime");
  assert.equal(client.calls.filter((call) => call.kind === "history" || call.kind === "entry").length, 0);
  client.restart(); client.latestUsage = null;
  await reopened.loadSession("one", true);
  assert.equal(reopened.latestUsage("one"), null, "replacement source cannot inherit stale usage");
  reopened.stop();
});

test("a new user-only run reuses its overview and hands later receipts into the process without a cold read", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start();
  await store.loadSession("one");
  store.select("test", "one");
  const initial = store.runDetails("one", "n1");
  assert.equal(initial.total, 1);
  assert.deepEqual(initial.pages.flatMap((page) => page.items.map((item) => item.node.id)), ["n1"]);
  const unwatch = store.watchRun("one", "n1");
  await store.loadRun("one", "n1");
  assert.equal(client.calls.filter((call) => call.kind === "history").length, 0, "the overview already contains this entire run");

  client.emit({ type: "message_end", readVersion: { generation: "AgentA", state: 6, configuration: 1, queue: 1 },
    messageId: "AgentA/next", message: { role: "assistant", content: "live process" } });
  client.advance(); client.setLog(3);
  client.emit({ type: "message_receipt", accepted: true, messageId: "AgentA/next", entryId: "n2", generation: "SourceA" });
  await store.loadSession("one", true);
  assert.equal(store.session("one").pending.length, 0);
  const detail = store.runDetails("one", "n1");
  assert.equal(detail.total, 3);
  assert.deepEqual(detail.pages.flatMap((page) => page.items.map((item) => item.node.id)), ["n1", "n2", "n3"]);
  assert.deepEqual(client.calls.filter((call) => call.kind === "history").map((call) => call.query.afterId), ["n1"], "append to the known prefix before discarding live receipts");
  unwatch(); store.stop();
});

test("an overview cannot stand in for a run containing omitted metadata entries", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(2);
  const read = client.readResource;
  client.readResource = async (...args) => {
    const result = await read(...args);
    if (args[1] === "runs") {
      // The second raw entry is a setting change, so it is absent from the
      // overview's messages but still occupies a position in scoped history.
      result.data.runs[0].result = undefined;
      result.data.items = result.data.items.slice(0, 1);
    }
    return result;
  };
  await store.loadSession("one");
  assert.equal(store.runDetails("one", "n1"), undefined);
  store.stop();
});

test("cached session revisits read no whole projection and reuse the fixed history range", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000);
  const view = await store.loadSession("one");
  assert.equal(view.window.pages[0].runs.length, 128);
  assert.equal(view.window.start, 2872);
  assert.equal(client.calls.find((call) => call.kind === "runs" && !call.query.metadataOnly).query.maxBytes, 512 * 1024);
  const count = client.calls.length;
  assert.equal(await store.loadSession("one"), view);
  assert.equal(client.calls.length, count);
  const owner = Symbol();
  store.select(owner, "one");
  await store.loadSession("one");
  assert.equal(client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).length, 1);
  store.select(owner, null);
});

test("snapshot overlap uses core message IDs and receipts; a tail read replaces pending exactly once", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start();
  const owner = Symbol();
  store.select(owner, "one");
  const delayed = deferred();
  client.delayLive = delayed;
  const baseline = store.loadSession("one");
  await tick();
  const version = (state) => ({ generation: "AgentA", state, configuration: 1, queue: 1 });
  client.emit({ type: "message_update", readVersion: version(6), messageId: "AgentA/2", message: { role: "assistant", content: "complete" } });
  client.emit({ type: "message_end", readVersion: version(7), messageId: "AgentA/2", message: { role: "assistant", content: "complete" } });
  client.advance();
  client.emit({ type: "message_receipt", readVersion: version(8), messageId: "AgentA/2", generation: "SourceA", entryId: "n2", logVersion: 2, viewVersion: 2, accepted: true, durable: true });
  assert.equal(store.lastAppliedCursor, "EpochA:0", "buffered events must not advance the cache checkpoint");
  delayed.resolve();
  await baseline;
  assert.equal(store.session("one").pending.length, 1);
  assert.equal(store.session("one").pending[0].entryId, "n2");
  assert.equal(store.session("one").live.streaming, null);
  await until(() => store.session("one").window.anchorId === "n2");
  assert.equal(store.session("one").pending.length, 0);
  assert.deepEqual(store.session("one").window.pages.flatMap((page) => page.items.map((item) => item.node.id)), ["n1", "n2"]);
  const history = client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly);
  assert.equal(history.length, 2);
  assert.equal(history[1].query.afterId, "n1");
  assert.equal(store.lastAppliedCursor, "EpochA:3");
  store.stop();
});

test("resource versions deduplicate replay while activity has its own revision", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start();
  await store.loadSession("one");
  client.emit({ type: "message_update", readVersion: { generation: "AgentA", state: 4, configuration: 1, queue: 1 }, messageId: "AgentA/2", message: { role: "assistant", content: "stale" } });
  assert.equal(store.session("one").live.streaming.message.content[0].text, "partial");
  client.emit({ type: "live_resource", activityVersion: { generation: "ActivityA", revision: 4 }, activity: { phase: "retry_wait", retryWaiting: true, retryAttempt: 2 } });
  assert.equal(store.session("one").live.state.retryWaiting, true);
  client.emit({ type: "auto_retry_start", readVersion: { generation: "AgentA", state: 3, configuration: 1, queue: 1 }, activityVersion: { generation: "ActivityA", revision: 3 }, activity: { phase: "retry_wait", retryWaiting: false } });
  assert.equal(store.session("one").live.state.retryWaiting, true);
  store.stop();
});

test("restart replaces both resource generation and opaque cursor even at a lower sequence", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start();
  const owner = Symbol();
  store.select(owner, "one");
  await store.loadSession("one");
  for (let i = 0; i < 8; i++) client.emit({ type: "unrelated" });
  assert.equal(store.lastAppliedCursor, "EpochA:8");
  client.restart();
  client.subscriptions.at(-1).observer.onReset(1, "expired", "EpochB:1");
  await until(() => store.session("one").metadata.version.generation === "SourceB");
  assert.equal(store.session("one").window.version.generation, "SourceB");
  assert.equal(store.lastAppliedCursor, "EpochB:1");
  assert.deepEqual(client.subscriptions.at(-1).sessions, ["one"]);
  store.stop();
});

test("history render windows stay bounded and old-node lookup skips all intervening pages", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000);
  await store.loadSession("one");
  for (let index = 0; index < 5; index++) await store.pageHistory("one", "older");
  let value = store.session("one").window;
  assert.ok(value.pages.flatMap((page) => page.items).length <= 768);
  assert.equal(value.start, 2232);
  assert.equal(value.end, 2616);
  await store.pageHistory("one", "newer");
  value = store.session("one").window;
  assert.equal(value.end, 2744);
  const previous = client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).length;
  await store.pageHistory("one", "latest", "n21");
  assert.equal(client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).length, previous + 1);
  assert.equal(store.session("one").window.end, 6);
  assert.equal(store.session("one").window.following, false);
  await store.pageHistory("one", "latest");
  assert.equal(store.session("one").window.end, 3000);
});

test("small tail updates accumulate into a recent window instead of evicting one page per message", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(512);
  await store.loadSession("one");
  for (let log = 513; log <= 552; log++) {
    client.setLog(log);
    await store.loadSession("one", true);
  }
  const value = store.session("one").window;
  assert.equal(value.start, 0);
  assert.equal(value.end, 138);
  assert.equal(value.pages.length, 2);
});

test("requests from a stopped connection cannot overwrite its resumed baseline", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  const wait = deferred();
  client.delayLive = wait;
  const old = store.loadSession("one");
  await tick();
  store.stop();
  client.restart();
  const current = store.loadSession("one", true);
  wait.resolve();
  await Promise.all([old, current]);
  assert.equal(store.session("one").metadata.version.generation, "SourceB");
});


test("failed recovery keeps the applied cursor and automatically retries the baseline", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start();
  store.select(Symbol(), "one");
  await store.loadSession("one");
  client.emit({ type: "unrelated" });
  const applied = store.lastAppliedCursor;
  const read = client.readResource.bind(client);
  let fail = true;
  client.readResource = async (...args) => {
    if (fail && args[1] === "live") throw new Error("offline during baseline");
    return read(...args);
  };
  client.restart();
  client.subscriptions.at(-1).observer.onReset(1, "expired", "EpochB:1");
  await until(() => store.lastError.includes("offline"));
  assert.equal(store.lastAppliedCursor, applied);
  assert.ok(client.subscriptions.at(-1).closed);
  fail = false;
  // The retry timer owns reconnecting; no user action or periodic poll is used.
  await new Promise((resolve) => setTimeout(resolve, 550));
  await until(() => store.lastAppliedCursor === "EpochB:1");
  assert.equal(store.session("one").metadata.version.generation, "SourceB");
  assert.equal(client.subscriptions.at(-1).closed, false);
  store.stop();
});

test("recovery holds both events and cursor until the selected baseline completes", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start();
  store.select(Symbol(), "one");
  await store.loadSession("one");
  client.emit({ type: "unrelated" });
  const applied = store.lastAppliedCursor, pending = deferred();
  client.restart();
  client.delayLive = pending;
  client.subscriptions.at(-1).observer.onReset(1, "expired", "EpochB:1");
  await until(() => client.subscriptions.at(-1).after === "EpochB:1");
  client.emit({ type: "unrelated" });
  client.subscriptions.at(-1).observer.onConnected("EpochB:2");
  assert.equal(store.lastAppliedCursor, applied);
  pending.resolve();
  await until(() => store.lastAppliedCursor === "EpochB:2");
  assert.equal(store.session("one").metadata.version.generation, "SourceB");
  store.stop();
});

test("a second reset during recovery renews the baseline before applying a checkpoint", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start(); store.select(Symbol(), "one"); await store.loadSession("one");
  client.emit({ type: "unrelated" });
  const applied = store.lastAppliedCursor, pending = deferred();
  client.restart(); client.delayLive = pending;
  client.subscriptions.at(-1).observer.onReset(1, "expired", "EpochB:1");
  await until(() => client.subscriptions.at(-1).after === "EpochB:1");
  const count = client.calls.filter((call) => call.kind === "overview").length;
  client.subscriptions.at(-1).observer.onReset(1, "expired again", "EpochB:1");
  pending.resolve();
  assert.equal(store.lastAppliedCursor, applied);
  await until(() => client.calls.filter((call) => call.kind === "overview").length > count && store.lastAppliedCursor === "EpochB:1");
  store.stop();
});


test("full navigation is metadata-only, appends only its tail, and distant jumps read one body page", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000); store.select(Symbol(), "one");
  await store.loadSession("one");
  await until(() => store.navigation("one")?.items.length === 3000);
  assert.equal(client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).length, 1);
  const original = store.navigation("one").items.map((item) => item.id);
  const count = client.calls.length;
  client.setLog(12004); await store.loadSession("one", true);
  await until(() => store.navigation("one")?.items.length === 3001);
  assert.deepEqual(store.navigation("one").items.slice(0, 3000).map((item) => item.id), original);
  const nodes = client.calls.slice(count).filter((call) => call.kind === "runs" && call.query.metadataOnly);
  assert.equal(nodes.length, 1);
  assert.ok(nodes.every((call) => call.query.afterId === "n12000"));
  const bodyReads = client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).length;
  await store.pageHistory("one", "latest", "n21");
  assert.equal(client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).length, bodyReads + 1);
  assert.equal(client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).at(-1).query.aroundId, "n21");
  assert.equal(store.navigation("one").items.length, 3001, "paging never renumbers the full navigation index");
  assert.equal(store.navigation("one").items[0].summary, "entry 4", "navigation items include the assistant result preview");
  assert.equal(store.navigation("one").items[3000].summary, "entry 12004", "appended tail run includes its result summary");
  client.setLog(12005); await store.loadSession("one", true);
  await until(() => store.navigation("one")?.items.length === 3002);
  assert.equal(store.navigation("one").items[3001].summary, undefined, "unanswered user turn omits summary until a result arrives");
  client.setLog(12008); await store.loadSession("one", true);
  await until(() => store.navigation("one")?.items[3001]?.summary === "entry 12008");
  store.stop();
});


test("runtime admission preserves an edit draft only when the full entry identity matches", async () => {
  for (const changed of [false, true]) {
    const client = fakeClient(), store = new ApplicationDataStore(client);
    store.select(Symbol(), "one"); await store.loadSession("one");
    const oldKey = store.draftKey("one", "SourceA", "n1");
    store.drafts.set(oldKey, { text: "unsent draft", original: "entry 1", contentToken: "entry-1-0" });
    store.editing.set(JSON.stringify(["one", "SourceA"]), "n1");
    client.restart(); if (changed) client.changeEntry();
    await store.loadSession("one", true);
    await tick();
    const newKey = store.draftKey("one", "SourceB", "n1");
    if (changed) {
      assert.equal(store.drafts.get(oldKey).text, "unsent draft");
      assert.equal(store.drafts.has(newKey), false, "a reused entry ID cannot receive another source's draft");
    } else {
      await until(() => store.drafts.has(newKey));
      assert.equal(store.drafts.get(newKey).text, "unsent draft");
      assert.equal(store.editing.get(JSON.stringify(["one", "SourceB"])), "n1");
    }
    store.stop();
  }
});

test("a session deleted during disconnection cannot trap all other synchronization in recovery", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start(); store.select(Symbol(), "one"); await store.loadSession("one");
  client.restart(); client.deleted = true;
  client.subscriptions.at(-1).observer.onReset(1, "expired", "EpochB:1");
  await until(() => store.lastAppliedCursor === "EpochB:1");
  assert.equal(store.session("one"), undefined);
  assert.equal(store.isMissing("one"), true);
  client.emit({ type: "unrelated" }, "another");
  assert.equal(store.lastAppliedCursor, "EpochB:2");
  store.stop();
});


test("scrolling past an old snapshot reads the next new page without skipping the append gap", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(1024); await store.loadSession("one");
  await store.pageHistory("one", "older");
  client.setLog(4096); await store.loadSession("one", true);
  assert.equal(store.session("one").window.end, 256);
  await store.pageHistory("one", "newer");
  const window = store.session("one").window;
  assert.equal(window.end, 384);
  assert.equal(window.total, 1024);
  assert.equal(window.pages.at(-1).items[0].node.id, "n1025");
  const query = client.calls.filter((call) => call.kind === "runs" && !call.query.metadataOnly).at(-1).query;
  assert.equal(query.afterId, "n1024");
  assert.equal(query.direction, "newer");
  assert.equal(window.following, false);
});


test("a writer conflict keeps saved history readable and retries access without locking other sessions", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client, 1);
  client.inactive = true;
  store.select(Symbol(), "one"); // The selected session's access hint must survive payload eviction.
  let locked = true, attempts = 0;
  client.dispatch = async (id, command) => {
    assert.equal(command.type, "get_tools"); attempts++;
    if (id === "one" && locked) throw Object.assign(new Error("Locked"), { status: 423 });
    return [];
  };
  const view = await store.loadSession("one");
  assert.equal(view.live.active, false);
  assert.equal(store.isSessionReadOnly("one"), false, "absence of a local Runtime does not imply a lock");
  assert.equal(await store.sessionTools("one"), null);
  assert.equal(store.isSessionReadOnly("one"), true);
  assert.equal(await store.sessionTools("one"), null);
  assert.equal(attempts, 1, "reuse a confirmed lock until revalidation");
  assert.deepEqual(await store.sessionTools("two"), []);
  assert.equal(store.isSessionReadOnly("two"), false, "an empty tool list is writable");
  client.setLog(4);
  assert.equal((await store.loadSession("one", true)).window.pages[0].items.at(-1).message.content, "entry 4");
  assert.equal(store.lastError, "");
  locked = false;
  assert.deepEqual(await store.sessionTools("one", true), []);
  assert.equal(store.isSessionReadOnly("one"), false);
});

test("only writer contention changes access, including a conflict received while sending", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  const failure = Object.assign(new Error("session source changed while reading"), { status: 409 });
  client.dispatch = async () => { throw failure; };
  await assert.rejects(store.sessionTools("one"), failure);
  assert.equal(store.noteWriterConflict("one", new Error("disk I/O error")), false);
  assert.equal(store.isSessionReadOnly("one"), false);
  assert.equal(store.noteWriterConflict("one", "open session: session already has an active writer: file.jsonl"), true);
  assert.equal(store.isSessionReadOnly("one"), true);
  client.dispatch = async () => [];
  store.invalidateConfiguration();
  await store.sessionTools("one");
  assert.equal(store.isSessionReadOnly("one"), false);
});

test("the first readonly paint does not download an index that Runtime admission will replace", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.inactive = true; client.setLog(12000); store.select(Symbol(), "one");
  await store.loadSession("one"); await tick();
  assert.equal(client.calls.filter((call) => call.kind === "runs" && call.query.metadataOnly).length, 0);
  client.inactive = false; client.restart();
  await store.loadSession("one", true); await store.ensureNavigation("one");
  assert.equal(store.navigation("one").items.length, 3000);
  assert.equal(client.calls.filter((call) => call.kind === "runs" && call.query.metadataOnly).length, 12);
  store.stop();
});

test("the first screen seeds both directory levels and expanding a project reuses its session page", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  const info = (project, index) => ({ id: `${project}-${index}`, cwd: project, projectRoot: project, path: `${project}/${index}.jsonl`,
    modified: new Date(Date.UTC(2026, 0, 40 - index)).toISOString(), created: "2026-01-01T00:00:00Z", messageCount: 2, firstMessage: `question ${index}` });
  const directory = (project, start, limit) => ({ version: project, total: 35, start,
    sessions: Array.from({ length: Math.min(limit, 35 - start) }, (_, index) => info(project, start + index)),
    ...(start + limit < 35 ? { next: JSON.stringify({ project, start: start + limit }) } : {}) });
  const projectPage = (start) => ({ version: "projects", start, total: 12,
    projects: Array.from({ length: Math.min(8, 12 - start) }, (_, index) => {
      const path = `/project-${start + index}`;
      return { project: { path, modified: "2026-01-01T00:00:00Z", sessionCount: 35 }, sessions: directory(path, 0, 8) };
    }), ...(start === 0 ? { next: "next-projects" } : {}) });
  client.readApplicationResource = async (kind, query) => {
    client.calls.push({ kind, query });
    let data;
    if (kind === "overview") {
      const page = projectPage(0);
      data = { agentDir: "/agent", defaultCwd: "/project-0", projects: page.projects.map((item) => item.project),
        directory: page, sessionCount: 420, runningSessionIds: [] };
    } else if (kind === "projects") data = projectPage(query.cursor ? 8 : 0);
    else if (kind === "directory") {
      const start = query.cursor ? JSON.parse(query.cursor).start : 0;
      data = directory(query.project, start, query.limit);
    }
    return { token: JSON.stringify(data), data, cursor: "EpochA:0" };
  };
  await store.start();
  assert.equal(store.snapshot.projects.length, 8);
  assert.equal(store.snapshot.sessions.length, 64);
  assert.equal(store.hasMoreProjects, true);
  await store.loadDirectory("/project-0");
  assert.deepEqual(client.calls.map((call) => call.kind), ["overview"], "opening a seeded project must not request its first page again");
  await store.loadDirectory("/project-0", "", true);
  assert.equal(store.directory("/project-0").sessions.length, 28);
  assert.equal(client.calls.at(-1).query.limit, 20);
  await store.refreshOverview(true);
  assert.equal(store.directory("/project-0").sessions.length, 28, "head validation must retain manually expanded rows");
  await store.loadProjects();
  assert.equal(store.snapshot.projects.length, 12);
  assert.equal(store.hasMoreProjects, false);
  const count = client.calls.length;
  await store.loadDirectory("/project-10");
  assert.equal(client.calls.length, count, "project continuation must seed its session rows too");
  await store.loadDirectory("/project-0", "", true);
  assert.equal(store.directory("/project-0").sessions.length, 35);
  assert.equal(store.directory("/project-0").next, undefined);
  store.stop();
});

test("run overviews are complete and raw process pages are requested only after expansion", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 1200; client.setLog(4800);
  await store.loadSession("one");
  const overview = store.session("one").window;
  assert.equal(overview.pages[0].runs.length, 4);
  assert.deepEqual(overview.pages[0].items.map((item) => item.node.id), ["n1", "n1200", "n1201", "n2400", "n2401", "n3600", "n3601", "n4800"]);
  assert.equal(client.calls.filter((call) => call.kind === "history").length, 0);
  await store.loadRun("one", "n1201");
  assert.equal(store.runDetails("one", "n1201").start, 0);
  for (let i = 0; i < 5; i++) await store.loadRun("one", "n1201", "newer");
  let detail = store.runDetails("one", "n1201");
  assert.equal(detail.start, 384);
  assert.equal(detail.end, 768);
  assert.ok(detail.pages.flatMap((page) => page.items).length <= 384);
  assert.equal(detail.run.header.id, "n1201");
  assert.equal(detail.run.result.id, "n2400");
  await store.loadRun("one", "n1201", "older");
  detail = store.runDetails("one", "n1201");
  assert.equal(detail.start, 256); assert.equal(detail.end, 640);
  assert.equal(store.session("one").window, overview, "process paging cannot replace the run overview or its result");
  const calls = client.calls.length;
  await store.loadRun("one", "n1201");
  assert.equal(client.calls.length, calls, "collapse and re-expand retains the process range");
  assert.ok(client.calls.filter((call) => call.kind === "history").every((call) => call.query.runId === "n1201"));
});

test("the last requested anchor wins even when an earlier distant read finishes later", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000); await store.loadSession("one");
  const wait = deferred(), read = client.readResource.bind(client);
  client.readResource = async (...args) => {
    const result = await read(...args);
    if (args[1] === "runs" && args[2].aroundId === "n21") await wait.promise;
    return result;
  };
  const older = store.pageHistory("one", "latest", "n21");
  await tick();
  await store.pageHistory("one", "latest", "n401");
  wait.resolve(); await older;
  assert.equal(store.session("one").window.pages.at(-1).runs.at(-1).header.id, "n401");
  assert.equal(store.focusedEntry("one").entryId, "n401");
});

test("a deep process anchor reads its complete overview and just its scoped body range", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 1200; client.setLog(4800); await store.loadSession("one");
  const count = client.calls.length;
  await store.pageHistory("one", "latest", "n1800");
  assert.equal(store.focusedEntry("one").runId, "n1201");
  assert.equal(store.containsEntry("one", "n1800"), true);
  assert.deepEqual(client.calls.slice(count).map((call) => call.kind), ["runs", "history"]);
  assert.equal(store.session("one").window.pages.at(-1).runs.at(-1).result.id, "n2400");
  assert.equal(store.runDetails("one", "n1201").pages[0].items.at(-1).node.id, "n1800");
});

test("explicit refresh rereads the current session and returns to the latest runs without losing drafts", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000); await store.loadSession("one");
  await store.pageHistory("one", "latest", "n21");
  await store.loadRun("one", "n21");
  const key = store.draftKey("one", "SourceA", "n21");
  store.drafts.set(key, { text: "my draft", original: "entry 21" });
  const count = client.calls.length;
  await store.refreshSession("one");
  assert.equal(store.session("one").window.end, 3000);
  assert.equal(store.session("one").window.following, true);
  assert.equal(store.drafts.get(key).text, "my draft");
  assert.equal(store.runDetails("one", "n21"), undefined);
  assert.deepEqual(client.calls.slice(count).map((call) => call.kind), ["metadata", "live", "runs"]);
  assert.equal(store.focusedEntry("one").entryId, "");
});

test("browsing an active run stays fixed while a new tail arrives during an older-page read", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000); await store.loadSession("one");
  await store.loadRun("one", "n1");
  assert.equal(store.runDetails("one", "n1").following, true);
  const read = client.readResource.bind(client), wait = deferred();
  client.readResource = async (...args) => {
    const result = await read(...args);
    if (args[1] === "history" && args[2].cursor) await wait.promise;
    return result;
  };
  const older = store.loadRun("one", "n1", "older"); await tick();
  client.setLog(1100); await store.loadSession("one", true);
  assert.equal(store.runDetails("one", "n1").end, 1000);
  wait.resolve(); await older;
  const detail = store.runDetails("one", "n1");
  assert.equal(detail.following, false);
  assert.equal(detail.latestAvailable, true);
  assert.equal(detail.end, 1000);
  await store.loadRun("one", "n1", "newer");
  assert.equal(store.runDetails("one", "n1").end, 1100);
  assert.equal(store.runDetails("one", "n1").latestAvailable, false);
});

test("a collapsed run keeps its cached position without downloading changing process bodies", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000); await store.loadSession("one");
  const release = store.watchRun("one", "n1");
  await store.loadRun("one", "n1");
  client.setLog(1001); await store.loadSession("one", true);
  assert.equal(store.runDetails("one", "n1").end, 1001);
  release();
  const count = client.calls.filter((call) => call.kind === "history").length;
  client.setLog(1002); await store.loadSession("one", true);
  assert.equal(client.calls.filter((call) => call.kind === "history").length, count);
  assert.equal(store.runDetails("one", "n1").latestAvailable, true);
  await store.loadRun("one", "n1");
  assert.equal(store.runDetails("one", "n1").end, 1002);
  assert.equal(store.runDetails("one", "n1").latestAvailable, false);
});

test("cached early and late process pages stay separate until adjacent history fills the gap", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000);
  await store.loadSession("one");
  await store.loadRun("one", "n1", "initial", "n128");
  await store.loadRun("one", "n1", "newer");
  await store.loadRun("one", "n1", "newer");
  const earlyItem = store.runDetails("one", "n1").pages[0].items[1];
  assert.deepEqual([store.runDetails("one", "n1").start, store.runDetails("one", "n1").end], [0, 384]);

  await store.loadRun("one", "n1", "latest");
  assert.deepEqual([store.runDetails("one", "n1").start, store.runDetails("one", "n1").end], [872, 1000]);
  assert.equal(store.messageFor("one", "SourceA", { node: earlyItem.node }), earlyItem.message, "early records remain reusable in the cache");
  for (let page = 0; page < 7; page++) {
    await store.loadRun("one", "n1", "older");
    const detail = store.runDetails("one", "n1");
    assert.ok(detail.end - detail.start <= 384);
    assert.deepEqual(detail.pages.flatMap((page) => page.items.map((item) => item.node.id)),
      Array.from({ length: detail.end - detail.start }, (_, index) => `n${detail.start + index + 1}`), "the rendered window has no gaps or duplicate records");
  }
  assert.equal(store.runDetails("one", "n1").start, 0);
});

test("jumping back after a live append reads only the delta, then revisits both directions from memory", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 5000; client.setLog(1000);
  await store.loadSession("one");
  const release = store.watchRun("one", "n1");
  const page = direction => store.loadRun("one", "n1", direction);
  const detail = () => store.runDetails("one", "n1");
  const reads = () => client.calls.filter(c => c.kind === "history");
  await page("initial");
  for (let i = 0; i < 4; i++) await page("older");
  const start = detail().start;
  assert.equal(start, 360);
  assert.ok(detail().end < 1000, "the DOM window no longer contains the latest page");
  client.setLog(1001); await store.loadSession("one", true);
  const count = reads().length;
  await store.pageHistory("one", "latest");
  assert.deepEqual(reads().slice(count).map(c => c.query.afterId), ["n1000"], "only download new records");
  assert.equal(detail().end, 1001);
  for (let i = 0; i < 4; i++) {
    await store.warmPage("one", detail().older, "n1");
    await page("older");
  }
  assert.equal(detail().start, start);
  assert.ok(detail().end - start <= 384, "retained history is not mounted in full");
  for (let i = 0; i < 6 && hasNewer(detail()); i++) await page("newer");
  assert.equal(detail().end, 1001);
  assert.equal(store.runFollowsLive("one", "n1"), true);
  assert.equal(reads().length, count + 1, "revisiting cached positions must not fetch the opposite cursor");
  release();
});

test("different cursors on an overlapping page reuse the covered prefix and suffix without duplicates", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 5000; client.setLog(1000);
  await store.loadSession("one");
  await store.loadRun("one", "n1");
  await store.loadRun("one", "n1", "older");
  const count = client.calls.length;
  await store.loadRun("one", "n1", "initial", "n922");
  assert.equal(store.runDetails("one", "n1").end, 922);
  await store.loadRun("one", "n1", "older");
  await store.loadRun("one", "n1", "newer");
  const detail = store.runDetails("one", "n1");
  assert.equal(client.calls.length, count);
  assert.deepEqual([detail.start, detail.end, detail.total], [744, 1000, 1000]);
  assert.deepEqual(detail.pages.flatMap(page => page.items.map(item => item.node.id)),
    Array.from({ length: 256 }, (_, i) => `n${745 + i}`));
});

test("overview pages are reusable across a live append and a return trip", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000); await store.loadSession("one");
  const page = direction => store.pageHistory("one", direction);
  for (let i = 0; i < 5; i++) await page("older");
  const first = store.session("one").window.start;
  client.setLog(12004); await store.loadSession("one", true);
  const count = client.calls.length;
  await page("latest");
  for (let i = 0; i < 6 && store.session("one").window.start > first; i++) await page("older");
  assert.equal(store.session("one").window.start, first);
  for (let i = 0; i < 7 && hasNewer(store.session("one").window); i++) await page("newer");
  assert.equal(store.session("one").window.end, 3001);
  assert.equal(client.calls.length, count);
});

test("a distant retained anchor reuses the overview and cuts at the target instead of its page end", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000); await store.loadSession("one");
  for (let i = 0; i < 5; i++) await store.pageHistory("one", "older");
  await store.pageHistory("one", "latest");
  const count = client.calls.length;
  await store.pageHistory("one", "latest", "n9001");
  assert.equal(store.session("one").window.end, 2251);
  assert.equal(store.focusedEntry("one").runId, "n9001");
  await store.pageHistory("one", "newer");
  assert.equal(store.session("one").window.end, 2360);
  assert.equal(client.calls.length, count);
});

test("single-entry live receipts form a contiguous in-memory batch when the reader jumps back", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 5000; client.setLog(1000); await store.loadSession("one");
  const release = store.watchRun("one", "n1");
  await store.loadRun("one", "n1");
  for (let i = 1; i <= 24; i++) {
    client.setLog(1000 + i);
    await store.loadSession("one", true);
  }
  for (let i = 0; i < 4; i++) await store.loadRun("one", "n1", "older");
  const count = client.calls.length;
  await store.pageHistory("one", "latest");
  const detail = store.runDetails("one", "n1");
  assert.deepEqual(detail.pages.flatMap(p => p.items.map(item => item.node.id)),
    Array.from({ length: 24 }, (_, i) => `n${1001 + i}`));
  await store.loadRun("one", "n1", "older");
  assert.equal(store.runDetails("one", "n1").start, 872);
  assert.equal(client.calls.length, count);
  release();
});

test("thousands of entries survive a session resource event, image pressure and a shifted live cursor", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 6000; client.setLog(5000);
  await store.start();
  const owner = Symbol(); store.select(owner, "one");
  await store.loadSession("one");
  const release = store.watchRun("one", "n1");
  try {
    const reads = () => client.calls.filter(c => c.kind === "history").length;
    const back = async () => {
      for (let i = 0; i < 24; i++) await store.loadRun("one", "n1", "older");
    };
    await store.loadRun("one", "n1"); await back();
    const first = store.runDetails("one", "n1").start;
    assert.equal(first, 1800);
    assert.ok(store.cache.size < 100, "page retention must not duplicate 3,200 individual messages");
    const bytes = store.cache.retainedBytes;
    for (let i = 0; i < 32; i++) store.media.put(JSON.stringify(["image", "one", i]), "a".repeat(512 * 1024));
    assert.ok(store.media.retainedBytes <= store.media.budget);
    assert.equal(store.cache.retainedBytes, bytes);
    const count = reads();
    client.setLog(5001);
    client.emit({ type: "session_resource", generation: "SourceA", logVersion: 5001, viewVersion: 5001 });
    await until(() => store.session("one").window.anchorId === "n5001");
    await store.pageHistory("one", "latest");
    await back();
    assert.equal(reads(), count + 1);
    assert.equal(store.runDetails("one", "n1").start, first);
  } finally { release(); store.select(owner, null); store.stop(); }
});

test("a completed process read after a cached-node jump only warms the cache", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 1200; client.setLog(2400);
  await store.loadSession("one"); await store.loadRun("one", "n1201");
  const previous = store.runDetails("one", "n1201");
  const read = client.readResource.bind(client), wait = deferred();
  client.readResource = async (...args) => {
    const result = await read(...args);
    if (args[1] === "history" && args[2].cursor) await wait.promise;
    return result;
  };
  const loading = store.loadRun("one", "n1201", "older"); await tick();
  store.browseHistory("one"); // A's header is already in the overview.
  wait.resolve(); await loading;
  assert.equal(store.session("one").window.following, false);
  assert.equal(store.runDetails("one", "n1201").pages, previous.pages, "the obsolete read cannot replace the visible process window");
  assert.equal(store.runFollowsLive("one", "n1201"), false);

  const calls = client.calls.length;
  await store.loadRun("one", "n1201", "older");
  assert.equal(client.calls.length, calls, "returning to B reuses the completed request");
  assert.equal(store.runDetails("one", "n1201").start, previous.start - 128);
});

test("a baseline refresh cannot resume live following or replace a window after navigation", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(3500);
  await store.loadSession("one"); await store.loadRun("one", "n2001");
  const release = store.watchRun("one", "n2001"), previous = store.runDetails("one", "n2001");
  const read = client.readResource.bind(client), started = deferred(), wait = deferred();
  client.readResource = async (...args) => {
    const result = await read(...args);
    if (args[1] === "history" && args[2].afterId) { started.resolve(); await wait.promise; }
    return result;
  };
  client.setLog(3501);
  const refreshing = store.loadSession("one", true); await started.promise;
  store.browseHistory("one");
  const current = store.session("one").window;
  wait.resolve(); await refreshing;
  assert.equal(store.session("one").window.pages, current.pages);
  assert.equal(store.session("one").window.following, false);
  assert.equal(store.session("one").window.latestAvailable, true);
  assert.equal(store.runDetails("one", "n2001").pages, previous.pages);
  assert.equal(store.session("one").live.history.log, 3501, "live data still advances independently of the reading window");
  release();
});

test("opposite-edge trimming waits when the reader moved into the page it would evict", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000);
  await store.loadSession("one"); await store.loadRun("one", "n1");
  await store.loadRun("one", "n1", "older"); await store.loadRun("one", "n1", "older");
  const previous = store.runDetails("one", "n1");
  const read = client.readResource.bind(client), wait = deferred();
  client.readResource = async (...args) => {
    const result = await read(...args);
    if (args[1] === "history" && args[2].cursor) await wait.promise;
    return result;
  };
  const loading = store.loadRun("one", "n1", "older"); await tick();
  store.scroll.set(JSON.stringify(["one", "SourceA"]), { entryId: "n999", offset: -10, bottom: false });
  wait.resolve(); await loading;
  assert.equal(store.runDetails("one", "n1").pages, previous.pages);
  const calls = client.calls.length;
  store.scroll.set(JSON.stringify(["one", "SourceA"]), { entryId: "n650", offset: -10, bottom: false });
  await store.loadRun("one", "n1", "older");
  assert.equal(client.calls.length, calls);
  assert.deepEqual([store.runDetails("one", "n1").start, store.runDetails("one", "n1").end], [488, 872]);
});

test("read-ahead shares the cursor cache without committing either window or moving the reader", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 256; client.setLog(135 * 256);
  const { window } = await store.loadSession("one");
  const run = window.pages.at(-1).runs.at(-1).id;
  await store.loadRun("one", run);
  const detail = store.runDetails("one", run);
  const count = client.calls.length;
  let updates = 0;
  const stop = store.observe(() => { updates++; });
  await Promise.all([store.warmPage("one", window.older), store.warmPage("one", detail.older, run),
    store.warmPage("one", detail.older, run)]);
  assert.equal(updates, 0);
  assert.equal(store.session("one").window, window);
  assert.equal(store.runDetails("one", run), detail);
  stop();
  await store.loadRun("one", run, "older");
  await store.pageHistory("one", "older");
  assert.deepEqual(client.calls.slice(count).map(call => call.kind), ["runs", "history"]);
  assert.equal(store.session("one").window.start, 0);
  assert.equal(store.runDetails("one", run).start, 0);
});

test("paging the overview cannot leave a still expanded process empty", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(1000);
  await store.loadSession("one");
  const release = store.watchRun("one", "n997");
  const read = client.readResource.bind(client), wait = deferred();
  client.readResource = async (...args) => {
    if (args[1] === "history") await wait.promise;
    return read(...args);
  };
  const expanding = store.loadRun("one", "n997");
  await store.pageHistory("one", "older");
  wait.resolve(); await expanding;
  assert.equal(store.runDetails("one", "n997")?.end, 4);
  assert.equal(store.session("one").window.start, 0);
  release();
});

test("an expanded run reconnects incrementally after its overview catches up", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000);
  await store.loadSession("one");
  const release = store.watchRun("one", "n1");
  await store.loadRun("one", "n1");
  await store.loadRun("one", "n1", "older");
  const { start } = store.runDetails("one", "n1");
  store.browseHistory("one");
  client.setLog(1002); await store.loadSession("one", true);
  await store.pageHistory("one", "newer");
  await store.loadRun("one", "n1");
  assert.equal(client.calls.at(-1).query.afterId, "n1000");
  const detail = store.runDetails("one", "n1");
  assert.deepEqual([detail.start, detail.end, detail.latestAvailable], [start, 1002, false]);
  assert.equal(store.runFollowsLive("one", "n1"), true);
  release();
});

test("prepending an old cursor after a live append never advertises a phantom forward page", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000);
  await store.loadSession("one");
  const release = store.watchRun("one", "n1");
  await store.loadRun("one", "n1");
  client.setLog(1003);
  await store.loadSession("one", true);
  await store.loadRun("one", "n1", "older");
  const detail = store.runDetails("one", "n1");
  assert.deepEqual([detail.start, detail.end, detail.total, detail.run.lastEntryId], [744, 1003, 1003, "n1003"]);
  assert.equal(detail.latestAvailable, false);
  assert.equal(hasNewer(detail), false);
  assert.equal(store.runFollowsLive("one", "n1"), true);
  const count = client.calls.length;
  await store.loadRun("one", "n1", "newer");
  assert.equal(client.calls.length, count, "no empty afterId request at the live edge");
  client.setLog(1004); await store.loadSession("one", true);
  assert.equal(store.runDetails("one", "n1").end, 1004, "prepending did not stop live synchronization");
  release();
});

test("a forward page commits even when a stationary reader still sees the page at the opposite edge", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000);
  await store.loadSession("one");
  await store.loadRun("one", "n1", "initial", "n128");
  for (let i = 0; i < 2; i++) await store.loadRun("one", "n1", "newer");
  const scope = JSON.stringify(["one", "SourceA"]);
  store.scroll.set(scope, { entryId: "n106", offset: -20, bottom: false });
  await store.loadRun("one", "n1", "newer");
  const detail = store.runDetails("one", "n1");
  assert.deepEqual([detail.start, detail.end, detail.pages.length], [0, 512, 4]);
  store.scroll.set(scope, { entryId: "n434", offset: 0, bottom: false });
  await store.loadRun("one", "n1", "newer");
  const next = store.runDetails("one", "n1");
  assert.deepEqual([next.start, next.end], [256, 640], "release unprotected pages at the next commit");
});

test("a detached reader does not lose the live interval and reopening does not walk the gap", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(12000); await store.loadSession("one");
  await store.pageHistory("one", "latest", "n21");
  const scope = JSON.stringify(["one", "SourceA"]);
  store.scroll.set(scope, { entryId: "n21", offset: 10, bottom: false });
  client.setLog(12004); await store.loadSession("one", true);
  client.setLog(12008); await store.loadSession("one", true);
  assert.equal(store.session("one").window.end, 6, "new messages must not replace the reader");
  assert.equal(store.focusedEntry("one").entryId, "n21");
  assert.equal(store.prepareOpen("one"), true);
  assert.equal(store.focusedEntry("one"), undefined);
  assert.equal(store.scroll.get(scope).bottom, true);
  const count = client.calls.length;
  await store.pageHistory("one", "latest");
  assert.equal(client.calls.length, count, "the live tail was maintained independently");
  const window = store.session("one").window;
  assert.deepEqual([window.end, window.total, window.following, window.anchorId], [3002, 3002, true, "n12008"]);
  assert.equal(store.prepareOpen("one"), false, "no reload when the cached range is already current");
});

test("explicit open resets a stale inline process even with an up-to-date overview", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1600);
  await store.loadSession("one"); await store.loadRun("one", "n1", "initial", "n200");
  const overview = store.session("one").window;
  assert.equal(overview.following, true);
  assert.equal(store.prepareOpen("one"), true);
  const count = client.calls.length;
  await store.pageHistory("one", "latest");
  assert.deepEqual(client.calls.slice(count).map(c => [c.kind, c.query.direction]), [["history", "older"]]);
  assert.equal(store.runFollowsLive("one", "n1"), true);
  assert.equal(store.runDetails("one", "n1").end, 1600);
});

test("a gap inside an old process is not a gap after the final answer; pending tools don't leak across it", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1600); await store.loadSession("one");
  await store.loadRun("one", "n1", "initial", "n200");
  const w = store.session("one").window, items = w.pages[0].items;
  const messages = [...items.map(i => i.message), { role: "assistant", content: "pending" }];
  const ids = [...items.map(i => i.node.id), ""];
  const p = projectTimeline(store, "one", w, messages, ids, new Map());
  assert.equal(p.connected, true);
  assert.equal(p.followsLive, false);
  assert.equal(p.turns[0].result.entryId, "n1600");
  assert.equal(p.turns[0].tail.some(item => item.pending), false);
  assert.equal(projectTimeline(store, "one", w, messages, ids, p.cache).turns[0], p.turns[0]);
});

test("a disconnected history refresh still replaces the previous branch window", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.setLog(1000);
  await store.loadSession("one");
  await store.loadRun("one", "n997");
  client.setLog(400);
  await store.loadSession("one", true);
  assert.equal(store.session("one").window.anchorId, "n400");
  assert.equal(store.session("one").window.total, 100);
  assert.equal(store.runDetails("one", "n997"), undefined);
});

test("live receipts only attach to the latest contiguous process window, and latest restores both windows", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  client.runSize = 2000; client.setLog(1000);
  await store.loadSession("one");
  assert.equal(store.runFollowsLive("one", "n1"), false, "a cold process cannot skip directly to streaming output");
  await store.loadRun("one", "n1");
  assert.equal(store.runFollowsLive("one", "n1"), true);
  for (let i = 0; i < 3; i++) await store.loadRun("one", "n1", "older");
  assert.equal(store.runFollowsLive("one", "n1"), false);
  store.browseHistory("one");
  await store.pageHistory("one", "latest");
  assert.equal(store.session("one").window.following, true);
  assert.equal(store.runFollowsLive("one", "n1"), true);
  assert.deepEqual([store.runDetails("one", "n1").start, store.runDetails("one", "n1").end], [872, 1000]);
});

test("streaming message_update coalesces on observeStreaming without firing full store observers", async () => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  await store.start();
  await store.loadSession("one");
  let fullEmits = 0;
  let streamingEmits = 0;
  const offFull = store.observe(() => { fullEmits++; });
  const offStreaming = store.observeStreaming(() => { streamingEmits++; });
  const version = (state) => ({ generation: "AgentA", state, configuration: 1, queue: 1 });

  // Burst of consecutive text message_updates on an already-active streaming message.
  client.emit({ type: "message_update", readVersion: version(6), messageId: "AgentA/2", message: { role: "assistant", content: [{ type: "text", text: "partial 1" }] } });
  client.emit({ type: "message_update", readVersion: version(7), messageId: "AgentA/2", message: { role: "assistant", content: [{ type: "text", text: "partial 12" }] } });
  client.emit({ type: "message_update", readVersion: version(8), messageId: "AgentA/2", message: { role: "assistant", content: [{ type: "text", text: "partial 123" }] } });

  // Store state is updated synchronously, while full listeners are spared.
  assert.equal(store.streamingMessage("one")?.content[0]?.text, "partial 123");
  assert.equal(store.streamingMessage("one"), store.streamingMessage("one"), "streamingMessage snapshot must be referentially stable");
  assert.equal(fullEmits, 0, "pure text message_update must not notify full workbench observers");

  await until(() => streamingEmits === 1);
  assert.equal(fullEmits, 0);
  assert.equal(streamingEmits, 1, "burst should coalesce into one streaming notification");

  // New toolCall block in message_update notifies full observers so ToolCallsContext stays accurate.
  client.emit({
    type: "message_update",
    readVersion: version(9),
    messageId: "AgentA/2",
    message: { role: "assistant", content: [{ type: "text", text: "partial 123" }, { type: "toolCall", id: "tc-1", name: "bash" }] },
  });
  assert.equal(fullEmits, 1);
  assert.equal(streamingEmits, 2);

  // message_end immediately flushes and clears streamingMessage.
  client.emit({ type: "message_end", readVersion: version(10), messageId: "AgentA/2", message: { role: "assistant", content: [{ type: "text", text: "final" }] } });
  assert.equal(fullEmits, 2);
  assert.equal(streamingEmits, 3);
  assert.equal(store.streamingMessage("one"), null);

  offFull();
  offStreaming();
  store.stop();
});

test("external ACP live_resource snapshotChanged bursts isolate pure streaming updates and preserve pending/state references", async (t) => {
  const client = fakeClient(), store = new ApplicationDataStore(client);
  const owner = Symbol("workbench");
  t.after(() => { store.select(owner, null); store.stop(); });
  await store.start();
  store.select(owner, "one");
  await store.loadSession("one");
  await store.ensureNavigation("one");
  const baseline = store.session("one");
  assert.ok(baseline);

  let fullEmits = 0;
  let streamingEmits = 0;
  const offFull = store.observe(() => { fullEmits++; });
  const offStreaming = store.observeStreaming(() => { streamingEmits++; });

  // External ACP backends emit live_resource(snapshotChanged: true) per token chunk.
  client.setStreaming({ id: "AgentA/2", message: { role: "assistant", content: [{ type: "text", text: "acp chunk 1" }] } });
  client.emit({ type: "live_resource", snapshotChanged: true });
  client.setStreaming({ id: "AgentA/2", message: { role: "assistant", content: [{ type: "text", text: "acp chunk 12" }] } });
  client.emit({ type: "live_resource", snapshotChanged: true });
  assert.equal(fullEmits, 0, "snapshotChanged invalidation must not fire a synchronous pre-fetch full render");

  await until(() => store.streamingMessage("one")?.content[0]?.text === "acp chunk 12" && streamingEmits >= 1);
  assert.equal(fullEmits, 0, "pure /live streaming text updates must notify observeStreaming without full workbench emits");
  const afterChunk = store.session("one");
  assert.equal(afterChunk.window, baseline.window);
  assert.equal(afterChunk.pending, baseline.pending, "empty pending array must stay referentially stable across /live refreshes");
  assert.equal(afterChunk.live.state, baseline.live.state, "unchanged runtime state must stay referentially stable across /live refreshes");
  assert.equal(afterChunk.live.toolsRunning, baseline.live.toolsRunning);

  // When streaming finishes (streaming -> null, phase -> idle), full observers are notified immediately on load.
  client.setStreaming(null);
  client.runtimeState = { phase: "idle", isStreaming: false };
  client.emit({ type: "live_resource", snapshotChanged: true });
  await until(() => store.streamingMessage("one") === null && fullEmits >= 1);
  assert.equal(store.session("one")?.live.state?.isStreaming, false);

  offFull();
  offStreaming();
  store.select(owner, null);
  store.stop();
});
