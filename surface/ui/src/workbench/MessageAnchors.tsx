import {
  forwardRef,
  memo,
  useCallback,
  useEffect,
  useImperativeHandle,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type MouseEvent as ReactMouseEvent,
  type PointerEvent as ReactPointerEvent,
} from "react";
import {
  anchorSlotIndexAtClientY,
  computeActiveWindowScrollTop,
  computeAnchorEdgeScrollVelocity,
  computeAnchorFadeMask,
  DESKTOP_ANCHOR_PADDING_Y,
  DESKTOP_ANCHOR_PITCH,
  formatAnchorPreviewText,
  isDesktopDragDetached,
  type AnchorFadeMask,
} from "./anchor-window";

export interface MessageAnchorItem {
  id: string;
  label: string;
  summary?: string;
  level?: number;
}

interface MessageAnchorsProps {
  items: MessageAnchorItem[];
  activeIndex: number;
  mobile: boolean;
  open: boolean;
  onSelect(index: number): void;
  kind?: "messages" | "chapters";
}

export interface MessageAnchorsHandle {
  getTrackElement(): HTMLDivElement | null;
  contains(target: Node): boolean;
  setGestureIndex(index: number | null): void;
  setPreviewIndex(index: number | null): void;
  setPreviewPosition(position: AnchorPreviewPosition | null): void;
}

interface AnchorPreviewPosition {
  clientY: number;
  stageTop: number;
  stageBottom: number;
}

interface DesktopDragState {
  pointerId: number;
  startY: number;
  startScrollTop: number;
  engaged: boolean;
  detached: boolean;
  index: number;
}

const HOVER_EDGE_DWELL_MS = 85;
const DRAG_ENGAGE_PX = 3;
// Constant top-to-tick offset for summary cards prevents vertical title bounce
// when consecutive turns vary between 1, 2, and 3 wrapped summary lines.
const SUMMARY_CARD_ANCHOR_OFFSET_Y = 38;

function positionMobilePreview(element: HTMLDivElement | null, position: AnchorPreviewPosition | null, hasSummary: boolean): void {
  if (!element) return;
  if (!position) {
    element.style.removeProperty("--pi-anchor-scrub-top");
    return;
  }
  const height = element.getBoundingClientRect().height;
  const anchorOffset = hasSummary && height >= 56 ? SUMMARY_CARD_ANCHOR_OFFSET_Y : height / 2;
  const minTop = position.stageTop + 10;
  const maxTop = Math.max(minTop, position.stageBottom - 10 - height);
  const top = Math.max(minTop, Math.min(maxTop, Math.round(position.clientY - anchorOffset)));
  element.style.setProperty("--pi-anchor-scrub-top", `${top}px`);
}

function positionDesktopPreview(
  aside: HTMLElement | null,
  track: HTMLDivElement | null,
  preview: HTMLDivElement | null,
  index: number | null,
  pointerClientY: number | null,
  hasSummary: boolean,
): void {
  if (!aside || !track || !preview || index === null) return;
  const trackRect = track.getBoundingClientRect();
  if (trackRect.height <= 0) return;
  const asideRect = aside.getBoundingClientRect();
  const stageRect = (aside.parentElement ?? aside).getBoundingClientRect();

  // Anchor directly to continuous pointer Y whenever pointer-driven so wheel
  // scrolling and edge auto-scrolling never produce a 9px slot-center sawtooth.
  const targetViewportY = pointerClientY !== null
    ? trackRect.top + Math.max(
        DESKTOP_ANCHOR_PADDING_Y,
        Math.min(trackRect.height - DESKTOP_ANCHOR_PADDING_Y, pointerClientY - trackRect.top),
      )
    : trackRect.top + Math.max(
        5,
        Math.min(
          trackRect.height - 5,
          DESKTOP_ANCHOR_PADDING_Y + (index + 0.5) * DESKTOP_ANCHOR_PITCH - track.scrollTop,
        ),
      );

  const cardHeight = preview.offsetHeight;
  const anchorOffset = hasSummary && cardHeight >= 56 ? SUMMARY_CARD_ANCHOR_OFFSET_Y : cardHeight / 2;
  const minTop = stageRect.top + 12;
  const maxTop = Math.max(minTop, stageRect.bottom - 12 - cardHeight);
  const clampedViewportTop = Math.max(minTop, Math.min(maxTop, targetViewportY - anchorOffset));
  preview.style.setProperty("--pi-anchor-preview-top", `${Math.round(clampedViewportTop - asideRect.top)}px`);
}

