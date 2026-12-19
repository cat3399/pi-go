import { toolActivity, partitionToolBlocks, orphanToolCallBlock, inputString, recordValue, matchSegments, type ProcessGroupName } from "./tool-activity";
import { displayableAssistantBlocks, isActiveTurnBusy, isTurnResultSuperseded, resolveTurnProcessMessages, type TurnMessageItem } from "./turn-layout";
import { writeClipboardText } from "../clipboard";
import {
  createContext,
  memo,
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type KeyboardEvent as ReactKeyboardEvent,
  type MouseEvent as ReactMouseEvent,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
} from "react";
import { ArrowDown, ArrowUpRight, BookOpen, Check, ChevronRight, Copy, FilePenLine, Globe, GitFork, Info, Languages, LoaderCircle, Pencil, RotateCcw, Search, Server, SquareTerminal, X } from "lucide-react";
import type { AgentMessage, EnvironmentInfo, HistoryRun, LiveSnapshot, MessageContentBlock, TranslationSettingsView } from "../contracts";
import { environmentDisplayName } from "../environments";
import { MarkdownBody, MarkdownMediaContext } from "../content/MarkdownBody";
import { AnchoredPopover } from "../primitives/AnchoredPopover";
import { ImagePreview } from "../primitives/ImagePreview";
import { MiddleTruncate } from "../primitives/MiddleTruncate";
import { OverlayScrollbar } from "../primitives/OverlayScrollbar";
import { ENVIRONMENT_CHANGE_CUSTOM_TYPE, messageText, parseEnvironmentChangeMessage, visibleMessage } from "./message";
import { ElapsedClock, elapsedBetween } from "./elapsed-time";
import { ComposerCancelButton, ComposerInput, ComposerSendButton } from "./ComposerInput";
import { MessageAnchors, type MessageAnchorsHandle } from "./MessageAnchors";
import { TranscriptViewport } from "./TranscriptViewport";
import { captureTranscriptPosition, restoreTranscriptPosition, transcriptPositionTarget } from "./transcript-position";
import { useAnchorGestures } from "./useAnchorGestures";
import { hashThinkingText, thinkingBlockKey, useThinkingTranslation, type TranslateThinkingFn } from "./thinking-translation";

import type { SessionImageCache } from "./session-images";
import type { ApplicationDataStore, HistoryWindow, RunDetailWindow, ScrollPosition } from "./application-data";

const ImageCacheContext = createContext<SessionImageCache | null>(null);
const HistoryContext = createContext<{ data: ApplicationDataStore; sessionId: string; generation: string; onPreviewFile?(path: string): void; cwd?: string; environments?: EnvironmentInfo[] } | null>(null);
const RunningTurnContext = createContext(false);
const TurnIDContext = createContext("");
type ThinkingTranslationController = ReturnType<typeof useThinkingTranslation>;
const ThinkingTranslationContext = createContext<ThinkingTranslationController | null>(null);
const ToolCallsContext = createContext<Set<string>>(new Set());
const ToolResultEntriesContext = createContext<Map<string, string>>(new Map());
const EMPTY_TOOL_RESULTS = new Map<string, AgentMessage>();

function sameStringSet(left: Set<string>, right: Set<string>): boolean {
  if (left.size !== right.size) return false;
  for (const value of left) if (!right.has(value)) return false;
  return true;
}

function sameStringMap(left: Map<string, string>, right: Map<string, string>): boolean {
  if (left.size !== right.size) return false;
  for (const [key, value] of left) if (right.get(key) !== value) return false;
  return true;
}

function useDisclosure(kind: string, identity: string, initial: boolean): [boolean, (value: boolean | ((previous: boolean) => boolean)) => void] {
  const history = useContext(HistoryContext);
  const key = history && identity ? JSON.stringify([history.sessionId, history.generation, kind, identity]) : "";
  const [value, setValue] = useState(initial);
  const current = key ? history?.data.disclosures.get(key) ?? value : value;
  return [current, (next) => {
    const result = typeof next === "function" ? next(current) : next;
    if (key) history?.data.disclosures.set(key, result);
    setValue(result);
  }];
}

interface MessageListProps {
  imageCache: SessionImageCache;
  data: ApplicationDataStore;
  historyWindow: HistoryWindow | null;
  toolProgress: LiveSnapshot["toolsRunning"];
  onLoadHistory(direction: "older" | "newer" | "latest", aroundId?: string): Promise<void>;
  sessionId: string;
  messages: AgentMessage[];
  pendingMessages: AgentMessage[];
  entryIds: string[];
  hasStreaming: boolean;
  dataRevision?: number;
  busy: boolean;
  compacting: boolean;
  mobile: boolean;
  anchorsEnabled: boolean;
  cwd?: string;
  environments?: EnvironmentInfo[];
  onPreviewFile?(path: string): void;
  peekLocalImage?(path: string): string | null;
  resolveLocalImage?(path: string): Promise<string | null>;
  onOpenTerminal?(id: string): void;
  onFork?(entryId: string): Promise<void>;
  forkableEntryId?: string | null;
  onEdit?(entryId: string, text: string): Promise<void>;
  translationSettings?: TranslationSettingsView | null;
  onTranslateThinking?: TranslateThinkingFn;
}

function contentBlocks(message: AgentMessage): MessageContentBlock[] {
  return Array.isArray(message.content) ? message.content : [];
}

function MessageImage({ block, alt }: { block: MessageContentBlock; alt: string }) {
  const cache = useContext(ImageCacheContext)!;
  const [src, setSource] = useState(() => cache.source(block));
  const [status, setStatus] = useState<"idle" | "loading" | "loaded" | "error">(
    block.imageRef && !cache.availableSource(block) ? "idle" : "loaded",
  );
  const [preview, setPreview] = useState(false);
  const identity = JSON.stringify(block.imageRef ?? block.url ?? block.source ?? block.data);
  useEffect(() => {
    setSource(cache.source(block));
    setStatus(block.imageRef && !cache.availableSource(block) ? "idle" : "loaded");
    setPreview(false);
  }, [cache, identity]);
  if (!src && !block.imageRef) return null;
  const size = typeof block.byteSize === "number"
    ? block.byteSize >= 1024 * 1024
      ? `${(block.byteSize / (1024 * 1024)).toFixed(1)} MB`
      : `${Math.max(1, Math.round(block.byteSize / 1024))} KB`
    : "";
  return (
    <>
      <button
        className="pi-message-image-button"
        type="button"
        aria-label={status === "loaded" ? `预览${alt}` : `加载${alt}`}
        aria-busy={status === "loading"}
        onClick={() => {
          if (status === "loaded") { setPreview(true); return; }
          setStatus("loading");
          void cache.load(block).then(setSource).catch(() => setStatus("error"));
        }}
      >
        {src && (status === "loading" || status === "loaded") && (
          <img className="pi-message-image" src={src} alt={alt}
            onLoad={() => { cache.rememberLoaded(block, src); setStatus("loaded"); }} onError={() => setStatus("error")} />
        )}
        {status !== "loaded" && (
          <span className="pi-message-image-placeholder" role={status === "error" ? "alert" : "status"}>
            {status === "loading" ? "图片加载中…" : status === "error" ? "图片加载失败，点击重试" : "点击查看图片"}
            {size && ` · ${size}`}
          </span>
        )}
      </button>
      {preview && <ImagePreview src={src} alt={alt} onClose={() => setPreview(false)} />}
    </>
  );
}

function imageBlockKey(block: MessageContentBlock, index: number): string {
  return block.imageRef ? `${block.imageRef.generation}:${block.imageRef.entryId}:${block.imageRef.blockIndex}` : `inline-${index}`;
}

function toolCallID(block: MessageContentBlock): string {
  if (typeof block.toolCallId === "string") return block.toolCallId;
  return typeof block.id === "string" ? block.id : "";
}

function resultText(message: AgentMessage | undefined): string {
  if (!message) return "";
  return messageText(message);
}

type FileChangeKind = "context" | "added" | "removed" | "separator";

interface FileChangeLine {
  kind: FileChangeKind;
  oldLine?: number;
  newLine?: number;
  text: string;
}

function fileName(path: string): string {
  const normalized = path.replace(/\\/g, "/").replace(/\/$/, "");
  return normalized.split("/").pop() || path || "文件";
}

function contentLines(value: string): string[] {
  if (!value) return [];
  const lines = value.replace(/\r\n/g, "\n").split("\n");
  if (lines.at(-1) === "") lines.pop();
  return lines;
}

function parseUnifiedPatch(patch: string): FileChangeLine[] {
  const rows: FileChangeLine[] = [];
  let oldLine = 0;
  let newLine = 0;
  let inHunk = false;
  let hunkCount = 0;

  for (const line of patch.replace(/\r\n/g, "\n").split("\n")) {
    const hunk = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(line);
    if (hunk) {
      oldLine = Number(hunk[1]);
      newLine = Number(hunk[2]);
      if (hunkCount > 0) rows.push({ kind: "separator", text: "…" });
      hunkCount += 1;
      inHunk = true;
      continue;
    }
    if (!inHunk || line === "\\ No newline at end of file" || line.length === 0) continue;
    const marker = line[0];
    const text = line.slice(1);
    if (marker === "+") {
      rows.push({ kind: "added", newLine, text });
      newLine += 1;
    } else if (marker === "-") {
      rows.push({ kind: "removed", oldLine, text });
      oldLine += 1;
    } else if (marker === " ") {
      rows.push({ kind: "context", oldLine, newLine, text });
      oldLine += 1;
      newLine += 1;
    }
  }
  return rows;
}

function parseDisplayDiff(diff: string): FileChangeLine[] {
  const rows: FileChangeLine[] = [];
  for (const line of diff.replace(/\r\n/g, "\n").split("\n")) {
    if (/^\s*\.\.\.\s*$/.test(line)) {
      rows.push({ kind: "separator", text: "…" });
      continue;
    }
    const match = /^([ +\-])(\d+)\s?(.*)$/.exec(line);
    if (!match) continue;
    const lineNumber = Number(match[2]);
    const text = match[3] ?? "";
    if (match[1] === "+") rows.push({ kind: "added", newLine: lineNumber, text });
    else if (match[1] === "-") rows.push({ kind: "removed", oldLine: lineNumber, text });
    else rows.push({ kind: "context", oldLine: lineNumber, newLine: lineNumber, text });
  }
  return rows;
}

function editFallbackLines(input: Record<string, unknown>): FileChangeLine[] {
  const edits = Array.isArray(input.edits) ? input.edits : [];
  const rows: FileChangeLine[] = [];
  edits.forEach((value, index) => {
    const edit = recordValue(value);
    if (!edit) return;
    if (rows.length > 0) rows.push({ kind: "separator", text: "…" });
    contentLines(inputString(edit, "oldText")).forEach((text) => rows.push({ kind: "removed", text }));
    contentLines(inputString(edit, "newText")).forEach((text) => rows.push({ kind: "added", text }));
  });
  return rows;
}

function fileChangeLines(name: string, input: Record<string, unknown>, details: Record<string, unknown>): FileChangeLine[] {
  if (name === "write") {
    return contentLines(inputString(input, "content")).map((text, index) => ({
      kind: "added",
      newLine: index + 1,
      text,
    }));
  }
  const patch = details && typeof details.patch === "string" ? details.patch : "";
  const parsed = patch ? parseUnifiedPatch(patch) : [];
  if (parsed.length > 0) return parsed;
  const diff = details && typeof details.diff === "string" ? details.diff : "";
  const displayRows = diff ? parseDisplayDiff(diff) : [];
  return displayRows.length > 0 ? displayRows : editFallbackLines(input);
}

