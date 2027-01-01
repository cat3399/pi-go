import type {
  AgentMessage, AgentReadVersion, ApplicationClient, ApplicationEvent, ApplicationEventEnvelope, ApplicationOverview,
  ApplicationReadRequest, ApplicationResources, ApplicationSnapshot, EnvironmentInfo, EventSubscription, HistoryItem, RunsPage,
  HistoryPage, LiveSnapshot, NodesPage, ReadMessage, ReadResourceRequest, ResourceResponse, ResourceRevision,
  ProjectDirectoryPage, ProjectInfo, SessionDirectoryPage, SessionInfo, SessionMetadata, SessionResources, SessionRuntimeState, SessionVersion,
} from "../contracts";
import { isRemoteEnvironment, normalizeEnvironmentId, normalizePathForKey, projectKey, sortEnvironments } from "../environments.ts";
import type { ToolEntry } from "../tool-presets";
import { ResourceCache, retainedBytes } from "./resource-cache.ts";
import { latestAssistantUsageInfo, type LatestAssistantUsageInfo } from "./message.ts";
import { ReadMarkers } from "./read-markers.ts";
import { presentationBudget, TimelineArchive } from "./timeline-archive.ts";
import {
  appendHistoryPages, appendRunPages, hasNewer, makeRunWindow, makeWindow, mergeRunWindow,
  pageBytes, pageLimit, syncOverview, syncRun, trimInterval, type HistoryWindow, type RunDetailWindow,
} from "./timeline-window.ts";
export type { HistoryWindow, RunDetailWindow } from "./timeline-window.ts";

const projectLimit = 8;
const directoryLimit = 8;
const directoryMoreLimit = 20;
const revalidateAfter = 30_000;
const maxBufferedBytes = 8 * 1024 * 1024;

export interface NavigationIndex {
  version: SessionVersion;
  leafId: string;
  items: { id: string; label: string; summary?: string; position: number; runId: string }[];
}

interface PendingReadMessage extends ReadMessage { entryId?: string; generation?: string }

const emptyPending: PendingReadMessage[] = [];

function sameJSONValue(left: unknown, right: unknown): boolean {
  if (Object.is(left, right)) return true;
  if (!left || !right || typeof left !== "object" || typeof right !== "object") return false;
  if (Array.isArray(left)) {
    if (!Array.isArray(right) || left.length !== right.length) return false;
    for (let i = 0; i < left.length; i++) {
      if (!sameJSONValue(left[i], right[i])) return false;
    }
    return true;
  }
  if (Array.isArray(right)) return false;
  const leftRecord = left as Record<string, unknown>;
  const rightRecord = right as Record<string, unknown>;
  const leftKeys = Object.keys(leftRecord);
  const rightKeys = Object.keys(rightRecord);
  let leftCount = 0;
  for (const key of leftKeys) {
    if (leftRecord[key] === undefined) continue;
    leftCount++;
    if (!(key in rightRecord) || !sameJSONValue(leftRecord[key], rightRecord[key])) return false;
  }
  let rightCount = 0;
  for (const key of rightKeys) {
    if (rightRecord[key] !== undefined) rightCount++;
  }
  return leftCount === rightCount;
}

export interface SessionReadView {
  metadata: SessionMetadata;
  live: LiveSnapshot;
  window: HistoryWindow;
  pending: PendingReadMessage[];
  controls?: { generation: string; controls: number };
}

export interface DirectoryWindow {
  pages: SessionDirectoryPage[];
  sessions: SessionInfo[];
  overrides: Record<string, SessionInfo | null>;
  total: number;
  start: number;
  next?: string;
}

interface ProjectDirectoryWindow {
  pages: ProjectDirectoryPage[];
  projects: ProjectInfo[];
  next?: string;
}

const projectDirectoryKey = '["project-directory"]';

export interface ScrollPosition {
  entryId: string;
  offset: number;
  bottom: boolean;
  target?: "process";
  messagePart?: "process" | "message";
  media?: { index: number; offset: number };
}
export interface EditDraft { text: string; original: string; contentToken?: string }

type BufferedEvent = { envelope: ApplicationEventEnvelope } | { connected: string };
type Listener = () => void;

function queryKey(query: object): string {
  return JSON.stringify(Object.fromEntries(Object.entries(query).filter(([, value]) => value !== undefined).sort(([a], [b]) => a.localeCompare(b))));
}

function resourceKey(id: string, kind: string, query: object = {}): string { return JSON.stringify(["session", id, kind, queryKey(query)]); }
function applicationKey(kind: string, query: object = {}): string { return JSON.stringify(["application", kind, queryKey(query)]); }
function configurationKey(scope: string, id: string): string { return JSON.stringify(["configuration", scope, id]); }
function navigationKey(id: string): string { return JSON.stringify(["navigation", id]); }
function viewKey(id: string): string { return JSON.stringify(["view", id]); }
function tailKey(id: string): string { return JSON.stringify(["timeline-tail", id]); }
function directoryKey(project: string, search: string, environmentId?: string): string {
  const envScope = project
    ? normalizeEnvironmentId(environmentId)
    : (environmentId ? normalizeEnvironmentId(environmentId) : "");
  return JSON.stringify(["directory", envScope, project, search.trim().toLowerCase()]);
}
function directoryReadQuery(
  project: string,
  search: string,
  limit: number,
  environmentId?: string,
  cursor?: string,
): ApplicationReadRequest {
  return {
    project,
    search,
    limit,
    ...(isRemoteEnvironment(environmentId) ? { environmentId: normalizeEnvironmentId(environmentId) } : {}),
    ...(cursor ? { cursor } : {}),
  };
}
function entityKey(id: string, generation: string, entryId: string): string { return JSON.stringify(["entry", id, generation, entryId]); }
function runWindowKey(id: string, generation: string, runId: string): string { return JSON.stringify(["run-window", id, generation, runId]); }
function sameVersion(a: SessionVersion | undefined, b: SessionVersion | undefined): boolean {
  return Boolean(a && b && a.generation === b.generation && a.log === b.log && a.view === b.view);
}
function cursorParts(cursor: string): [string, number] {
  const index = cursor.lastIndexOf(":");
  return [cursor.slice(0, index), Number(cursor.slice(index + 1))];
}
function isAfter(cursor: string, previous: string): boolean {
  if (!previous) return true;
  const [epoch, sequence] = cursorParts(cursor), [oldEpoch, oldSequence] = cursorParts(previous);
  return epoch === oldEpoch && sequence > oldSequence;
}
function errorText(error: unknown): string { return error instanceof Error ? error.message : String(error); }
function isWriterConflict(error: unknown): boolean {
  // Native IPC and older Web servers carry the wrapped Go error as text.
  return Boolean(error && typeof error === "object" && "status" in error && error.status === 423)
    || /\bsession already has an active writer(?=:|$)/.test(errorText(error));
}
function isConflict(error: unknown): boolean {
  return Boolean(error && typeof error === "object" && "status" in error && error.status === 409)
    || /cursor is unavailable|source changed|session changed/.test(errorText(error));
}
function isMissing(error: unknown): boolean {
  return Boolean(error && typeof error === "object" && "status" in error && error.status === 404)
    || /session not found|session does not exist/.test(errorText(error));
}
function newerRevision(value: ResourceRevision | undefined, current: ResourceRevision | undefined): boolean {
  return Boolean(value && (!current || value.generation === current.generation && value.revision > current.revision));
}
function projectMatches(project: string, value: SessionInfo, environmentId?: string): boolean {
  if (environmentId && normalizeEnvironmentId(value.environmentId) !== normalizeEnvironmentId(environmentId)) {
    return false;
  }
  return !project || normalizePathForKey(value.projectRoot || value.cwd) === normalizePathForKey(project);
}
function searchMatches(search: string, value: SessionInfo): boolean {
  return `${value.name ?? ""}\n${value.firstMessage}\n${value.id}`.toLowerCase().includes(search.trim().toLowerCase());
}
function streamingToolCallSignature(message: AgentMessage | undefined): string {
  if (!message || !Array.isArray(message.content)) return "";
  let ids = "";
  for (const block of message.content) {
    if (block && typeof block === "object" && block.type === "toolCall") {
      const id = typeof block.id === "string" ? block.id : typeof block.toolCallId === "string" ? block.toolCallId : "";
      ids += `${id}\0`;
    }
  }
  return ids;
}
type EventUpdateKind = "noop" | "streaming" | "throttled" | "full";

// One cache and synchronization owner per ApplicationClient/data source. This
// layer owns only evictable presentation data; all identities and versions come
// from Application, AgentSession and SessionManager.
export class ApplicationDataStore {
  readonly cache: ResourceCache;
  readonly media = new ResourceCache(24 * 1024 * 1024);
  private readonly archive: TimelineArchive;
  readonly drafts = new Map<string, EditDraft>();
  readonly disclosures = new Map<string, boolean>();
  readonly editing = new Map<string, string>();
  readonly scroll = new Map<string, ScrollPosition>();
  // Sample the viewport at commit time, not at the start of an async read.
  readonly visibleEntries = new Map<string, (runId?: string, paging?: boolean) => Set<string>>();
  private readonly client: ApplicationClient;
  private readonly listeners = new Set<Listener>();
  private readonly streamingListeners = new Set<Listener>();
  private readonly eventListeners = new Set<(event: ApplicationEventEnvelope) => void>();
  private readonly streamingMessages = new Map<string, { raw: ReadMessage; message: AgentMessage }>();
  private streamingFrame: number | null = null;
  private streamingTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingFullEmit = false;
  private readonly scopes = new Map<symbol, string>();
  private readonly scopePins = new Map<symbol, () => void>();
  private readonly navigationFlights = new Map<string, Promise<void>>();
  private readonly sessionFlights = new Map<string, Promise<SessionReadView>>();
  private readonly runFlights = new Map<string, Promise<void>>();
  private readonly navigationRequests = new Map<string, number>();
  private readonly runRequests = new Map<string, number>();
  private readonly resetSessions = new Set<string>();
  private readonly dirtySessions = new Set<string>();
  private readonly summaryReads = new Set<string>();
  private readonly directoryQueries = new Map<string, { project: string; search: string; environmentId?: string }>();
  private readonly visibleDirectories = new Map<string, number>();
  private readonly visibleRuns = new Map<string, number>();
  private subscription: EventSubscription | null = null;
  private streamSerial = 0;
  private lifecycle = 0;
  private running = false;
  private cursor = "";
  private buffer: BufferedEvent[] = [];
  private bufferBytes = 0;
  private holds = 0;
  private overflowed = false;
  private recovering: Promise<void> | null = null;
  private recoveryTimer: ReturnType<typeof setTimeout> | null = null;
  private recoveryAttempts = 0;
  private needsBaseline = false;
  private recoveryAgain = false;
  private refreshTimer: ReturnType<typeof setTimeout> | null = null;
  private validationTimer: ReturnType<typeof setInterval> | null = null;
  private revision = 0;
  private configurationRevision = 0;
  private overview: ApplicationOverview | null = null;
  private snapshotValue: ApplicationSnapshot | null = null;
  private unreadSessionIdsValue: string[] = [];
  private error = "";
  private readMarkers: ReadMarkers | undefined;
  private readonly completedSessions = new Set<string>();
  private readonly localActivities = new Map<string, Set<symbol>>();
  private readonly onStorage = (event: StorageEvent) => {
    if (!this.readMarkers || event.key !== this.readMarkers.key) return;
    this.readMarkers.refresh(); this.rebuildSnapshot(); this.emit();
  };

