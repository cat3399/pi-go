import type { AgentMessage, HistoryPage, HistoryRun, RunsPage } from "../contracts";
import { retainedBytes, type ResourceCache } from "./resource-cache.ts";
import { pageBytes, pageLimit, type HistoryWindow, type PageDirection, type RunDetailWindow } from "./timeline-window.ts";

export function presentationBudget(host: "web" | "mobile" | "desktop"): number {
  const compact = host === "mobile" || host === "web" && (typeof window === "undefined"
    || window.innerWidth < 800 || window.matchMedia?.("(pointer: coarse)").matches);
  return (compact ? 128 : 256) * 1024 * 1024;
}

type Page = HistoryPage | RunsPage;
type Window = HistoryWindow | RunDetailWindow;
interface Snapshot {
  path: { tip: string };
  references: number;
  // The last overview can still gain a result, unlike a committed entry.
  lastRunClosed: boolean;
}
interface Span { page: Page; snapshot: Snapshot; incremental: boolean }

function snapshotKey(id: string, generation: string, anchorId: string): string {
  return JSON.stringify([id, generation, anchorId]);
}
function scopeKey(id: string, generation: string, runId?: string): string {
  return JSON.stringify([id, generation, runId]);
}
function isOverview(page: Page): page is RunsPage {
  return "runs" in page && Array.isArray(page.runs);
}

// An index over the ordinary resource cache, not a second owner of page data.
// The server's opaque cursor identifies a read, not the lifetime of its rows.
// Only a server-confirmed append extends a path; a fork from an older tip
// must get a different path even within the same file generation.
export class TimelineArchive {
  private readonly scopes = new Map<string, Map<string, Span>>();
  private readonly snapshots = new Map<string, Snapshot>();

  private readonly cache: ResourceCache;
  constructor(cache: ResourceCache) { this.cache = cache; }

  remember(key: string, page: Page, afterId?: string): void {
    const count = isOverview(page) ? page.runs.length : page.items.length;
    if (page.end <= page.start || count !== page.end - page.start) return;
    this.cache.index(key, page, () => {
      const { sessionId: id, version: { generation }, anchorId } = page;
      const scope = scopeKey(id, generation, page.run?.id);
      const identity = snapshotKey(id, generation, anchorId);
      let snapshot = this.snapshots.get(identity);
      if (!snapshot) {
        const previous = afterId && page.connected && isOverview(page)
          ? this.snapshots.get(snapshotKey(id, generation, afterId)) : undefined;
        const path = previous && previous.path.tip === afterId ? previous.path : { tip: anchorId };
        if (previous && previous.path === path && isOverview(page)) {
          previous.lastRunClosed = page.runs[0]?.header.parentId === afterId;
          path.tip = anchorId;
        }
        snapshot = { path, references: 0, lastRunClosed: false };
        this.snapshots.set(identity, snapshot);
      }
      snapshot.references++;
      const spans = this.scopes.get(scope) ?? new Map<string, Span>();
      spans.set(key, { page, snapshot, incremental: !!afterId && page.connected });
      this.scopes.set(scope, spans);
      return () => {
        spans.delete(key);
        if (!spans.size) this.scopes.delete(scope);
        if (--snapshot.references === 0) this.snapshots.delete(identity);
      };
    });
  }

  // A cached body tail can seed an afterId read even if the reader has long
  // since scrolled it out of the mounted window. Never append across a gap.
  tail(id: string, window: HistoryWindow, run: HistoryRun): HistoryPage | undefined {
    const generation = window.version.generation;
    const spans = this.scopes.get(scopeKey(id, generation, run.id));
    if (!spans) return;
    const path = this.snapshots.get(snapshotKey(id, generation, window.anchorId))?.path;
    let best: string | undefined, end = 0, size = 0;
    for (const [key, { page, snapshot }] of spans) {
      if (!page.run || page.end !== page.total || page.version.log > window.version.log) continue;
      if (page.run.lastEntryId !== run.lastEntryId && snapshot.path !== path) continue;
      if (page.end > end || page.end === end && page.items.length > size) {
        best = key; end = page.end; size = page.items.length;
      }
    }
    return best ? this.groupReceipts(best, this.cache.peek<HistoryPage>(best)!, "older") : undefined;
  }