function fileChangeCopyValue(name: string, input: Record<string, unknown>, details: Record<string, unknown>): string {
  if (name === "write") return inputString(input, "content");
  if (details && typeof details.patch === "string" && details.patch) return details.patch;
  if (details && typeof details.diff === "string" && details.diff) return details.diff;
  return (Array.isArray(input.edits) ? input.edits : []).flatMap((value) => {
    const edit = recordValue(value);
    if (!edit) return [];
    return [inputString(edit, "oldText"), inputString(edit, "newText")].filter(Boolean);
  }).join("\n");
}

function ToolFileLink({ path }: { path: string }) {
  const history = useContext(HistoryContext);
  const absolute = /^(?:[a-z]:[\\/]|[\\/])/i.test(path) ? path : history?.cwd ? history.cwd + "/" + path : "";
  const label = fileName(path);
  if (!history?.onPreviewFile || !path || !absolute) return <MiddleTruncate text={label} />;
  return <button type="button" className="pi-tool-file-link" title={absolute}
    aria-label={`预览 ${label}`} onClick={() => history.onPreviewFile?.(absolute)}>
    <MiddleTruncate text={label} /> <ArrowUpRight size={13} />
  </button>;
}

function FileChangeCard({
  rows, details,
  name,
  input,
  result,
  streaming,
}: {
  rows: FileChangeLine[];
  details: Record<string, unknown>;
  name: string;
  input: Record<string, unknown>;
  result?: AgentMessage;
  streaming: boolean;
}) {
  const [copied, setCopied] = useState(false);
  const viewportRef = useRef<HTMLDivElement>(null);
  const path = inputString(input, "path");
  const copyValue = fileChangeCopyValue(name, input, details);
  const failed = result?.isError === true;
  const complete = Boolean(result && !result.partial);
  const running = streaming || result?.partial === true;

  const copy = async () => {
    await writeClipboardText(copyValue);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1500);
  };

  return (
    <section className={`pi-file-change ${failed ? "is-error" : running && !complete ? "is-running" : ""}`}>
      <header className="pi-file-change-header">
        <span className="pi-file-change-name" title={path}><ToolFileLink path={path} /></span>
        {(failed || !complete) && (
          <span className="pi-file-change-status">
            {running && !complete ? (name === "write" ? "写入中" : "修改中") : failed ? "失败" : "等待"}
          </span>
        )}
        <button
          type="button"
          className="pi-file-change-copy"
          aria-label={copied ? "变更已复制" : "复制变更"}
          title={copied ? "已复制" : "复制变更"}
          disabled={!copyValue}
          onClick={() => void copy()}
        >
          {copied ? <Check size={14} /> : <Copy size={14} />}
        </button>
      </header>
      <div className="pi-file-change-scroll pi-overlay-scroll-host">
        <div ref={viewportRef} className="pi-file-change-lines pi-overlay-scroll-viewport">
          {rows.length > 0 ? rows.map((line, index) => line.kind === "separator" ? (
            <div className="pi-file-change-separator" key={`separator-${index}`}>{line.text}</div>
          ) : (
            <div className={`pi-file-change-line is-${line.kind}`} key={`${line.kind}-${index}`}>
              <span className="pi-file-change-number">{line.kind === "removed" ? line.oldLine : line.newLine}</span>
              <span className="pi-file-change-marker">{line.kind === "added" ? "+" : line.kind === "removed" ? "−" : ""}</span>
              <code>{line.text || " "}</code>
            </div>
          )) : (
            <div className="pi-file-change-empty">{failed ? "文件变更失败" : "没有文本行变更"}</div>
          )}
        </div>
        <OverlayScrollbar viewportRef={viewportRef} />
      </div>
    </section>
  );
}

const groupIcons = { bash: SquareTerminal, edit: FilePenLine, read: BookOpen, search: Search, web: Globe };

function ToolDataSection(props: {
  entryId?: string;
  kind: "input" | "output";
  value: string;
  children: ReactNode;
}) {
  const [copied, setCopied] = useState(false);
  const viewportRef = useRef<HTMLDivElement>(null);
  const label = props.kind === "input" ? "输入" : "输出";

  const copy = async () => {
    await writeClipboardText(props.value);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1500);
  };

  return (
    <div className={`pi-tool-section pi-overlay-scroll-host is-${props.kind}`} data-entry-id={props.entryId}>
      <div ref={viewportRef} className="pi-tool-section-content pi-overlay-scroll-viewport">{props.children}</div>
      <button
        className="pi-tool-section-copy"
        type="button"
        aria-label={copied ? `${label}已复制` : `复制${label}`}
        onClick={() => void copy()}
      >
        {copied ? <Check size={13} /> : <Copy size={13} />}
      </button>
      <OverlayScrollbar viewportRef={viewportRef} />
    </div>
  );
}

// The same result section handles inline and on-demand text. No agent or
// file identity is selected by the view.
function useToolOutput(entryId: string | undefined, needed: boolean) {
  const history = useContext(HistoryContext);
  const running = useContext(RunningTurnContext);
  const [extra, setExtra] = useState<{ id: string; text: string } | null>(null);
  const data = history?.data, sessionId = history?.sessionId, generation = history?.generation;
  useEffect(() => {
    if (!needed || running || !entryId || !data || !sessionId || !generation || extra?.id === entryId) return;
    let current = true;
    void data.read(sessionId, "tool-output", { entryId, generation }, true).then(
      ({ data: value }) => { if (current && value.text) setExtra({ id: entryId, text: value.text }); },
      () => {}, // Unavailable supplementary data leaves the original result intact.
    );
    return () => { current = false; };
  }, [needed, running, entryId, data, sessionId, generation, extra?.id]);
  return extra && extra.id === entryId ? extra.text : "";
}

const ToolCall = memo(function ToolCall({
  block,
  result,
  streaming,
  onOpenTerminal,
}: {
  onOpenTerminal?(id: string): void;
  block: MessageContentBlock;
  result?: AgentMessage;
  streaming: boolean;
}) {
  const resultEntryId = useContext(ToolResultEntriesContext).get(toolCallID(block));
  const [expanded, setExpanded] = useDisclosure("tool", toolCallID(block), false);
  const presentation = useMemo(() => toolActivity(block, result), [block, result]);
  const { input, command, terminalId, query } = presentation;
  const inline = resultText(result);
  const extra = useToolOutput(resultEntryId, expanded && presentation.deferredOutput && !inline);
  const output = inline || extra;
  const failed = result?.isError === true;
  const complete = Boolean(result && !result.partial);
  const running = streaming || result?.partial === true;
  const Icon = presentation.group ? groupIcons[presentation.group] : SquareTerminal;
  const canOpenTerminal = Boolean(terminalId && onOpenTerminal);
  const inputCopyValue = command || JSON.stringify(input, null, 2);
  const change = useMemo(() => {
    if (!presentation.changes.length) return null;
    let additions = 0, removals = 0;
    const files = presentation.changes.map((file) => {
      const rows = fileChangeLines(file.name, file.input, file.details);
      for (const line of rows) {
        if (line.kind === "added") additions++;
        else if (line.kind === "removed") removals++;
      }
      return { ...file, rows };
    });
    return { files, additions, removals };
  }, [presentation]);
  const hasFileChange = Boolean(change);

  return (
    <div className={`pi-tool ${failed ? "is-error" : running && !complete ? "is-running" : ""} ${expanded ? "is-open" : ""}`} data-entry-id={!output || hasFileChange && !failed ? resultEntryId : undefined}>
      <div className="pi-tool-heading">
        <button className="pi-tool-summary" type="button" aria-expanded={canOpenTerminal ? undefined : expanded} title={canOpenTerminal ? "打开终端" : undefined} onClick={() => canOpenTerminal ? onOpenTerminal?.(terminalId) : setExpanded((value) => !value)}>
          <Icon size={15} />
          <span>{presentation.status === "background" ? "后台运行" : presentation.status === "interrupted" ? "调用中断" : presentation.status === "cancelled" ? "已取消" : failed ? "调用失败" : presentation.verb}</span>
          {presentation.target && (
            <code title={presentation.target}>
              {!command && (presentation.path || presentation.file)
                ? <MiddleTruncate text={presentation.target} />
                : presentation.target}
            </code>
          )}
          {presentation.matches !== null && <span>{presentation.matches} 项匹配</span>}
          {presentation.exitCode !== null && <span>退出码 {presentation.exitCode}</span>}
          {change && !failed && (
            <span className="pi-file-change-stats" aria-label={`${change.additions} 行新增，${change.removals} 行删除`}>
              <span className="is-added">+{change.additions}</span>
              <span className="is-removed">-{change.removals}</span>
            </span>
          )}
          {canOpenTerminal ? <ArrowUpRight size={14} /> : <ChevronRight className="pi-disclosure" size={14} />}
        </button>
        {canOpenTerminal && <button className="pi-icon-button pi-terminal-details" type="button" aria-label="终端调用详情" aria-expanded={expanded} onClick={() => setExpanded((value) => !value)}><ChevronRight className="pi-disclosure" size={14} /></button>}
      </div>
      {expanded && (
        <div className={`pi-tool-body ${hasFileChange ? "is-file-change" : ""}`}>
          {change ? (
            change.files.map((file, index) => (
              <FileChangeCard key={index} {...file} result={result} streaming={streaming} />
            ))
          ) : (
            <>
              <div className="pi-tool-card-header">
                <span>{presentation.card}</span>
                {presentation.file && <ToolFileLink path={presentation.file} />}
                {command && presentation.path && <code>{presentation.path}</code>}
                {(failed || !complete || presentation.status === "background") && (
                  <span className="pi-tool-card-status">
                    {running && !complete ? (presentation.background ? "后台运行中" : "运行中") : failed ? "失败" : presentation.status === "background" ? "后台运行" : "等待"}
                  </span>
                )}
              </div>
              <ToolDataSection kind="input" value={inputCopyValue}>
                <pre className="pi-tool-input">{command ? `$ ${command}` : inputCopyValue}</pre>
              </ToolDataSection>
            </>
          )}
          {output && (!hasFileChange || failed) && (
            <ToolDataSection kind="output" value={output} entryId={resultEntryId}>
              {presentation.markdownOutput ? <MarkdownBody loadImages={false}>{output}</MarkdownBody> : (
                <pre className="pi-tool-output">{matchSegments(output, query).map((part, index) => (
                  <span key={index}>{index > 0 && <mark>{query}</mark>}{part}</span>
                ))}</pre>
              )}
              {presentation.truncated && <small>结果已截断</small>}
            </ToolDataSection>
          )}
          {result && contentBlocks(result).map((image, index) => image.type === "image" ? (
            <MessageImage key={imageBlockKey(image, index)} block={image} alt={`工具结果图片 ${index + 1}`} />
          ) : null)}
        </div>
      )}
    </div>
  );
});