  constructor(client: ApplicationClient, budget = presentationBudget("web")) {
    this.client = client;
    // Keep a count guard for tiny resources, but scale it with the host's
    // budget. Indexed pages, not each constituent message, occupy LRU slots.
    this.cache = new ResourceCache(budget, Math.max(2048, Math.floor(budget / (32 * 1024))));
    this.archive = new TimelineArchive(this.cache);
    this.cache.pin(projectDirectoryKey);
  }
  get version(): number { return this.revision; }
  get configurationVersion(): number { return this.configurationRevision; }
  get lastAppliedCursor(): string { return this.cursor; }
  get lastError(): string { return this.error; }
  get snapshot(): ApplicationSnapshot | null { return this.snapshotValue; }
  get unreadSessionIds(): string[] { return this.unreadSessionIdsValue; }

  markRead(id: string): void {
    const view = this.session(id);
    if (view && this.readMarkers?.markRead(view.metadata.info)) { this.rebuildSnapshot(); this.emit(); }
  }

  beginLocalActivity(id: string): () => void {
    const token = Symbol(), pending = this.localActivities.get(id) ?? new Set();
    pending.add(token); this.localActivities.set(id, pending);
    this.rebuildSnapshot(); this.emit();
    return () => {
      pending.delete(token);
      if (pending.size === 0) this.localActivities.delete(id);
      this.rebuildSnapshot(); this.emit();
    };
  }
  get hasMoreProjects(): boolean { return Boolean(this.cache.peek<ProjectDirectoryWindow>(projectDirectoryKey)?.next); }
  observe(listener: Listener): () => void { this.listeners.add(listener); return () => this.listeners.delete(listener); }
  observeStreaming(listener: Listener): () => void { this.streamingListeners.add(listener); return () => { this.streamingListeners.delete(listener); }; }
  streamingMessage(id: string): AgentMessage | null {
    const view = this.session(id);
    const raw = view?.window.following ? view.live.streaming : null;
    if (!raw) {
      this.streamingMessages.delete(id);
      return null;
    }
    const cached = this.streamingMessages.get(id);
    if (cached && cached.raw === raw) return cached.message;
    const message: AgentMessage = { ...raw.message, id: raw.id };
    this.streamingMessages.set(id, { raw, message });
    return message;
  }
  observeEvents(listener: (event: ApplicationEventEnvelope) => void): () => void { this.eventListeners.add(listener); return () => this.eventListeners.delete(listener); }
  isMissing(id: string): boolean { return this.cache.peek(JSON.stringify(["missing", id])) === true; }
  session(id: string): SessionReadView | undefined { return this.cache.peek(viewKey(id)); }
  navigation(id: string): NavigationIndex | undefined { return this.cache.peek(navigationKey(id)); }
  directory(project: string, search = "", environmentId?: string): DirectoryWindow | undefined {
    return this.cache.peek(directoryKey(project, search, environmentId));
  }
  runDetails(id: string, runId: string): RunDetailWindow | undefined {
    const generation = this.session(id)?.window.version.generation;
    return generation ? this.cache.peek(runWindowKey(id, generation, runId)) : undefined;
  }
  private protectedEntries(id: string, generation: string, runId?: string, paging = false): Set<string> {
    const scope = JSON.stringify([id, generation]);
    const reading = this.scroll.get(scope);
    // A pinned reader follows live appends. Page fills, including a cache hit
    // before the first scroll commit, must still protect the visible tail.
    if (reading?.bottom && !paging) return new Set();
    const sample = this.visibleEntries.get(scope);
    if (sample) return sample(runId, paging);
    return new Set(reading?.entryId ? [reading.entryId] : []);
  }

  // Only an explicit selection resets the reading target. Remounting the same
  // conversation (panels, transient host changes) retains the viewport anchor.
  prepareOpen(id: string): boolean {
    this.cache.forget(JSON.stringify(["history-focus", id]));
    for (const key of this.scroll.keys()) if (JSON.parse(key)[0] === id) this.scroll.delete(key);
    const current = this.session(id);
    if (!current) return false;
    this.scroll.set(JSON.stringify([id, current.window.version.generation]), { entryId: "", offset: 0, bottom: true });
    const window = current.window, last = window.pages.at(-1)?.runs.at(-1);
    const detail = last && this.runDetails(id, last.id);
    return !window.following || window.latestAvailable || !!window.preview || hasNewer(window)
      || !!detail && (!detail.following || detail.latestAvailable || hasNewer(detail));
  }

  runFollowsLive(id: string, runId: string): boolean {
    const view = this.session(id), detail = this.runDetails(id, runId);
    const run = view?.window.pages.at(-1)?.runs.at(-1);
    return Boolean(view?.window.following && run?.id === runId && detail?.following
      && !detail.latestAvailable && detail.end === detail.total && detail.run.lastEntryId === run.lastEntryId);
  }
  watchRun(id: string, runId: string): () => void {
    const generation = this.session(id)?.window.version.generation ?? "";
    const key = runWindowKey(id, generation, runId), release = this.cache.pin(key);
    this.visibleRuns.set(key, (this.visibleRuns.get(key) ?? 0) + 1);
    return () => {
      const count = this.visibleRuns.get(key) ?? 0;
      if (count > 1) this.visibleRuns.set(key, count - 1); else this.visibleRuns.delete(key);
      release();
    };
  }
  focusedEntry(id: string): { runId: string; entryId: string; serial: number } | undefined {
    return this.cache.peek(JSON.stringify(["history-focus", id]));
  }
  containsEntry(id: string, entryId: string): boolean {
    const window = this.session(id)?.window;
    if (!window) return false;
    if (window.pages.some((page) => page.items.some((item) => item.node.id === entryId))) return true;
    return window.pages.flatMap((page) => page.runs).some((run) => this.runDetails(id, run.id)?.pages.some((page) => page.items.some((item) => item.node.id === entryId)));
  }
  watchDirectory(project: string, search = "", environmentId?: string): () => void {
    const key = directoryKey(project, search, environmentId);
    this.visibleDirectories.set(key, (this.visibleDirectories.get(key) ?? 0) + 1);
    const unpin = this.cache.pin(key);
    return () => {
      const count = this.visibleDirectories.get(key) ?? 0;
      if (count > 1) this.visibleDirectories.set(key, count - 1); else this.visibleDirectories.delete(key);
      unpin();
    };
  }
  draftKey(id: string, generation: string, entryId: string): string { return JSON.stringify([id, generation, entryId]); }

  async start(): Promise<void> {
    if (this.running) return;
    this.running = true;
    if (typeof window !== "undefined") window.addEventListener("storage", this.onStorage);
    const lifecycle = ++this.lifecycle;
    try {
      if (!this.cursor) {
        const result = await this.readApplication("overview", {}, true);
        if (lifecycle !== this.lifecycle) return;
        if (!result.cursor) throw new Error("服务端未返回事件同步起点");
        this.acceptOverview(result.data);
        this.cursor = result.cursor;
        this.rebuildSnapshot();
      }
      if (lifecycle !== this.lifecycle) return;
      if (this.needsBaseline) await this.recover(); else this.openStream();
      this.validationTimer = setInterval(() => { void this.validateVisible().catch((error) => this.fail(error)); }, revalidateAfter);
    } catch (error) { this.running = false; this.fail(error); throw error; }
  }

  stop(): void {
    this.running = false;
    if (typeof window !== "undefined") window.removeEventListener("storage", this.onStorage);
    this.lifecycle++;
    this.streamSerial++;
    this.subscription?.close();
    this.subscription = null;
    this.cancelScheduledEmit();
    this.streamingMessages.clear();
    if (this.validationTimer) clearInterval(this.validationTimer);
    if (this.refreshTimer) clearTimeout(this.refreshTimer);
    if (this.recoveryTimer) clearTimeout(this.recoveryTimer);
    this.recoveryTimer = null;
    this.validationTimer = this.refreshTimer = null;
    // Data and its applied cursor survive a remount together. In-flight reads
    // are invalidated so a stopped connection cannot publish an old baseline.
    this.cache.invalidate((key) => key.startsWith('["session"') || key.startsWith('["application"'));
    this.buffer = [];
    this.bufferBytes = 0;
    this.sessionFlights.clear();
    this.navigationFlights.clear();
    this.runFlights.clear();
  }

  select(owner: symbol, id: string | null): void {
    const previous = this.scopes.get(owner);
    if (previous === id || !previous && !id) return;
    this.scopePins.get(owner)?.();
    this.scopePins.delete(owner);
    if (id) this.cache.forget(JSON.stringify(["missing", id]));
    if (id) {
      this.scopes.set(owner, id);
      const releaseView = this.cache.pin(viewKey(id)), releaseNavigation = this.cache.pin(navigationKey(id));
      const releaseTools = this.cache.pin(configurationKey("tools", id));
      this.scopePins.set(owner, () => { releaseView(); releaseNavigation(); releaseTools(); });
      // Details omitted by the previous scope must be validated, even when a
      // global cursor is already at the current event-stream frontier.
      this.invalidateSession(id, false);
    } else this.scopes.delete(owner);
    if (previous && !this.selectedIDs().includes(previous)) this.cancelHistoryNavigation(previous);
    if (this.running) {
      if (this.recovering) this.recoveryAgain = true;
      else if (this.needsBaseline) void this.recover().catch((error) => this.fail(error));
      else this.openStream();
    }
    if (id) this.schedule();
  }

