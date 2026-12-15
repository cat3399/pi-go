export const DESKTOP_ANCHOR_PITCH = 9;
export const DESKTOP_ANCHOR_PADDING_Y = 8;
export const DESKTOP_EDGE_ZONE_PX = 32;
export const DESKTOP_MAX_OVERDRAG_PX = 140;
export const DESKTOP_DRAG_DETACH_X_PX = 148;
export const DESKTOP_DRAG_REATTACH_X_PX = 132;
const FADE_EPSILON_PX = 2;

export type AnchorFadeMask = "none" | "top" | "bottom" | "both";

/**
 * Normalizes raw Markdown preview snippets into clean single-paragraph plain text
 * suitable for compact hover preview cards.
 */
export function formatAnchorPreviewText(raw: string | undefined): string {
  if (!raw) return "";
  return raw
    .replace(/^\s*```[^\n]*$/gm, " ")
    .replace(/^\s*#{1,6}\s+/gm, "")
    .replace(/^\s*>\s?/gm, "")
    .replace(/^\s*(?:[-*+]|\d+\.)\s+/gm, "")
    .replace(/\*\*([^*]+)\*\*/g, "$1")
    .replace(/`([^`]+)`/g, "$1")
    .replace(/\s+/g, " ")
    .trim();
}

export function computeAnchorFadeMask(scrollTop: number, clientHeight: number, scrollHeight: number): AnchorFadeMask {
  if (clientHeight <= 0 || scrollHeight <= clientHeight + FADE_EPSILON_PX) return "none";
  const canScrollUp = scrollTop > FADE_EPSILON_PX;
  const canScrollDown = scrollTop + clientHeight < scrollHeight - FADE_EPSILON_PX;
  if (canScrollUp && canScrollDown) return "both";
  if (canScrollUp) return "top";
  if (canScrollDown) return "bottom";
  return "none";
}

/**
 * Computes a scrollTop that keeps the active 1:1 tick comfortably inside the
 * visible ruler window without unnecessary micro-jitter when already centered.
 */
export function computeActiveWindowScrollTop(options: {
  activeIndex: number;
  itemCount: number;
  scrollTop: number;
  clientHeight: number;
  scrollHeight: number;
  pitch?: number;
  paddingY?: number;
}): number {
  const pitch = options.pitch ?? DESKTOP_ANCHOR_PITCH;
  const paddingY = options.paddingY ?? DESKTOP_ANCHOR_PADDING_Y;
  const maxScroll = Math.max(0, options.scrollHeight - options.clientHeight);
  if (options.itemCount <= 0 || options.clientHeight <= 0 || maxScroll <= 0) return 0;
  const clampedIndex = Math.max(0, Math.min(options.itemCount - 1, options.activeIndex));
  const itemCenter = paddingY + (clampedIndex + 0.5) * pitch;
  const ideal = itemCenter - options.clientHeight / 2;
  return Math.max(0, Math.min(maxScroll, Math.round(ideal)));
}

/**
 * Maps a viewport Y coordinate to the hovered/dragged 1:1 tick index inside a
 * scrollable track. When `clampToTrack` is enabled (during an active pointer
 * drag), pulling beyond the track edges clamps cleanly to the first/last
 * currently visible slot in the window.
 */
export function anchorSlotIndexAtClientY(options: {
  clientY: number;
  trackTop: number;
  trackBottom: number;
  scrollTop: number;
  itemCount: number;
  clampToTrack?: boolean;
  pitch?: number;
  paddingY?: number;
}): number | null {
  const { clientY, trackTop, trackBottom, scrollTop, itemCount, clampToTrack } = options;
  if (itemCount <= 0 || trackBottom <= trackTop) return null;
  if (!clampToTrack && (clientY < trackTop || clientY > trackBottom)) return null;
  const pitch = options.pitch ?? DESKTOP_ANCHOR_PITCH;
  const paddingY = options.paddingY ?? DESKTOP_ANCHOR_PADDING_Y;
  const effectiveY = clampToTrack
    ? Math.max(trackTop + paddingY, Math.min(trackBottom - paddingY - 0.01, clientY))
    : clientY;
  const localY = effectiveY - trackTop + scrollTop - paddingY;
  const index = Math.floor(localY / pitch);
  return Math.max(0, Math.min(itemCount - 1, index));
}

/**
 * Computes auto-scroll velocity (in px/s) when hovering inside the top/bottom
 * fade zone or dragging into/beyond the ruler edges.
 */
export function computeAnchorEdgeScrollVelocity(options: {
  clientY: number;
  trackTop: number;
  trackBottom: number;
  scrollTop: number;
  clientHeight: number;
  scrollHeight: number;
  dragging: boolean;
  edgeZonePx?: number;
}): number {
  const maxScroll = Math.max(0, options.scrollHeight - options.clientHeight);
  if (options.clientHeight <= 0 || maxScroll <= 0 || options.trackBottom <= options.trackTop) return 0;

  const zone = Math.min(options.edgeZonePx ?? DESKTOP_EDGE_ZONE_PX, options.clientHeight * 0.35);
  if (zone <= 0) return 0;

  if (!options.dragging && (options.clientY < options.trackTop || options.clientY > options.trackBottom)) {
    return 0;
  }

  const topThreshold = options.trackTop + zone;
  if (options.clientY < topThreshold && options.scrollTop > 0.5) {
    if (options.clientY >= options.trackTop) {
      const ratio = Math.min(1, (topThreshold - options.clientY) / zone);
      return options.dragging
        ? -(42 + 123 * Math.pow(ratio, 1.85))
        : -(36 + 108 * Math.pow(ratio, 1.9));
    }
    const overRatio = Math.min(1, (options.trackTop - options.clientY) / DESKTOP_MAX_OVERDRAG_PX);
    return -(165 + 215 * Math.pow(overRatio, 1.35));
  }

  const bottomThreshold = options.trackBottom - zone;
  if (options.clientY > bottomThreshold && options.scrollTop < maxScroll - 0.5) {
    if (options.clientY <= options.trackBottom) {
      const ratio = Math.min(1, (options.clientY - bottomThreshold) / zone);
      return options.dragging
        ? 42 + 123 * Math.pow(ratio, 1.85)
        : 36 + 108 * Math.pow(ratio, 1.9);
    }
    const overRatio = Math.min(1, (options.clientY - options.trackBottom) / DESKTOP_MAX_OVERDRAG_PX);
    return 165 + 215 * Math.pow(overRatio, 1.35);
  }

  return 0;
}

/**
 * Evaluates whether an active desktop pointer drag has pulled far enough away
 * horizontally from the left ruler corridor to enter the snap-back cancel state,
 * using hysteresis so hovering near the boundary never flickers.
 */
export function isDesktopDragDetached(options: {
  clientX: number;
  trackLeft: number;
  currentlyDetached: boolean;
  detachOffsetPx?: number;
  reattachOffsetPx?: number;
}): boolean {
  const dx = options.clientX - options.trackLeft;
  const detachAt = options.detachOffsetPx ?? DESKTOP_DRAG_DETACH_X_PX;
  const reattachAt = options.reattachOffsetPx ?? DESKTOP_DRAG_REATTACH_X_PX;
  if (options.currentlyDetached) {
    return dx > reattachAt || dx < -36;
  }
  return dx > detachAt || dx < -48;
}
