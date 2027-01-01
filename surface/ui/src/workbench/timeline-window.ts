import type { HistoryPage, HistoryRun, RunsPage, SessionVersion } from "../contracts";
import { retainedBytes } from "./resource-cache.ts";

// Wire limits are not viewport sizes. A page can be a single, collapsed tool.
export const pageLimit = 128;
export const pageBytes = 512 * 1024;
// These are fallbacks for unmeasured render windows, not retention limits.
// The archive keeps evictable source pages independently of mounted rows.
const workingItems = 384;
const workingBytes = 1536 * 1024;
export type PageDirection = "older" | "newer";

interface Interval<Page extends HistoryPage> {
  pages: Page[];
  version: SessionVersion;
  anchorId: string;
  start: number;
  end: number;
  total: number;
  older?: string;
  newer?: string;
  // Whether this interval tracks appends, NOT whether the reader is pinned.
  following: boolean;
  latestAvailable: boolean;
}
export interface HistoryWindow extends Interval<RunsPage> { preview?: boolean }
export interface RunDetailWindow extends Interval<HistoryPage> { run: HistoryRun }

// Only a real discontinuity creates a pagination target. A live interval may
// be reconciling with a newer overview; that is synchronization, not paging.
export function hasNewer(window: (Interval<HistoryPage> & { preview?: boolean }) | null | undefined): boolean {
  return !!window && (window.end < window.total || !!window.newer
    || window.latestAvailable && !window.following && !window.preview);
}

export function makeWindow<P extends HistoryPage>(pages: P[], following: boolean, latestAvailable = false): Interval<P> {
  const first = pages[0]!, last = pages.at(-1)!;
  return { pages, version: last.version, anchorId: last.anchorId, start: first.start, end: last.end, total: last.total,
    older: first.older, newer: last.newer, following, latestAvailable };
}

export function makeRunWindow(pages: HistoryPage[], following: boolean): RunDetailWindow {
  const run = pages.at(-1)?.run;
  if (!run) throw new Error("历史详情缺少所属运行信息");
  return { ...makeWindow(pages, following), run };
}

// Cursors refer to immutable snapshots. The page we just fetched is not
// necessarily the newest snapshot in the interval, or even its right edge.
export function mergeRunWindow(pages: HistoryPage[], previous: RunDetailWindow | undefined, current: HistoryRun,
  trackTail: boolean): RunDetailWindow {
  const detail = makeRunWindow(pages, trackTail);
  if (previous && previous.version.log > detail.version.log) {
    detail.version = previous.version;
    detail.anchorId = previous.anchorId;
    detail.total = previous.total;
    detail.run = previous.run;
  }
  detail.latestAvailable = detail.run.lastEntryId !== current.lastEntryId;
  detail.following = trackTail && detail.end === detail.total && !detail.newer && !(previous && detail.latestAvailable);
  return detail;
}

const costs = new WeakMap<HistoryPage, number>();
function cost(page: HistoryPage): number {
  let size = costs.get(page);
  if (size === undefined) { size = retainedBytes(page); costs.set(page, size); }
  return size;
}

// Keep the requested edge and the visible range, then reclaim from the far
// side. Limits are soft for a viewport spanning several byte-limited pages.
// An automatic producer must not expand a protected interval indefinitely.
// It may detach the reading interval and only warm the resource cache.
export function trimInterval<P extends HistoryPage>(pages: P[], direction: PageDirection,
  visible: ReadonlySet<string>, policy: "protect" | "defer" | "viewport" = "protect"): P[] | null {
  if (pages.length <= 2) return pages;
  // Once layout is known, keep the measured reading band plus the requested
  // edge, rather than accumulating hundreds of offscreen Markdown/tool nodes.
  const measured = policy === "viewport" && visible.size > 0;
  let start = 0, end = pages.length;
  let bytes = measured ? 0 : pages.reduce((sum, page) => sum + cost(page), 0);
  while (end - start > 2 && (measured || pages[end - 1]!.end - pages[start]!.start > workingItems || bytes > workingBytes)) {
    const page = pages[direction === "older" ? end - 1 : start]!;
    if (visible.size && page.items.some(item => visible.has(item.node.id))) {
      if (policy === "defer") return null;
      break;
    }
    if (!measured) bytes -= cost(page);
    if (direction === "older") end--; else start++;
  }
  return start === 0 && end === pages.length ? pages : pages.slice(start, end);
}