  private selectedIDs(): string[] { return [...new Set(this.scopes.values())].sort(); }

  private openStream(after = this.cursor): void {
    if (!this.running) return;
    const serial = ++this.streamSerial;
    this.subscription?.close();
    this.subscription = this.client.subscribe(after, {
      onEvent: (envelope) => { if (serial === this.streamSerial) this.receive({ envelope }); },
      onConnected: (cursor) => { if (serial === this.streamSerial) this.receive({ connected: cursor }); },
      onReset: (_revision, reason) => {
        if (serial !== this.streamSerial) return;
        // Keep the old checkpoint until a new resource baseline is installed.
        void this.recover(reason).catch((error) => this.fail(error));
      },
    }, this.selectedIDs());
    void this.subscription.ready.catch((error) => {
      if (serial !== this.streamSerial) return;
      this.fail(error);
      void this.recover().catch((failure) => this.fail(failure));
    });
  }

  private receive(value: BufferedEvent): void {
    if (this.holds > 0) {
      this.bufferBytes += retainedBytes(value);
      if (this.bufferBytes > maxBufferedBytes || this.buffer.length >= 2048) {
        this.overflowed = true;
        this.buffer = [];
      } else if (!this.overflowed) this.buffer.push(value);
      return;
    }
    if (this.needsBaseline) return;
    if ("connected" in value) {
      const [epoch] = cursorParts(value.connected), [previousEpoch] = cursorParts(this.cursor);
      if (this.cursor && epoch !== previousEpoch) { void this.recover().catch((error) => this.fail(error)); return; }
      if (isAfter(value.connected, this.cursor)) this.cursor = value.connected;
      this.error = "";
      this.emit();
      return;
    }
    const envelope = value.envelope;
    if (!envelope.cursor) { void this.recover("事件缺少同步游标").catch((error) => this.fail(error)); return; }
    const [epoch] = cursorParts(envelope.cursor), [previousEpoch] = cursorParts(this.cursor);
    if (this.cursor && epoch !== previousEpoch) { void this.recover().catch((error) => this.fail(error)); return; }
    if (!isAfter(envelope.cursor, this.cursor)) return;
    const update = this.applyEvent(envelope);
    this.cursor = envelope.cursor;
    for (const listener of this.eventListeners) listener(envelope);
    if (update === "streaming") this.scheduleEmit(false);
    else if (update === "throttled") this.scheduleEmit(true);
    else if (update === "full") this.emit();
    this.schedule();
  }

  private hold(): () => void {
    this.holds++;
    return () => {
      this.holds--;
      if (this.holds !== 0) return;
      const buffered = this.buffer;
      this.buffer = [];
      this.bufferBytes = 0;
      if (this.overflowed) {
        this.overflowed = false;
        void this.recover("读取期间的事件过多，正在校验当前资源").catch((error) => this.fail(error));
      } else for (const value of buffered) this.receive(value);
    };
  }

  private recover(reason?: string): Promise<void> {
    this.needsBaseline = true;
    if (this.recovering) { this.recoveryAgain = true; return this.recovering; }
    if (!this.running) return Promise.resolve();
    if (this.recoveryTimer) clearTimeout(this.recoveryTimer);
    this.recoveryTimer = null;
    this.subscription?.close();
    this.subscription = null;
    this.streamSerial++;
    this.error = reason ?? "正在恢复同步";
    this.buffer = [];
    this.bufferBytes = 0;
    this.overflowed = this.recoveryAgain = false;
    const lifecycle = this.lifecycle;
    const release = this.hold();
    const work = (async () => {
      this.cache.invalidate((key) => key.startsWith('["application"') || key.startsWith('["session"'));
      const selected = this.selectedIDs();
      for (const id of selected) this.dirtySessions.add(id);
      const baseline = await this.readApplication("overview", {}, true);
      if (lifecycle !== this.lifecycle || !this.running) return;
      if (!baseline.cursor) throw new Error("服务端未返回恢复起点");
      // Subscribe at the candidate baseline, while keeping the applied cursor
      // unchanged until all selected resources have successfully validated.
      this.openStream(baseline.cursor);
      this.acceptOverview(baseline.data);
      const results = await Promise.allSettled([
        ...selected.map((id) => this.loadSession(id, true)), this.refreshLoadedDirectories(),
      ]);
      if (lifecycle !== this.lifecycle || !this.running) return;
      const failure = results.find((result) => result.status === "rejected" && !isMissing(result.reason));
      if (failure?.status === "rejected") throw failure.reason;
      if (this.recoveryAgain || this.overflowed) return;
      this.cursor = baseline.cursor;
      this.needsBaseline = false;
      this.recoveryAttempts = 0;
      this.rebuildSnapshot();
      this.error = "";
    })();
    const done = work.finally(() => {
      if (this.recovering === done) this.recovering = null;
      if (this.needsBaseline && lifecycle === this.lifecycle) {
        this.subscription?.close();
        this.subscription = null;
        this.streamSerial++;
        this.buffer = [];
        this.bufferBytes = 0;
        this.overflowed = false;
        if (this.running) {
          const delay = this.recoveryAgain ? 0 : Math.min(5000, 500 * 2 ** Math.min(this.recoveryAttempts++, 4));
          this.recoveryTimer = setTimeout(() => {
            this.recoveryTimer = null;
            void this.recover().catch((error) => this.fail(error));
          }, delay);
        }
      }
      release();
      this.emit();
    });
    this.recovering = done;
    return done;
  }

  private readApplication<K extends keyof ApplicationResources>(kind: K, query: ApplicationReadRequest = {}, force = false): Promise<ResourceResponse<ApplicationResources[K]> & { data: ApplicationResources[K] }> {
    return this.cache.read(applicationKey(kind, query), (known) => this.client.readApplicationResource(kind, query, known), { force });
  }

  read<K extends keyof SessionResources>(id: string, kind: K, query: ReadResourceRequest = {}, force = false): Promise<ResourceResponse<SessionResources[K]> & { data: SessionResources[K] }> {
    return this.cache.read(resourceKey(id, kind, query), (known) => this.client.readResource(id, kind, query, known), { force });
  }

  async cached<T>(scope: string, id: string, load: () => Promise<T>, force = false): Promise<T> {
    const result = await this.cache.read(configurationKey(scope, id), async () => ({ token: "", data: await load() }), { force, maxAge: revalidateAfter });
    return result.data;
  }

  // get_tools already admits the Runtime. A confirmed writer conflict is a
  // cacheable read-only outcome; an inactive live snapshot alone is not.
  isSessionReadOnly(id: string): boolean {
    return this.cache.peek(configurationKey("tools", id)) === null;
  }

  async sessionTools(id: string, retryReadOnly = false): Promise<ToolEntry[] | null> {
    const wasReadOnly = this.isSessionReadOnly(id);
    const tools = await this.cached("tools", id, async () => {
      try { return (await this.client.dispatch<ToolEntry[]>(id, { type: "get_tools" })) ?? []; }
      catch (error) { if (isWriterConflict(error)) return null; throw error; }
    }, retryReadOnly && wasReadOnly);
    if (wasReadOnly !== (tools === null)) this.emit();
    return tools;
  }

  noteWriterConflict(id: string, error: unknown): boolean {
    if (!isWriterConflict(error)) return false;
    if (!this.isSessionReadOnly(id)) {
      this.cache.put(configurationKey("tools", id), null);
      this.emit();
    }
    return true;
  }

  invalidateConfiguration(id?: string): void {
    this.cache.invalidate((key) => key.startsWith('["configuration"') && (!id || key.includes(JSON.stringify(id))));
    this.configurationRevision++;
  }

  async refreshOverview(force = false): Promise<ApplicationSnapshot> {
    const result = await this.readApplication("overview", {}, force);
    this.acceptOverview(result.data);
    this.rebuildSnapshot();
    this.emit();
    return this.snapshotValue!;
  }

  setEnvironments(environments: EnvironmentInfo[]): void {
    if (!this.overview) return;
    this.overview = { ...this.overview, environments: sortEnvironments(environments) };
    this.rebuildSnapshot();
    this.emit();
  }

  private acceptOverview(value: ApplicationOverview): void {
    this.readMarkers ??= new ReadMarkers(JSON.stringify([this.client.kind, this.client.endpoint, value.agentDir]));
    this.overview = value;
    if (value.directory) this.installProjectPage(value.directory, false);
  }

  private installProjectPage(page: ProjectDirectoryPage, more: boolean): void {
    const previous = this.cache.peek<ProjectDirectoryWindow>(projectDirectoryKey);
    let pages = more && previous ? [...previous.pages, page] : [page];
    if (!more && previous) pages = previous.pages[0]?.version === page.version ? [page, ...previous.pages.slice(1)] : previous.pages;
    const projects = new Map(
      pages.flatMap((item) => item.projects).map((item) => [projectKey(item.project.path, item.project.environmentId), item.project]),
    );
    for (const item of page.projects) {
      const envId = normalizeEnvironmentId(item.project.environmentId);
      projects.set(projectKey(item.project.path, envId), item.project);
      const key = directoryKey(item.project.path, "", envId);
      const old = this.directory(item.project.path, "", envId);
      const head = item.sessions;
      const window = !old ? this.directoryWindow([head], {})
        : old.pages[0]?.version === head.version ? this.directoryWindow([head, ...old.pages.slice(1)], old.overrides)
          : this.directoryWindow(old.pages, { ...old.overrides, ...Object.fromEntries(head.sessions.map((info) => [info.id, info])) });
      this.directoryQueries.set(key, { project: item.project.path, search: "", environmentId: envId });
      this.cache.put(key, window);
      this.cache.put(applicationKey("directory", directoryReadQuery(item.project.path, "", directoryLimit, envId)), head);
    }
    this.cache.put(projectDirectoryKey, {
      pages,
      projects: [...projects.values()].sort(
        (a, b) =>
          b.modified.localeCompare(a.modified)
          || a.path.localeCompare(b.path)
          || normalizeEnvironmentId(a.environmentId).localeCompare(normalizeEnvironmentId(b.environmentId)),
      ),
      next: pages.at(-1)?.next ?? (page.total > projects.size ? page.next : undefined),
    } satisfies ProjectDirectoryWindow);
  }

