import assert from "node:assert/strict";
import test from "node:test";
import {
  hasEntriesAfterTurnResult,
  isActiveTurnBusy,
  isTurnResultSuperseded,
  resolveTurnProcessMessages,
} from "../src/workbench/turn-layout.ts";

const assistant = (id, text, extraBlocks = []) => ({
  entryId: id,
  message: {
    role: "assistant",
    content: [...extraBlocks, { type: "text", text }],
  },
});

const toolResult = (id, toolCallId, text) => ({
  entryId: id,
  message: {
    role: "toolResult",
    toolCallId,
    toolName: "run_command",
    content: [{ type: "text", text }],
    details: { background: true, status: "completed", activity: { operation: "execute", command: "sleep 30" } },
  },
});

test("active turn streaming a newer message supersedes earlier turn.result to preserve chronological order", () => {
  const step380 = assistant("m10", "first progress update", [{ type: "thinking", thinking: "plan" }]);
  const run = { id: "r1", lastEntryId: "m10" };
  const tail = [step380];

  const superseded = isTurnResultSuperseded({
    active: true,
    busy: true,
    compacting: false,
    showStreaming: true,
    run,
    tail,
    result: step380,
  });
  assert.equal(superseded, true);

  const processItems = resolveTurnProcessMessages(tail, step380, superseded);
  assert.deepEqual(processItems.map((i) => i.entryId), ["m10"]);
  // Full message (including text) stays inline in processMessages above StreamingTurnMessage.
  assert.equal(processItems[0].message.content.length, 2);
});

test("consecutive multi-message wakeups keep older committed updates above newer streaming or pending items", () => {
  const step380 = assistant("m10", "first update");
  const step382 = assistant("m11", "second update");
  const run = { id: "r1", lastEntryId: "m11" };

  // Case A: detail loaded with both step380 and step382 while step384 streams.
  const supersededA = isTurnResultSuperseded({
    active: true,
    busy: true,
    compacting: false,
    showStreaming: true,
    run,
    tail: [step380, step382],
    result: step382,
  });
  assert.equal(supersededA, true);
  assert.deepEqual(
    resolveTurnProcessMessages([step380, step382], step382, supersededA).map((i) => i.entryId),
    ["m10", "m11"],
  );

  // Case B: detail has not loaded yet (tail empty) while step382 is streaming after step380.
  assert.deepEqual(
    resolveTurnProcessMessages([], step380, true).map((i) => i.entryId),
    ["m10"],
  );

  // Case C: detail has not loaded yet and a newer pending entry arrived after step380.
  const pending382 = { ...step382, pending: true };
  assert.deepEqual(
    resolveTurnProcessMessages([pending382], step380, true).map((i) => i.entryId),
    ["m10", "m11"],
  );

  // Case D: user paginated to an older page (hasNewerDetail=true): do not inject result onto older page.
  assert.deepEqual(
    resolveTurnProcessMessages([step380], step382, true, true).map((i) => i.entryId),
    ["m10"],
  );
});

test("trailing entries after turn.result keep active turn busy and superseded, but settle normally once completed", () => {
  const step1 = assistant("m10", "daemon started");
  const bgRes = toolResult("m11", "bg1", "BG_DONE");
  const run = { id: "r1", lastEntryId: "m11" };
  const tail = [step1, bgRes];

  assert.equal(hasEntriesAfterTurnResult(run, tail, step1), true);
  assert.equal(isTurnResultSuperseded({
    active: true,
    busy: true,
    compacting: false,
    showStreaming: false,
    run,
    tail,
    result: step1,
  }), true);
  assert.equal(isActiveTurnBusy({
    isActiveTurn: true,
    busy: true,
    compacting: false,
    hasStreaming: false,
    hasRunningTools: false,
    run,
    tail,
    result: step1,
  }), true);

  // Once the turn finishes (busy=false), turn.result promotes normally below process fold.
  assert.equal(isTurnResultSuperseded({
    active: true,
    busy: false,
    compacting: false,
    showStreaming: false,
    run,
    tail,
    result: step1,
  }), false);
  const completedProcess = resolveTurnProcessMessages(tail, step1, false);
  assert.deepEqual(completedProcess.map((i) => i.entryId), ["m11"]);
});

test("live compaction supersedes turn.result and native settling window keeps final answer promoted", () => {
  const finalMsg = assistant("m10", "final answer", [{ type: "thinking", thinking: "thought" }]);
  const run = { id: "r1", lastEntryId: "m10" };
  const tail = [finalMsg];

  // Live compaction after an earlier result keeps that result above CompactionStatus.
  assert.equal(isTurnResultSuperseded({
    active: true,
    busy: false,
    compacting: true,
    showStreaming: false,
    run,
    tail,
    result: finalMsg,
  }), true);

  // Native settling window: final answer is the latest entry, no streaming, no running tools.
  assert.equal(isTurnResultSuperseded({
    active: true,
    busy: true,
    compacting: false,
    showStreaming: false,
    run,
    tail,
    result: finalMsg,
  }), false);
  assert.equal(isActiveTurnBusy({
    isActiveTurn: true,
    busy: true,
    compacting: false,
    hasStreaming: false,
    hasRunningTools: false,
    run,
    tail,
    result: finalMsg,
  }), false);

  // Running background tools keep active turn busy even after an intermediate FinishStop text update.
  assert.equal(isActiveTurnBusy({
    isActiveTurn: true,
    busy: true,
    compacting: false,
    hasStreaming: false,
    hasRunningTools: true,
    run,
    tail,
    result: finalMsg,
  }), true);

  // Non-superseded final answer splits thinking into process and leaves text in turn.result.
  const processItems = resolveTurnProcessMessages(tail, finalMsg, false);
  assert.equal(processItems.length, 1);
  assert.deepEqual(processItems[0].message.content, [{ type: "thinking", thinking: "thought" }]);
});
