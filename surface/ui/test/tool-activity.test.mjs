import assert from "node:assert/strict";
import test from "node:test";
import { matchSegments, orphanToolCallBlock, partitionToolBlocks, toolGroup, toolActivity } from "../src/workbench/tool-activity.ts";
import { backendModels } from "../src/workbench/backend-models.ts";

const call = (toolName, input) => ({ type: "toolCall", toolCallId: "t", toolName, input });
const result = (activity, partial = false) => ({ role: "toolResult", details: { activity }, partial });

test("native and declared capabilities use the same rendering and process groups", () => {
  for (const [name, input, fields, group] of [
    ["read", {path:"a", offset:10, limit:3}, { operation:"read", path:"a", startLine:10, endLine:12 }, "read"],
    ["grep", {pattern:"ABC", path:"src"}, {operation:"search", query:"ABC", path:"src"}, "search"],
    ["bash", {command:"pwd"}, {operation:"execute", command:"pwd"}, "bash"],
    ["edit", {path:"a"}, {operation:"edit",path:"a"}, "edit"],
  ]) {
    const opaque = call("custom-tool", {});
    assert.equal(toolGroup(call(name, input)), group);
    assert.equal(toolGroup(opaque, result(fields)), group);
    const a = toolActivity(call(name, input), {role:"toolResult"});
    const b = toolActivity(opaque, result(fields));
    for (const property of ["target", "verb", "group", "command", "query", "file"]) {
      assert.equal(b[property], a[property], name + " " + property);
    }
    assert.match(toolActivity(opaque, result(fields, true)).verb, /^正在/);
  }
});

test("multiple changes and sparse progress retain file names, zero counts, and source input", () => {
  const block = call("batch", {id:7});
  const r = result({ operation:"edit", changes: [{path:"src/a",patch:"PATCH"}, {path:"b",patch:"PATCH_B"}] });
  const view = toolActivity(block,r);
  assert.deepEqual(view.changes.map(c=>[c.input.path,c.details.patch]), [["src/a","PATCH"],["b","PATCH_B"]]);
  assert.equal(view.input.id,7);
  const final = toolActivity(block,result({operation:"execute",command:"test",exitCode:0,input:{n:1}}));
  assert.equal(final.exitCode,0);
  assert.equal(final.input.n,1);
  assert.equal(toolActivity(block,result({operation:"search",matches:0})).matches,0);
  assert.deepEqual(matchSegments("a(b)c","(b)"),["a","c"]);
  assert.equal(toolActivity(call("__proto__"),result({title:"Custom"})).target,"Custom");
  assert.equal(toolGroup(block,result({operation:"web-search"})),"web");
});

test("draft defaults and opaque model IDs remain local to the chosen agent", () => {
  const models=[{id:"team/model",name:"Model",levels:["low","default"]}];
  assert.equal(backendModels("x","X",models).defaultModel,null);
  const view=backendModels("y","Y",models,"team/model");
  assert.deepEqual(view.defaultModel,{provider:"y",modelId:"team/model"});
  assert.deepEqual(view.thinkingLevels["y:team/model"],["low","default"]);
});

test("output delivery and presentation depend on capabilities, not the agent name", () => {
  const block = call("opaque", {});
  const fields = { operation: "web-search", query: "a", deferredOutput: true, outputFormat: "markdown" };
  assert.equal(toolActivity(block, result(fields)).deferredOutput, true);
  assert.equal(toolActivity(block, result(fields)).markdownOutput, true);
  assert.equal(toolActivity(block, result(fields, true)).deferredOutput, false);
  assert.equal(toolActivity(block, { ...result(fields), isError: true }).deferredOutput, false);
  assert.equal(toolActivity(block, result({ operation: "read" })).markdownOutput, false);
  assert.equal(toolActivity(block, result({ operation: "web-search" })).markdownOutput, false);
});

test("single tool call renders directly without a secondary process group", () => {
  const single = partitionToolBlocks([call("read", { path: "a.txt" })], () => undefined);
  assert.equal(single.length, 1);
  assert.equal(single[0].kind, "block");

  const mixed = partitionToolBlocks([
    call("read", { path: "a.txt" }),
    call("bash", { command: "pwd" }),
    call("read", { path: "b.txt" }),
    call("read", { path: "c.txt" }),
  ], () => undefined);
  assert.deepEqual(mixed.map((item) => item.kind === "group" ? `${item.group}:${item.blocks.length}` : item.block.toolName), [
    "read",
    "bash",
    "read:2",
  ]);
});

test("background tool progress and settled background status expose background presentation", () => {
  const block = call("run_command", { command: "sleep 30" });
  const runningBg = toolActivity(block, {
    role: "toolResult",
    partial: true,
    details: { activity: { operation: "execute", command: "sleep 30" }, status: "in_progress", background: true },
  });
  assert.equal(runningBg.background, true);
  assert.equal(runningBg.verb, "后台运行");

  const settledBg = toolActivity(block, {
    role: "toolResult",
    partial: false,
    isError: false,
    details: { activity: { operation: "execute", command: "sleep 30" }, status: "background", background: true },
  });
  assert.equal(settledBg.background, true);
  assert.equal(settledBg.status, "background");
  assert.equal(settledBg.verb, "已运行");
});

test("orphanToolCallBlock synthesizes a toolCall block only for structured orphan tool results", () => {
  const synth = orphanToolCallBlock({
    role: "toolResult",
    toolCallId: "bg-1",
    toolName: "run_command",
    details: {
      background: true,
      status: "completed",
      activity: { operation: "execute", command: "echo hi", input: { command: "echo hi" } },
    },
  });
  assert.deepEqual(synth, {
    type: "toolCall",
    id: "bg-1",
    name: "run_command",
    arguments: { command: "echo hi" },
  });

  assert.equal(orphanToolCallBlock({ role: "toolResult", toolCallId: "x", details: {} }), null);
  assert.equal(orphanToolCallBlock({ role: "assistant", content: [] }), null);
});
