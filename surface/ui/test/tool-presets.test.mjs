import assert from "node:assert/strict";
import test from "node:test";
import {
  DEFAULT_TOOL_CATALOG,
  PRESET_DEFAULT,
  PRESET_FULL,
  PRESET_NONE,
  PRESET_READONLY,
  getPresetFromTools,
  getToolNamesForPreset,
  matchToolPreset,
} from "../src/tool-presets.ts";

test("tool presets round-trip between names and preset identifiers", () => {
  assert.deepEqual(getToolNamesForPreset("none"), PRESET_NONE);
  assert.deepEqual(getToolNamesForPreset("readonly"), PRESET_READONLY);
  assert.deepEqual(getToolNamesForPreset("default"), PRESET_DEFAULT);
  assert.deepEqual(getToolNamesForPreset("full"), PRESET_FULL);

  assert.equal(matchToolPreset([]), "none");
  assert.equal(matchToolPreset(["ls", "find", "grep", "read"]), "readonly");
  assert.equal(matchToolPreset([...PRESET_DEFAULT].reverse()), "default");
  assert.equal(matchToolPreset([...PRESET_FULL]), "full");
  assert.equal(matchToolPreset(["read", "bash"]), "custom");

  const toEntries = (active) =>
    DEFAULT_TOOL_CATALOG.map((item) => ({ ...item, active: active.includes(item.name) }));

  assert.equal(getPresetFromTools(toEntries(PRESET_READONLY)), "readonly");
  assert.equal(getPresetFromTools(toEntries(PRESET_FULL)), "full");
  assert.equal(getPresetFromTools(toEntries([])), "none");
  assert.equal(getPresetFromTools(toEntries(["read", "write"])), "default");
});