const ProcessGroup = memo(function ProcessGroup(props: {
  kind: ProcessGroupName;
  blocks: MessageContentBlock[];
  toolResults: Map<string, AgentMessage>;
  streaming: boolean;
}) {
  const history = useContext(HistoryContext);
  const resultEntries = useContext(ToolResultEntriesContext);
  const focus = history?.data.focusedEntry(history.sessionId);
  const retainedEntry = history?.data.scroll.get(JSON.stringify([history.sessionId, history.generation]))?.entryId;
  const [expanded, setExpanded] = useDisclosure("process", props.blocks.map(toolCallID).join(":"), true);
  const containsFocus = props.blocks.some((block) => {
    const entry = resultEntries.get(toolCallID(block));
    return Boolean(entry && (entry === focus?.entryId || entry === retainedEntry));
  });
  useLayoutEffect(() => {
    if (containsFocus) setExpanded(true);
  }, [focus?.serial, containsFocus]);
  const complete = props.blocks.every((block) => { const result = props.toolResults.get(toolCallID(block)); return Boolean(result && !result.partial); });
  const failed = props.blocks.some((block) => props.toolResults.get(toolCallID(block))?.isError === true);
  const labels = {
    bash: complete ? "运行了命令" : "正在运行命令",
    web: complete ? "已检索网页" : "正在检索网页",
    edit: complete ? "已编辑文件" : "正在编辑文件",
    read: complete ? "已读取文件" : "正在读取文件",
    search: complete ? "已搜索文件" : "正在搜索文件",
  };
  const Icon = groupIcons[props.kind];

  return (
    <div className={`pi-process-group ${failed ? "is-error" : ""} ${expanded ? "is-open" : ""}`}>
      <button className="pi-process-summary" type="button" aria-expanded={expanded} onClick={() => setExpanded((value) => !value)}>
        <Icon size={15} />
        <span>{labels[props.kind]}</span>
        <ChevronRight className="pi-disclosure" size={14} />
      </button>
      {expanded && (
        <div className="pi-process-steps">
          {props.blocks.map((block, index) => {
            const id = toolCallID(block);
            return (
              <ToolCall
                key={id || index}
                block={block}
                result={props.toolResults.get(id)}
                streaming={props.streaming}
              />
            );
          })}
        </div>
      )}
    </div>
  );
});

function ThinkingTranslationMenu({ controller }: { controller: ThinkingTranslationController }) {
  const menu = controller.menu;
  const anchorRef = useRef<HTMLElement | null>(null);
  const surfaceRef = useRef<HTMLDivElement>(null);
  anchorRef.current = menu?.anchor ?? null;

  useEffect(() => {
    if (!menu) return;
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target instanceof Node ? event.target : null;
      if (target && surfaceRef.current?.contains(target)) return;
      controller.setMenu(null);
    };
    document.addEventListener("pointerdown", onPointerDown, true);
    return () => document.removeEventListener("pointerdown", onPointerDown, true);
  }, [controller, menu]);

  if (!menu) return null;
  const textHash = hashThinkingText(menu.text);
  const translated = controller.getTranslatedText(menu.blockKey, textHash) !== null;
  const pending = controller.pendingKeys.has(menu.blockKey);
  const turnActive = controller.activeTurns.has(menu.turnId);

  const runAction = (action: "block" | "turn") => {
    controller.setMenu(null);
    if (action === "block") {
      if (pending) controller.cancelBlock(menu.blockKey);
      else if (translated) controller.restoreBlock(menu.turnId, menu.blockKey);
      else controller.translateBlock(menu.turnId, menu.blockKey, menu.text);
      return;
    }
    if (turnActive) controller.restoreTurn(menu.turnId);
    else controller.translateTurn(menu.turnId);
  };

  const onKeyDown = (event: ReactKeyboardEvent<HTMLDivElement>) => {
    if (event.key === "Escape" || event.key === "Tab") {
      if (event.key === "Escape") event.preventDefault();
      event.stopPropagation();
      controller.setMenu(null);
      return;
    }
    if (!["ArrowDown", "ArrowUp", "ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
    event.preventDefault();
    const items = Array.from(surfaceRef.current?.querySelectorAll<HTMLButtonElement>("[role=menuitem]") ?? []);
    if (items.length === 0) return;
    const current = items.indexOf(document.activeElement as HTMLButtonElement);
    const delta = event.key === "ArrowUp" || event.key === "ArrowLeft" ? -1 : 1;
    const next = event.key === "Home" ? 0 : event.key === "End" ? items.length - 1 : (current + delta + items.length) % items.length;
    items[next]?.focus();
  };

  return (
    <AnchoredPopover
      ref={surfaceRef}
      anchorRef={anchorRef}
      anchorPoint={menu.point}
      open
      onDismiss={() => controller.setMenu(null)}
      align="center"
      placement="above"
      gap={10}
      className="pi-context-menu pi-thinking-translate-menu"
      role="menu"
      aria-label="思考翻译操作"
      onKeyDown={onKeyDown}
      onContextMenu={(event) => event.preventDefault()}
    >
      <button type="button" role="menuitem" data-translate-action="block" onClick={() => runAction("block")}>
        {pending ? <X size={15} /> : translated ? <RotateCcw size={15} /> : <Languages size={15} />}
        <span>{pending ? "取消本段翻译" : translated ? "显示原文" : "仅翻译本段"}</span>
      </button>
      <button type="button" role="menuitem" data-translate-action="turn" onClick={() => runAction("turn")}>
        {turnActive ? <RotateCcw size={15} /> : <Languages size={15} />}
        <span>{turnActive ? "整轮显示原文" : "翻译整轮"}</span>
      </button>
    </AnchoredPopover>
  );
}

const ThinkingBlock = memo(function ThinkingBlock({ block, streaming, identity }: { block: MessageContentBlock; streaming: boolean; identity: string }) {
  const [expanded, setExpanded] = useDisclosure("thinking", identity, false);
  const turnId = useContext(TurnIDContext);
  const translation = useContext(ThinkingTranslationContext);
  const rootRef = useRef<HTMLDivElement>(null);
  const cancelGestureRef = useRef<(() => void) | null>(null);
  const suppressClickUntilRef = useRef(0);

  const value = typeof block.thinking === "string" ? block.thinking.trim() : "";
  const textHash = useMemo(() => (value ? hashThinkingText(value) : ""), [value]);
  const blockKey = useMemo(
    () => (value ? thinkingBlockKey(identity || turnId, textHash) : ""),
    [identity, textHash, turnId, value],
  );
  const translatable = Boolean(translation?.enabled && !streaming && value);

  useEffect(() => {
    if (!translation?.enabled || !value || !rootRef.current) return;
    return translation.registerBlock({
      node: rootRef.current,
      blockKey,
      turnId,
      text: value,
      textHash,
      streaming,
    });
  }, [blockKey, streaming, textHash, translation, turnId, value]);

  useEffect(() => () => cancelGestureRef.current?.(), []);

  if (!value) return null;
  const [summary, ...remainder] = value.split("\n");
  const body = remainder.join("\n").trim();
  const translatedText = translation ? translation.getTranslatedText(blockKey, textHash) : null;
  const pending = Boolean(translation?.pendingKeys.has(blockKey));

  let displaySummary = summary;
  let displayBody = body;
  if (translatedText !== null) {
    const [tSummary, ...tRemainder] = translatedText.split("\n");
    displaySummary = tSummary || translatedText;
    displayBody = body ? (tRemainder.join("\n").trim() || translatedText) : "";
  }

  const openMenuAt = (point?: { x: number; y: number }) => {
    if (!translation || !translatable) return;
    translation.setMenu({
      blockKey,
      turnId,
      text: value,
      point,
      anchor: rootRef.current,
    });
  };

  const onPointerDown = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (!translatable || event.pointerType === "mouse" || !event.isPrimary || event.button !== 0) return;
    cancelGestureRef.current?.();
    suppressClickUntilRef.current = 0;
    const { pointerId, clientX: startX, clientY: startY } = event;
    let opened = false;
    let highlighted: HTMLButtonElement | null = null;

    const clearHighlight = () => {
      highlighted?.classList.remove("is-active");
      highlighted = null;
    };
    const itemAt = (x: number, y: number): HTMLButtonElement | null => {
      const candidate = document.elementFromPoint(x, y)?.closest<HTMLButtonElement>(".pi-thinking-translate-menu [data-translate-action]");
      return candidate && !candidate.disabled ? candidate : null;
    };
    const cleanup = () => {
      window.clearTimeout(timer);
      document.removeEventListener("pointermove", onMove);
      document.removeEventListener("pointerup", onUp);
      document.removeEventListener("pointercancel", onCancel);
      document.removeEventListener("pointerdown", onExtraPointer, true);
      document.removeEventListener("touchmove", onTouchMove);
      window.removeEventListener("scroll", onScroll, true);
      window.removeEventListener("blur", onCancel);
      clearHighlight();
      cancelGestureRef.current = null;
      if (opened) suppressClickUntilRef.current = performance.now() + 700;
    };
    const onCancel = () => {
      const wasOpen = opened;
      cleanup();
      if (wasOpen) translation?.setMenu(null);
    };
    const onScroll = () => {
      if (!opened) cleanup();
    };
    const onMove = (next: globalThis.PointerEvent) => {
      if (next.pointerId !== pointerId) return;
      if (!opened) {
        if (Math.hypot(next.clientX - startX, next.clientY - startY) > 10) cleanup();
        return;
      }
      next.preventDefault();
      const target = itemAt(next.clientX, next.clientY);
      if (target !== highlighted) {
        clearHighlight();
        highlighted = target;
        highlighted?.classList.add("is-active");
      }
    };
    const onUp = (next: globalThis.PointerEvent) => {
      if (next.pointerId !== pointerId) return;
      const target = opened ? itemAt(next.clientX, next.clientY) : null;
      cleanup();
      if (!opened) return;
      next.preventDefault();
      // Drag-release runs the hovered item immediately; lifting in place keeps
      // the two-button popover open so the user can tap either action.
      if (target) target.click();
    };
    const onExtraPointer = (next: globalThis.PointerEvent) => {
      if (next.pointerId !== pointerId) onCancel();
    };
    const onTouchMove = (next: TouchEvent) => {
      if (opened && next.cancelable) next.preventDefault();
    };
    const timer = window.setTimeout(() => {
      opened = true;
      suppressClickUntilRef.current = Number.POSITIVE_INFINITY;
      if (typeof navigator !== "undefined" && typeof navigator.vibrate === "function") {
        navigator.vibrate(10);
      }
      openMenuAt({ x: startX, y: startY });
    }, 360);

    cancelGestureRef.current = cleanup;
    document.addEventListener("pointermove", onMove, { passive: false });
    document.addEventListener("pointerup", onUp);
    document.addEventListener("pointercancel", onCancel);
    document.addEventListener("pointerdown", onExtraPointer, true);
    document.addEventListener("touchmove", onTouchMove, { passive: false });
    window.addEventListener("scroll", onScroll, true);
    window.addEventListener("blur", onCancel);
  };

  const onContextMenu = (event: ReactMouseEvent<HTMLDivElement>) => {
    if (!translatable) return;
    event.preventDefault();
    event.stopPropagation();
    if (performance.now() < suppressClickUntilRef.current) return;
    openMenuAt({ x: event.clientX, y: event.clientY });
  };

  const onKeyDown = (event: ReactKeyboardEvent<HTMLDivElement>) => {
    if (!translatable) return;
    if (event.key !== "ContextMenu" && !(event.shiftKey && event.key === "F10")) return;
    event.preventDefault();
    event.stopPropagation();
    openMenuAt(undefined);
  };

  const onClickCapture = (event: ReactMouseEvent<HTMLDivElement>) => {
    if (event.detail === 0 || performance.now() >= suppressClickUntilRef.current) return;
    event.preventDefault();
    event.stopPropagation();
  };

  const gestureProps = translatable
    ? { onPointerDown, onContextMenu, onKeyDown, onClickCapture, "data-thinking-translatable": "true" as const }
    : {};
  const stateClasses = `${translatable ? "is-translatable" : ""} ${pending ? "is-translating" : ""}`.trim();

  if (streaming || !body) {
    return (
      <div
        ref={rootRef}
        className={`pi-thinking-line ${stateClasses}`.trim()}
        data-thinking-translated={translatedText !== null ? "true" : undefined}
        {...gestureProps}
      >
        {displaySummary}
      </div>
    );
  }
  return (
    <div
      ref={rootRef}
      className={`pi-thinking ${expanded ? "is-open" : ""} ${stateClasses}`.trim()}
      data-thinking-translated={translatedText !== null ? "true" : undefined}
      {...gestureProps}
    >
      <button
        className="pi-thinking-summary"
        type="button"
        aria-expanded={expanded}
        onClick={() => setExpanded((current) => !current)}
      >
        <span>{displaySummary}</span>
        <ChevronRight className="pi-disclosure" size={14} />
      </button>
      {expanded && <MarkdownBody>{displayBody}</MarkdownBody>}
    </div>
  );
});