// Reopening an expanded process and a live baseline use the same append rule.
// A truncated tail after a long disconnect is not adjacent to the reader.
export function syncRun(previous: RunDetailWindow, tail: HistoryPage, visible: ReadonlySet<string>): RunDetailWindow {
  const pages = tail.connected && tail.start === previous.end
    ? trimInterval(appendHistoryPages(previous.pages, tail), "newer", visible, "defer")
    : visible.size ? null : [tail];
  return pages ? makeRunWindow(pages, true) : { ...previous, following: false, latestAvailable: true };
}

// Follow sync independently from navigation. A connected server tail can
// still skip thousands of rows after a disconnect. Never bridge that gap by
// concatenation, or evict the active reader just to install a new live head.
export function syncOverview(reading: HistoryWindow, latest: HistoryWindow | undefined, tail: RunsPage,
  visible: ReadonlySet<string>, pinned: boolean): { window: HistoryWindow; latest?: HistoryWindow } {
  const adjacent = latest && tail.start <= latest.end && tail.start >= latest.start && latest.end === latest.total
    && (tail.start === latest.end || latest.pages.flatMap(page => page.runs)[tail.start - latest.start]?.id === tail.runs[0]?.id);
  const pages = latest && adjacent && tail.runs.length
    ? trimInterval(appendRunPages(latest.pages, tail), "newer", visible, "defer") : [tail];
  const next = latest && adjacent && !tail.runs.length
    ? { ...latest, version: tail.version, anchorId: tail.anchorId, total: tail.total }
    : makeWindow(pages ?? [tail], true);
  if (reading.following && pages && (adjacent || pinned)) return { window: next };
  return {
    window: { ...reading, following: false, latestAvailable: tail.anchorId !== reading.anchorId },
    latest: next.pages.some(page => page.runs.length) ? next : undefined,
  };
}

// An append can replace the last overview (same user, new answer). Preserve
// the previous run boundary rather than rendering two copies of that turn.
export function appendRunPages(pages: RunsPage[], tail: RunsPage): RunsPage[] {
  const preceding: RunsPage[] = [];
  for (const page of pages) {
    if (page.end <= tail.start) { preceding.push(page); continue; }
    if (page.start >= tail.start) break;
    const runs = page.runs.slice(0, tail.start - page.start);
    const ids = new Set(runs.flatMap((run) => [run.header.id, run.result?.id]));
    preceding.push({ ...page, runs, items: page.items.filter((item) => ids.has(item.node.id)), end: tail.start, newer: undefined });
  }
  const previous = preceding.at(-1);
  if (previous && previous.end === tail.start && previous.runs.length + tail.runs.length <= pageLimit
    && retainedBytes(previous.items) + retainedBytes(tail.items) <= pageBytes) {
    return [...preceding.slice(0, -1), { ...tail, start: previous.start, older: previous.older,
      items: [...previous.items, ...tail.items], runs: [...previous.runs, ...tail.runs] }];
  }
  return [...preceding, tail];
}

export function appendHistoryPages(pages: HistoryPage[], tail: HistoryPage): HistoryPage[] {
  const previous = pages.at(-1);
  if (previous && previous.end === tail.start && previous.items.length + tail.items.length <= pageLimit
    && retainedBytes(previous.items) + retainedBytes(tail.items) <= pageBytes) {
    return [...pages.slice(0, -1), { ...tail, start: previous.start, older: previous.older, items: [...previous.items, ...tail.items] }];
  }
  return [...pages, tail];
}
