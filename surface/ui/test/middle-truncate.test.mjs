import assert from "node:assert/strict";
import test from "node:test";
import { splitMiddleTruncate } from "../src/primitives/middle-truncate.ts";

test("short names are not split", () => {
  assert.deepEqual(splitMiddleTruncate("README.md"), ["README.md", ""]);
  assert.deepEqual(splitMiddleTruncate("a.txt"), ["a.txt", ""]);
});

test("long ASCII and CJK filenames preserve extension and trailing characters", () => {
  const ascii = "2026-12-08_production_release_configuration_backup_final_v2.txt";
  const [aHead, aTail] = splitMiddleTruncate(ascii);
  assert.equal(aHead + aTail, ascii);
  assert.ok(aTail.endsWith("final_v2.txt"), `tail = ${aTail}`);

  const cjk = "【全本_12篇番外】这是一个非常非常长的中文测试文件名用于验证截断方式.txt";
  const [cHead, cTail] = splitMiddleTruncate(cjk);
  assert.equal(cHead + cTail, cjk);
  assert.ok(cTail.endsWith("截断方式.txt"), `tail = ${cTail}`);
  assert.ok(cHead.startsWith("【全本_12篇番外】"), `head = ${cHead}`);
});

test("long paths and line ranges keep trailing filename and suffix intact", () => {
  const path = "very_long_nested_directory_name/extremely_long_configuration_document_title_2026.md:10–25";
  const [head, tail] = splitMiddleTruncate(path);
  assert.equal(head + tail, path);
  assert.ok(tail.endsWith(".md:10–25"), `tail = ${tail}`);

  const folder = "very_long_nested_directory_name_alpha_beta_gamma";
  const [fHead, fTail] = splitMiddleTruncate(folder);
  assert.equal(fHead + fTail, folder);
  assert.ok(fTail.endsWith("beta_gamma"), `tail = ${fTail}`);
});