const Message = memo(function Message({
  message,
  streaming = false,
  toolResults,
  entryId,
  onFork,
  forkableEntryId,
  onOpenTerminal,
  editing = false,
  editAvailable = false,
  editEnabled = false,
  onEditStart,
  onEditCancel,
  onEdit,
  process = false,
}: {
  message: AgentMessage;
  streaming?: boolean;
  toolResults: Map<string, AgentMessage>;
  entryId?: string;
  onOpenTerminal?(id: string): void;
  onFork?(entryId: string): Promise<void>;
  forkableEntryId?: string | null;
  editing?: boolean;
  editAvailable?: boolean;
  editEnabled?: boolean;
  onEditStart?(entryId: string): void;
  onEditCancel?(): void;
  onEdit?(entryId: string, text: string): Promise<void>;
  process?: boolean;
}) {
  const history = useContext(HistoryContext);
  const linkedToolCalls = useContext(ToolCallsContext);
  const [copied, setCopied] = useState(false);
  const [userActionsVisible, setUserActionsVisible] = useState(false);
  const [draft, setDraft] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const actionsHideTimerRef = useRef<number | null>(null);
  const copiedTimerRef = useRef<number | null>(null);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const blocks = contentBlocks(message);
  const text = messageText(message);
  const draftKey = history && entryId ? history.data.draftKey(history.sessionId, history.generation, entryId) : "";

  useEffect(() => () => {
    if (actionsHideTimerRef.current !== null) window.clearTimeout(actionsHideTimerRef.current);
    if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current);
  }, []);

  useEffect(() => {
    if (
      history
      && message.role === "toolResult"
      && typeof message.toolCallId === "string"
      && !linkedToolCalls.has(message.toolCallId)
      && recordValue(message.details)?.background !== true
    ) {
      // An orphan result is visible at a page boundary. When its call arrives
      // on the preceding page, retain that output inside the associated card.
      history.data.disclosures.set(JSON.stringify([history.sessionId, history.generation, "tool", message.toolCallId]), true);
    }
  }, [history, message.role, message.toolCallId, linkedToolCalls, message.details]);

  useEffect(() => {
    if (!editing) return;
    const value = draftKey ? history?.data.drafts.get(draftKey)?.text ?? text : text;
    setDraft(value);
    setSubmitting(false);
    requestAnimationFrame(() => {
      const textarea = textareaRef.current;
      if (!textarea) return;
      textarea.focus({ preventScroll: true });
      textarea.setSelectionRange(value.length, value.length);
      textarea.style.height = "auto";
      textarea.style.height = `${Math.min(Math.max(textarea.scrollHeight, 76), 180)}px`;
    });
  }, [editing, text, draftKey, history?.data]);

  useEffect(() => {
    if (!editing) return;
    const textarea = textareaRef.current;
    if (!textarea) return;
    textarea.style.height = "auto";
    textarea.style.height = `${Math.min(Math.max(textarea.scrollHeight, 76), 180)}px`;
  }, [draft, editing]);

  if (message.role === "toolResult") {
    if (linkedToolCalls.has(String(message.toolCallId ?? ""))) return null;
    const syntheticCall = orphanToolCallBlock(message);
    if (syntheticCall) {
      return (
        <article className="pi-message pi-message-assistant is-process" data-entry-id={entryId} data-message-part="process">
          <ToolCall block={syntheticCall} result={message} streaming={false} onOpenTerminal={onOpenTerminal} />
        </article>
      );
    }
    const output = resultText(message);
    return <article className="pi-message" data-entry-id={entryId}>
      {output && <ToolDataSection kind="output" value={output}><pre className="pi-tool-output">{output}</pre></ToolDataSection>}
      {blocks.map((image, index) => image.type === "image" ? <MessageImage key={imageBlockKey(image, index)} block={image} alt={`工具结果图片 ${index + 1}`} /> : null)}
    </article>;
  }
  if (!visibleMessage(message)) return null;
  if (message.role === "custom" && message.customType === ENVIRONMENT_CHANGE_CUSTOM_TYPE) {
    return <EnvironmentChangeRecord message={message} entryId={entryId} />;
  }
  if (message.role === "custom" && (message.customType === "compaction" || message.customType === "pi-go.context-reminder.v1")) {
    return <ContextRecord message={message} entryId={entryId} />;
  }
  const role = message.role === "user"
    ? "user"
    : message.role === "custom"
      ? "custom"
      : message.role === "bashExecution"
        ? "bash"
        : "assistant";
  const renderedBlocks: ReactNode[] = [];
  for (const item of partitionToolBlocks(blocks, (candidate) => toolResults.get(toolCallID(candidate)))) {
    if (item.kind === "group") {
      renderedBlocks.push(
        <ProcessGroup
          key={`process-${item.startIndex}-${item.group}`}
          kind={item.group}
          blocks={item.blocks}
          toolResults={toolResults}
          streaming={streaming}
        />,
      );
      continue;
    }
    const { block, index } = item;
    if (block.type === "text" && typeof block.text === "string" && block.text && !(message.role === "user" && editing)) {
      renderedBlocks.push(<MarkdownBody key={index} isStreaming={streaming}>{block.text}</MarkdownBody>);
    } else if (block.type === "thinking" && block.thinking) {
      renderedBlocks.push(<ThinkingBlock key={index} block={block} streaming={streaming} identity={entryId ? `${entryId}:${index}` : ""} />);
    } else if (block.type === "toolCall") {
      const id = toolCallID(block);
      renderedBlocks.push(
        <ToolCall key={id || index} block={block} result={toolResults.get(id)} streaming={streaming} onOpenTerminal={onOpenTerminal} />,
      );
    } else if (block.type === "image") {
      renderedBlocks.push(<MessageImage key={imageBlockKey(block, index)} block={block} alt={`消息图片 ${index + 1}`} />);
    }
  }

  const copy = async () => {
    if (!text) return;
    await writeClipboardText(text);
    setCopied(true);
    if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current);
    copiedTimerRef.current = window.setTimeout(() => {
      copiedTimerRef.current = null;
      setCopied(false);
    }, 1500);
  };

  const clearActionsHideTimer = () => {
    if (actionsHideTimerRef.current === null) return;
    window.clearTimeout(actionsHideTimerRef.current);
    actionsHideTimerRef.current = null;
  };

  const showUserActions = () => {
    clearActionsHideTimer();
    setUserActionsVisible(true);
  };

  const hideUserActionsAfter = (delay: number) => {
    clearActionsHideTimer();
    actionsHideTimerRef.current = window.setTimeout(() => {
      actionsHideTimerRef.current = null;
      setUserActionsVisible(false);
    }, delay);
  };

  const userCopyAvailable = message.role === "user" && !streaming && Boolean(text);
  const userEditAvailable = message.role === "user" && !streaming && editAvailable && Boolean(entryId && onEditStart);
  const userActionsAvailable = !editing && (userCopyAvailable || userEditAvailable);
  const hasImages = blocks.some((block) => block.type === "image");
  const canSubmitEdit = editEnabled && !submitting && (draft.trim().length > 0 || hasImages);

  const cancelEdit = () => {
    if (submitting) return;
    setDraft(text);
    onEditCancel?.();
  };

  const submitEdit = async () => {
    if (!entryId || !onEdit || !canSubmitEdit) return;
    setSubmitting(true);
    try {
      await onEdit(entryId, draft);
    } catch {
      // The controller owns error presentation. Keep the draft in place.
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <>
      <article
        data-entry-id={entryId}
        data-message-part={process ? "process" : "message"}
        className={`pi-message pi-message-${role} ${streaming ? "is-streaming" : ""} ${process ? "is-process" : ""} ${userActionsVisible ? "is-actions-visible" : ""} ${editing ? "is-editing" : ""}`}
        onPointerEnter={(event) => {
          if (userActionsAvailable && event.pointerType === "mouse") showUserActions();
        }}
        onPointerLeave={(event) => {
          if (userActionsAvailable && event.pointerType === "mouse") hideUserActionsAfter(420);
        }}
        onClick={(event) => {
          if (!userActionsAvailable) return;
          const target = event.target;
          if (target instanceof Element && target.closest("button, a")) return;
          showUserActions();
          hideUserActionsAfter(3200);
        }}
      >
      {message.role === "bashExecution" && typeof message.command === "string" && (
        <div className="pi-bash-command">$ {message.command}</div>
      )}
      {message.role === "user" && editing ? (
        <ComposerInput
          ref={textareaRef}
          className="pi-inline-message-composer"
          leading={renderedBlocks.length > 0 ? (
            <div className="pi-inline-message-composer-media">{renderedBlocks}</div>
          ) : undefined}
          rows={1}
          value={draft}
          disabled={submitting}
          aria-label="编辑消息"
          onChange={(event) => {
            setDraft(event.target.value);
            if (draftKey && history) history.data.drafts.set(draftKey, { ...history.data.drafts.get(draftKey), text: event.target.value, original: text });
          }}
          onKeyDown={(event) => {
            if (event.key === "Escape" && !submitting) {
              event.preventDefault();
              event.stopPropagation();
              cancelEdit();
              return;
            }
            if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
              event.preventDefault();
              void submitEdit();
            }
          }}
          toolbarLeft={(
            <ComposerCancelButton
              disabled={submitting}
              aria-label="取消编辑"
              title="取消编辑"
              onClick={cancelEdit}
            />
          )}
          toolbarRight={(
            <ComposerSendButton
              disabled={!canSubmitEdit}
              submitting={submitting}
              aria-label="发送"
              title="发送"
              onClick={() => void submitEdit()}
            />
          )}
        />
      ) : (
        <>
          {typeof message.content === "string" && text && (
            role === "bash"
              ? <pre className="pi-bash-output">{text}</pre>
              : <MarkdownBody isStreaming={streaming}>{text}</MarkdownBody>
          )}
          {renderedBlocks}
        </>
      )}
      {message.role === "assistant" && message.stopReason === "error" && (
        <div className="pi-message-error">
          {typeof message.errorMessage === "string" ? message.errorMessage : "模型返回错误"}
        </div>
      )}
      {userActionsAvailable && (
        <div
          className="pi-user-message-actions"
          onPointerEnter={showUserActions}
          onPointerLeave={() => hideUserActionsAfter(420)}
        >
          {userCopyAvailable && (
            <button
              type="button"
              aria-label={copied ? "消息已复制" : "复制消息"}
              title={copied ? "已复制" : "复制消息"}
              onClick={(event) => {
                event.stopPropagation();
                event.currentTarget.blur();
                void copy().catch(() => undefined).finally(() => hideUserActionsAfter(1200));
              }}
            >
              {copied ? <Check size={14} /> : <Copy size={14} />}
            </button>
          )}
          {entryId && onEditStart && (
            <button
              type="button"
              aria-label="编辑消息"
              title="编辑消息"
              onClick={(event) => {
                event.stopPropagation();
                event.currentTarget.blur();
                onEditStart(entryId);
              }}
            >
              <Pencil size={14} />
            </button>
          )}
        </div>
      )}
      {message.role === "assistant" && !process && !streaming && (text || (entryId && onFork && (forkableEntryId === undefined || entryId === forkableEntryId)) || messageTimestamp(message) !== null) && (
        <div className="pi-message-actions">
          {text && (
            <button type="button" aria-label={copied ? "已复制" : "复制"} title={copied ? "已复制" : "复制"} onClick={() => void copy()}>
              {copied ? <Check size={14} /> : <Copy size={14} />}
            </button>
          )}
          {entryId && onFork && (forkableEntryId === undefined || entryId === forkableEntryId) && (
            <button type="button" aria-label="从此处分支" title="从此处分支" onClick={() => void onFork(entryId)}>
              <GitFork size={14} />
            </button>
          )}
          {messageTimestamp(message) !== null && <time>{formatClock(messageTimestamp(message)!)}</time>}
        </div>
      )}
      </article>
    </>
  );
});