  async loadProjects(): Promise<void> {
    const previous = this.cache.peek<ProjectDirectoryWindow>(projectDirectoryKey);
    if (previous && !previous.next) return;
    try {
      const page = (await this.readApplication("projects", { limit: projectLimit, sessionLimit: directoryLimit, ...(previous?.next ? { cursor: previous.next } : {}) })).data;
      this.installProjectPage(page, Boolean(previous));
    } catch (error) {
      if (!isConflict(error)) throw error;
      this.cache.forget(projectDirectoryKey);
      let next: string | undefined;
      do {
        const page = (await this.readApplication("projects", { limit: projectLimit, sessionLimit: directoryLimit, ...(next ? { cursor: next } : {}) }, true)).data;
        this.installProjectPage(page, Boolean(next)); next = page.next;
      } while (next && (this.cache.peek<ProjectDirectoryWindow>(projectDirectoryKey)?.projects.length ?? 0) < (previous?.projects.length ?? projectLimit) + projectLimit);
    }
    this.rebuildSnapshot(); this.emit();
  }

  async loadDirectory(project: string, search = "", more = false, force = false, environmentId?: string): Promise<DirectoryWindow> {
    const envScope = project
      ? normalizeEnvironmentId(environmentId)
      : (environmentId ? normalizeEnvironmentId(environmentId) : undefined);
    const key = directoryKey(project, search, envScope), previous = this.directory(project, search, envScope);
    for (const candidate of this.directoryQueries.keys()) if (!this.cache.peek(candidate) && !this.visibleDirectories.has(candidate)) this.directoryQueries.delete(candidate);
    this.directoryQueries.set(key, { project, search, environmentId: envScope });
    if (!more && !force && previous && this.cache.isFresh(applicationKey("directory", directoryReadQuery(project, search, directoryLimit, envScope)), revalidateAfter)) return previous;
    const cursor = more ? previous?.next : undefined;
    if (more && !cursor && previous) return previous;
    let page: SessionDirectoryPage;
    try { page = (await this.readApplication("directory", directoryReadQuery(project, search, cursor ? directoryMoreLimit : directoryLimit, envScope, cursor), force)).data; }
    catch (error) { if (more && isConflict(error)) {
      const pages: SessionDirectoryPage[] = [];
      let next: string | undefined;
      do {
        const result = (await this.readApplication("directory", directoryReadQuery(project, search, next ? directoryMoreLimit : directoryLimit, envScope, next), true)).data;
        pages.push(result); next = result.next;
      } while (next && pages.reduce((count, item) => count + item.sessions.length, 0) < (previous?.sessions.length ?? directoryLimit));
      const value = this.directoryWindow(pages, {});
      this.cache.put(key, value); this.rebuildSnapshot(); this.emit(); return value;
    } throw error; }
    let pages = cursor && previous ? [...previous.pages, page] : [page];
    let overrides = cursor && previous ? previous.overrides : {};
    if (!cursor && previous) {
      if (previous.pages[0]?.version === page.version) pages = previous.pages;
      else {
        pages = previous.pages;
        overrides = { ...previous.overrides };
        for (const info of page.sessions) overrides[info.id] = info;
      }
    }
    const value = this.directoryWindow(pages, overrides);
    this.cache.put(key, value);
    this.rebuildSnapshot();
    this.emit();
    return value;
  }

  private directoryWindow(pages: SessionDirectoryPage[], overrides: Record<string, SessionInfo | null>): DirectoryWindow {
    const byID = new Map(pages.flatMap((page) => page.sessions).map((session) => [session.id, session]));
    for (const [id, value] of Object.entries(overrides)) { if (value) byID.set(id, value); else byID.delete(id); }
    const sessions = [...byID.values()].sort((a, b) => b.modified.localeCompare(a.modified) || a.id.localeCompare(b.id));
    const first = pages[0]!, last = pages[pages.length - 1]!;
    return { pages, sessions, overrides, total: last.total, start: first.start, next: last.next };
  }

  private patchSummary(id: string, info: SessionInfo | null): void {
    for (const [key, query] of this.directoryQueries) {
      const value = this.cache.peek<DirectoryWindow>(key);
      if (!value) { this.directoryQueries.delete(key); continue; }
      const present = value.sessions.some((session) => session.id === id);
      // Retain updates for loaded rows. New rows are admitted through the
      // directory head, so unrelated session events cannot grow this map.
      if (!present) {
        this.cache.invalidate(applicationKey("directory", directoryReadQuery(query.project, query.search, directoryLimit, query.environmentId)));
        continue;
      }
      const match = info && projectMatches(query.project, info, query.environmentId) && searchMatches(query.search, info);
      this.cache.put(key, this.directoryWindow(value.pages, { ...value.overrides, [id]: match ? info : null }));
    }
  }

  private rebuildSnapshot(): void {
    if (!this.overview) return;
    const sessions = new Map<string, SessionInfo>();
    for (const key of this.directoryQueries.keys()) {
      for (const value of this.cache.peek<DirectoryWindow>(key)?.sessions ?? []) sessions.set(value.id, value);
    }
    for (const id of this.selectedIDs()) {
      const view = this.session(id);
      if (view) sessions.set(id, view.metadata.info);
    }
    for (const info of sessions.values()) {
      this.readMarkers?.initialize(info, this.completedSessions.has(info.id));
      this.completedSessions.delete(info.id);
    }
    this.snapshotValue = { revision: cursorParts(this.cursor)[1] || 0, cursor: this.cursor, ...this.overview,
      projects: this.cache.peek<ProjectDirectoryWindow>(projectDirectoryKey)?.projects ?? this.overview.projects, sessions: [...sessions.values()],
      runningSessionIds: [...new Set([...this.overview.runningSessionIds, ...this.localActivities.keys()])].sort() };
    const running = new Set(this.snapshotValue.runningSessionIds);
    const nextUnread = this.snapshotValue.sessions
      .filter((info) => !running.has(info.id) && this.readMarkers?.unread(info))
      .map((info) => info.id);
    if (
      nextUnread.length !== this.unreadSessionIdsValue.length
      || nextUnread.some((id, index) => id !== this.unreadSessionIdsValue[index])
    ) {
      this.unreadSessionIdsValue = nextUnread;
    }
  }

  invalidateSession(id: string, history = true): void {
    this.cache.invalidate(resourceKey(id, "live"));
    if (history) this.cache.invalidate(resourceKey(id, "metadata"));
    if (this.session(id) || this.selectedIDs().includes(id)) this.dirtySessions.add(id);
  }

  loadSession(id: string, force = false): Promise<SessionReadView> {
    if (force) this.invalidateSession(id);
    const pending = this.sessionFlights.get(id);
    if (pending) return pending;
    const previous = this.session(id);
    if (!force && previous && !this.dirtySessions.has(id) && this.cache.isFresh(resourceKey(id, "metadata"), revalidateAfter) && this.cache.isFresh(resourceKey(id, "live"), revalidateAfter)) return Promise.resolve(previous);
    const release = this.hold(), lifecycle = this.lifecycle, navigation = this.navigationRequests.get(id) ?? 0;
    const work = this.readSessionBaseline(id).then((view) => {
      if (lifecycle !== this.lifecycle) return view;
      const current = this.session(id);
      if (current && current.window !== previous?.window && navigation !== (this.navigationRequests.get(id) ?? 0)
        && current.window.version.generation === view.window.version.generation) {
        const head = view.live.active && view.live.history ? view.live.history : { ...view.metadata.version, leafId: view.metadata.leafId };
        view = { ...view, window: { ...current.window, latestAvailable: current.window.latestAvailable
          || !sameVersion(current.window.version, head) || current.window.anchorId !== (head.leafId ?? "") } };
      }
      this.cache.forget(JSON.stringify(["missing", id]));
      if (this.drafts.size > 0) {
        for (const page of view.window.pages) for (const item of page.items) {
          const key = this.draftKey(id, view.window.version.generation, item.node.id), draft = this.drafts.get(key);
          if (draft && !draft.contentToken && item.node.contentToken) this.drafts.set(key, { ...draft, contentToken: item.node.contentToken });
        }
      }
      const prevOverview = this.overview;
      if (view.live.state) this.updateRunning(id, view.live.state);
      const sameWindowAndMetadata = Boolean(current && current.metadata === view.metadata && current.window === view.window);
      const onlyStreamingChanged = Boolean(
        sameWindowAndMetadata
        && current
        && current.pending === view.pending
        && current.controls === view.controls
        && current.live.state === view.live.state
        && current.live.toolsRunning === view.live.toolsRunning
        && current.live.latestUsage === view.live.latestUsage,
      );
      if (sameWindowAndMetadata && current) {
        const liveDelta = view.live === current.live
          ? 0
          : onlyStreamingChanged
            ? retainedBytes(view.live.streaming) - retainedBytes(current.live.streaming)
            : retainedBytes(view.live) - retainedBytes(current.live);
        const pendingDelta = view.pending === current.pending
          ? 0
          : retainedBytes(view.pending) - retainedBytes(current.pending);
        this.cache.patch(viewKey(id), view, liveDelta + pendingDelta);
      } else {
        this.cache.put(viewKey(id), view);
      }
      if (
        !force
        && current
        && onlyStreamingChanged
        && !this.resetSessions.has(id)
        && !this.error
        && this.overview === prevOverview
        && current.live.active === view.live.active
        && current.live.errorMessage === view.live.errorMessage
        && sameVersion(current.live.history, view.live.history)
        && current.live.history?.leafId === view.live.history?.leafId
        && Boolean(current.live.streaming)
        && Boolean(view.live.streaming)
        && streamingToolCallSignature(current.live.streaming?.message) === streamingToolCallSignature(view.live.streaming?.message)
      ) {
        this.dirtySessions.delete(id);
        if (view.live.streaming !== current.live.streaming) this.scheduleEmit(false);
        return view;
      }
      this.resetSessions.delete(id);
      if (this.selectedIDs().includes(id)) {
        if (view.live.active || this.isSessionReadOnly(id)) void this.ensureNavigation(id).catch((error) => this.fail(error));
        void this.restoreEditingSource(id, view.window.version.generation).catch((error) => this.fail(error));
      }
      this.dirtySessions.delete(id);
      this.patchSummary(id, view.metadata.info);
      this.rebuildSnapshot();
      this.error = "";
      this.emit();
      return view;
    }).catch((error) => {
      if (lifecycle === this.lifecycle && isMissing(error)) this.markMissing(id);
      throw error;
    });
    const done = work.finally(() => { if (this.sessionFlights.get(id) === done) this.sessionFlights.delete(id); release(); });
    this.sessionFlights.set(id, done);
    return done;
  }

