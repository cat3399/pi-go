import { createContext, useCallback, useContext, useLayoutEffect, useMemo, useRef, useState } from "react";
import { LoaderCircle } from "lucide-react";
import { nearestGap, readAheadScreens, type TimelineController, type TimelineGap } from "./timeline-controller";
import type { PageDirection, HistoryWindow, RunDetailWindow } from "./timeline-window";

interface GapSlot {
  gap: TimelineGap;
  cursor?: string;
  position: number;
}

interface GapActions {
  load(gap: TimelineGap, prime: boolean): Promise<void>;
  warm(gap: TimelineGap, cursor: string): Promise<void>;
  cached(gap: TimelineGap): boolean;
  bounds(): { top: number; bottom: number } | undefined;
  latestRunId?: string;
}

// Run gaps and conversation gaps share one viewport, request lane and retry
// path. A row only describes a boundary. It cannot issue follow-up loads.
export function useTimelineGaps(controller: TimelineController, actions: GapActions) {
  const [current, setCurrent] = useState<TimelineGap>();
  const [failed, setFailed] = useState<TimelineGap>();
  const slots = useMemo(() => new Map<HTMLElement, GapSlot>(), []);
  const warmed = useMemo(() => new WeakMap<TimelineGap, string>(), []);
  const latest = useRef(actions);
  latest.current = actions;
  const active = useRef<symbol | undefined>(undefined);
  const primed = useRef<string | undefined>(undefined);
  const cancel = useCallback(() => {
    active.current = undefined;
    primed.current = undefined;
    controller.cancel();
    setCurrent(undefined);
  }, [controller]);

  const find = useCallback((direction: PageDirection, screens?: number) => {
    const bounds = latest.current.bounds();
    if (!bounds) return;
    const candidates = [];
    for (const [element, slot] of slots) {
      if (slot.gap.direction !== direction) continue;
      const rect = element.getBoundingClientRect();
      candidates.push({ ...slot.gap, top: rect.top, bottom: rect.bottom, slot });
    }
    return nearestGap(candidates, direction, bounds.top, bounds.bottom, screens)?.slot;
  }, [slots]);

  const request = useCallback((gap: TimelineGap, mode: "click" | "scroll" | "prime" = "click") => {
    const next = () => {
      const slot = find(gap.direction);
      return slot?.gap === gap ? slot.position : undefined;
    };
    const prime = mode === "prime";
    const token = Symbol();
    void controller.request(gap, async () => {
      // Only an admitted request owns the busy/error state. Ignored requests
      // and superseded completions must not clear a later load of the same gap.
      active.current = token;
      // Restoring rows from memory is a local render, not a network wait.
      setCurrent(latest.current.cached(gap) ? undefined : gap);
      setFailed(undefined);
      await latest.current.load(gap, prime);
      // Measure only after React has committed the new range and the viewport
      // restored its anchor. An unchanged edge terminates the fill.
      if (mode !== "click") await new Promise<void>(resolve => requestAnimationFrame(() => resolve()));
    }, mode === "click" ? undefined : next, prime).catch(() => {
      if (active.current === token) setFailed(gap);
    }).finally(() => {
      if (active.current !== token) return;
      active.current = undefined;
      setCurrent(undefined);
    });
  }, [controller, find]);

  const warm = useCallback((direction: PageDirection) => {
    const slot = find(direction, readAheadScreens);
    if (!slot?.cursor || warmed.get(slot.gap) === slot.cursor) return;
    warmed.set(slot.gap, slot.cursor);
    // A failed speculative read is retried by normal pagination, not by scroll.
    void latest.current.warm(slot.gap, slot.cursor).catch(() => {});
  }, [find, warmed]);
  const prefetch = useCallback((direction: PageDirection) => {
    const slot = find(direction);
    if (slot) request(slot.gap, "scroll");
    else warm(direction);
  }, [find, request, warm]);

  useLayoutEffect(() => {
    if (current || !controller.following || !actions.latestRunId || primed.current === actions.latestRunId) return;
    const frame = requestAnimationFrame(() => {
      if (!controller.following) return;
      const slot = find("older", readAheadScreens);
      if (!slot || slot.gap.runId !== actions.latestRunId) return;
      primed.current = actions.latestRunId;
      if (find("older")?.gap === slot.gap) request(slot.gap, "prime");
      else warm("older");
    });
    return () => cancelAnimationFrame(frame);
  });
  return useMemo(() => ({ slots, current, failed, request, prefetch, cancel }), [slots, current, failed, request, prefetch, cancel]);
}

export const TimelineGaps = createContext<ReturnType<typeof useTimelineGaps> | null>(null);

export function GapRow({ runId, direction, interval }: TimelineGap & { interval: HistoryWindow | RunDetailWindow }) {
  const { slots, current, failed, request } = useContext(TimelineGaps)!;
  const gap = useMemo(() => ({ runId, direction }), [runId, direction]);
  const busy = current === gap;
  const retry = failed === gap;
  const cursor = interval[direction];
  const position = direction === "older" ? interval.start : interval.end;
  const register = useCallback((element: HTMLButtonElement | null) => {
    if (!element || retry) return;
    slots.set(element, { gap, position, cursor });
    return () => { slots.delete(element); };
  }, [slots, gap, retry, position, cursor]);
  const label = runId ? "过程" : "对话";
  return <button ref={register} className={`pi-history-more${retry ? " is-error" : ""}`} type="button"
    data-run-page={runId ? direction : undefined} data-history-page={runId ? undefined : direction}
    disabled={!!current} aria-busy={busy} onClick={() => request(gap)}>
    {busy && <LoaderCircle className="pi-loading-spinner" size={13} />}
    {busy ? `正在加载${label}…` : retry ? "加载失败，点击重试" : `查看${direction === "older" ? "更早的" : "后续"}${label}`}
  </button>;
}
