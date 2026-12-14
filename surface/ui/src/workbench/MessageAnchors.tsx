import {
  forwardRef,
  memo,
  useEffect,
  useImperativeHandle,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
} from "react";

export interface MessageAnchorItem {
  id: string;
  label: string;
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

function positionPreview(element: HTMLDivElement | null, position: AnchorPreviewPosition | null): void {
  if (!element) return;
  if (!position) {
    element.style.removeProperty("--pi-anchor-scrub-top");
    return;
  }
  const halfHeight = element.getBoundingClientRect().height / 2;
  const minimumCenter = position.stageTop + halfHeight;
  const maximumCenter = Math.max(minimumCenter, position.stageBottom - halfHeight);
  const previewCenter = Math.max(minimumCenter, Math.min(maximumCenter, position.clientY));
  element.style.setProperty("--pi-anchor-scrub-top", `${previewCenter - halfHeight}px`);
}

export const MessageAnchors = memo(forwardRef<MessageAnchorsHandle, MessageAnchorsProps>(function MessageAnchors(props, ref) {
  const [gestureIndex, setGestureIndex] = useState<number | null>(null);
  const [previewIndex, setPreviewIndex] = useState<number | null>(null);
  const [expandedIndex, setExpandedIndex] = useState<number | null>(null);
  const [hoveredIndex, setHoveredIndex] = useState<number | null>(null);
  const trackRef = useRef<HTMLDivElement>(null);
  const previewRef = useRef<HTMLDivElement>(null);
  const previewPositionRef = useRef<AnchorPreviewPosition | null>(null);

  useImperativeHandle(ref, () => ({
    getTrackElement: () => trackRef.current,
    contains: (target) => Boolean(trackRef.current?.parentElement?.contains(target)),
    setGestureIndex,
    setPreviewIndex,
    setPreviewPosition(position) {
      previewPositionRef.current = position;
      positionPreview(previewRef.current, position);
    },
  }), []);
  useEffect(() => {
    if (!props.open) {
      setGestureIndex(null);
      setPreviewIndex(null);
    }
  }, [props.open]);

  const displayedActiveIndex = gestureIndex === null
    ? props.activeIndex
    : Math.max(0, Math.min(gestureIndex, props.items.length - 1));
  const displayedPreviewIndex = previewIndex === null || props.items.length === 0
    ? null
    : Math.max(0, Math.min(previewIndex, props.items.length - 1));
  const preview = displayedPreviewIndex === null ? null : props.items[displayedPreviewIndex];
  useLayoutEffect(() => {
    positionPreview(previewRef.current, previewPositionRef.current);
  }, [displayedPreviewIndex, preview?.label]);
  useLayoutEffect(() => {
    if (expandedIndex === null || !trackRef.current) return;
    trackRef.current.scrollTop = (expandedIndex + 0.5) * 36 - trackRef.current.clientHeight / 2;
  }, [expandedIndex]);
  if (props.items.length === 0) return null;
  const desktopHeight = Math.min(320, 16 + props.items.length * 18);
  const mobileHeight = Math.max(40, 16 + props.items.length * 24);
  const mobileDotSize = props.items.length > 120 ? 3 : props.items.length > 80 ? 4 : props.items.length > 60 ? 5 : 6;
  const chapters = props.kind === "chapters";
  const emptyLabel = chapters ? "（无标题章节）" : "（无文字消息）";

  return (
    <>
      <aside
        id={chapters ? "pi-chapter-anchors" : "pi-message-anchors"}
        className={`pi-message-anchors ${props.mobile ? "is-mobile" : "is-desktop"} ${props.open ? "is-open" : ""} ${gestureIndex !== null ? "is-scrubbing" : ""} ${expandedIndex !== null ? "is-expanded" : ""}`}
        aria-label={chapters ? "章节导航" : "消息锚点"}
        onPointerEnter={(event) => {
          if (props.mobile || props.items.length <= 30 || expandedIndex !== null) return;
          const bounds = event.currentTarget.getBoundingClientRect();
          const index = Math.floor((event.clientY - bounds.top - 8) / Math.max(1, bounds.height - 16) * props.items.length);
          setExpandedIndex(Math.max(0, Math.min(props.items.length - 1, index)));
        }}
        onPointerLeave={() => { setExpandedIndex(null); setHoveredIndex(null); }}
        onKeyDown={(event) => { if (event.key === "Escape") setExpandedIndex(null); }}
        style={props.mobile
          ? {
              "--pi-anchor-mobile-height": `${mobileHeight}px`,
              "--pi-anchor-size": `${mobileDotSize}px`,
            } as CSSProperties
          : { height: `min(${desktopHeight}px, calc(100% - 112px))` }}
      >
        <div ref={trackRef} className="pi-anchor-track" aria-label={chapters ? "快速定位到章节" : "快速定位到对话"}>
          {props.items.length > 1 && <span className="pi-anchor-line" />}
          {props.items.map((item, index) => (
            <button
              key={item.id}
              type="button"
              className={index === displayedActiveIndex ? "is-active" : ""}
              // Long indexes use the same proportional slots as mobile. The
              // normal desktop spacing stays intact; the track cannot overflow.
              style={!props.mobile && props.items.length > 30 && expandedIndex === null ? { minHeight: 0, flexBasis: 0 } : undefined}
              tabIndex={props.mobile ? -1 : 0}
              aria-label={`第 ${index + 1} ${chapters ? "节" : "轮"}：${item.label || emptyLabel}`}
              aria-current={index === displayedActiveIndex ? "location" : undefined}
              onPointerEnter={() => setHoveredIndex(index)}
              onFocus={() => setHoveredIndex(index)}
              onBlur={() => setHoveredIndex(null)}
              onClick={() => { props.onSelect(index); setExpandedIndex(null); }}
            >
              <span className="pi-anchor-dot" />
              {!props.mobile && (expandedIndex !== null || hoveredIndex === index) && (
                <span className="pi-anchor-preview">
                  <small>{String(index + 1).padStart(2, "0")}</small>
                  <span style={expandedIndex !== null && item.level ? { paddingLeft: (item.level - 1) * 8 } : undefined}>{item.label || emptyLabel}</span>
                </span>
              )}
            </button>
          ))}
        </div>
      </aside>
      {props.mobile && (
        <div
          ref={previewRef}
          className={`pi-anchor-scrub-preview ${props.open && preview ? "is-visible" : ""}`}
          aria-hidden="true"
        >
          <small>{preview && displayedPreviewIndex !== null ? String(displayedPreviewIndex + 1).padStart(2, "0") : ""}</small>
          <span>{preview?.label || (preview ? emptyLabel : "")}</span>
        </div>
      )}
    </>
  );
}));