  async refreshSession(id: string): Promise<SessionReadView> {
    await this.sessionFlights.get(id)?.catch(() => undefined);
    const view = this.session(id);
    this.cancelHistoryNavigation(id);
    this.resetSessions.add(id);
    this.cache.invalidate((key) => {
      const parts = JSON.parse(key);
      return parts[0] === "session" && parts[1] === id;
    });
    this.cache.forget(navigationKey(id));
    this.cache.forget(tailKey(id));
    this.cache.forget((key) => { const parts = JSON.parse(key); return (parts[0] === "run-window" || parts[0] === "entry") && parts[1] === id; });
    for (const [key, serial] of this.runRequests) if (JSON.parse(key)[1] === id) this.runRequests.set(key, serial + 1);
    this.invalidateConfiguration(id);
    if (view) this.invalidateConfiguration(view.metadata.info.cwd);
    const result = await this.loadSession(id, true);
    this.cache.put(JSON.stringify(["history-focus", id]), { runId: "", entryId: "", serial: this.navigationRequests.get(id) ?? 0 });
    this.emit();
    return result;
  }

  private async readSessionBaseline(id: string): Promise<SessionReadView> {
    const navigation = this.navigationRequests.get(id) ?? 0;
    for (let attempt = 0; attempt < 3; attempt++) {
      const [metadataResult, liveResult] = await Promise.all([this.read(id, "metadata"), this.read(id, "live")]);
      const metadata = metadataResult.data, live = liveResult.data;
      const head = live.active && live.history ? live.history : { ...metadata.version, leafId: metadata.leafId };
      if (metadata.version.generation !== head.generation) { this.invalidateSession(id); continue; }
      const old = this.session(id);
      let window = this.resetSessions.has(id) ? undefined : old?.window;
      try {
        if (!window || window.version.generation !== head.generation) {
          this.cache.forget(navigationKey(id));
          this.cache.forget(tailKey(id));
          window = makeWindow([await this.runs(id, { at: head, leafId: head.leafId ?? "" })], true);
        } else if (window.preview) {
          window = { ...window, latestAvailable: true };
        } else if (!sameVersion(window.version, head) || window.anchorId !== (head.leafId ?? "")) {
          // Synchronize the newest interval even when the reader has jumped
          // elsewhere. It is evictable, unlike the active reading interval.
          const latest = window.following ? window : this.cache.peek<HistoryWindow>(tailKey(id));
          const tail = await this.runs(id, { at: head, leafId: head.leafId ?? "", afterId: latest?.anchorId ?? window.anchorId });
          if (!tail.connected) {
            this.cache.forget(navigationKey(id));
            this.cache.forget(tailKey(id));
            this.cache.forget((key) => { const parts = JSON.parse(key); return parts[0] === "run-window" && parts[1] === id; });
            this.navigationRequests.set(id, (this.navigationRequests.get(id) ?? 0) + 1);
            window = makeWindow([tail], true);
          } else {
            const visible = window.following ? this.protectedEntries(id, head.generation) : new Set<string>();
            const reading = this.scroll.get(JSON.stringify([id, head.generation]));
            const next = syncOverview(window, latest, tail, visible, !!reading?.bottom);
            if (next.latest) this.cache.put(tailKey(id), next.latest);
            window = next.window;
          }
        }
      } catch (error) {
        if (isConflict(error) && attempt < 2) { this.invalidateSession(id); continue; }
        throw error;
      }
      this.forgetOldGeneration(id, head.generation);
      // Refresh visible process windows before replacing pending receipts. The
      // completed tool/assistant must not disappear between these two reads.
      for (const run of window.pages.flatMap((page) => page.runs)) {
        if (navigation !== (this.navigationRequests.get(id) ?? 0)) break;
        const key = runWindowKey(id, head.generation, run.id);
        let detail = this.cache.peek<RunDetailWindow>(key);
        // A newly accepted user-only group is already complete in the overview.
        // Seed that exact range before it mounts, so the live process can append
        // to it without a redundant cold read or dropping pending receipts.
        if (!detail && run.header.role === "user" && run.end === run.start + 1 && run.lastEntryId === run.header.id && run.processCount === 0) {
          const header = window.pages.flatMap((page) => page.items).find((item) => item.node.id === run.header.id);
          if (header?.message) {
            detail = makeRunWindow([{ sessionId: id, version: window.version, anchorId: window.anchorId, run,
              items: [header], start: 0, end: 1, total: 1, connected: true }], true);
            this.cache.put(key, detail);
          }
        }
        if (!detail || detail.run.lastEntryId === run.lastEntryId) continue;
        if (!window.following || !detail.following || !this.visibleRuns.has(key) || this.runFlights.has(key)) {
          this.cache.put(key, { ...detail, latestAvailable: true });
          continue;
        }
        const page = await this.history(id, { runId: run.id, at: window.version, leafId: window.anchorId,
          afterId: detail.pages.at(-1)?.items.at(-1)?.node.id });
        if (this.cache.peek(key) !== detail || navigation !== (this.navigationRequests.get(id) ?? 0)) continue;
        this.cache.put(key, syncRun(detail, page, this.protectedEntries(id, head.generation, run.id)));
      }
      const rawPending = live.pending ?? [];
      const pending = rawPending.length === 0
        ? (old?.pending.length === 0 ? old.pending : emptyPending)
        : (old && sameJSONValue(old.pending, rawPending) ? old.pending : [...rawPending]);
      const stabilizedMetadata = old && sameJSONValue(old.metadata, metadata) ? old.metadata : metadata;
      let stabilizedLive = live;
      if (old) {
        const state = sameJSONValue(old.live.state, live.state) ? old.live.state : live.state;
        const toolsRunning = sameJSONValue(old.live.toolsRunning, live.toolsRunning) ? old.live.toolsRunning : live.toolsRunning;
        const latestUsage = sameJSONValue(old.live.latestUsage, live.latestUsage) ? old.live.latestUsage : live.latestUsage;
        const streaming = sameJSONValue(old.live.streaming, live.streaming) ? old.live.streaming : live.streaming;
        if (
          state !== live.state
          || toolsRunning !== live.toolsRunning
          || latestUsage !== live.latestUsage
          || streaming !== live.streaming
        ) {
          stabilizedLive = { ...live, state, toolsRunning, latestUsage, streaming };
        }
      }
      return { metadata: stabilizedMetadata, live: stabilizedLive, window, pending, controls: old?.controls };
    }
    throw new Error("会话正在切换，读取尚未稳定");
  }

  private forgetOldGeneration(id: string, generation: string): void {
    const old = this.session(id);
    if (!old || old.metadata.version.generation === generation) return;
    this.cache.forget((key) => {
      const parts: unknown[] = JSON.parse(key);
      if (parts[1] !== id) return false;
      if (parts[0] === "entry" || parts[0] === "run-window") return parts[2] !== generation;
      if (parts[0] !== "session" || parts[2] === "metadata" || parts[2] === "live") return false;
      return !key.includes(generation);
    });
    this.invalidateConfiguration(id);
  }

  hasCachedPage(id: string, direction: "older" | "newer", runId?: string): boolean {
    const window = runId ? this.runDetails(id, runId) : this.session(id)?.window;
    return !!window && this.archive.covers(window, direction);
  }

  // Prefetch consults the same range index as navigation. Otherwise merely
  // approaching a previously read edge would re-download a shifted cursor.
  async warmPage(id: string, cursor: string, runId?: string): Promise<void> {
    const window = runId ? this.runDetails(id, runId) : this.session(id)?.window;
    if (!window || cursor !== window.older && cursor !== window.newer) return;
    if (this.archive.covers(window, cursor === window.older ? "older" : "newer")) return;
    if (runId) await this.history(id, { cursor, runId });
    else await this.runs(id, { cursor });
  }

  private async history(id: string, query: ReadResourceRequest): Promise<HistoryPage> {
    const request = { limit: pageLimit, maxBytes: pageBytes, ...query };
    const page = (await this.read(id, "history", request)).data;
    this.archive.remember(resourceKey(id, "history", request), page, query.direction ? undefined : query.afterId);
    return page;
  }

  private async runs(id: string, query: ReadResourceRequest): Promise<RunsPage> {
    const request = { limit: pageLimit, maxBytes: pageBytes, ...query };
    const page = (await this.read(id, "runs", request)).data;
    if (!query.metadataOnly) this.archive.remember(resourceKey(id, "runs", request), page,
      query.direction ? undefined : query.afterId);
    return page;
  }

