import assert from "node:assert/strict";
import test from "node:test";
import {
  anchorSlotIndexAtClientY,
  computeActiveWindowScrollTop,
  computeAnchorEdgeScrollVelocity,
  computeAnchorFadeMask,
  DESKTOP_ANCHOR_PADDING_Y,
  DESKTOP_ANCHOR_PITCH,
  formatAnchorPreviewText,
  isDesktopDragDetached,
} from "../src/workbench/anchor-window.ts";

test("formatAnchorPreviewText strips markdown syntax noise while keeping readable identifiers", () => {
  const raw = "### 排查结论\n\n- **112 项 Rust 测试**通过\n- 已提交 `slide_writer.rs` 的 `r:embed` 修复\n> 详见压测表";
  assert.equal(
    formatAnchorPreviewText(raw),
    "排查结论 112 项 Rust 测试通过 已提交 slide_writer.rs 的 r:embed 修复 详见压测表",
  );
  assert.equal(formatAnchorPreviewText("```go\nfunc main() {}\n```"), "func main() {}");
  assert.equal(formatAnchorPreviewText("   \n\t  "), "");
  assert.equal(formatAnchorPreviewText(undefined), "");
});

test("computeAnchorFadeMask reports overflow edges accurately", () => {
  assert.equal(computeAnchorFadeMask(0, 336, 336), "none");
  assert.equal(computeAnchorFadeMask(0, 336, 337), "none");
  assert.equal(computeAnchorFadeMask(0, 336, 988), "bottom");
  assert.equal(computeAnchorFadeMask(120, 336, 988), "both");
  assert.equal(computeAnchorFadeMask(652, 336, 988), "top");
});

test("computeActiveWindowScrollTop centers active tick inside overflowing 1:1 window", () => {
  const itemCount = 108;
  const scrollHeight = DESKTOP_ANCHOR_PADDING_Y * 2 + itemCount * DESKTOP_ANCHOR_PITCH;
  const clientHeight = 336;

  assert.equal(
    computeActiveWindowScrollTop({ activeIndex: 0, itemCount, scrollTop: 200, clientHeight, scrollHeight }),
    0,
  );
  assert.equal(
    computeActiveWindowScrollTop({ activeIndex: 50, itemCount, scrollTop: 0, clientHeight, scrollHeight }),
    Math.round(DESKTOP_ANCHOR_PADDING_Y + 50.5 * DESKTOP_ANCHOR_PITCH - clientHeight / 2),
  );
  assert.equal(
    computeActiveWindowScrollTop({ activeIndex: 107, itemCount, scrollTop: 0, clientHeight, scrollHeight }),
    scrollHeight - clientHeight,
  );
  assert.equal(
    computeActiveWindowScrollTop({ activeIndex: 4, itemCount: 10, scrollTop: 0, clientHeight: 336, scrollHeight: 106 }),
    0,
  );
});

test("anchorSlotIndexAtClientY maps pointer coordinates and clamps over-drag to visible window edges", () => {
  const trackTop = 200;
  const trackBottom = 536; // height = 336
  const itemCount = 108;
  const maxScroll = DESKTOP_ANCHOR_PADDING_Y * 2 + itemCount * DESKTOP_ANCHOR_PITCH - 336; // 652

  assert.equal(
    anchorSlotIndexAtClientY({ clientY: 180, trackTop, trackBottom, scrollTop: 180, itemCount }),
    null,
  );
  assert.equal(
    anchorSlotIndexAtClientY({
      clientY: 140,
      trackTop,
      trackBottom,
      scrollTop: 30 * DESKTOP_ANCHOR_PITCH,
      itemCount,
      clampToTrack: true,
    }),
    30,
  );
  assert.equal(
    anchorSlotIndexAtClientY({
      clientY: 140,
      trackTop,
      trackBottom,
      scrollTop: 0,
      itemCount,
      clampToTrack: true,
    }),
    0,
  );
  assert.equal(
    anchorSlotIndexAtClientY({
      clientY: 620,
      trackTop,
      trackBottom,
      scrollTop: maxScroll,
      itemCount,
      clampToTrack: true,
    }),
    107,
  );
});

test("computeAnchorEdgeScrollVelocity provides smooth hover edge-glide and over-drag acceleration", () => {
  const trackTop = 200;
  const trackBottom = 536;
  const clientHeight = 336;
  const scrollHeight = 988;

  // Stable middle deadzone
  assert.equal(
    computeAnchorEdgeScrollVelocity({
      clientY: 368,
      trackTop,
      trackBottom,
      scrollTop: 200,
      clientHeight,
      scrollHeight,
      dragging: true,
    }),
    0,
  );

  // Already at top / bottom limits -> 0 velocity
  assert.equal(
    computeAnchorEdgeScrollVelocity({
      clientY: 204,
      trackTop,
      trackBottom,
      scrollTop: 0,
      clientHeight,
      scrollHeight,
      dragging: true,
    }),
    0,
  );
  assert.equal(
    computeAnchorEdgeScrollVelocity({
      clientY: 530,
      trackTop,
      trackBottom,
      scrollTop: scrollHeight - clientHeight,
      clientHeight,
      scrollHeight,
      dragging: true,
    }),
    0,
  );

  // Outside track when NOT dragging -> 0; when dragging -> high-speed over-drag scroll
  assert.equal(
    computeAnchorEdgeScrollVelocity({
      clientY: 150,
      trackTop,
      trackBottom,
      scrollTop: 300,
      clientHeight,
      scrollHeight,
      dragging: false,
    }),
    0,
  );
  const insideEdgeVel = computeAnchorEdgeScrollVelocity({
    clientY: 215,
    trackTop,
    trackBottom,
    scrollTop: 300,
    clientHeight,
    scrollHeight,
    dragging: true,
  });
  const overDragVel = computeAnchorEdgeScrollVelocity({
    clientY: 120,
    trackTop,
    trackBottom,
    scrollTop: 300,
    clientHeight,
    scrollHeight,
    dragging: true,
  });
  assert.ok(insideEdgeVel < -42 && insideEdgeVel > -165);
  assert.ok(overDragVel < insideEdgeVel && overDragVel <= -240);
});

test("isDesktopDragDetached applies horizontal snap-back hysteresis cleanly", () => {
  const trackLeft = 220;
  // Inside 0..148px corridor -> attached
  assert.equal(isDesktopDragDetached({ clientX: 240, trackLeft, currentlyDetached: false }), false);
  assert.equal(isDesktopDragDetached({ clientX: 360, trackLeft, currentlyDetached: false }), false);
  // Crosses > 148px -> detached
  assert.equal(isDesktopDragDetached({ clientX: 372, trackLeft, currentlyDetached: false }), true);
  // Stays detached inside the 132..148px hysteresis band (no boundary flicker)
  assert.equal(isDesktopDragDetached({ clientX: 360, trackLeft, currentlyDetached: true }), true);
  // Pulls back <= 132px -> re-attaches seamlessly
  assert.equal(isDesktopDragDetached({ clientX: 348, trackLeft, currentlyDetached: true }), false);
});
