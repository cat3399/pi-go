import assert from "node:assert/strict";
import test from "node:test";
import { captureTranscriptPosition, restoreTranscriptPosition, transcriptPositionTarget, visibleTranscriptEntries } from "../src/workbench/transcript-position.ts";

// Deterministic layout: scroll changes viewport coordinates, while a prepend
// changes document coordinates. The process and answer share a durable ID.
function transcript() {
  let scrollTop = 500;
  const elements = [];
  const writes = [];
  const viewport = {
    clientHeight: 600,
    scrollHeight: 1800,
    get scrollTop() { return scrollTop; },
    set scrollTop(value) {
      scrollTop = Math.max(0, Math.min(value, this.scrollHeight - this.clientHeight));
      writes.push(scrollTop);
    },
    getBoundingClientRect: () => ({ top: 50, bottom: 650 }),
    querySelectorAll(selector) {
      return elements.filter((element) => selector.includes("[data-entry-id]") && element.dataset.entryId
        || selector.includes("[data-run-summary]") && element.dataset.runSummary);
    },
  };
  const add = (dataset, top, height) => {
    const element = {
      dataset, top, height,
      getBoundingClientRect() { return { top: 50 + this.top - scrollTop, bottom: 50 + this.top + this.height - scrollTop }; },
    };
    elements.push(element);
    return element;
  };
  const summary = add({ runSummary: "user" }, 50, 24);
  const process = add({ entryId: "assistant", messagePart: "process" }, 100, 30);
  const answer = add({ entryId: "assistant", messagePart: "message" }, 154, 1400);
  return { viewport, elements, writes, summary, process, answer };
}

test("a completed answer stays still across rerenders with its process expanded", () => {
  const { viewport, writes, answer } = transcript();
  for (let render = 0; render < 5; render++) {
    const position = captureTranscriptPosition(viewport, false);
    assert.equal(transcriptPositionTarget(viewport, position), answer);
    assert.equal(restoreTranscriptPosition(viewport, position), true);
    assert.equal(viewport.scrollTop, 500, "restoring the answer must not use its process prefix");
  }
  assert.deepEqual(writes, [], "unchanged layout must not interrupt native scrolling");
});

test("resizing content above a split answer compensates only for the actual height change", () => {
  const { viewport, process, answer } = transcript();
  const position = captureTranscriptPosition(viewport, false);
  const before = answer.getBoundingClientRect().top;
  process.height += 90;
  answer.top += 90;
  assert.equal(restoreTranscriptPosition(viewport, position), true);
  assert.equal(viewport.scrollTop, 590);
  assert.equal(answer.getBoundingClientRect().top, before);
});

test("a delayed image above the reading line inside the same long answer preserves the paragraph", () => {
  const { viewport, answer, writes } = transcript();
  let height = 2;
  const image = { getBoundingClientRect: () => ({ bottom: answer.getBoundingClientRect().top + 66 + height }) };
  answer.querySelectorAll = () => [image];
  const position = captureTranscriptPosition(viewport, false);
  const before = image.getBoundingClientRect().bottom;
  height = 560;
  viewport.scrollHeight += 558;
  assert.ok(restoreTranscriptPosition(viewport, position));
  assert.equal(image.getBoundingClientRect().bottom, before);
  assert.deepEqual(writes, [1058]);
  assert.ok(restoreTranscriptPosition(viewport, position));
  assert.equal(writes.length, 1, "a second resize notification needs no adjustment");
});

test("an attachment tapped in view grows down without moving its top", () => {
  const { viewport, answer, writes } = transcript();
  let height = 48;
  const image = { getBoundingClientRect: () => ({ bottom: answer.getBoundingClientRect().top + 470 + height }) };
  answer.querySelectorAll = () => [image];
  const position = captureTranscriptPosition(viewport, false);
  height = 440;
  viewport.scrollHeight += 392;
  assert.ok(restoreTranscriptPosition(viewport, position));
  assert.deepEqual(writes, []);
});

test("paging protects the return path when an image pushes messages just outside the viewport", () => {
  const { viewport } = transcript();
  const turns = [0, 520, 950, 1780, 2350].map((top, i) => ({
    dataset: { runId: String(i) },
    getBoundingClientRect: () => ({ top, bottom: top + 80 }),
  }));
  viewport.querySelectorAll = () => turns;
  assert.deepEqual([...visibleTranscriptEntries(viewport, 650)], ["0", "1"]);
  assert.deepEqual([...visibleTranscriptEntries(viewport, 650, undefined, 2)], ["0", "1", "2", "3"]);
});