  async pageHistory(id: string, direction: "older" | "newer" | "latest", aroundId?: string): Promise<void> {
    this.cancelHistoryNavigation(id);
    const serial = this.navigationRequests.get(id)!;
    const value = await this.loadSession(id);
    const previous = value.window;
    if (this.navigationRequests.get(id) !== serial) return;
    let page: RunsPage;
    let latest: HistoryWindow | undefined;
    let preview = false;
    if (direction === "latest" || aroundId) {
      const head = value.live.active && value.live.history ? value.live.history : { ...value.metadata.version, leafId: value.metadata.leafId };
      const cached = previous.following ? previous : this.cache.peek<HistoryWindow>(tailKey(id));
      const current = cached && sameVersion(cached.version, head) && cached.anchorId === (head.leafId ?? "") ? cached : undefined;
      if (!aroundId) latest = current;
      const retained = aroundId && current ? this.archive.around(current, aroundId) : latest?.pages.at(-1);
      try { page = retained ?? await this.runs(id, { at: head, leafId: head.leafId ?? "", ...(aroundId ? { aroundId } : {}) }); }
      catch (error) {
        if (!aroundId || !/outside the selected path|entry not found/.test(errorText(error))) throw error;
        page = await this.runs(id, { at: head, leafId: aroundId, aroundId });
        preview = true;
      }
    } else {
      const retained = this.archive.adjacent(previous, direction);
      const cursor = previous[direction];
      if (retained) page = retained;
      else if (cursor) page = await this.runs(id, { cursor });
      else if (direction === "older" && previous.start > 0) {
        const aroundId = previous.pages[0]?.runs[0]?.header.parentId;
        if (!aroundId) return;
        page = await this.runs(id, { at: previous.version, leafId: previous.anchorId, aroundId });
      } else if (direction === "newer" && hasNewer(previous)) {
        const head = previous.preview ? { ...previous.version, leafId: previous.anchorId }
          : value.live.active && value.live.history ? value.live.history : { ...value.metadata.version, leafId: value.metadata.leafId };
        const afterId = previous.pages.at(-1)?.runs.at(-1)?.lastEntryId;
        page = await this.runs(id, { at: head, leafId: head.leafId ?? "", afterId, direction: "newer" });
        if (!page.connected) { this.invalidateSession(id); return; }
      } else return;
    }
    const current = this.session(id);
    if (!current || this.navigationRequests.get(id) !== serial || current.window.version.generation !== previous.version.generation
      || direction !== "latest" && !aroundId && current.window.pages !== previous.pages) return;
    let pages: RunsPage[];
    if (direction === "latest" || aroundId) pages = latest?.pages ?? [page];
    else if (direction === "older" && page.end === previous.start) pages = [page, ...previous.pages];
    else if (direction === "newer" && page.start === previous.end) pages = [...previous.pages, page];
    else if (direction === "newer" && page.start < previous.end && page.start >= previous.start) pages = appendRunPages(previous.pages, page);
    else return;
    if (direction !== "latest") {
      const visible = this.protectedEntries(id, previous.version.generation, undefined, true);
      const measured = this.visibleEntries.has(JSON.stringify([id, previous.version.generation]));
      pages = trimInterval(pages, direction, visible, measured ? "viewport" : "protect")!;
    }
    const window: HistoryWindow = latest ? { ...latest } : makeWindow(pages, false);
    window.preview = preview || direction !== "latest" && previous.preview;
    if (direction !== "latest" && previous.version.log >= window.version.log) {
      window.total = previous.total;
      window.version = previous.version;
      window.anchorId = previous.anchorId;
    }
    const liveHead = current.live.active && current.live.history ? current.live.history.leafId : current.metadata.leafId;
    window.latestAvailable = !!window.preview || window.anchorId !== (liveHead ?? "");
    window.following = !window.preview && !hasNewer(window);
    if (window.following) this.cache.forget(tailKey(id));
    else if (previous.following && previous.anchorId === (liveHead ?? "")) this.cache.put(tailKey(id), previous);
    this.cache.put(viewKey(id), { ...current, window });
    if (aroundId) {
      const target = page.runs.at(-1);
      if (target) {
        this.cache.put(JSON.stringify(["history-focus", id]), { runId: target.id, entryId: aroundId, serial });
        if (target.header.id !== aroundId && target.result?.id !== aroundId) {
          this.disclosures.set(JSON.stringify([id, window.version.generation, "turn", target.id]), true);
          this.emit();
          await this.loadRun(id, target.id, "initial", aroundId);
        }
      }
    } else if (direction === "latest") {
      this.cache.forget(JSON.stringify(["history-focus", id]));
      const last = page.runs.at(-1), detail = last && this.runDetails(id, last.id);
      if (last && detail && !this.runFollowsLive(id, last.id)) await this.loadRun(id, last.id, "latest");
    }
    this.emit();
  }

  cancelHistoryNavigation(id: string): void {
    this.navigationRequests.set(id, (this.navigationRequests.get(id) ?? 0) + 1);
    for (const key of this.runFlights.keys()) {
      if (JSON.parse(key)[1] === id) this.runFlights.delete(key);
    }
  }

  browseHistory(id: string): void {
    this.cancelHistoryNavigation(id);
    const view = this.session(id);
    if (!view) return;
    if (view.window.following) this.cache.put(tailKey(id), view.window);
    this.cache.put(viewKey(id), { ...view, window: { ...view.window, following: false } });
    this.emit();
  }

  loadRun(id: string, runId: string, direction: "initial" | "older" | "newer" | "latest" = "initial",
    aroundId?: string, prime = false): Promise<void> {
    const view = this.session(id);
    if (!view) return Promise.resolve();
    const window = view.window, key = runWindowKey(id, window.version.generation, runId);
    const run = window.pages.flatMap((page) => page.runs).find((run) => run.id === runId);
    if (!run) return Promise.resolve();
    const previous = this.cache.peek<RunDetailWindow>(key);
    const initial = direction === "initial" && !aroundId;
    if (initial) {
      if (previous && (!previous.following || previous.run.lastEntryId === run.lastEntryId)) return Promise.resolve();
      const pending = this.runFlights.get(key);
      if (pending) return pending;
    }
    const serial = (this.runRequests.get(key) ?? 0) + 1, lifecycle = this.lifecycle;
    const navigation = this.navigationRequests.get(id) ?? 0;
    this.runRequests.set(key, serial);
    const scope = JSON.stringify([id, window.version.generation]);
    const initialReading = direction === "older" || direction === "newer"
      ? this.protectedEntries(id, window.version.generation, runId, true) : undefined;
    const query: ReadResourceRequest = { runId, at: window.version, leafId: window.anchorId };
    const work = (async () => {
      let page: HistoryPage;
      let seed: HistoryPage | undefined;
      if (aroundId) {
        const cached = previous?.run.lastEntryId === run.lastEntryId ? this.archive.around(previous, aroundId) : undefined;
        page = cached ?? await this.history(id, { ...query, aroundId });
      } else if (initial && previous) {
        page = await this.history(id, { ...query, afterId: previous.pages.at(-1)?.items.at(-1)?.node.id });
      } else if ((direction === "older" || direction === "newer") && previous) {
        const retained = this.archive.adjacent(previous, direction);
        const cursor = previous[direction];
        if (retained) page = retained;
        else if (cursor) page = await this.history(id, { runId, cursor });
        else if (direction === "older" && previous.start > 0) {
          const aroundId = previous.pages[0]?.items[0]?.node.parentId;
          if (!aroundId) return;
          page = await this.history(id, { ...query, aroundId });
        } else if (direction === "newer" && hasNewer(previous)) {
          page = await this.history(id, { ...query, direction: "newer", afterId: previous.pages.at(-1)?.items.at(-1)?.node.id });
          if (!page.connected) { this.invalidateSession(id); return; }
        } else return;
      } else {
        const active = run.id === window.pages.at(-1)?.runs.at(-1)?.id && window.following
          && Boolean(view.live.state?.isStreaming || view.live.state?.isPromptRunning);
        const latest = direction === "latest" || active;
        const cached = latest ? this.archive.tail(id, window, run) : undefined;
        if (cached?.run?.lastEntryId === run.lastEntryId) {
          page = { ...cached, run, version: window.version, anchorId: window.anchorId };
        } else if (cached?.run) {
          page = await this.history(id, { ...query, afterId: cached.run.lastEntryId });
          if (page.connected && page.start === cached.end) seed = cached;
        } else {
          page = await this.history(id, { ...query, direction: latest ? "older" : "newer" });
        }
      }
      const current = this.session(id)?.window;
      const currentRun = current?.pages.flatMap((page) => page.runs).find((run) => run.id === runId);
      if (lifecycle !== this.lifecycle || this.runRequests.get(key) !== serial || current?.version.generation !== window.version.generation || !currentRun) return;
      // Paging the overview can retain a mounted group whose first expansion
      // is still loading. Filling its empty body is not a navigation command.
      const coldExpansion = initial && !previous && this.visibleRuns.has(key) && !this.cache.peek(key)
        && currentRun.lastEntryId === run.lastEntryId;
      if (navigation !== (this.navigationRequests.get(id) ?? 0) && !coldExpansion) return;
      let pages = seed ? appendHistoryPages([seed], page) : [page];
      const extending = !aroundId && previous && (direction === "older" || direction === "newer");
      if (extending) {
        if (this.cache.peek<RunDetailWindow>(key)?.pages !== previous.pages) return;
        if (direction === "older" && page.end === previous.start) pages = [page, ...previous.pages];
        else if (direction === "newer" && page.start === previous.end) pages = [...previous.pages, page];
        else return;
        const visible = this.protectedEntries(id, window.version.generation, runId, true);
        const reading = this.scroll.get(scope)?.entryId;
        // If the reader moved to the opposite edge in flight, only warm the
        // cache. Otherwise make room for a short page without losing the reader.
        const moved = reading && !initialReading?.has(reading) && visible.has(reading);
        const policy = moved ? "defer" : this.visibleEntries.has(scope) ? "viewport" : "protect";
        const retained = trimInterval(pages, direction, visible, policy);
        // Initial runway may grow backwards but can never displace the live
        // edge or the previous tail that a user just started reading.
        if (!retained || prime && retained.at(-1) !== previous.pages.at(-1)) return;
        pages = retained;
      }
      if (initial && previous && this.cache.peek<RunDetailWindow>(key)?.pages !== previous.pages) return;
      const detail = initial && previous
        ? syncRun(previous, page, this.protectedEntries(id, window.version.generation, runId))
        : mergeRunWindow(pages, extending ? previous : undefined, currentRun, !aroundId);
      if (initial && previous && detail.following) detail.latestAvailable = detail.run.lastEntryId !== currentRun.lastEntryId;
      // An append that raced a prepend belongs to live reconciliation, not
      // to the scroll lane. Keep watching if the same right edge survived.
      if (direction === "older" && previous?.following && this.visibleRuns.has(key)
        && detail.end === previous.end && detail.latestAvailable) detail.following = true;
      this.cache.put(key, detail);
      if (aroundId) {
        const item = page.items.find((item) => item.node.id === aroundId), callId = item?.message?.toolCallId;
        if (typeof callId === "string") this.disclosures.set(JSON.stringify([id, window.version.generation, "tool", callId]), true);
      }
      this.emit();
      if (detail.latestAvailable && detail.following) {
        this.invalidateSession(id, false);
        this.schedule();
      }
    })();
    const done = work.finally(() => { if (this.runFlights.get(key) === done) this.runFlights.delete(key); });
    this.runFlights.set(key, done);
    return done;
  }

  async loadEntry(id: string, generation: string, entryId: string): Promise<AgentMessage | null> {
    const result = await this.read(id, "entry", { generation, entryId });
    if (result.data.message) this.cache.put(entityKey(id, generation, entryId), result.data.message);
    this.emit();
    return result.data.message;
  }

  messageFor(id: string, generation: string, item: HistoryItem): AgentMessage | undefined {
    if (item.projection === "answer") return item.message;
    return this.cache.peek<AgentMessage>(entityKey(id, generation, item.node.id)) ?? item.message
      ?? (item.node.role ? this.archive.message(id, generation, item.node.id) : undefined);
  }