const StreamingTurnMessage = memo(function StreamingTurnMessage({
  data,
  sessionId,
  toolResults,
  onFork,
  forkableEntryId,
  onOpenTerminal,
  onStreamingUpdate,
  process = true,
}: {
  data: ApplicationDataStore;
  sessionId: string;
  toolResults: Map<string, AgentMessage>;
  onFork?(entryId: string): Promise<void>;
  forkableEntryId?: string | null;
  onOpenTerminal?(id: string): void;
  onStreamingUpdate(): void;
  process?: boolean;
}) {
  const subscribe = useCallback((listener: () => void) => data.observeStreaming(listener), [data]);
  const getSnapshot = useCallback(() => data.streamingMessage(sessionId), [data, sessionId]);
  const streamingMessage = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);

  useLayoutEffect(() => {
    if (streamingMessage) onStreamingUpdate();
  }, [streamingMessage, onStreamingUpdate]);

  if (!streamingMessage) return null;
  return (
    <Message
      message={streamingMessage}
      toolResults={toolResults}
      onFork={onFork}
      forkableEntryId={forkableEntryId}
      onOpenTerminal={onOpenTerminal}
      streaming
      process={process}
    />
  );
});

type IndexedMessage = TurnMessageItem;

interface ConversationTurn {
  id: string;
  run?: HistoryRun;
  detail?: RunDetailWindow;
  anchor: IndexedMessage;
  result?: IndexedMessage;
  tail: IndexedMessage[];
}

function sameIndexedMessage(left: IndexedMessage | undefined, right: IndexedMessage | undefined): boolean {
  if (left === right) return true;
  if (!left || !right) return false;
  return left.message === right.message && left.entryId === right.entryId && left.pending === right.pending;
}

function sameTurn(left: ConversationTurn, right: ConversationTurn): boolean {
  if (left.id !== right.id || left.run !== right.run || left.detail !== right.detail) return false;
  if (!sameIndexedMessage(left.anchor, right.anchor) || !sameIndexedMessage(left.result, right.result)) return false;
  if (left.tail.length !== right.tail.length) return false;
  for (let i = 0; i < left.tail.length; i++) {
    if (!sameIndexedMessage(left.tail[i], right.tail[i])) return false;
  }
  return true;
}

function messageTimestamp(message: { timestamp?: unknown } | undefined): number | null {
  if (!message) return null;
  const value = message.timestamp;
  if (typeof value === "number" && Number.isFinite(value)) {
    return value < 10_000_000_000 ? value * 1000 : value;
  }
  if (typeof value === "string") {
    const parsed = Date.parse(value);
    return Number.isNaN(parsed) ? null : parsed;
  }
  return null;
}

function formatClock(timestamp: number): string {
  const value = new Date(timestamp);
  return `${String(value.getHours()).padStart(2, "0")}:${String(value.getMinutes()).padStart(2, "0")}`;
}

function elapsedLabel(elapsed: number | null): string | null {
  if (elapsed === null) return null;
  const seconds = Math.max(1, Math.floor(elapsed / 1000));
  const minutes = Math.floor(seconds / 60);
  const remainder = seconds % 60;
  return minutes > 0 ? `耗时 ${minutes}分钟 ${remainder}秒` : `耗时 ${seconds}秒`;
}

function EnvironmentChangeRecord({ message, entryId }: IndexedMessage) {
  const history = useContext(HistoryContext);
  const parsed = parseEnvironmentChangeMessage(message);
  const envId = parsed?.environmentId ?? "";
  const envLabel = envId ? environmentDisplayName(history?.environments, envId) : "";
  const cwd = parsed?.cwd ?? "";
  const targetDisplay = envLabel && envLabel !== envId
    ? `${envLabel} (${envId})`
    : envLabel || envId;
  const fallbackText = !targetDisplay && !cwd ? messageText(message).trim() : "";
  const tooltip = [targetDisplay, cwd].filter(Boolean).join(" · ") || fallbackText || "已切换执行环境";
  return (
    <article className="pi-compaction-result pi-env-change-record" data-entry-id={entryId}>
      <div className="pi-env-change-summary" title={tooltip}>
        <Server size={14} aria-hidden="true" />
        <span className="pi-env-change-title">已切换执行环境</span>
        {parsed?.sourceLabel && <span className="pi-env-change-origin">{parsed.sourceLabel}</span>}
        {targetDisplay && <span className="pi-env-change-env">{targetDisplay}</span>}
        {cwd && <code className="pi-env-change-cwd">{cwd}</code>}
        {fallbackText && <span className="pi-compaction-tokens">{fallbackText}</span>}
      </div>
    </article>
  );
}

function ContextRecord({ message, entryId }: IndexedMessage) {
  const [expanded, setExpanded] = useDisclosure("context-record", entryId ?? String(message.id ?? message.timestamp ?? ""), false);
  const details = recordValue(message.details);
  const reminder = message.customType === "pi-go.context-reminder.v1";
  const handoff = details?.strategy === "handoff";
  const title = !reminder ? (handoff ? "已切换上下文窗口" : "上下文已压缩")
    : details?.kind === "manual" ? "已请求换窗" : details?.kind === "urgent" ? "已提醒模型换窗" : "上下文余量提醒";
  const tokens = reminder ? details?.remainingTokens : details?.tokensBefore;
  const Icon = reminder ? Info : Check;
  return <article className={`pi-compaction-result ${expanded ? "is-open" : ""}`} data-entry-id={entryId}>
    <button className="pi-compaction-summary" type="button" aria-expanded={expanded} onClick={() => setExpanded((value) => !value)}>
      <Icon size={14} aria-hidden="true" />
      <span>{title}</span>
      {details?.kind === "manual" && <span className="pi-compaction-tokens">手动触发</span>}
      {typeof tokens === "number" && <span className="pi-compaction-tokens">{reminder ? "约剩" : handoff ? "切换前" : "压缩前"} {tokens.toLocaleString("zh-CN")} tokens</span>}
      <ChevronRight className="pi-disclosure" size={14} aria-hidden="true" />
    </button>
    {expanded && <div className="pi-compaction-body">
      {typeof details?.focus === "string" && details.focus && <p>额外要求：{details.focus}</p>}
      {reminder ? <pre className="pi-context-prompt">{messageText(message)}</pre> : <MarkdownBody>{messageText(message)}</MarkdownBody>}
      {handoff && typeof details?.recoveryPrompt === "string" && details.recoveryPrompt && <details>
        <summary>查看模型提示</summary><pre className="pi-context-prompt">{details.recoveryPrompt}</pre>
      </details>}
    </div>}
  </article>;
}

function compactingElapsedLabel(seconds: number): string {
  const minutes = Math.floor(seconds / 60);
  const remainder = seconds % 60;
  return minutes > 0 ? `耗时 ${minutes} 分 ${remainder} 秒` : `耗时 ${seconds} 秒`;
}

function CompactionStatus() {
  const [startedAt] = useState(() => Date.now());
  const [elapsed, setElapsed] = useState(0);

  useEffect(() => {
    const update = () => setElapsed(Math.max(0, Math.floor((Date.now() - startedAt) / 1000)));
    update();
    const timer = window.setInterval(update, 1000);
    return () => window.clearInterval(timer);
  }, [startedAt]);

  return (
    <div className="pi-compaction-status" role="status" aria-live="polite">
      <LoaderCircle size={15} aria-hidden="true" />
      <span>正在压缩上下文</span>
      <time aria-hidden="true" dateTime={`PT${elapsed}S`}>· {compactingElapsedLabel(elapsed)}</time>
    </div>
  );
}



function hasDisplayableProcessMessage(message: AgentMessage): boolean {
  if (message.role === "assistant") {
    return typeof message.content === "string"
      ? message.content.trim().length > 0
      : displayableAssistantBlocks(message).length > 0;
  }
  return message.role === "toolResult" || visibleMessage(message);
}

function sameRefMap<K, V>(left: Map<K, V>, right: Map<K, V>): boolean {
  if (left === right) return true;
  if (left.size !== right.size) return false;
  for (const [key, value] of right) {
    if (left.get(key) !== value || !left.has(key)) return false;
  }
  return true;
}

const TurnElapsedLabel = memo(function TurnElapsedLabel(props: {
  clock: ElapsedClock;
  running: boolean;
  active: boolean;
  hasPendingTail: boolean;
  startTime: number | null;
  endTime: number | null;
}) {
  const [, refreshClock] = useState(0);
  useEffect(() => {
    if (!props.running) return;
    const timer = window.setInterval(() => refreshClock((value) => value + 1), 1000);
    return () => window.clearInterval(timer);
  }, [props.running]);

  const historicalElapsed = elapsedBetween(props.startTime, props.endTime);
  let elapsed = historicalElapsed;
  if (props.running && props.startTime !== null) elapsed = props.clock.read(props.startTime, performance.now(), Date.now());
  // Keep the last displayed duration while the final receipt is still handing
  // off to history; the previous tool entry is not the end of this run.
  else if (props.active && props.hasPendingTail) elapsed = props.clock.lastElapsed ?? historicalElapsed;
  return <span>{elapsedLabel(elapsed) ?? "耗时未知"}</span>;
});

