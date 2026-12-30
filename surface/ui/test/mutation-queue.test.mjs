import assert from "node:assert/strict";
import test from "node:test";
import { MutationCoordinator } from "../src/workbench/mutation-queue.ts";

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

test("serializes burst mutations in FIFO order and coalesces revalidation to the tail", async () => {
  const events = [];
  let revalidateCalls = 0;
  const w1 = deferred();
  const w2 = deferred();
  const w3 = deferred();

  const coordinator = new MutationCoordinator({
    async revalidate(isCurrent) {
      revalidateCalls += 1;
      events.push(`revalidate:${isCurrent()}`);
    },
  });

  const p1 = coordinator.enqueue(async () => {
    events.push("start:1");
    await w1.promise;
    events.push("end:1");
  });
  const p2 = coordinator.enqueue(async () => {
    events.push("start:2");
    await w2.promise;
    events.push("end:2");
  });
  const p3 = coordinator.enqueue(async () => {
    events.push("start:3");
    await w3.promise;
    events.push("end:3");
  });

  await Promise.resolve();
  assert.deepEqual(events, ["start:1"]);

  // Resolve out of order: w2 and w3 before w1; execution order must still be 1 -> 2 -> 3.
  w2.resolve();
  w3.resolve();
  w1.resolve();

  await Promise.all([p1, p2, p3]);
  assert.equal(revalidateCalls, 1);
  assert.deepEqual(events, [
    "start:1",
    "end:1",
    "start:2",
    "end:2",
    "start:3",
    "end:3",
    "revalidate:true",
  ]);
});

test("invalidates in-flight revalidation if a new optimistic mutation arrives mid-read", async () => {
  const revalGate = deferred();
  const committed = [];

  const coordinator = new MutationCoordinator({
    async revalidate(isCurrent) {
      await revalGate.promise;
      if (isCurrent()) committed.push("stale-server-snapshot");
    },
  });

  const first = coordinator.enqueue(async () => "toggle-A");
  // Wait until write 1 finishes and enters revalidate
  await Promise.resolve();
  await Promise.resolve();

  // User clicks switch B while revalidation #1 is still in flight!
  const second = coordinator.enqueue(
    async () => "toggle-B",
    {
      async revalidate(isCurrent) {
        if (isCurrent()) committed.push("fresh-server-snapshot");
      },
    },
  );

  revalGate.resolve();
  await Promise.all([first, second]);

  assert.deepEqual(committed, ["fresh-server-snapshot"]);
});

test("tracks pending state per named scope without blocking unscoped toggles", async () => {
  const syncGate = deferred();
  const errors = [];
  const coordinator = new MutationCoordinator({
    onError(err) {
      errors.push(err.message);
    },
  });

  assert.equal(coordinator.isPending("sync"), false);
  const pSync = coordinator.enqueue(() => syncGate.promise, { scope: "sync" });
  assert.equal(coordinator.isPending("sync"), true);
  assert.equal(coordinator.isPending("other"), false);

  const pFail = coordinator.enqueue(async () => {
    throw new Error("boom");
  });

  syncGate.resolve();
  await Promise.all([pSync, pFail]);
  assert.equal(coordinator.isPending("sync"), false);
  assert.deepEqual(errors, ["boom"]);
});

test("survives React StrictMode deactivate and activate cycle cleanly", async () => {
  const applied = [];
  const coordinator = new MutationCoordinator({
    async revalidate(isCurrent) {
      if (isCurrent()) applied.push("revalidated");
    },
  });

  coordinator.activate();
  const staleGuard = coordinator.beginRead();
  coordinator.deactivate();
  assert.equal(staleGuard(), false);

  coordinator.activate();
  const freshGuard = coordinator.beginRead();
  assert.equal(freshGuard(), true);
  await coordinator.enqueue(async () => applied.push("mutated"));
  assert.deepEqual(applied, ["mutated", "revalidated"]);
});