test("paging before the viewport preserves the answer offset through prepends and trims", () => {
  const { viewport, elements, answer } = transcript();
  for (const shift of [300, -240]) {
    const position = captureTranscriptPosition(viewport, false);
    const before = answer.getBoundingClientRect().top;
    for (const element of elements) element.top += shift;
    viewport.scrollHeight += shift;
    assert.equal(restoreTranscriptPosition(viewport, position), true);
    assert.equal(answer.getBoundingClientRect().top, before);
  }
  assert.equal(viewport.scrollTop, 560);
});

test("reading the process restores that fragment, and never substitutes the final answer", () => {
  const { viewport, elements, process, answer } = transcript();
  viewport.scrollTop = 100;
  const position = captureTranscriptPosition(viewport, false);
  assert.equal(transcriptPositionTarget(viewport, position), process);
  assert.equal(restoreTranscriptPosition(viewport, position), true);
  elements.splice(elements.indexOf(process), 1);
  assert.equal(restoreTranscriptPosition(viewport, position), false);
  assert.ok(elements.includes(answer));
  assert.equal(viewport.scrollTop, 100);
});

test("a collapsed process does not change the identity of the saved answer", () => {
  const { viewport, elements, process, answer } = transcript();
  const position = captureTranscriptPosition(viewport, false);
  const before = answer.getBoundingClientRect().top;
  elements.splice(elements.indexOf(process), 1);
  answer.top -= 54;
  assert.equal(restoreTranscriptPosition(viewport, position), true);
  assert.equal(answer.getBoundingClientRect().top, before);
});

test("run summaries and navigation to entries without a captured fragment remain addressable", () => {
  const { viewport, summary, process } = transcript();
  viewport.scrollTop = 50;
  const position = captureTranscriptPosition(viewport, false);
  assert.equal(transcriptPositionTarget(viewport, position), summary);
  summary.top += 20;
  assert.equal(restoreTranscriptPosition(viewport, position), true);
  assert.equal(viewport.scrollTop, 70);
  assert.equal(transcriptPositionTarget(viewport, { entryId: "assistant", offset: 24, bottom: false }), process);
});

test("following the bottom still tracks appended content without redundant scroll writes", () => {
  const { viewport, writes } = transcript();
  viewport.scrollTop = viewport.scrollHeight;
  writes.length = 0;
  const position = captureTranscriptPosition(viewport, true);
  assert.equal(restoreTranscriptPosition(viewport, position), true);
  assert.deepEqual(writes, []);
  viewport.scrollHeight += 100;
  assert.equal(restoreTranscriptPosition(viewport, position), true);
  assert.equal(viewport.scrollTop, 1300);
});

test("long transcripts binary-search turn blocks instead of measuring every offscreen turn", () => {
  const scrollTop = 28_000;
  let rectReads = 0;
  const blocks = Array.from({ length: 140 }, (_, index) => {
    const top = index * 220;
    const user = {
      dataset: { entryId: `u-${index}`, messagePart: "message" },
      getBoundingClientRect() {
        rectReads++;
        return { top: 50 + top - scrollTop, bottom: 50 + top + 40 - scrollTop };
      },
    };
    const answer = {
      dataset: { entryId: `a-${index}`, messagePart: "message" },
      getBoundingClientRect() {
        rectReads++;
        return { top: 50 + top + 50 - scrollTop, bottom: 50 + top + 210 - scrollTop };
      },
    };
    return {
      dataset: {},
      getBoundingClientRect() {
        rectReads++;
        return { top: 50 + top - scrollTop, bottom: 50 + top + 210 - scrollTop };
      },
      querySelectorAll() {
        return [user, answer];
      },
    };
  });
  const viewport = {
    firstElementChild: { children: blocks },
    getBoundingClientRect: () => ({ top: 50, bottom: 650 }),
    querySelectorAll() {
      assert.fail("full-transcript querySelectorAll must not run when turn blocks are available");
    },
  };
  const position = captureTranscriptPosition(viewport, false);
  assert.equal(position.entryId, "a-127");
  assert.equal(position.messagePart, "message");
  assert.ok(rectReads < 20, `expected O(log N) bounding-rect reads, got ${rectReads}`);
});