const Turn = memo(function Turn(props: {
  turn: ConversationTurn;
  toolResults: Map<string, AgentMessage>;
  hasStreaming: boolean;
  followsLive: boolean;
  busy: boolean;
  compacting: boolean;
  active: boolean;
  onStreamingUpdate(): void;
  onLoadProcess(runId: string, direction: "initial" | "older" | "newer"): Promise<boolean>;
  onExpand(runId: string): void;
  onOpenTerminal?(id: string): void;
  onFork?(entryId: string): Promise<void>;
  forkableEntryId?: string | null;
  editingEntryId: string | null;
  editAvailable: boolean;
  editEnabled: boolean;
  onEditStart?(entryId: string): void;
  onEditCancel(): void;
  onEdit(entryId: string, text: string): Promise<void>;
}) {
  const history = useContext(HistoryContext)!;
  const { turn, followsLive } = props;
  const running = props.active && (props.busy || props.compacting);
  const [expanded, setExpanded] = useDisclosure("turn", turn.id, running);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [clock] = useState(() => new ElapsedClock());
  const wasBusy = useRef(running);
  const loadingRef = useRef(false);
  const lastDirectionRef = useRef<"initial" | "older" | "newer">("initial");
  const processRef = useRef<HTMLDivElement>(null);
  const detail = turn.detail;
  const showStreaming = props.active && props.hasStreaming && followsLive;
  const resultSuperseded = isTurnResultSuperseded({
    active: props.active,
    busy: props.busy,
    compacting: props.compacting,
    showStreaming,
    run: turn.run,
    tail: turn.tail,
    result: turn.result,
  });
  const processMessages = useMemo(
    () => resolveTurnProcessMessages(turn.tail, turn.result, resultSuperseded, Boolean(detail?.newer)),
    [turn.tail, turn.result, resultSuperseded, detail?.newer],
  );
  const processVisible = Boolean(turn.run?.processCount) || showStreaming || processMessages.some(({ message }) => hasDisplayableProcessMessage(message));
  const startTime = messageTimestamp(turn.run ? { timestamp: turn.run.header.timestamp } : turn.anchor.message);
  const endTime = turn.run ? messageTimestamp({ timestamp: turn.run.lastActivity })
    : messageTimestamp(turn.tail.at(-1)?.message ?? turn.result?.message);
  const hasPendingTail = props.active && turn.tail.some((item) => item.pending);
  const load = async (direction: "initial" | "older" | "newer") => {
    if (!turn.run || loadingRef.current) return;
    lastDirectionRef.current = direction;
    loadingRef.current = true;
    setLoading(true); setError("");
    try { if (!await props.onLoadProcess(turn.run.id, direction)) lastDirectionRef.current = "initial"; }
    catch (error) { setError(error instanceof Error ? error.message : String(error)); }
    finally { loadingRef.current = false; setLoading(false); }
  };
  useEffect(() => {
    if (running && !wasBusy.current) setExpanded(true);
    wasBusy.current = running;
  }, [running]);
  useEffect(() => {
    if (!expanded || !turn.run) return;
    const release = history.data.watchRun(history.sessionId, turn.run.id);
    void load("initial");
    return release;
  }, [expanded, turn.run?.id, turn.run?.lastEntryId, history.generation, Boolean(detail)]);
  useEffect(() => {
    if (!expanded || loading || error || lastDirectionRef.current !== "newer") return;
    const frame = requestAnimationFrame(() => {
      const button = processRef.current?.querySelector<HTMLButtonElement>(`[data-run-page="${lastDirectionRef.current}"]`);
      const transcript = processRef.current?.closest(".pi-transcript");
      if (!button || !transcript) return;
      const bounds = transcript.getBoundingClientRect(), box = button.getBoundingClientRect();
      // A result may only update an already visible tool card. If this adds no
      // scrollable height, continue until the requested edge leaves the view.
      if (box.bottom > bounds.top && box.top < bounds.bottom - 80) void load(lastDirectionRef.current);
    });
    return () => cancelAnimationFrame(frame);
  }, [expanded, loading, error, detail?.start, detail?.end]);
  const nonUserMessageProps = {
    toolResults: props.toolResults,
    onFork: props.onFork,
    forkableEntryId: props.forkableEntryId,
    onOpenTerminal: props.onOpenTerminal,
  };
  const userMessageProps = {
    ...nonUserMessageProps,
    editAvailable: props.editAvailable,
    editEnabled: props.editEnabled,
    onEditStart: props.onEditStart,
    onEditCancel: props.onEditCancel,
    onEdit: props.onEdit,
  };
  return (
    <TurnIDContext.Provider value={turn.id}>
    <section className="pi-turn" data-run-id={turn.id}>
      <Message {...(turn.anchor.message.role === "user" ? userMessageProps : nonUserMessageProps)} message={turn.anchor.message} entryId={turn.anchor.entryId} editing={props.editingEntryId === turn.anchor.entryId} />
      {(processVisible || running) && (
        <div className={`pi-turn-process ${expanded ? "is-open" : ""}`}>
          <button className="pi-turn-process-summary" data-run-summary={turn.id} type="button" aria-expanded={expanded}
            onClick={() => { props.onExpand(turn.id); setExpanded((value) => !value); }}>
            <TurnElapsedLabel
              clock={clock}
              running={running}
              active={props.active}
              hasPendingTail={hasPendingTail}
              startTime={startTime}
              endTime={endTime}
            />
            <ChevronRight className="pi-disclosure" size={14} />
          </button>
          {expanded && <div ref={processRef} className="pi-turn-process-body" data-run-start={detail?.start} data-run-end={detail?.end}>
            {detail?.older && <button className="pi-history-more" data-run-page="older" type="button" disabled={loading} aria-busy={loading} onClick={() => void load("older")}>{loading && <LoaderCircle className="pi-loading-spinner" size={13} />}{loading ? "正在加载过程…" : "查看更早的过程"}</button>}
            <RunningTurnContext.Provider value={running}>
              {processMessages.map(({ message, entryId }, index) => <Message {...(message.role === "user" ? userMessageProps : nonUserMessageProps)}
                key={entryId || String(message.id ?? `process-${index}`)} message={message} entryId={entryId}
                editing={props.editingEntryId === entryId} process />)}
              {showStreaming && (
                <StreamingTurnMessage
                  data={history.data}
                  sessionId={history.sessionId}
                  toolResults={props.toolResults}
                  onFork={props.onFork}
                  forkableEntryId={props.forkableEntryId}
                  onOpenTerminal={props.onOpenTerminal}
                  onStreamingUpdate={props.onStreamingUpdate}
                />
              )}
            </RunningTurnContext.Provider>
            {loading && !detail && <div className="pi-process-loading" role="status"><LoaderCircle className="pi-loading-spinner" size={14} />正在加载过程…</div>}
            {error && <button className="pi-history-more is-error" type="button" onClick={() => void load(lastDirectionRef.current)}>加载失败，点击重试</button>}
            {(detail?.newer || detail?.latestAvailable || running && detail && !detail.following) && <button className="pi-history-more" data-run-page="newer" type="button" disabled={loading} aria-busy={loading} onClick={() => void load("newer")}>{loading && <LoaderCircle className="pi-loading-spinner" size={13} />}{loading ? "正在加载过程…" : "查看后续过程"}</button>}
            {props.compacting && <CompactionStatus />}
          </div>}
        </div>
      )}
      {turn.result && !resultSuperseded && <Message {...(turn.result.message.role === "user" ? userMessageProps : nonUserMessageProps)} message={turn.result.message} entryId={turn.result.entryId} editing={props.editingEntryId === turn.result.entryId} />}
    </section>
    </TurnIDContext.Provider>
  );
});

export function MessageList(props: MessageListProps) {
  const history = useMemo(() => ({ data: props.data, sessionId: props.sessionId,
    generation: props.historyWindow?.version.generation ?? "", cwd: props.cwd, environments: props.environments, onPreviewFile: props.onPreviewFile,
  }), [props.data, props.sessionId, props.historyWindow?.version.generation, props.cwd, props.environments, props.onPreviewFile]);
  const markdownMedia = useMemo(() => ({
    baseDir: props.cwd,
    onPreviewFile: props.onPreviewFile,
    peekLocalImage: props.peekLocalImage,
    resolveLocalImage: props.resolveLocalImage,
  }), [props.cwd, props.onPreviewFile, props.peekLocalImage, props.resolveLocalImage]);
  const prevToolCallsRef = useRef<Set<string>>(new Set());
  const prevResultEntriesRef = useRef<Map<string, string>>(new Map());
  const { toolCalls, resultEntries } = useMemo(() => {
    const detailed = props.historyWindow?.pages.flatMap((page) => page.runs.flatMap((run) =>
      props.data.runDetails(props.sessionId, run.id)?.pages.flatMap((p) => p.items) ?? [])) ?? [];
    const streaming = props.hasStreaming ? props.data.streamingMessage(props.sessionId) : null;
    const nextToolCalls = new Set<string>();
    const addToolCalls = (message: AgentMessage) => {
      for (const block of contentBlocks(message)) {
        if (block.type === "toolCall") nextToolCalls.add(toolCallID(block));
      }
    };
    for (const message of props.messages) addToolCalls(message);
    for (const item of detailed) if (item.message) addToolCalls(item.message);
    if (streaming) addToolCalls(streaming);

    const nextResultEntries = new Map<string, string>();
    for (let index = 0; index < props.messages.length; index++) {
      const message = props.messages[index];
      const entryId = props.entryIds[index];
      if (entryId && message?.role === "toolResult" && typeof message.toolCallId === "string") {
        nextResultEntries.set(message.toolCallId, entryId);
      }
    }
    for (const item of detailed) {
      if (item.node.id && item.message?.role === "toolResult" && typeof item.message.toolCallId === "string") {
        nextResultEntries.set(item.message.toolCallId, item.node.id);
      }
    }

    const stableToolCalls = sameStringSet(prevToolCallsRef.current, nextToolCalls) ? prevToolCallsRef.current : nextToolCalls;
    prevToolCallsRef.current = stableToolCalls;
    const stableResultEntries = sameStringMap(prevResultEntriesRef.current, nextResultEntries) ? prevResultEntriesRef.current : nextResultEntries;
    prevResultEntriesRef.current = stableResultEntries;
    return { toolCalls: stableToolCalls, resultEntries: stableResultEntries };
  }, [props.data, props.sessionId, props.historyWindow, props.messages, props.entryIds, props.hasStreaming, props.dataRevision]);
  return (
    <ImageCacheContext.Provider value={props.imageCache}>
      <MarkdownMediaContext.Provider value={markdownMedia}>
        <HistoryContext.Provider value={history}>
          <ToolCallsContext.Provider value={toolCalls}>
            <ToolResultEntriesContext.Provider value={resultEntries}>
              <MessageListContent key={`${props.sessionId}:${history.generation}`} {...props} />
            </ToolResultEntriesContext.Provider>
          </ToolCallsContext.Provider>
        </HistoryContext.Provider>
      </MarkdownMediaContext.Provider>
    </ImageCacheContext.Provider>
  );
}