  latestUsage(id: string): LatestAssistantUsageInfo | null {
    const view = this.session(id);
    if (!view) return null;
    // Read usage from its owner, including the receipt handoff. Overview pages
    // deliberately omit tool-call assistants, and browsing must not select a
    // different response's statistics. Incomplete streams retain the last result.
    const source = view.live.active ? view.live.latestUsage : view.metadata.latestUsage;
    return latestAssistantUsageInfo([
      ...(source ? [{ role: "assistant", ...source }] : []),
      ...view.pending.map((item) => item.message),
    ]);
  }

  async nodes(id: string, query: ReadResourceRequest = {}): Promise<NodesPage> {
    // Fixed cursors stay reusable; the initial node index is invalidated only
    // by log/source changes, independently of the currently rendered history.
    return (await this.read(id, "nodes", { limit: 80, ...query })).data;
  }

  ensureNavigation(id: string): Promise<void> {
    const view = this.session(id);
    if (!view) return Promise.resolve();
    const head = view.live.active && view.live.history ? view.live.history : { ...view.metadata.version, leafId: view.metadata.leafId };
    const previous = this.navigation(id), leafId = head.leafId ?? "";
    if (previous?.version.generation === head.generation && previous.leafId === leafId) return Promise.resolve();
    const key = JSON.stringify([id, head.generation, head.log, leafId]);
    const running = this.navigationFlights.get(key);
    if (running) return running;
    const lifecycle = this.lifecycle;
    const afterId = previous?.version.generation === head.generation ? previous.leafId : "";
    const collect = async (): Promise<{ items: NavigationIndex["items"]; connected: boolean }> => {
      const items: NavigationIndex["items"] = [];
      let cursor: string | undefined, connected = true;
      do {
        const page = await this.runs(id, { metadataOnly: true, limit: 256,
          ...(cursor ? { cursor } : { at: head, direction: "newer", leafId, ...(afterId ? { afterId } : {}) }) });
        items.push(...page.runs.flatMap((run) => {
          const summary = run.result?.preview?.trim() || undefined;
          return run.anchors.map((node) => ({
            id: node.id,
            label: node.preview,
            ...(summary && run.result?.id !== node.id ? { summary } : {}),
            position: node.position ?? 0,
            runId: run.id,
          }));
        }));
        connected = page.connected;
        cursor = page.newer;
        if (lifecycle !== this.lifecycle) return { items: [], connected: false };
      } while (cursor);
      return { items, connected };
    };
    const work = (async () => {
      const result = await collect();
      const current = this.session(id), currentHead = current?.live.history ?? current?.metadata.version;
      const currentLeaf = current?.live.history ? current.live.history.leafId ?? "" : current?.metadata.leafId ?? "";
      if (lifecycle !== this.lifecycle || currentHead?.generation !== head.generation || currentLeaf !== leafId) return;
      const base = previous && afterId && result.connected ? previous.items : [];
      const byID = new Map([...base, ...result.items].map((item) => [item.id, item]));
      this.cache.put(navigationKey(id), { version: head, leafId, items: [...byID.values()].sort((a, b) => a.position - b.position) } satisfies NavigationIndex);
      this.emit();
    })();
    const done = work.finally(() => { if (this.navigationFlights.get(key) === done) this.navigationFlights.delete(key); });
    this.navigationFlights.set(key, done);
    return done;
  }

  private async restoreEditingSource(id: string, generation: string): Promise<void> {
    const scope = JSON.stringify([id, generation]);
    if (this.editing.has(scope)) return;
    for (const [oldScope, entryId] of [...this.editing].reverse()) {
      const [owner, oldGeneration] = JSON.parse(oldScope) as [string, string];
      if (owner !== id || oldGeneration === generation) continue;
      const oldKey = this.draftKey(id, oldGeneration, entryId), draft = this.drafts.get(oldKey);
      if (!draft?.contentToken) continue;
      const current = (await this.read(id, "entry", { generation, entryId })).data;
      if (this.session(id)?.window.version.generation !== generation || this.editing.has(scope)) return;
      // A Runtime admission can change the read generation while retaining
      // the exact entry. Match its full raw identity, never just displayed text.
      if (current.contentToken !== draft.contentToken) return;
      this.drafts.set(this.draftKey(id, generation, entryId), this.drafts.get(oldKey) ?? draft);
      this.editing.set(scope, entryId);
      this.drafts.delete(oldKey); this.editing.delete(oldScope);
      this.emit();
      return;
    }
  }

  private markMissing(id: string): void {
    this.patchSummary(id, null);
    this.streamingMessages.delete(id);
    this.cache.forget((key) => JSON.parse(key)[1] === id);
    this.media.forget((key) => JSON.parse(key)[1] === id);
    this.cache.put(JSON.stringify(["missing", id]), true);
    this.dirtySessions.delete(id);
    this.summaryReads.delete(id);
    this.cache.invalidate(applicationKey("overview"));
    this.invalidateConfiguration(id);
    for (const [owner, selected] of this.scopes) if (selected === id) {
      this.scopes.delete(owner);
      this.scopePins.get(owner)?.();
      this.scopePins.delete(owner);
    }
    this.rebuildSnapshot();
    this.emit();
  }

  private applyEvent(envelope: ApplicationEventEnvelope): EventUpdateKind {
    const { sessionId: id, event } = envelope;
    if (event.type === "agent_settled") {
      this.completedSessions.add(id);
      this.summaryReads.add(id);
      this.cache.invalidate(resourceKey(id, "metadata"));
    }
    let view = this.session(id);
    if (event.type === "environment_changed") {
      this.applyEnvironmentChanged(event);
      return "full";
    }
    if (event.type === "project_catalog") { this.cache.forget(projectDirectoryKey); this.cache.invalidate(applicationKey("overview")); return "full"; }
    if (event.type === "session_catalog") {
      this.cache.invalidate(applicationKey("overview"));
      if (event.change === "deleted") {
        this.markMissing(id);
      } else {
        this.summaryReads.add(id);
        this.invalidateSession(id);
      }
      this.rebuildSnapshot();
      return "full";
    }
    if (
      event.type === "live_resource"
      && event.snapshotChanged
      && !event.activityVersion
      && !event.bashVersion
      && !event.agent
      && !event.session
    ) {
      this.invalidateSession(id, false);
      return view && this.selectedIDs().includes(id) ? "noop" : "full";
    }
    if (event.type === "session_resource") {
      const version = { generation: String(event.generation), log: Number(event.logVersion), view: Number(event.viewVersion) };
      const head = view?.live.history ?? view?.metadata.version;
      if (!head || version.generation !== head.generation || version.log > head.log || version.view > head.view || event.uncertain) {
        this.invalidateSession(id);
        this.summaryReads.add(id);
        if (!head || version.generation !== head.generation || version.log > head.log || event.uncertain) this.cache.invalidate((key) => {
          const parts = JSON.parse(key);
          // Appending does not invalidate an overview read at a fixed snapshot.
          if (parts[0] !== "session" || parts[1] !== id || String(parts[3]).includes('"cursor"')) return false;
          return parts[2] === "nodes" || parts[2] === "runs" && (event.uncertain === true || !String(parts[3]).includes('"at"'));
        });
        this.cache.invalidate(JSON.stringify(["configuration", "stats", id]));
        this.cache.invalidate(applicationKey("overview"));
      }
      return "full";
    }
    if (event.type === "session_availability") {
      this.invalidateSession(id);
      this.invalidateConfiguration(id);
      return "full";
    }
    if (event.type === "configuration_resource") {
      const cwd = typeof event.cwd === "string" ? event.cwd : "";
      this.cache.invalidate((key) => {
        const [kind, scope, id] = JSON.parse(key);
        if (kind !== "configuration") return false;
        if (scope === "models" || scope.startsWith("models:")) return Boolean(event.models) && (!cwd || projectMatches(cwd, { cwd: id, projectRoot: id } as SessionInfo));
        const owner = this.session(id)?.metadata.info;
        return Boolean(event.resources) && (!cwd || !owner || projectMatches(cwd, owner));
      });
      this.configurationRevision++;
      for (const selected of this.selectedIDs()) {
        const owner = this.session(selected)?.metadata.info;
        if (!cwd || !owner || projectMatches(cwd, owner)) this.invalidateSession(selected, false);
      }
      return "full";
    }
    if (!view) {
      const key = JSON.stringify(["activity", id]);
      const previous = this.cache.peek<{ state: SessionRuntimeState; activityVersion?: ResourceRevision; bashVersion?: ResourceRevision }>(key) ?? { state: {} };
      const next = { ...previous, state: { ...previous.state } };
      const activity = event.activityVersion as ResourceRevision | undefined, bash = event.bashVersion as ResourceRevision | undefined;
      if (newerRevision(activity, previous.activityVersion) && event.activity && typeof event.activity === "object") {
        next.activityVersion = activity;
        Object.assign(next.state, event.activity);
      }
      if (newerRevision(bash, previous.bashVersion) && typeof event.bashRunning === "boolean") { next.bashVersion = bash; next.state.isBashRunning = event.bashRunning; }
      if (next.activityVersion || next.bashVersion) { this.cache.put(key, next); this.updateRunning(id, next.state); }
      return "full";
    }
    const initialView = view;
    const initialLive = view.live;
    let activityChanged = false;
    let live = view.live;
    const activityVersion = event.activityVersion as ResourceRevision | undefined;
    if (newerRevision(activityVersion, live.activityVersion) && event.activity && typeof event.activity === "object") {
      const activity = event.activity as SessionRuntimeState;
      live = { ...live, activityVersion, state: { ...live.state, ...activity, isPromptRunning: activity.phase !== "idle" } };
      this.updateRunning(id, live.state!);
      activityChanged = true;
    }
    const bashVersion = event.bashVersion as ResourceRevision | undefined;
    if (newerRevision(bashVersion, live.bashVersion) && typeof event.bashRunning === "boolean") {
      live = { ...live, bashVersion, state: { ...live.state, isBashRunning: event.bashRunning } };
      this.updateRunning(id, live.state!);
      activityChanged = true;
    }
    if (event.type === "live_resource") {
      if (event.snapshotChanged) this.invalidateSession(id, false);
      const agent = event.agent as AgentReadVersion | undefined;
      const controls = event.session as SessionReadView["controls"];
      if (agent && (!live.version || agent.generation !== live.version.generation || agent.configuration > live.version.configuration || agent.queue > live.version.queue)
        || controls && (!view.controls || controls.generation !== view.controls.generation || controls.controls > view.controls.controls)) {
        this.invalidateSession(id, false);
      }
      if (agent && (!live.version || agent.generation !== live.version.generation || agent.configuration > live.version.configuration)) {
        this.invalidateConfiguration(id);
      }
      view = { ...view, controls: controls ?? view.controls };
    }
    const readVersion = event.readVersion as AgentReadVersion | undefined;
    const sameAgent = readVersion && live.version?.generation === readVersion.generation;
    if (readVersion && !sameAgent) this.invalidateSession(id, false);
    if (event.type === "queue_update" && sameAgent && readVersion.queue > (live.version?.queue ?? -1)) {
      live = { ...live, version: { ...live.version!, queue: readVersion.queue }, state: { ...live.state, queuedMessages: {
        steering: Array.isArray(event.steering) ? event.steering as string[] : [], followUp: Array.isArray(event.followUp) ? event.followUp as string[] : [],
      } } };
    }
    if (sameAgent && readVersion.state > (live.version?.state ?? -1)) {
      const message = event.message as AgentMessage | undefined;
      const messageId = typeof event.messageId === "string" ? event.messageId : "";
      switch (event.type) {
        case "message_start": case "message_update":
          if (message && messageId) live = { ...live, streaming: { id: messageId, message } };
          break;
        case "message_end":
          if (message && messageId) {
            const pending = view.pending.filter((item) => item.id !== messageId);
            pending.push({ id: messageId, message });
            view = { ...view, pending };
            live = { ...live, streaming: null };
          }
          break;
        case "agent_end": live = { ...live, streaming: null, toolsRunning: [] }; break;
        case "tool_execution_start": case "tool_execution_update": {
          if (typeof event.toolCallId !== "string") break;
          const tools = [...(live.toolsRunning ?? [])];
          const index = tools.findIndex((tool) => tool.toolCallId === event.toolCallId);
          const value = { toolCallId: event.toolCallId, toolName: String(event.toolName ?? ""), args: event.args,
            ...(event.partialResult && typeof event.partialResult === "object" ? { partialResult: event.partialResult as Record<string, unknown> } : {}) };
          if (index >= 0) tools[index] = { ...tools[index]!, ...value }; else tools.push(value);
          live = { ...live, toolsRunning: tools };
          break;
        }
        case "tool_execution_end": live = { ...live, toolsRunning: live.toolsRunning?.filter((tool) => tool.toolCallId !== event.toolCallId) }; break;
      }
      if (["agent_start", "message_start", "message_update", "message_end", "agent_end", "tool_execution_start", "tool_execution_update", "tool_execution_end"].includes(event.type)) {
        live = { ...live, version: { ...live.version!, state: readVersion.state } };
      }
    }
    if (event.type === "message_receipt" && event.accepted && typeof event.messageId === "string" && typeof event.entryId === "string") {
      const entryId = event.entryId, generation = String(event.generation);
      view = { ...view, pending: view.pending.map((item) => item.id === event.messageId ? { ...item, entryId, generation } : item) };
      if (generation === view.window.version.generation && view.window.pages.some((page) => page.items.some((item) => item.node.id === entryId))) {
        view = { ...view, pending: view.pending.filter((item) => item.id !== event.messageId) };
      }
      this.invalidateSession(id);
    }
    if (event.type === "thinking_level_changed" && typeof event.level === "string") this.invalidateSession(id, false);
    if (event.type === "agent_settled" || event.type === "compaction_end" || event.type === "auto_retry_end") this.invalidateSession(id, false);
    if (event.type === "operation") {
      if (event.status === "failed") this.error = typeof event.errorMessage === "string" ? event.errorMessage : "指令执行失败";
      this.invalidateSession(id);
    }
    if (view === initialView && live === initialLive) {
      return event.type === "message_update" || event.type === "tool_execution_update" ? "noop" : "full";
    }
    const onlyStreamingChanged = (
      live !== initialLive
      && !activityChanged
      && live.state === initialLive.state
      && live.toolsRunning === initialLive.toolsRunning
      && live.latestUsage === initialLive.latestUsage
    );
    const liveByteDelta = live === initialLive
      ? 0
      : onlyStreamingChanged
        ? retainedBytes(live.streaming) - retainedBytes(initialLive.streaming)
        : retainedBytes(live) - retainedBytes(initialLive);
    const byteDelta = liveByteDelta
      + (view.pending === initialView.pending ? 0 : retainedBytes(view.pending) - retainedBytes(initialView.pending));
    this.cache.patch(viewKey(id), { ...view, live }, byteDelta);
    if (
      event.type === "message_update"
      && !activityChanged
      && Boolean(sameAgent)
      && Boolean(initialLive.streaming)
      && Boolean(live.streaming)
      && streamingToolCallSignature(initialLive.streaming?.message) === streamingToolCallSignature(live.streaming?.message)
    ) {
      return "streaming";
    }
    if (
      event.type === "tool_execution_update"
      && !activityChanged
      && Boolean(sameAgent)
      && typeof event.toolCallId === "string"
      && (initialLive.toolsRunning ?? []).some((tool) => tool.toolCallId === event.toolCallId)
    ) {
      return "throttled";
    }
    return "full";
  }

