import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from "react";
import type { ApplicationDataStore, HistoryWindow, ScrollPosition } from "./application-data";
import type { MessageAnchorsHandle } from "./MessageAnchors";
import type { ConversationTurn } from "./timeline-projection";
import { useAnchorGestures } from "./useAnchorGestures";
import { captureTranscriptPosition, restoreTranscriptPosition, visibleTranscriptEntries } from "./transcript-position";
import { bindTimelineInput, renderAheadScreens, TimelineController } from "./timeline-controller";
import { useTimelineGaps } from "./TimelineGaps";

interface TimelineViewportOptions {
  data: ApplicationDataStore;
  sessionId: string;
  scrollScope: string;
  historyWindow: HistoryWindow | null;
  turns: ConversationTurn[];
  connected: boolean;
  stageRef: RefObject<HTMLDivElement | null>;
  transcriptRef: RefObject<HTMLDivElement | null>;
  mobile: boolean;
  anchorsEnabled: boolean;
  onLoadHistory(direction: "older" | "newer" | "latest", aroundId?: string): Promise<void>;
}

// One viewport owns all transcript scroll writes. Data commits, resizes and
// user navigation have different policies but share the same reading anchor.
export function useTimelineViewport({ data, sessionId, scrollScope, historyWindow, turns, connected,
  stageRef, transcriptRef, mobile, anchorsEnabled, onLoadHistory }: TimelineViewportOptions) {
  const turnRefs = useRef<(HTMLDivElement | null)[]>([]);
  const currentWindowRef = useRef(historyWindow);
  currentWindowRef.current = historyWindow;
  const connectedRef = useRef(connected);
  connectedRef.current = connected;
  const messageAnchorsRef = useRef<MessageAnchorsHandle>(null);
  const [timeline] = useState(() => new TimelineController());
  const initializedScrollRef = useRef(false);
  const [showScrollToBottom, setShowScrollToBottom] = useState(false);
  const [activeAnchorIndex, setActiveAnchorIndex] = useState(0);
  const [loadingHistory, setLoadingHistory] = useState(false);
  const loadingHistoryRef = useRef(false);
  const lastAssistantMessageId = data.session(sessionId)?.metadata.info.lastAssistantMessageId;
  const markedReadKeyRef = useRef("");
  useLayoutEffect(() => {
    const transcript = transcriptRef.current;
    if (!transcript || !lastAssistantMessageId) return;
    const readKey = `${sessionId}\0${lastAssistantMessageId}`;
    if (markedReadKeyRef.current === readKey) return;
    let frame = 0;
    const check = () => {
      if (markedReadKeyRef.current === readKey) return;
      const window = currentWindowRef.current;
      if (document.visibilityState === "visible" && document.hasFocus() && initializedScrollRef.current
        && timeline.following && window?.following && !window.latestAvailable && !window.preview && connectedRef.current
        && data.containsEntry(sessionId, lastAssistantMessageId)) {
        markedReadKeyRef.current = readKey;
        data.markRead(sessionId);
      }
    };
    const schedule = () => {
      if (markedReadKeyRef.current === readKey) return;
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(check);
    };
    transcript.addEventListener("scroll", schedule, { passive: true });
    window.addEventListener("focus", schedule);
    document.addEventListener("visibilitychange", schedule);
    schedule();
    return () => {
      cancelAnimationFrame(frame);
      transcript.removeEventListener("scroll", schedule);
      window.removeEventListener("focus", schedule);
      document.removeEventListener("visibilitychange", schedule);
    };
  }, [data, sessionId, lastAssistantMessageId, historyWindow, connected, showScrollToBottom]);
  const pendingScrollRef = useRef<{ scope: string; position: ScrollPosition } | null>(null);
  const scrollNavigationRef = useRef<{ entryId: string; destination?: number } | null>(null);
  const historyRequestRef = useRef(0);
  const stablePositionRef = useRef<ScrollPosition | null>(null);
  const turnsRef = useRef(turns);
  turnsRef.current = turns;
  const anchors = data.navigation(sessionId)?.items ?? [];
  const anchorIndices = useMemo(() => new Map(anchors.map((anchor, index) => [anchor.id, index])), [anchors]);
  const anchorIndexRef = useRef(anchorIndices);
  anchorIndexRef.current = anchorIndices;

  const capturePosition = (): ScrollPosition => {
    const transcript = transcriptRef.current;
    const bottom = timeline.following;
    if (!transcript || bottom) return { entryId: "", offset: 0, bottom: true };
    return captureTranscriptPosition(transcript, false);
  };

  const restorePosition = (position: ScrollPosition): boolean => {
    const transcript = transcriptRef.current;
    if (!transcript || !restoreTranscriptPosition(transcript, position)) return false;
    timeline.following = position.bottom;
    return true;
  };

  const restorePendingPosition = () => {
    if (loadingHistoryRef.current) return;
    const pending = pendingScrollRef.current;
    if (!pending) return;
    if (pending.scope !== scrollScope) { pendingScrollRef.current = null; return; }
    if (!restorePosition(pending.position)) return;
    pendingScrollRef.current = null;
    const position = capturePosition();
    stablePositionRef.current = position;
    data.scroll.set(scrollScope, position);
    timeline.positioned(transcriptRef.current?.scrollTop ?? 0);
    setShowScrollToBottom(!timeline.following);
  };

  const restoreNavigation = (): boolean => {
    const navigation = scrollNavigationRef.current, transcript = transcriptRef.current;
    if (!navigation || !transcript) return false;
    const target = [...transcript.querySelectorAll<HTMLElement>("[data-entry-id]")].find((element) => element.dataset.entryId === navigation.entryId);
    if (!target) return true;
    const destination = Math.min(transcript.scrollHeight - transcript.clientHeight,
      Math.max(0, target.getBoundingClientRect().top - transcript.getBoundingClientRect().top + transcript.scrollTop - 20));
    if (navigation.destination === undefined || Math.abs(navigation.destination - destination) > 0.5) {
      navigation.destination = destination;
      transcript.scrollTo({ top: destination, behavior: "smooth" });
    }
    if (Math.abs(transcript.scrollTop - destination) < 1) scrollNavigationRef.current = null;
    return true;
  };

  const restoreAfterRender = (position: ScrollPosition | null) => {
    if (!initializedScrollRef.current) return;
    if (pendingScrollRef.current) { restorePendingPosition(); return; }
    if (restoreNavigation()) return;
    if (!position) return;
    // A projected tool/streaming row may have been replaced. Even if its
    // anchor disappeared, the resulting scroll clamp is not a user gesture.
    restorePosition(position);
    const viewport = transcriptRef.current;
    if (viewport) timeline.reconcile(connected, viewport.scrollHeight - viewport.clientHeight - viewport.scrollTop);
    setShowScrollToBottom(!timeline.following || !connected);
    const current = capturePosition();
    stablePositionRef.current = current;
    data.scroll.set(scrollScope, current);
    timeline.positioned(transcriptRef.current?.scrollTop ?? 0);
  };

  const loadHistory = async (direction: "older" | "newer" | "latest", aroundId?: string) => {
    if (loadingHistoryRef.current && direction !== "latest" && !aroundId) return;
    const request = ++historyRequestRef.current;
    loadingHistoryRef.current = true;
    setLoadingHistory(direction === "latest" || !data.hasCachedPage(sessionId, direction));
    scrollNavigationRef.current = null;
    pendingScrollRef.current = direction === "latest" || aroundId
      ? { scope: scrollScope, position: aroundId ? { entryId: aroundId, offset: 24, bottom: false } : { entryId: "", offset: 0, bottom: true } }
      : null;
    if (direction === "latest") gaps.cancel();
    timeline.following = false;
    try {
      await onLoadHistory(direction, aroundId);
      if (request === historyRequestRef.current && aroundId && !data.containsEntry(sessionId, aroundId)) pendingScrollRef.current = null;
    } catch (error) {
      if (request === historyRequestRef.current) pendingScrollRef.current = null;
      if (direction !== "latest") throw error;
    } finally {
      if (request === historyRequestRef.current) { loadingHistoryRef.current = false; setLoadingHistory(false); }
    }
  };
  const composerHeight = useRef(0);
  const gaps = useTimelineGaps(timeline, {
    latestRunId: connected && historyWindow?.following ? turns.at(-1)?.run?.id : undefined,
    bounds() {
      const viewport = transcriptRef.current;
      if (!viewport || pendingScrollRef.current || scrollNavigationRef.current || loadingHistoryRef.current) return;
      const { top, bottom } = viewport.getBoundingClientRect();
      return { top, bottom: bottom - composerHeight.current };
    },
    cached: ({ runId, direction }) => data.hasCachedPage(sessionId, direction, runId),
    warm: ({ runId }, cursor) => data.warmPage(sessionId, cursor, runId),
    async load({ runId, direction }, prime) {
      if (pendingScrollRef.current || scrollNavigationRef.current || loadingHistoryRef.current) return;
      if (!prime) setShowScrollToBottom(true);
      if (runId) await data.loadRun(sessionId, runId, direction, undefined, prime);
      else await loadHistory(direction);
    },
  });

  const prepareExpansion = useCallback((runId: string) => {
    const transcript = transcriptRef.current;
    const summary = transcript && [...transcript.querySelectorAll<HTMLElement>("[data-run-summary]")].find((element) => element.dataset.runSummary === runId);
    if (!transcript || !summary) return;
    timeline.following = false;
    stablePositionRef.current = { entryId: runId, target: "process", offset: summary.getBoundingClientRect().top - transcript.getBoundingClientRect().top, bottom: false };
  }, [timeline]);

  const pinBottomIfFollowing = useCallback(() => {
    const transcript = transcriptRef.current;
    if (!transcript || !timeline.following) return;
    if (transcript.scrollHeight - transcript.clientHeight - transcript.scrollTop > 0.5) {
      transcript.scrollTop = transcript.scrollHeight;
      timeline.positioned(transcript.scrollTop);
    }
  }, [timeline]);
  const anchorsEnabledRef = useRef(anchorsEnabled);
  anchorsEnabledRef.current = anchorsEnabled;
  const anchorSyncFrameRef = useRef<number | null>(null);

  const measureActiveAnchorIndex = () => {
    const transcript = transcriptRef.current;
    if (!transcript || !initializedScrollRef.current || pendingScrollRef.current) return;
    if (!anchorsEnabledRef.current || anchorIndexRef.current.size === 0) return;
    const currentTurns = turnsRef.current;
    const count = currentTurns.length;
    if (count === 0) return;
    const focus = transcript.getBoundingClientRect().top + transcript.clientHeight * 0.28;
    let lo = 0;
    let hi = count - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      const element = turnRefs.current[mid];
      if (!element || element.getBoundingClientRect().top < focus) lo = mid + 1;
      else hi = mid;
    }
    let nearest = 0;
    let distance = Number.POSITIVE_INFINITY;
    for (const candidate of [lo - 1, lo, lo + 1]) {
      if (candidate < 0 || candidate >= count) continue;
      const element = turnRefs.current[candidate];
      if (!element) continue;
      const nextDistance = Math.abs(element.getBoundingClientRect().top - focus);
      if (nextDistance < distance) {
        distance = nextDistance;
        nearest = anchorIndexRef.current.get(currentTurns[candidate]?.anchor.entryId ?? "") ?? nearest;
      }
    }
    setActiveAnchorIndex((prev) => (prev === nearest ? prev : nearest));
  };

  const scheduleMeasureActiveAnchorIndex = () => {
    if (!anchorsEnabledRef.current || anchorIndexRef.current.size === 0) return;
    if (anchorSyncFrameRef.current !== null) return;
    anchorSyncFrameRef.current = window.requestAnimationFrame(() => {
      anchorSyncFrameRef.current = null;
      measureActiveAnchorIndex();
    });
  };

  useEffect(() => () => {
    if (anchorSyncFrameRef.current !== null) {
      window.cancelAnimationFrame(anchorSyncFrameRef.current);
      anchorSyncFrameRef.current = null;
    }
  }, []);

  const syncActiveAnchor = (immediate = false): ScrollPosition | null => {
    const transcript = transcriptRef.current;
    // Initial DOM geometry is not a saved browsing position. Restore the
    // viewport before observations are allowed to overwrite its cache.
    if (!transcript || !initializedScrollRef.current || pendingScrollRef.current) return null;
    const position = capturePosition();
    stablePositionRef.current = position;
    data.scroll.set(scrollScope, position);
    const nextShowScrollToBottom = !timeline.following || !connectedRef.current;
    setShowScrollToBottom((prev) => (prev === nextShowScrollToBottom ? prev : nextShowScrollToBottom));
    if (immediate) {
      if (anchorSyncFrameRef.current !== null) {
        window.cancelAnimationFrame(anchorSyncFrameRef.current);
        anchorSyncFrameRef.current = null;
      }
      measureActiveAnchorIndex();
    } else {
      scheduleMeasureActiveAnchorIndex();
    }
    return position;
  };

  const scrollToAnchor = (index: number) => {
    const transcript = transcriptRef.current, anchor = anchors[index];
    if (!transcript || !anchor) return;
    const target = [...transcript.querySelectorAll<HTMLElement>("[data-entry-id]")].find((element) => element.dataset.entryId === anchor.id);
    setActiveAnchorIndex(index);
    if (!target) { void loadHistory("latest", anchor.id); return; }
    historyRequestRef.current++;
    pendingScrollRef.current = null;
    loadingHistoryRef.current = false; setLoadingHistory(false);
    gaps.cancel();
    timeline.following = false;
    scrollNavigationRef.current = { entryId: anchor.id };
    data.cancelHistoryNavigation(sessionId);
    restoreNavigation();
    setShowScrollToBottom(true);
  };

  const interruptNavigation = () => {
    if (!scrollNavigationRef.current && !pendingScrollRef.current) return;
    scrollNavigationRef.current = null;
    pendingScrollRef.current = null;
    historyRequestRef.current++;
    data.cancelHistoryNavigation(sessionId);
    loadingHistoryRef.current = false;
    setLoadingHistory(false);
    const transcript = transcriptRef.current;
    if (transcript) transcript.scrollTo({ top: transcript.scrollTop, behavior: "instant" });
  };

  const focused = data.focusedEntry(sessionId);
  useLayoutEffect(() => {
    if (!focused || focused.entryId) return;
    pendingScrollRef.current = null;
    scrollNavigationRef.current = null;
    gaps.cancel();
    timeline.following = true;
    pinBottomIfFollowing();
    stablePositionRef.current = { entryId: "", offset: 0, bottom: true };
    setShowScrollToBottom(false);
  }, [focused?.serial]);

  useLayoutEffect(() => { syncActiveAnchor(true); }, [anchors.length]);

  const anchorGestures = useAnchorGestures({
    navigatorRef: messageAnchorsRef, mobile, enabled: anchorsEnabled,
    itemCount: anchors.length, activeIndex: activeAnchorIndex, scope: scrollScope, onSelect: scrollToAnchor,
  });

  useLayoutEffect(() => {
    const transcript = transcriptRef.current;
    if (!transcript) return;
    const saved = data.scroll.get(scrollScope);
    if (!saved || !restorePosition(saved)) {
      transcript.scrollTop = transcript.scrollHeight;
      timeline.following = connectedRef.current;
      if (saved?.entryId) {
        pendingScrollRef.current = { scope: scrollScope, position: saved };
        void data.pageHistory(sessionId, "latest", saved.entryId).catch(() => { pendingScrollRef.current = null; });
      }
    }
    setShowScrollToBottom(false);
    setActiveAnchorIndex(Math.max(0, anchors.length - 1));
    initializedScrollRef.current = true;
    timeline.positioned(transcript.scrollTop);
    syncActiveAnchor(true);
    return () => { initializedScrollRef.current = false; timeline.cancel(); };
  }, [scrollScope]);

  useLayoutEffect(restorePendingPosition);

  useLayoutEffect(() => { pinBottomIfFollowing(); }, [turns, pinBottomIfFollowing]);

  // The history owner can change while this conversation is already visible.
  // Measure its composer and restore the viewport before the remounted list paints.
  useLayoutEffect(() => {
    const transcript = transcriptRef.current;
    if (!transcript) return;
    const composer = stageRef.current?.closest(".pi-conversation")?.querySelector(".pi-composer-wrap");
    let lastViewportHeight = transcript.clientHeight;
    const updateComposerHeight = () => {
      if (!composer) return;
      const height = composer.getBoundingClientRect().height;
      if (Math.abs(height - composerHeight.current) < 0.5) return;
      composerHeight.current = height;
      stageRef.current?.style.setProperty("--pi-composer-height", `${height}px`);
    };
    const onScroll = () => {
      if (!initializedScrollRef.current) return;
      const pending = pendingScrollRef.current;
      if (pending) return;
      const direction = timeline.observe(transcript.scrollTop,
        transcript.scrollHeight - transcript.scrollTop - transcript.clientHeight, connectedRef.current);
      syncActiveAnchor();
      if (!restoreNavigation() && direction) gaps.prefetch(direction);
    };
    const onResize = (entries?: ResizeObserverEntry[]) => {
      if (!entries || (composer && entries.some((entry) => entry.target === composer))) {
        updateComposerHeight();
      }
      restorePendingPosition();
      if (restoreNavigation()) return;
      let movedScroll = false;
      if (timeline.following) {
        if (transcript.scrollHeight - transcript.clientHeight - transcript.scrollTop > 0.5) {
          transcript.scrollTop = transcript.scrollHeight;
          movedScroll = true;
        }
      } else if (!pendingScrollRef.current && stablePositionRef.current) {
        const beforeTop = transcript.scrollTop;
        restorePosition(stablePositionRef.current);
        movedScroll = Math.abs(transcript.scrollTop - beforeTop) > 0.5;
      }
      const viewportHeight = transcript.clientHeight;
      const viewportHeightChanged = Math.abs(viewportHeight - lastViewportHeight) >= 0.5;
      lastViewportHeight = viewportHeight;
      timeline.positioned(transcript.scrollTop);
      if (!loadingHistoryRef.current && !pendingScrollRef.current && (timeline.following || movedScroll || viewportHeightChanged || !stablePositionRef.current)) {
        syncActiveAnchor();
      }
    };
    const unbind = bindTimelineInput(stageRef.current!, transcript, timeline, gaps.prefetch);
    data.visibleEntries.set(scrollScope, (runId, paging) => visibleTranscriptEntries(transcript,
      transcript.getBoundingClientRect().bottom - composerHeight.current, runId, paging ? renderAheadScreens : 0));
    transcript.addEventListener("scroll", onScroll, { passive: true });
    const observer = new ResizeObserver(onResize);
    observer.observe(transcript);
    if (transcript.firstElementChild) observer.observe(transcript.firstElementChild);
    if (composer) observer.observe(composer);
    onResize();
    return () => {
      unbind();
      data.visibleEntries.delete(scrollScope);
      transcript.removeEventListener("scroll", onScroll);
      observer.disconnect();
    };
  }, [data, scrollScope, timeline, gaps.prefetch]);

  const jumpToLatest = () => {
    if (!connected || historyWindow?.following === false || turns.at(-1)?.detail?.following === false) {
      void loadHistory("latest");
      return;
    }
    gaps.cancel();
    timeline.following = true;
    pinBottomIfFollowing();
    syncActiveAnchor(true);
  };
  const pauseFollowing = () => {
    timeline.endInput();
    timeline.following = false;
    syncActiveAnchor();
  };
  const capture = () => {
    if (!initializedScrollRef.current) return null;
    const position = capturePosition();
    const transcript = transcriptRef.current;
    // A run header stays above its inline gap. During a prepend, pin the
    // visible body instead of leaving the reader at the top of a new page.
    if (transcript && !position.bottom && position.entryId) {
      const turn = turns.find(item => item.id === position.entryId);
      if (turn?.detail) {
        const body = transcript.querySelector<HTMLElement>(`[data-run-id="${CSS.escape(turn.id)}"] [data-run-start]`);
        if (body && Number(body.dataset.runStart) > turn.detail.start) {
          return captureTranscriptPosition(transcript, false, body);
        }
      }
    }
    return position;
  };
  return { turnRefs, messageAnchorsRef, anchors, activeAnchorIndex, anchorGestures, interruptNavigation,
    gaps, loadingHistory, capture, restoreAfterRender, prepareExpansion, pauseFollowing,
    pinBottomIfFollowing, showScrollToBottom, jumpToLatest };
}
