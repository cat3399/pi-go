import type { PageDirection } from "./timeline-window";

export interface TimelineGap {
  direction: PageDirection;
  runId?: string;
}

export interface GapBounds extends TimelineGap {
  top: number;
  bottom: number;
}

// Start warming immutable cursors before entering the render buffer. Use
// readable screens, excluding the area covered by the composer and keyboard.
export const readAheadScreens = 4;
export const renderAheadScreens = 2;
export const maxFillPages = 4;

export function nearestGap<T extends GapBounds>(gaps: Iterable<T>, direction: PageDirection,
  top: number, bottom: number, screens = renderAheadScreens): T | undefined {
  let best: T | undefined;
  let distance = Infinity;
  for (const gap of gaps) {
    if (gap.direction !== direction) continue;
    const margin = Math.max(240, bottom - top) * screens;
    const delta = direction === "older" ? top - gap.bottom : gap.top - bottom;
    // Only approach a gap from the side containing its loaded rows.
    if (delta > margin || delta < -(bottom - top) / 2) continue;
    const edgeDistance = Math.abs(delta);
    if (edgeDistance < distance) { best = gap; distance = edgeDistance; }
  }
  return best;
}

// A scroll event is a geometry observation, never a paging command. A physical
// gesture grants one directional crossing. Correcting the viewport after a
// commit, changing a row's height, or a cached reply cannot renew that grant.
export class TimelineController {
  following = true;
  private direction?: PageDirection;
  private consumed = false;
  private previousTop = 0;
  private pending?: symbol;
  private intent = 0;
  private catchingUp = false;
  private connected = true;

  input(direction: PageDirection, fresh = false): void {
    if (fresh || direction !== this.direction) {
      this.consumed = false;
      this.intent++;
    }
    this.direction = direction;
    if (direction === "older") this.catchingUp = false;
  }

  endInput(): void {
    this.direction = undefined;
    this.consumed = false;
  }

  cancel(): void {
    this.endInput();
    this.pending = undefined;
    this.intent++;
    this.catchingUp = false;
  }

  get demand(): PageDirection | undefined {
    return !this.consumed && !this.pending ? this.direction : undefined;
  }

  // The final forward page may contain only a result for an existing tool.
  // Resume following if it closes the gap without moving the end out of view.
  reconcile(connected: boolean, distanceFromEnd: number): void {
    const joined = !this.connected && connected;
    this.connected = connected;
    if (!connected || !this.catchingUp) return;
    this.catchingUp = false;
    if (joined && distanceFromEnd <= 1) this.following = true;
  }

  /** Move the measurement baseline, without changing reading intent. */
  positioned(top: number): void { this.previousTop = top; }

  observe(top: number, distanceFromEnd: number, connected: boolean): PageDirection | undefined {
    this.connected = connected;
    const delta = top - this.previousTop;
    this.previousTop = top;
    if (!delta || !this.direction || (delta < 0 ? "older" : "newer") !== this.direction) return;
    this.following = this.direction === "newer" && connected && distanceFromEnd < 48;
    return this.demand;
  }

  async request(gap: TimelineGap, load: () => Promise<void>,
    next?: () => number | undefined, prime = false): Promise<void> {
    if (this.pending) return;
    const request = this.pending = Symbol(), intent = this.intent;
    if (!prime) {
      this.consumed = true;
      this.catchingUp = gap.direction === "newer";
      this.following = false;
    }
    // One directional fill may require several byte-limited tool pages. Only
    // continue across a strictly advancing boundary, never on button visibility
    // alone. A manual click is always exactly one page.
    try {
      let edge = next?.();
      for (let page = 0; page < maxFillPages; page++) {
        await load();
        if (!next || edge === undefined || request !== this.pending || intent !== this.intent || prime && !this.following) break;
        const after = next();
        if (after === undefined || (gap.direction === "older" ? after >= edge : after <= edge)) break;
        edge = after;
      }
    } finally { if (this.pending === request) this.pending = undefined; }
  }
}

// Listen on the host too: the overlay scrollbar is a sibling of the list.
// Keep touch momentum in the same gesture until scrollend. New touch/wheel
// input works independently on WebViews without scrollend support.
export function bindTimelineInput(host: HTMLElement, viewport: HTMLElement, controller: TimelineController,
  demand: (direction: PageDirection) => void): () => void {
  const abort = new AbortController();
  const options = { passive: true, capture: true, signal: abort.signal };
  let touchY: number | undefined, dragY: number | undefined;
  let touchStart = 0;
  const input = (delta: number, fresh = false) => {
    if (delta) controller.input(delta < 0 ? "older" : "newer", fresh);
  };
  // There may be no native scroll event at all for a short tool-only page.
  // Let a *new* gesture at that edge request a fill, never a resize/commit.
  const edge = (target: EventTarget | null) => {
    const direction = controller.demand;
    if (!direction || !(target instanceof Element) || target.closest(".pi-overlay-scroll-viewport") !== viewport) return;
    const remaining = direction === "older" ? viewport.scrollTop : viewport.scrollHeight - viewport.clientHeight - viewport.scrollTop;
    if (remaining <= 1) demand(direction);
  };
  host.addEventListener("wheel", e => {
    if (e.ctrlKey || Math.abs(e.deltaY) <= Math.abs(e.deltaX)) return;
    input(e.deltaY, true);
    edge(e.target);
  }, options);
  host.addEventListener("touchstart", e => {
    controller.endInput();
    touchY = e.touches.length === 1 ? e.touches[0]?.clientY : undefined;
    touchStart = touchY ?? 0;
  }, options);
  host.addEventListener("touchmove", e => {
    const next = e.touches.length === 1 ? e.touches[0]?.clientY : undefined;
    if (touchY !== undefined && next !== undefined) {
      input(touchY - next);
      if (Math.abs(touchStart - next) >= 16) edge(e.target);
    }
    touchY = next;
  }, options);
  host.addEventListener("touchend", () => { touchY = undefined; }, options);
  host.addEventListener("touchcancel", () => { touchY = undefined; controller.endInput(); }, options);
  host.addEventListener("pointerdown", e => {
    const track = (e.target as Element).closest(".pi-overlay-scrollbar");
    if (!track || track.parentElement !== viewport.parentElement) return;
    dragY = e.clientY;
    const thumb = track.firstElementChild?.getBoundingClientRect();
    if (thumb) input(e.clientY - (thumb.top + thumb.height / 2), true);
  }, options);
  host.addEventListener("pointermove", e => {
    if (dragY === undefined || !e.buttons) return;
    input(e.clientY - dragY);
    dragY = e.clientY;
  }, options);
  host.addEventListener("pointerup", () => { dragY = undefined; }, options);
  host.addEventListener("pointercancel", () => { dragY = undefined; }, options);
  host.addEventListener("keydown", e => {
    if ((e.target as Element).closest("input, textarea, [contenteditable]")) return;
    if (["ArrowUp", "PageUp", "Home"].includes(e.key) || e.key === " " && e.shiftKey) input(-1, true);
    else if (["ArrowDown", "PageDown", "End", " "].includes(e.key)) input(1, true);
    else return;
    edge(e.target);
  }, options);
  viewport.addEventListener("scrollend", e => {
    if (e.target === viewport && touchY === undefined && dragY === undefined) controller.endInput();
  }, options);
  return () => abort.abort();
}