function AnchorPreviewBody({ item, emptyLabel }: { item: MessageAnchorItem; emptyLabel: string }) {
  const title = formatAnchorPreviewText(item.label) || emptyLabel;
  const summary = formatAnchorPreviewText(item.summary);
  return (
    <>
      <span className={`pi-anchor-preview-title ${summary ? "has-summary" : ""}`}>{title}</span>
      {summary && <span className="pi-anchor-preview-summary">{summary}</span>}
    </>
  );
}

export const MessageAnchors = memo(forwardRef<MessageAnchorsHandle, MessageAnchorsProps>(function MessageAnchors(props, ref) {
  const [gestureIndex, setGestureIndex] = useState<number | null>(null);
  const [previewIndex, setPreviewIndex] = useState<number | null>(null);
  const [hoveredIndex, setHoveredIndex] = useState<number | null>(null);
  const [focusedIndex, setFocusedIndex] = useState<number | null>(null);
  const [isDragging, setIsDragging] = useState(false);
  const [isDragDetached, setIsDragDetached] = useState(false);
  const [fadeMask, setFadeMask] = useState<AnchorFadeMask>("none");

  const asideRef = useRef<HTMLElement>(null);
  const trackRef = useRef<HTMLDivElement>(null);
  const desktopPreviewRef = useRef<HTMLDivElement>(null);
  const mobilePreviewRef = useRef<HTMLDivElement>(null);
  const previewPositionRef = useRef<AnchorPreviewPosition | null>(null);
  const pointerInsideRef = useRef(false);
  const lastPointerXRef = useRef<number | null>(null);
  const lastPointerYRef = useRef<number | null>(null);
  const dragRef = useRef<DesktopDragState | null>(null);
  const suppressNextClickRef = useRef(false);
  const suppressContextMenuUntilRef = useRef(0);
  const buttonRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const lastDesktopPreviewRef = useRef<MessageAnchorItem | null>(null);
  const lastMobilePreviewRef = useRef<MessageAnchorItem | null>(null);

  const itemsRef = useRef(props.items);
  itemsRef.current = props.items;
  const itemsLengthRef = useRef(props.items.length);
  itemsLengthRef.current = props.items.length;

  const edgeDwellTimerRef = useRef<number | null>(null);
  const edgeDwellReadyRef = useRef(false);
  const edgeRafRef = useRef<number | null>(null);
  const edgeLastTimeRef = useRef<number | null>(null);
  const edgeRemainderRef = useRef(0);

  const stopEdgeScroll = useCallback((resetDwell = true) => {
    if (edgeRafRef.current !== null) {
      window.cancelAnimationFrame(edgeRafRef.current);
      edgeRafRef.current = null;
    }
    if (resetDwell) {
      if (edgeDwellTimerRef.current !== null) {
        window.clearTimeout(edgeDwellTimerRef.current);
        edgeDwellTimerRef.current = null;
      }
      edgeDwellReadyRef.current = false;
    }
    edgeLastTimeRef.current = null;
    edgeRemainderRef.current = 0;
  }, []);

  const syncFadeMask = useCallback(() => {
    const track = trackRef.current;
    if (!track || props.mobile) {
      setFadeMask("none");
      return;
    }
    const next = computeAnchorFadeMask(track.scrollTop, track.clientHeight, track.scrollHeight);
    setFadeMask((current) => (current === next ? current : next));
  }, [props.mobile]);

  const updatePointerSelectionAt = useCallback((clientY: number, dragging: boolean): number | null => {
    const track = trackRef.current;
    if (!track || itemsLengthRef.current <= 0) return null;
    const bounds = track.getBoundingClientRect();
    const nextIndex = anchorSlotIndexAtClientY({
      clientY,
      trackTop: bounds.top,
      trackBottom: bounds.bottom,
      scrollTop: track.scrollTop,
      itemCount: itemsLengthRef.current,
      clampToTrack: dragging,
    });
    if (nextIndex !== null) {
      setHoveredIndex((current) => (current === nextIndex ? current : nextIndex));
      if (dragRef.current && !dragRef.current.detached) {
        dragRef.current.index = nextIndex;
        if (dragRef.current.engaged) {
          setGestureIndex((current) => (current === nextIndex ? current : nextIndex));
        }
      }
      const nextItem = itemsRef.current[nextIndex];
      const hasSummary = Boolean(formatAnchorPreviewText(nextItem?.summary));
      positionDesktopPreview(asideRef.current, track, desktopPreviewRef.current, nextIndex, clientY, hasSummary);
    }
    return nextIndex;
  }, []);

  const startEdgeScrollRaf = useCallback(() => {
    if (edgeRafRef.current !== null) return;
    const step = (now: number) => {
      edgeRafRef.current = null;
      const track = trackRef.current;
      const clientY = lastPointerYRef.current;
      const drag = dragRef.current;
      const dragging = drag !== null;
      if (!track || clientY === null || drag?.detached || (!dragging && !pointerInsideRef.current)) {
        stopEdgeScroll();
        return;
      }
      const bounds = track.getBoundingClientRect();
      const velocity = computeAnchorEdgeScrollVelocity({
        clientY,
        trackTop: bounds.top,
        trackBottom: bounds.bottom,
        scrollTop: track.scrollTop,
        clientHeight: track.clientHeight,
        scrollHeight: track.scrollHeight,
        dragging,
      });
      if (velocity === 0) {
        stopEdgeScroll();
        return;
      }
      const dt = edgeLastTimeRef.current === null
        ? 1 / 60
        : Math.min(0.05, Math.max(0, (now - edgeLastTimeRef.current) / 1000));
      edgeLastTimeRef.current = now;
      edgeRemainderRef.current += velocity * dt;
      const delta = Math.trunc(edgeRemainderRef.current * 2) / 2;
      if (Math.abs(delta) >= 0.5) {
        edgeRemainderRef.current -= delta;
        const maxScroll = Math.max(0, track.scrollHeight - track.clientHeight);
        const nextTop = Math.max(0, Math.min(maxScroll, track.scrollTop + delta));
        if (Math.abs(nextTop - track.scrollTop) > 0.1) {
          track.scrollTop = nextTop;
          syncFadeMask();
          if (dragRef.current && !dragRef.current.engaged && Math.abs(nextTop - dragRef.current.startScrollTop) >= 2) {
            dragRef.current.engaged = true;
            setIsDragging(true);
          }
          updatePointerSelectionAt(clientY, dragging);
        }
      }
      edgeRafRef.current = window.requestAnimationFrame(step);
    };
    edgeLastTimeRef.current = null;
    edgeRafRef.current = window.requestAnimationFrame(step);
  }, [stopEdgeScroll, syncFadeMask, updatePointerSelectionAt]);

  const syncEdgeScroll = useCallback(() => {
    if (props.mobile) return;
    const track = trackRef.current;
    const clientY = lastPointerYRef.current;
    const drag = dragRef.current;
    const dragging = drag !== null;
    if (!track || clientY === null || drag?.detached || (!dragging && !pointerInsideRef.current)) {
      stopEdgeScroll();
      return;
    }
    const bounds = track.getBoundingClientRect();
    const velocity = computeAnchorEdgeScrollVelocity({
      clientY,
      trackTop: bounds.top,
      trackBottom: bounds.bottom,
      scrollTop: track.scrollTop,
      clientHeight: track.clientHeight,
      scrollHeight: track.scrollHeight,
      dragging,
    });
    if (velocity === 0) {
      stopEdgeScroll();
      return;
    }
    if (dragging || edgeDwellReadyRef.current) {
      if (edgeDwellTimerRef.current !== null) {
        window.clearTimeout(edgeDwellTimerRef.current);
        edgeDwellTimerRef.current = null;
      }
      edgeDwellReadyRef.current = true;
      startEdgeScrollRaf();
      return;
    }
    if (edgeDwellTimerRef.current === null) {
      edgeDwellTimerRef.current = window.setTimeout(() => {
        edgeDwellTimerRef.current = null;
        edgeDwellReadyRef.current = true;
        startEdgeScrollRaf();
      }, HOVER_EDGE_DWELL_MS);
    }
  }, [props.mobile, startEdgeScrollRaf, stopEdgeScroll]);

  const cancelDesktopDrag = useCallback((restoreScroll = false) => {
    const drag = dragRef.current;
    if (!drag) return;
    const track = trackRef.current;
    if (track?.hasPointerCapture(drag.pointerId)) {
      track.releasePointerCapture(drag.pointerId);
    }
    if (restoreScroll && track) {
      track.scrollTop = drag.startScrollTop;
      syncFadeMask();
    }
    dragRef.current = null;
    setIsDragging(false);
    setIsDragDetached(false);
    setGestureIndex(null);
    stopEdgeScroll();
  }, [stopEdgeScroll, syncFadeMask]);

  const hasMobileSummaryRef = useRef(false);

  useImperativeHandle(ref, () => ({
    getTrackElement: () => trackRef.current,
    contains: (target) => Boolean(asideRef.current?.contains(target)),
    setGestureIndex,
    setPreviewIndex,
    setPreviewPosition(position) {
      previewPositionRef.current = position;
      positionMobilePreview(mobilePreviewRef.current, position, hasMobileSummaryRef.current);
    },
  }), []);

  useEffect(() => {
    if (!props.open) {
      setGestureIndex(null);
      setPreviewIndex(null);
    }
  }, [props.open]);

  useEffect(() => () => {
    stopEdgeScroll();
  }, [stopEdgeScroll]);

  useEffect(() => {
    if (!isDragging) return;
    const onWindowKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        event.preventDefault();
        cancelDesktopDrag(true);
        pointerInsideRef.current = false;
        setHoveredIndex(null);
      }
    };
    const onWindowMouseDown = (event: MouseEvent) => {
      // Right-click while holding left-drag immediately cancels the drag.
      if (event.button === 2 && dragRef.current) {
        event.preventDefault();
        event.stopPropagation();
        suppressContextMenuUntilRef.current = Date.now() + 400;
        cancelDesktopDrag(true);
        pointerInsideRef.current = false;
        setHoveredIndex(null);
      }
    };
    const onWindowContextMenu = (event: MouseEvent) => {
      if (dragRef.current || Date.now() < suppressContextMenuUntilRef.current) {
        event.preventDefault();
        event.stopPropagation();
        suppressContextMenuUntilRef.current = 0;
      }
    };
    window.addEventListener("keydown", onWindowKeyDown, true);
    window.addEventListener("mousedown", onWindowMouseDown, true);
    window.addEventListener("contextmenu", onWindowContextMenu, true);
    return () => {
      window.removeEventListener("keydown", onWindowKeyDown, true);
      window.removeEventListener("mousedown", onWindowMouseDown, true);
      window.removeEventListener("contextmenu", onWindowContextMenu, true);
    };
  }, [isDragging, cancelDesktopDrag]);

  useEffect(() => {
    if (hoveredIndex !== null && hoveredIndex >= props.items.length) {
      setHoveredIndex(props.items.length > 0 ? props.items.length - 1 : null);
    }
    if (focusedIndex !== null && focusedIndex >= props.items.length) {
      setFocusedIndex(props.items.length > 0 ? props.items.length - 1 : null);
    }
  }, [props.items.length, hoveredIndex, focusedIndex]);

  const clampedActiveIndex = props.items.length === 0
    ? 0
    : Math.max(0, Math.min(props.activeIndex, props.items.length - 1));
  const displayedActiveIndex = gestureIndex === null
    ? clampedActiveIndex
    : Math.max(0, Math.min(gestureIndex, Math.max(0, props.items.length - 1)));

  const displayedMobilePreviewIndex = previewIndex === null || props.items.length === 0
    ? null
    : Math.max(0, Math.min(previewIndex, props.items.length - 1));
  const mobilePreview = displayedMobilePreviewIndex === null ? null : props.items[displayedMobilePreviewIndex] ?? null;
  if (mobilePreview) lastMobilePreviewRef.current = mobilePreview;
  const renderedMobilePreview = mobilePreview ?? lastMobilePreviewRef.current;
  hasMobileSummaryRef.current = Boolean(formatAnchorPreviewText(renderedMobilePreview?.summary));

  const desktopFocusIndex = !props.mobile && props.items.length > 0 && !isDragDetached
    ? (hoveredIndex ?? focusedIndex)
    : null;
  const desktopPreview = desktopFocusIndex !== null ? props.items[desktopFocusIndex] ?? null : null;
  if (desktopPreview) lastDesktopPreviewRef.current = desktopPreview;
  const renderedDesktopPreview = desktopPreview ?? lastDesktopPreviewRef.current;
  const hasDesktopSummary = Boolean(formatAnchorPreviewText(renderedDesktopPreview?.summary));

  useLayoutEffect(() => {
    positionMobilePreview(mobilePreviewRef.current, previewPositionRef.current, hasMobileSummaryRef.current);
  }, [displayedMobilePreviewIndex, mobilePreview?.label, mobilePreview?.summary]);

  useLayoutEffect(() => {
    if (props.mobile || desktopFocusIndex === null) return;
    const pointerY = hoveredIndex !== null ? lastPointerYRef.current : null;
    positionDesktopPreview(asideRef.current, trackRef.current, desktopPreviewRef.current, desktopFocusIndex, pointerY, hasDesktopSummary);
  }, [props.mobile, desktopFocusIndex, hoveredIndex, desktopPreview?.label, desktopPreview?.summary, hasDesktopSummary, props.items.length]);

  // Keep the active 1:1 tick centered within the sliding window when the user
  // scrolls the conversation, without fighting manual pointer/keyboard browsing.
  useLayoutEffect(() => {
    const track = trackRef.current;
    if (!track || props.mobile || props.items.length === 0) {
      setFadeMask("none");
      return;
    }
    if (!pointerInsideRef.current && !dragRef.current && focusedIndex === null) {
      const targetTop = computeActiveWindowScrollTop({
        activeIndex: displayedActiveIndex,
        itemCount: props.items.length,
        scrollTop: track.scrollTop,
        clientHeight: track.clientHeight,
        scrollHeight: track.scrollHeight,
      });
      if (Math.abs(track.scrollTop - targetTop) > 1) {
        track.scrollTop = targetTop;
      }
    }
    syncFadeMask();
  }, [props.mobile, props.items.length, displayedActiveIndex, focusedIndex, syncFadeMask]);

  useEffect(() => {
    const track = trackRef.current;
    if (!track || props.mobile) return;
    const observer = new ResizeObserver(() => {
      syncFadeMask();
      if (desktopFocusIndex !== null) {
        const pointerY = hoveredIndex !== null ? lastPointerYRef.current : null;
        positionDesktopPreview(asideRef.current, track, desktopPreviewRef.current, desktopFocusIndex, pointerY, hasDesktopSummary);
      }
    });
    observer.observe(track);
    return () => observer.disconnect();
  }, [props.mobile, props.items.length, desktopFocusIndex, hoveredIndex, hasDesktopSummary, syncFadeMask]);

  if (props.items.length === 0) return null;

  const desktopHeight = DESKTOP_ANCHOR_PADDING_Y * 2 + props.items.length * DESKTOP_ANCHOR_PITCH;
  const mobileHeight = Math.max(40, 16 + props.items.length * 10);
  const mobileTickHeight = props.items.length > 90 ? 1 : 1.5;
  const chapters = props.kind === "chapters";
  const emptyLabel = chapters ? "（无标题章节）" : "（无文字消息）";
  const rovingTabStop = focusedIndex ?? displayedActiveIndex;

  const focusButtonAt = (nextIndex: number) => {
    const clamped = Math.max(0, Math.min(props.items.length - 1, nextIndex));
    setFocusedIndex(clamped);
    const button = buttonRefs.current[clamped];
    button?.focus({ preventScroll: true });
    button?.scrollIntoView({ block: "nearest" });
  };

  const onKeyDown = (event: ReactKeyboardEvent<HTMLElement>) => {
    if (props.mobile || props.items.length === 0) return;
    const current = focusedIndex ?? displayedActiveIndex;
    if (event.key === "ArrowDown") {
      event.preventDefault();
      focusButtonAt(current + 1);
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      focusButtonAt(current - 1);
    } else if (event.key === "Home") {
      event.preventDefault();
      focusButtonAt(0);
    } else if (event.key === "End") {
      event.preventDefault();
      focusButtonAt(props.items.length - 1);
    } else if (event.key === "Escape") {
      cancelDesktopDrag(true);
      setHoveredIndex(null);
      setFocusedIndex(null);
    }
  };

  const onTrackPointerDown = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (props.mobile || props.items.length === 0 || !event.isPrimary) return;
    if (event.button === 2 && dragRef.current) {
      event.preventDefault();
      suppressContextMenuUntilRef.current = Date.now() + 400;
      cancelDesktopDrag(true);
      pointerInsideRef.current = false;
      setHoveredIndex(null);
      return;
    }
    if (event.button !== 0) return;
    const track = trackRef.current;
    if (!track) return;
    event.preventDefault();
    pointerInsideRef.current = true;
    lastPointerXRef.current = event.clientX;
    lastPointerYRef.current = event.clientY;
    const initialIndex = updatePointerSelectionAt(event.clientY, true) ?? displayedActiveIndex;
    dragRef.current = {
      pointerId: event.pointerId,
      startY: event.clientY,
      startScrollTop: track.scrollTop,
      engaged: false,
      detached: false,
      index: initialIndex,
    };
    setIsDragDetached(false);
    track.setPointerCapture(event.pointerId);
    syncEdgeScroll();
  };

  const onTrackPointerMove = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (props.mobile) return;
    const drag = dragRef.current;
    if (drag && drag.pointerId === event.pointerId) {
      event.preventDefault();
      lastPointerXRef.current = event.clientX;
      lastPointerYRef.current = event.clientY;
      const track = trackRef.current;
      if (!track) return;
      const bounds = track.getBoundingClientRect();

      if (!drag.engaged && (Math.abs(event.clientY - drag.startY) >= DRAG_ENGAGE_PX || event.clientX - bounds.left > 48)) {
        drag.engaged = true;
        setIsDragging(true);
      }

      const nextDetached = drag.engaged && isDesktopDragDetached({
        clientX: event.clientX,
        trackLeft: bounds.left,
        currentlyDetached: drag.detached,
      });

      if (nextDetached !== drag.detached) {
        drag.detached = nextDetached;
        setIsDragDetached(nextDetached);
        if (nextDetached) {
          stopEdgeScroll();
          track.scrollTop = drag.startScrollTop;
          syncFadeMask();
          setGestureIndex(null);
          setHoveredIndex(null);
          return;
        }
      }

      if (drag.detached) return;

      const nextIndex = updatePointerSelectionAt(event.clientY, true);
      if (drag.engaged && nextIndex !== null) {
        setGestureIndex(nextIndex);
      }
      syncEdgeScroll();
      return;
    }
    pointerInsideRef.current = true;
    lastPointerXRef.current = event.clientX;
    lastPointerYRef.current = event.clientY;
    updatePointerSelectionAt(event.clientY, false);
    syncEdgeScroll();
  };

  const finishTrackPointer = (event: ReactPointerEvent<HTMLDivElement>, cancelled: boolean) => {
    const drag = dragRef.current;
    if (!drag || drag.pointerId !== event.pointerId) return;
    const track = trackRef.current;
    if (track?.hasPointerCapture(event.pointerId)) {
      track.releasePointerCapture(event.pointerId);
    }
    const wasDetached = drag.detached;
    const finalIndex = wasDetached ? drag.index : (updatePointerSelectionAt(event.clientY, true) ?? drag.index);
    dragRef.current = null;
    setIsDragging(false);
    setIsDragDetached(false);
    setGestureIndex(null);

    const bounds = track?.getBoundingClientRect();
    const stillInside = Boolean(
      !wasDetached
      && bounds
      && event.clientX >= bounds.left
      && event.clientX <= bounds.right
      && event.clientY >= bounds.top
      && event.clientY <= bounds.bottom,
    );
    pointerInsideRef.current = stillInside;
    if (!stillInside) {
      lastPointerXRef.current = null;
      lastPointerYRef.current = null;
      setHoveredIndex(null);
      stopEdgeScroll();
    } else {
      setHoveredIndex(finalIndex);
      stopEdgeScroll();
    }

    suppressNextClickRef.current = true;
    window.requestAnimationFrame(() => { suppressNextClickRef.current = false; });

    if (!cancelled && !wasDetached) {
      props.onSelect(finalIndex);
    }
  };

  const onContextMenu = (event: ReactMouseEvent<HTMLElement>) => {
    if (dragRef.current || Date.now() < suppressContextMenuUntilRef.current) {
      event.preventDefault();
      suppressContextMenuUntilRef.current = 0;
    }
  };

  return (
    <>
      <aside
        ref={asideRef}
        id={chapters ? "pi-chapter-anchors" : "pi-message-anchors"}
        className={[
          "pi-message-anchors",
          props.mobile ? "is-mobile" : "is-desktop",
          props.open ? "is-open" : "",
          gestureIndex !== null ? "is-scrubbing" : "",
          isDragging ? "is-dragging" : "",
          isDragDetached ? "is-drag-detached" : "",
          desktopFocusIndex !== null ? "is-hovering" : "",
        ].filter(Boolean).join(" ")}
        aria-label={chapters ? "章节导航" : "消息锚点"}
        onContextMenu={onContextMenu}
        onPointerEnter={(event) => {
          if (props.mobile) return;
          pointerInsideRef.current = true;
          lastPointerXRef.current = event.clientX;
          lastPointerYRef.current = event.clientY;
        }}
        onPointerLeave={() => {
          if (props.mobile || dragRef.current) return;
          pointerInsideRef.current = false;
          lastPointerXRef.current = null;
          lastPointerYRef.current = null;
          stopEdgeScroll();
          setHoveredIndex(null);
        }}
        onKeyDown={onKeyDown}
        style={props.mobile
          ? {
              "--pi-anchor-mobile-height": `${mobileHeight}px`,
              "--pi-anchor-tick-height": `${mobileTickHeight}px`,
            } as CSSProperties
          : {
              "--pi-anchor-desktop-height": `${desktopHeight}px`,
            } as CSSProperties}
      >
        <div
          ref={trackRef}
          className={`pi-anchor-track fade-${fadeMask}`}
          aria-label={chapters ? "快速定位到章节" : "快速定位到对话"}
          onPointerDown={onTrackPointerDown}
          onPointerMove={onTrackPointerMove}
          onPointerUp={(event) => finishTrackPointer(event, false)}
          onPointerCancel={(event) => finishTrackPointer(event, true)}
          onLostPointerCapture={() => {
            if (!dragRef.current) return;
            dragRef.current = null;
            setIsDragging(false);
            setIsDragDetached(false);
            setGestureIndex(null);
            stopEdgeScroll();
          }}
          onScroll={() => {
            if (props.mobile) return;
            syncFadeMask();
            const track = trackRef.current;
            if (!track) return;
            const drag = dragRef.current;
            if (drag?.detached) return;
            const dragging = drag !== null;
            if ((pointerInsideRef.current || dragging) && lastPointerYRef.current !== null) {
              updatePointerSelectionAt(lastPointerYRef.current, dragging);
              return;
            }
            if (desktopFocusIndex !== null) {
              positionDesktopPreview(asideRef.current, track, desktopPreviewRef.current, desktopFocusIndex, null, hasDesktopSummary);
            }
          }}
        >
          {(!props.mobile || props.open) && props.items.map((item, index) => {
            const isActive = index === displayedActiveIndex;
            const isHovered = !props.mobile && index === desktopFocusIndex;
            const isNear = props.mobile
              ? gestureIndex !== null && Math.abs(index - displayedActiveIndex) === 1
              : desktopFocusIndex !== null && Math.abs(index - desktopFocusIndex) === 1;
            const labelText = formatAnchorPreviewText(item.label) || emptyLabel;
            return (
              <button
                key={item.id}
                ref={(element) => { buttonRefs.current[index] = element; }}
                type="button"
                className={[
                  isActive ? "is-active" : "",
                  isHovered ? "is-hovered" : "",
                  isNear ? "is-near" : "",
                ].filter(Boolean).join(" ")}
                data-level={chapters && item.level ? item.level : undefined}
                tabIndex={props.mobile ? -1 : index === rovingTabStop ? 0 : -1}
                aria-label={labelText}
                aria-current={isActive ? "location" : undefined}
                onFocus={() => { if (!props.mobile) setFocusedIndex(index); }}
                onBlur={() => { if (!props.mobile) setFocusedIndex((current) => (current === index ? null : current)); }}
                onClick={() => {
                  if (suppressNextClickRef.current) {
                    suppressNextClickRef.current = false;
                    return;
                  }
                  props.onSelect(index);
                }}
              >
                <span className="pi-anchor-tick" />
              </button>
            );
          })}
        </div>
        {!props.mobile && (
          <div
            ref={desktopPreviewRef}
            className={`pi-anchor-preview ${desktopPreview ? "is-visible" : ""}`}
            aria-hidden="true"
          >
            {renderedDesktopPreview && <AnchorPreviewBody item={renderedDesktopPreview} emptyLabel={emptyLabel} />}
          </div>
        )}
      </aside>
      {props.mobile && (
        <div
          ref={mobilePreviewRef}
          className={`pi-anchor-scrub-preview ${props.open && mobilePreview ? "is-visible" : ""}`}
          aria-hidden="true"
        >
          {renderedMobilePreview && <AnchorPreviewBody item={renderedMobilePreview} emptyLabel={emptyLabel} />}
        </div>
      )}
    </>
  );
}));