  private applyEnvironmentChanged(event: ApplicationEvent): void {
    if (!this.overview) {
      this.cache.invalidate(applicationKey("overview"));
      return;
    }
    const change = typeof event.change === "string" ? event.change : "";
    const envId = typeof event.envId === "string" ? event.envId.trim() : "";
    const rawInfo = event.info && typeof event.info === "object" ? (event.info as Partial<EnvironmentInfo>) : null;
    const info = rawInfo && typeof rawInfo.id === "string" && rawInfo.id.trim()
      ? (rawInfo as EnvironmentInfo)
      : null;
    const current = this.overview.environments ?? [];
    if (change === "config_deleted") {
      const targetId = envId || info?.id || "";
      if (!targetId) {
        this.cache.invalidate(applicationKey("overview"));
        return;
      }
      this.overview = {
        ...this.overview,
        environments: current.filter((item) => item.id !== targetId),
      };
      this.rebuildSnapshot();
      return;
    }
    if (info) {
      const next = current.filter((item) => item.id !== info.id);
      next.push(info);
      this.overview = {
        ...this.overview,
        environments: sortEnvironments(next),
      };
      this.rebuildSnapshot();
      return;
    }
    this.cache.invalidate(applicationKey("overview"));
  }

  private updateRunning(id: string, state: SessionRuntimeState): void {
    if (!this.overview) return;
    const running = Boolean(state.isPromptRunning || state.isStreaming || state.isCompacting || state.isBashRunning || state.phase && state.phase !== "idle");
    const ids = new Set(this.overview.runningSessionIds);
    if (running === ids.has(id)) return;
    if (running) ids.add(id); else ids.delete(id);
    this.overview = { ...this.overview, runningSessionIds: [...ids].sort() };
    this.rebuildSnapshot();
  }

  private schedule(): void {
    if (!this.running || this.refreshTimer || this.holds > 0 || this.needsBaseline) return;
    this.refreshTimer = setTimeout(() => {
      this.refreshTimer = null;
      const selected = this.selectedIDs().filter((id) => this.dirtySessions.has(id));
      const summaries = [...this.summaryReads].filter((id) => !selected.includes(id));
      this.summaryReads.clear();
      const work: Promise<unknown>[] = selected.map((id) => this.loadSession(id));
      if (!this.cache.isFresh(applicationKey("overview"))) work.push(this.refreshOverview());
      for (const [key, query] of this.directoryQueries) {
        if (this.visibleDirectories.has(key) && !this.cache.isFresh(applicationKey("directory", directoryReadQuery(query.project, query.search, directoryLimit, query.environmentId))))
          work.push(this.loadDirectory(query.project, query.search, false, false, query.environmentId));
      }
      for (const id of summaries) work.push(this.read(id, "metadata").then(({ data }) => { this.patchSummary(id, data.info); this.rebuildSnapshot(); this.emit(); }));
      void Promise.allSettled(work).then((results) => {
        const failure = results.find((result) => result.status === "rejected");
        if (failure?.status === "rejected") this.fail(failure.reason);
      });
    }, 20);
  }

  private async refreshLoadedDirectories(): Promise<void> {
    await Promise.all([...this.directoryQueries].filter(([key]) => this.visibleDirectories.has(key)).map(([, query]) => this.loadDirectory(query.project, query.search, false, true, query.environmentId)));
  }

  async validateVisible(): Promise<void> {
    if (!this.running) return;
    if (this.needsBaseline) return this.recover();
    await Promise.all([this.refreshOverview(true), this.refreshLoadedDirectories(), ...this.selectedIDs().map((id) => this.loadSession(id, true))]);
    this.invalidateConfiguration();
    this.emit();
  }

  private cancelScheduledEmit(): void {
    if (this.streamingFrame !== null && typeof cancelAnimationFrame === "function") cancelAnimationFrame(this.streamingFrame);
    if (this.streamingTimer !== null) clearTimeout(this.streamingTimer);
    this.streamingFrame = null;
    this.streamingTimer = null;
    this.pendingFullEmit = false;
  }

  private scheduleEmit(full: boolean): void {
    if (full) this.pendingFullEmit = true;
    if (!full && this.streamingListeners.size === 0 && !this.pendingFullEmit) return;
    if (this.streamingFrame !== null || this.streamingTimer !== null) return;
    const flush = () => {
      this.streamingFrame = null;
      this.streamingTimer = null;
      const shouldEmitFull = this.pendingFullEmit;
      this.pendingFullEmit = false;
      if (shouldEmitFull) {
        this.emit();
      } else {
        for (const listener of this.streamingListeners) listener();
      }
    };
    if (typeof requestAnimationFrame === "function" && (typeof document === "undefined" || document.visibilityState !== "hidden")) {
      this.streamingFrame = requestAnimationFrame(flush);
    } else {
      this.streamingTimer = setTimeout(flush, 16);
    }
  }

  private emit(): void {
    this.cancelScheduledEmit();
    this.revision++;
    for (const listener of this.listeners) listener();
    for (const listener of this.streamingListeners) listener();
  }
  private fail(error: unknown): void { this.error = errorText(error); this.emit(); }
}

const stores = new WeakMap<ApplicationClient, ApplicationDataStore>();
export function applicationDataFor(client: ApplicationClient, host: "mobile" | "desktop" | "web" = "web"): ApplicationDataStore {
  let store = stores.get(client);
  if (!store) { store = new ApplicationDataStore(client, presentationBudget(host)); stores.set(client, store); }
  return store;
}