function MessageListContent({
  data,
  historyWindow,
  toolProgress,
  onLoadHistory,
  sessionId,
  messages,
  pendingMessages,
  entryIds,
  hasStreaming,
  dataRevision,
  busy,
  compacting,
  mobile,
  anchorsEnabled,
  onFork,
  forkableEntryId,
  onOpenTerminal,
  onEdit,
  translationSettings,
  onTranslateThinking,
}: MessageListProps) {
  const stageRef = useRef<HTMLDivElement>(null);
  const transcriptRef = useRef<HTMLDivElement>(null);
  const thinkingTranslation = useThinkingTranslation({
    sessionId,
    settings: translationSettings,
    translate: onTranslateThinking,
    viewportRef: transcriptRef,
  });
  const turnRefs = useRef<(HTMLDivElement | null)[]>([]);
  const messageAnchorsRef = useRef<MessageAnchorsHandle>(null);
  const atBottomRef = useRef(true);
  const initializedScrollRef = useRef(false);
  const [showScrollToBottom, setShowScrollToBottom] = useState(false);
  const [activeAnchorIndex, setActiveAnchorIndex] = useState(0);
  const [editingEntryId, setEditingEntryId] = useState<string | null>(null);
  const [loadingHistory, setLoadingHistory] = useState(false);
  const loadingHistoryRef = useRef(false);
  const currentWindowRef = useRef(historyWindow);
  currentWindowRef.current = historyWindow;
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
        && atBottomRef.current && window?.following && !window.latestAvailable && !window.preview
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
  }, [data, sessionId, lastAssistantMessageId, historyWindow]);
  const scrollScope = JSON.stringify([sessionId, historyWindow?.version.generation ?? ""]);
  const pendingScrollRef = useRef<{ scope: string; position: ScrollPosition } | null>(null);
  const scrollNavigationRef = useRef<{ entryId: string; destination?: number } | null>(null);
  const historyRequestRef = useRef(0);
  const stablePositionRef = useRef<ScrollPosition | null>(null);
  const previousScrollTopRef = useRef(0);
  const toolCalls = useContext(ToolCallsContext);
  const prevTurnsRef = useRef<Map<string, ConversationTurn>>(new Map());
  const { turns, leading } = useMemo(() => {
    const rawTurns: ConversationTurn[] = [];
    const nextLeading: IndexedMessage[] = [];
    const generation = historyWindow?.version.generation ?? "";
    const messagesByID = new Map(messages.map((message, index) => [entryIds[index], message]));
    const covered = new Set<string>();
    for (const run of historyWindow?.pages.flatMap((page) => page.runs) ?? []) {
      const header = messagesByID.get(run.header.id);
      if (!header) continue;
      covered.add(run.header.id);
      if (run.result) covered.add(run.result.id);
      const detail = data.runDetails(sessionId, run.id);
      const tail = (detail?.pages.flatMap((page) => page.items) ?? []).flatMap((item) => {
        covered.add(item.node.id);
        const message = data.messageFor(sessionId, generation, item);
        return message && item.node.id !== run.header.id ? [{ message, entryId: item.node.id }] : [];
      });
      const final = run.result && messagesByID.get(run.result.id);
      rawTurns.push({ id: run.id, run, detail, anchor: { message: header, entryId: run.header.id }, tail,
        result: final && run.result ? { message: final, entryId: run.result.id } : undefined });
    }
    // Only unsettled live messages need provisional groups. Durable boundaries
    // and final answers always come from the complete core read projection.
    for (let index = 0; index < messages.length; index++) {
      const entryId = entryIds[index], message = messages[index]!;
      if (entryId && covered.has(entryId)) continue;
      const item = { message, entryId, pending: true };
      if (message.role === "user") rawTurns.push({ id: entryId || String(message.id ?? `live-${index}`), anchor: item, tail: [] });
      else if (rawTurns.length) {
        const turn = rawTurns.at(-1)!;
        if (!turn.run || data.runFollowsLive(sessionId, turn.run.id)) turn.tail.push(item);
      }
      else nextLeading.push(item);
    }
    const nextCache = new Map<string, ConversationTurn>();
    const nextTurns = rawTurns.map((candidate) => {
      const previous = prevTurnsRef.current.get(candidate.id);
      const stable = previous && sameTurn(previous, candidate) ? previous : candidate;
      nextCache.set(stable.id, stable);
      return stable;
    });
    prevTurnsRef.current = nextCache;
    return { turns: nextTurns, leading: nextLeading };
  }, [data, sessionId, historyWindow, messages, entryIds, dataRevision]);
  const turnsRef = useRef(turns);
  turnsRef.current = turns;
  const hasProcessPaginationRef = useRef(false);
  hasProcessPaginationRef.current = turns.some((turn) => Boolean(
    turn.detail && (turn.detail.older || turn.detail.newer || turn.detail.latestAvailable || !turn.detail.following),
  ));
  const activeTurnIndex = historyWindow && (historyWindow.end < historyWindow.total || historyWindow.preview || historyWindow.latestAvailable) ? -1 : turns.length - 1;
  const activeRun = turns[activeTurnIndex]?.run;
  const followsLive = historyWindow?.following !== false
    && (turns.length === 0 || activeTurnIndex >= 0 && (!activeRun || data.runFollowsLive(sessionId, activeRun.id)));
  const prevToolResultsRef = useRef<Map<string, AgentMessage>>(EMPTY_TOOL_RESULTS);
  const toolResults = useMemo(() => {
    const next = new Map<string, AgentMessage>();
    for (const message of messages) {
      if (message.role === "toolResult" && typeof message.toolCallId === "string") next.set(message.toolCallId, message);
    }
    for (const turn of turns) {
      for (const item of turn.tail) {
        if (item.message.role === "toolResult" && typeof item.message.toolCallId === "string") {
          next.set(item.message.toolCallId, item.message);
        }
      }
    }
    for (const tool of followsLive ? toolProgress ?? [] : []) {
      if (next.has(tool.toolCallId)) continue;
      next.set(tool.toolCallId, { role: "toolResult", toolCallId: tool.toolCallId, toolName: tool.toolName,
        ...tool.partialResult, partial: true,
        content: (tool.partialResult?.content as MessageContentBlock[] | undefined) ?? String(tool.partialResult?.text ?? "") });
    }
    if (next.size === 0) {
      prevToolResultsRef.current = EMPTY_TOOL_RESULTS;
      return EMPTY_TOOL_RESULTS;
    }
    const stable = sameRefMap(prevToolResultsRef.current, next) ? prevToolResultsRef.current : next;
    prevToolResultsRef.current = stable;
    return stable;
  }, [messages, turns, followsLive, toolProgress]);
  const anchors = data.navigation(sessionId)?.items ?? [];
  const anchorIndices = useMemo(() => new Map(anchors.map((anchor, index) => [anchor.id, index])), [anchors]);
  const anchorIndexRef = useRef(anchorIndices);
  anchorIndexRef.current = anchorIndices;


  const retainedEditingEntry = data.editing.get(scrollScope) ?? null;
  useEffect(() => { setEditingEntryId(retainedEditingEntry); }, [retainedEditingEntry]);

  const editingEntryIdRef = useRef(editingEntryId);
  editingEntryIdRef.current = editingEntryId;
  const onEditRef = useRef(onEdit);
  onEditRef.current = onEdit;

  const beginMessageEdit = useCallback((entryId: string) => {
    const window = currentWindowRef.current;
    const key = data.draftKey(sessionId, window?.version.generation ?? "", entryId);
    if (!data.drafts.has(key)) {
      const item = window?.pages.flatMap((page) => page.items).find((candidate) => candidate.node.id === entryId);
      if (item?.message) {
        const original = messageText(item.message);
        data.drafts.set(key, { text: original, original, contentToken: item.node.contentToken });
      }
    }
    data.editing.set(scrollScope, entryId);
    setEditingEntryId(entryId);
  }, [data, sessionId, scrollScope]);

  const cancelMessageEdit = useCallback(() => {
    const currentEditing = editingEntryIdRef.current;
    if (currentEditing) data.drafts.delete(data.draftKey(sessionId, currentWindowRef.current?.version.generation ?? "", currentEditing));
    data.editing.delete(scrollScope);
    setEditingEntryId(null);
  }, [data, sessionId, scrollScope]);

  const submitMessageEdit = useCallback(async (entryId: string, text: string) => {
    const edit = onEditRef.current;
    if (!edit) return;
    await edit(entryId, text);
    data.drafts.delete(data.draftKey(sessionId, currentWindowRef.current?.version.generation ?? "", entryId));
    data.editing.delete(scrollScope);
    setEditingEntryId(null);
  }, [data, sessionId, scrollScope]);

  const capturePosition = (): ScrollPosition => {
    const transcript = transcriptRef.current;
    const bottom = atBottomRef.current && currentWindowRef.current?.following !== false;
    if (!transcript || bottom) return { entryId: "", offset: 0, bottom: true };
    return captureTranscriptPosition(transcript, false);
  };

  const restorePosition = (position: ScrollPosition): boolean => {
    const transcript = transcriptRef.current;
    if (!transcript || !restoreTranscriptPosition(transcript, position)) return false;
    atBottomRef.current = position.bottom && currentWindowRef.current?.following !== false;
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
    data.lastScroll.set(sessionId, position);
    previousScrollTopRef.current = transcriptRef.current?.scrollTop ?? 0;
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
    if (!position || !restorePosition(position)) return;
    const current = capturePosition();
    stablePositionRef.current = current;
    data.scroll.set(scrollScope, current);
    data.lastScroll.set(sessionId, current);
    previousScrollTopRef.current = transcriptRef.current?.scrollTop ?? 0;
  };

  const loadHistory = async (direction: "older" | "newer" | "latest", aroundId?: string) => {
    if (loadingHistoryRef.current && direction !== "latest" && !aroundId) return;
    const request = ++historyRequestRef.current;
    loadingHistoryRef.current = true;
    setLoadingHistory(true);
    scrollNavigationRef.current = null;
    pendingScrollRef.current = direction === "latest" || aroundId
      ? { scope: scrollScope, position: aroundId ? { entryId: aroundId, offset: 24, bottom: false } : { entryId: "", offset: 0, bottom: true } }
      : null;
    atBottomRef.current = false;
    try {
      await onLoadHistory(direction, aroundId);
      if (request === historyRequestRef.current && aroundId && !data.containsEntry(sessionId, aroundId)) pendingScrollRef.current = null;
    } catch { if (request === historyRequestRef.current) pendingScrollRef.current = null; }
    finally {
      if (request === historyRequestRef.current) { loadingHistoryRef.current = false; setLoadingHistory(false); }
    }
  };
  const loadProcess = useCallback(async (runId: string, direction: "initial" | "older" | "newer") => {
    if (direction !== "initial" && (pendingScrollRef.current || scrollNavigationRef.current)) return false;
    const request = historyRequestRef.current;
    if (direction !== "initial") atBottomRef.current = false;
    await data.loadRun(sessionId, runId, direction);
    return request === historyRequestRef.current;
  }, [data, sessionId]);

  const prepareExpansion = useCallback((runId: string) => {
    const transcript = transcriptRef.current;
    const summary = transcript && [...transcript.querySelectorAll<HTMLElement>("[data-run-summary]")].find((element) => element.dataset.runSummary === runId);
    if (!transcript || !summary) return;
    atBottomRef.current = false;
    stablePositionRef.current = { entryId: runId, target: "process", offset: summary.getBoundingClientRect().top - transcript.getBoundingClientRect().top, bottom: false };
  }, []);

  const pinBottomIfFollowing = useCallback(() => {
    const transcript = transcriptRef.current;
    if (!transcript || !atBottomRef.current) return;
    if (transcript.scrollHeight - transcript.clientHeight - transcript.scrollTop > 0.5) {
      transcript.scrollTop = transcript.scrollHeight;
      previousScrollTopRef.current = transcript.scrollTop;
    }
  }, []);

  const loadHistoryRef = useRef(loadHistory);
  loadHistoryRef.current = loadHistory;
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
    atBottomRef.current = atBottomRef.current && transcript.scrollHeight - transcript.scrollTop - transcript.clientHeight < 96 && currentWindowRef.current?.following !== false;
    const position = capturePosition();
    stablePositionRef.current = position;
    data.scroll.set(scrollScope, position);
    data.lastScroll.set(sessionId, position);
    const nextShowScrollToBottom = !atBottomRef.current;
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
    atBottomRef.current = false;
    scrollNavigationRef.current = { entryId: anchor.id };
    // Commit the new reading window before starting the animation. Removing a
    // live tail can otherwise clamp scrollTop and cancel an in-progress scroll.
    data.browseHistory(sessionId);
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
    atBottomRef.current = true;
    if (transcriptRef.current) transcriptRef.current.scrollTop = transcriptRef.current.scrollHeight;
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
    const saved = data.scroll.get(scrollScope) ?? data.lastScroll.get(sessionId);
    if (!saved || !restorePosition(saved)) {
      transcript.scrollTop = transcript.scrollHeight;
      atBottomRef.current = currentWindowRef.current?.following !== false;
      if (saved?.entryId) {
        pendingScrollRef.current = { scope: scrollScope, position: saved };
        void data.pageHistory(sessionId, "latest", saved.entryId).catch(() => { pendingScrollRef.current = null; });
      }
    }
    setShowScrollToBottom(false);
    setActiveAnchorIndex(Math.max(0, anchors.length - 1));
    initializedScrollRef.current = true;
    previousScrollTopRef.current = transcript.scrollTop;
    syncActiveAnchor(true);
    const frame = requestAnimationFrame(() => {
      if (saved) restorePosition(saved);
      else transcript.scrollTop = transcript.scrollHeight;
      previousScrollTopRef.current = transcript.scrollTop;
      syncActiveAnchor(true);
    });
    return () => { initializedScrollRef.current = false; cancelAnimationFrame(frame); };
  }, [scrollScope]);

  useLayoutEffect(restorePendingPosition);

  useLayoutEffect(() => {
    pinBottomIfFollowing();
  }, [messages.length, pendingMessages.length, hasStreaming, busy, compacting, pinBottomIfFollowing]);

  // The history owner can change while this conversation is already visible.
  // Measure its composer and restore the viewport before the remounted list paints.
  useLayoutEffect(() => {
    const transcript = transcriptRef.current;
    if (!transcript) return;
    const composer = stageRef.current?.closest(".pi-conversation")?.querySelector(".pi-composer-wrap");
    let lastComposerHeight = -1;
    let lastViewportHeight = transcript.clientHeight;
    const updateComposerHeight = () => {
      if (!composer) return;
      const height = composer.getBoundingClientRect().height;
      if (Math.abs(height - lastComposerHeight) < 0.5) return;
      lastComposerHeight = height;
      stageRef.current?.style.setProperty("--pi-composer-height", `${height}px`);
    };
    const onScroll = () => {
      if (!initializedScrollRef.current) return;
      const pending = pendingScrollRef.current;
      if (pending) return;
      const upwards = transcript.scrollTop < previousScrollTopRef.current;
      const downwards = transcript.scrollTop > previousScrollTopRef.current;
      previousScrollTopRef.current = transcript.scrollTop;
      if (upwards) atBottomRef.current = false;
      else if (downwards && !scrollNavigationRef.current) atBottomRef.current = transcript.scrollHeight - transcript.scrollTop - transcript.clientHeight < 96;
      const position = syncActiveAnchor();
      if (restoreNavigation()) return;
      if (loadingHistoryRef.current) return;
      if ((upwards || downwards) && hasProcessPaginationRef.current) {
        const processButtons = [...transcript.querySelectorAll<HTMLButtonElement>(`[data-run-page="${upwards ? "older" : "newer"}"]:not(:disabled)`)];
        if (processButtons.length > 0) {
          const bounds = transcript.getBoundingClientRect();
          const reading = position && !position.bottom ? position : captureTranscriptPosition(transcript, false);
          const readingElement = transcriptPositionTarget(transcript, reading);
          const readingProcess = readingElement?.closest(".pi-turn-process-body");
          const processPage = processButtons.find((button) => {
            const box = button.getBoundingClientRect();
            return button.closest(".pi-turn-process-body") === readingProcess && box.bottom > bounds.top - 100 && box.top < bounds.bottom + 100;
          });
          if (processPage) { processPage.click(); return; }
        }
      }
      const window = currentWindowRef.current;
      if (upwards && transcript.scrollTop < 320 && window?.older) void loadHistoryRef.current("older");
      else if (downwards && transcript.scrollHeight - transcript.scrollTop - transcript.clientHeight < 320 && window && !window.following) {
        if (window.newer || window.end < window.total || window.latestAvailable && !window.preview) void loadHistoryRef.current("newer");
      }
    };
    const onResize = (entries?: ResizeObserverEntry[]) => {
      if (!entries || (composer && entries.some((entry) => entry.target === composer))) {
        updateComposerHeight();
      }
      restorePendingPosition();
      if (restoreNavigation()) return;
      let movedScroll = false;
      if (atBottomRef.current) {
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
      previousScrollTopRef.current = transcript.scrollTop;
      if (!loadingHistoryRef.current && !pendingScrollRef.current && (atBottomRef.current || movedScroll || viewportHeightChanged || !stablePositionRef.current)) {
        syncActiveAnchor();
      }
    };
    transcript.addEventListener("scroll", onScroll, { passive: true });
    const observer = new ResizeObserver(onResize);
    observer.observe(transcript);
    if (transcript.firstElementChild) observer.observe(transcript.firstElementChild);
    if (composer) observer.observe(composer);
    onResize();
    return () => {
      transcript.removeEventListener("scroll", onScroll);
      observer.disconnect();
    };
  }, [turns.length, scrollScope]);

  return (
    <div
      ref={stageRef}
      className="pi-message-stage"
      onPointerDownCapture={(event) => { interruptNavigation(); anchorGestures.onPointerDownCapture(event); }}
      onWheelCapture={interruptNavigation}
      onKeyDownCapture={(event) => {
        if (["ArrowUp", "ArrowDown", "PageUp", "PageDown", "Home", "End", " "].includes(event.key)
          && !(event.target as Element).closest("input, textarea, [contenteditable]")) interruptNavigation();
      }}
      onPointerMoveCapture={anchorGestures.onPointerMoveCapture}
      onPointerUpCapture={anchorGestures.onPointerUpCapture}
      onPointerCancelCapture={anchorGestures.onPointerCancelCapture}
    >
      <div className="pi-transcript-scroll pi-overlay-scroll-host">
        <ThinkingTranslationContext.Provider value={thinkingTranslation}>
        <TranscriptViewport viewportRef={transcriptRef} start={historyWindow?.start} end={historyWindow?.end} loading={loadingHistory}
          capture={() => initializedScrollRef.current ? capturePosition() : null} restore={restoreAfterRender}>
            {historyWindow?.older && <button className="pi-history-more" type="button" disabled={loadingHistory} onClick={() => void loadHistory("older")}>查看更早的对话</button>}
            {leading.map(({ message, entryId }, index) => {
              const isEditingMessage = Boolean(onEdit) && editingEntryId === entryId;
              const needsBusyEditGate = message.role === "user" && !messageText(message);
              return (
                <Message
                  key={entryId || String(message.id ?? `leading-${message.role}-${index}`)}
                  message={message}
                  toolResults={toolResults}
                  entryId={entryId}
                  onFork={onFork}
                  forkableEntryId={forkableEntryId}
                  onOpenTerminal={onOpenTerminal}
                  editing={isEditingMessage}
                  editAvailable={Boolean(onEdit) && editingEntryId === null && (!needsBusyEditGate || !busy)}
                  editEnabled={isEditingMessage && !busy}
                  onEditStart={onEdit ? beginMessageEdit : undefined}
                  onEditCancel={cancelMessageEdit}
                  onEdit={submitMessageEdit}
                />
              );
            })}
            {turns.map((turn, index) => {
              const isEditingTurn = Boolean(onEdit && editingEntryId && (
                editingEntryId === turn.anchor.entryId
                || editingEntryId === turn.result?.entryId
                || turn.tail.some((item) => item.entryId === editingEntryId)
              ));
              const anchorNeedsBusyEditGate = turn.anchor.message.role === "user" && !messageText(turn.anchor.message);
              return (
                <div
                  className="pi-turn-anchor"
                  key={turn.id}
                  ref={(element) => {
                    turnRefs.current[index] = element;
                  }}
                >
                  <Turn
                    turn={turn}
                    toolResults={turn.tail.length > 0 || index === activeTurnIndex ? toolResults : EMPTY_TOOL_RESULTS}
                    hasStreaming={index === activeTurnIndex && hasStreaming}
                    followsLive={!turn.run || data.runFollowsLive(sessionId, turn.run.id)}
                    busy={isActiveTurnBusy({
                      isActiveTurn: index === activeTurnIndex,
                      busy,
                      compacting,
                      hasStreaming,
                      hasRunningTools: Boolean(followsLive && toolProgress && toolProgress.length > 0),
                      run: turn.run,
                      tail: turn.tail,
                      result: turn.result,
                    })}
                    compacting={index === activeTurnIndex && compacting}
                    active={index === activeTurnIndex}
                    onStreamingUpdate={pinBottomIfFollowing}
                    onLoadProcess={loadProcess}
                    onExpand={prepareExpansion}
                    onFork={onFork}
                    forkableEntryId={forkableEntryId}
                    onOpenTerminal={onOpenTerminal}
                    editingEntryId={isEditingTurn ? editingEntryId : null}
                    editAvailable={Boolean(onEdit) && editingEntryId === null && (!anchorNeedsBusyEditGate || !busy)}
                    editEnabled={isEditingTurn && !busy}
                    onEditStart={onEdit ? beginMessageEdit : undefined}
                    onEditCancel={cancelMessageEdit}
                    onEdit={submitMessageEdit}
                  />
                </div>
              );
            })}
            {turns.length === 0 && hasStreaming && (
              <StreamingTurnMessage
                data={data}
                sessionId={sessionId}
                toolResults={toolResults}
                onFork={onFork}
                forkableEntryId={forkableEntryId}
                onOpenTerminal={onOpenTerminal}
                onStreamingUpdate={pinBottomIfFollowing}
                process={false}
              />
            )}
            {turns.length === 0 && busy && !compacting && !hasStreaming && (
              <div className="pi-working" role="status">
                <span />
                <span />
                <span />
              </div>
            )}
            {turns.length === 0 && compacting && <CompactionStatus />}
            {(followsLive ? toolProgress ?? [] : []).filter((tool) => !toolCalls.has(tool.toolCallId)).map((tool) => <ToolCall key={tool.toolCallId}
              block={{ type: "toolCall", id: tool.toolCallId, name: tool.toolName, arguments: tool.args }}
              result={toolResults.get(tool.toolCallId)} streaming onOpenTerminal={onOpenTerminal} />)}
            {pendingMessages.map((message, index) => (
              <Message
                key={String(message.id ?? `pending-${index}`)}
                message={message}
                toolResults={toolResults}
                onFork={onFork}
                onOpenTerminal={onOpenTerminal}
              />
            ))}
            {(historyWindow?.newer || historyWindow?.latestAvailable && !historyWindow.preview) && <button className="pi-history-more" type="button" disabled={loadingHistory} onClick={() => void loadHistory("newer")}>查看后续对话</button>}
        </TranscriptViewport>
        </ThinkingTranslationContext.Provider>
        <ThinkingTranslationMenu controller={thinkingTranslation} />
        <OverlayScrollbar viewportRef={transcriptRef} />
        {loadingHistory && <div className="pi-history-loading" role="status"><LoaderCircle className="pi-loading-spinner" size={14} />正在加载历史…</div>}
        {showScrollToBottom && (
          <button
            className="pi-scroll-to-bottom"
            type="button"
            aria-label="回到底部"
            title="回到底部"
            data-swipe-ignore
            onClick={() => {
              const transcript = transcriptRef.current;
              if (!transcript) return;
              if (currentWindowRef.current?.following === false || currentWindowRef.current?.latestAvailable || !followsLive) {
                void loadHistory("latest");
                return;
              }
              atBottomRef.current = true;
              transcript.scrollTop = transcript.scrollHeight;
              setShowScrollToBottom(false);
              syncActiveAnchor(true);
            }}
          >
            <ArrowDown size={18} />
          </button>
        )}
        {thinkingTranslation.notice && (
          <button
            className={`pi-translation-notice ${thinkingTranslation.translating ? "has-indicator" : ""}`}
            type="button"
            role="status"
            onClick={thinkingTranslation.dismissNotice}
          >
            {thinkingTranslation.notice}
          </button>
        )}
        {thinkingTranslation.translating && (
          <button
            className="pi-translation-indicator"
            type="button"
            aria-label="取消翻译"
            title="点击取消翻译"
            data-swipe-ignore
            onClick={thinkingTranslation.cancelAll}
          >
            <span className="pi-translation-ring" aria-hidden="true" />
            <Languages size={13} aria-hidden="true" />
          </button>
        )}
      </div>
      <MessageAnchors
        ref={messageAnchorsRef}
        items={anchors}
        activeIndex={activeAnchorIndex}
        mobile={mobile}
        open={anchorGestures.open}
        onSelect={anchorGestures.select}
      />
    </div>
  );
}