  // Live synchronization often reads a single entry at a time. Rebuild a
  // bounded batch from contiguous receipts only when rendering, without
  // storing a second copy or spending one scroll gesture on each receipt.
  private groupReceipts(key: string, page: HistoryPage, direction: PageDirection): HistoryPage {
    const spans = this.scopes.get(scopeKey(page.sessionId, page.version.generation, page.run!.id))!;
    const first = spans.get(key)!;
    if (!first.incremental) return page;
    const older = direction === "older";
    const neighbors = new Map<number, string>();
    for (const [id, span] of spans) {
      if (!span.incremental || span.snapshot.path !== first.snapshot.path || span.page.version.log > page.version.log) continue;
      neighbors.set(older ? span.page.end : span.page.start, id);
    }
    let bytes = retainedBytes(page.items);
    const items = [...page.items];
    let { start, end, older: before, newer: after } = page;
    while (items.length < pageLimit && bytes < pageBytes) {
      const next = neighbors.get(older ? start : end);
      if (!next) break;
      const part = this.cache.peek<HistoryPage>(next)!;
      bytes += retainedBytes(part.items);
      if (part.end > page.total || bytes > pageBytes || items.length + part.items.length > pageLimit) break;
      if (older) { items.unshift(...part.items); start = part.start; before = part.older; }
      else { items.push(...part.items); end = part.end; after = part.anchorId === page.anchorId ? part.newer : undefined; }
    }
    return { ...page, start, end, items, older: before, newer: after };
  }

  private match(window: Window, direction: PageDirection, aroundId?: string) {
    const id = window.pages[0]!.sessionId, generation = window.version.generation;
    const run = "run" in window ? window.run : undefined;
    const boundary = direction === "older" ? window.start : window.end;
    if (!aroundId && (direction === "older" ? !boundary : boundary >= window.total)) return;
    const spans = this.scopes.get(scopeKey(id, generation, run?.id));
    if (!spans) return;
    const path = this.snapshots.get(snapshotKey(id, generation, window.anchorId))?.path;
    let best: { key: string; start: number; end: number } | undefined;
    for (const [key, { page, snapshot }] of spans) {
      if (page.version.log > window.version.log) continue;
      const same = page.anchorId === window.anchorId || !!run && page.run?.lastEntryId === run.lastEntryId;
      if (!same && snapshot.path !== path) continue;
      const omitLast = !same && !run && !snapshot.lastRunClosed && page.end === page.total;
      const limit = Math.min(window.total, page.end - Number(omitLast));
      let edge = boundary;
      if (aroundId) {
        const index = isOverview(page)
          ? page.runs.findIndex(r => r.header.id === aroundId || r.result?.id === aroundId)
          : page.items.findIndex(item => item.node.id === aroundId);
        if (index < 0) continue;
        edge = page.start + index + 1;
      }
      const start = direction === "older" ? page.start : Math.max(page.start, edge);
      const end = direction === "older" ? Math.min(limit, edge) : limit;
      if (end <= start || (direction === "older" ? end : start) !== edge) continue;
      if (!best || end - start > best.end - best.start) best = { key, start, end };
    }
    return best;
  }

  covers(window: Window, direction: PageDirection): boolean {
    return !!this.match(window, direction);
  }

  adjacent(window: RunDetailWindow, direction: PageDirection): HistoryPage | undefined;
  adjacent(window: HistoryWindow, direction: PageDirection): RunsPage | undefined;
  adjacent(window: Window, direction: PageDirection): Page | undefined {
    return this.project(window, direction);
  }

  // aroundId reads end at the target, not at the end of the containing page.
  around(window: RunDetailWindow, entryId: string): HistoryPage | undefined;
  around(window: HistoryWindow, entryId: string): RunsPage | undefined;
  around(window: Window, entryId: string): Page | undefined {
    return this.project(window, "older", entryId);
  }

  private project(window: Window, direction: PageDirection, aroundId?: string): Page | undefined {
    const hit = this.match(window, direction, aroundId);
    if (!hit) return;
    const { key, start, end } = hit;
    const page = this.cache.peek<Page>(key)!;
    const from = start - page.start, to = end - page.start;
    // A cursor on a cut edge is not a cursor for the intersection. If the
    // next span has been evicted the client will use aroundId/afterId there.
    const range = { ...page, start, end, total: window.total, version: window.version, anchorId: window.anchorId,
      older: start === page.start ? page.older : undefined,
      newer: end === page.end && page.anchorId === window.anchorId ? page.newer : undefined };
    if (isOverview(page)) {
      const runs = page.runs.slice(from, to);
      const ids = new Set(runs.flatMap(run => [run.header.id, run.result?.id]));
      return { ...range, runs, items: page.items.filter(item => ids.has(item.node.id)) };
    }
    return this.groupReceipts(key, { ...range, run: (window as RunDetailWindow).run, items: page.items.slice(from, to) }, direction);
  }

  // Node-only lookups are rare. Avoid one additional charged cache entry per
  // message, which previously evicted whole pages at the resource count limit.
  message(id: string, generation: string, entryId: string): AgentMessage | undefined {
    for (const spans of this.scopes.values()) for (const [key, { page }] of spans) {
      if (page.sessionId !== id || page.version.generation !== generation) continue;
      const item = page.items.find(i => i.node.id === entryId && i.projection !== "answer");
      if (item?.message) { this.cache.peek(key); return item.message; }
    }
    return undefined;
  }
}
