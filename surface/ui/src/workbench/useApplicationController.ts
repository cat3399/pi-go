import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type {
  AgentMessage,
  ApplicationClient,
  BackendInfo, BackendModel,
  ApplicationEventEnvelope,
  ApplicationSnapshot,
  DirectoryView,
  ImageAttachment,
  ModelsView,
  ProjectInfo,
  QueuedMessages,
  SelectedModel,
  SessionStatsInfo,
  SessionRuntimeState,
  SessionInfo,
  NodesPage,
  ReadResourceRequest,
  LiveSnapshot,
  SlashCommandInfo,
} from "../contracts";
import {
  getPresetFromTools,
  getToolNamesForPreset,
  type ToolPreset,
} from "../tool-presets";
import { backendModels, externalCommand } from "./backend-models";
import { assistantResponseKey, assistantUsage, type LatestAssistantUsageInfo } from "./message";
import { isThinkingLevel, modelThinkingChoices, sessionDraftThinking } from "./model-thinking";
import { SessionImageCache } from "./session-images";
import { RefreshScheduler } from "./refresh-scheduler";
import { applicationDataFor, type ApplicationDataStore, type DirectoryWindow, type HistoryWindow } from "./application-data";

type ControllerStatus = "connecting" | "auth" | "ready" | "error";
export type SendBehavior = "prompt" | "steer" | "follow_up";

interface WorkbenchSession {
  sessionId: string;
  filePath: string;
  info: SessionInfo;
  leafId: string | null;
  context: { messages: AgentMessage[]; entryIds: string[]; thinkingLevel: string; model: SelectedModel | null };
  running: boolean;
  state?: SessionRuntimeState;
}

export interface ApplicationController {
  data: ApplicationDataStore;
  historyWindow: HistoryWindow | null;
  toolProgress: LiveSnapshot["toolsRunning"];
  loadHistory(direction: "older" | "newer" | "latest", aroundId?: string): Promise<void>;
  loadNodes(query?: ReadResourceRequest): Promise<NodesPage>;
  directory(project: string, search?: string): DirectoryWindow | undefined;
  watchDirectory(project: string, search?: string): () => void;
  loadDirectory(project: string, search?: string, more?: boolean, force?: boolean): Promise<DirectoryWindow>;
  hasMoreProjects: boolean;
  loadProjects(): Promise<void>;
  imageCache: SessionImageCache;
  status: ControllerStatus;
  error: string;
  snapshot: ApplicationSnapshot | null;
  models: ModelsView | null;
  backend: string;
  backends: BackendInfo[];
  chooseBackend(id: string): void;
  backendLoading: boolean;
  sessionView: WorkbenchSession | null;
  sessionLoading: boolean;
  sessionRefreshing: boolean;
  runtimeState: SessionRuntimeState | null;
  activeSessionId: string | null;
  workingDirectory: string;
  selectedModel: SelectedModel | null;
  thinkingLevel: string;
  toolPreset: ToolPreset;
  queuedMessages: QueuedMessages;
  slashCommands: SlashCommandInfo[];
  slashCommandsLoading: boolean;
  sessionStats: SessionStatsInfo | null;
  sessionStatsOpen: boolean;
  messages: AgentMessage[];
  pendingMessages: AgentMessage[];
  streamingMessage: AgentMessage | null;
  latestGenerationSpeed: AssistantGenerationSpeed | null;
  latestUsageInfo: LatestAssistantUsageInfo | null;
  busy: boolean;
  login(password: string): Promise<void>;
  selectSession(sessionId: string): Promise<void>;
  beginNewSession(cwd?: string): void;
  addProject(path: string): Promise<ProjectInfo>;
  removeProject(path: string): Promise<void>;
  send(text: string, behavior?: SendBehavior, images?: ImageAttachment[], onSessionCreated?: (sessionId: string) => void): Promise<void>;
  abort(): Promise<void>;
  clearQueue(): Promise<string[]>;
  setModel(model: SelectedModel): Promise<void>;
  setThinkingLevel(level: string): Promise<void>;
  setToolPreset(preset: ToolPreset): Promise<void>;
  browseDirectories(path?: string): Promise<DirectoryView>;
  setWorkingDirectory(path: string): Promise<void>;
  compact(customInstructions?: string): Promise<void>;
  reload(): Promise<void>;
  copyLastAssistant(): Promise<void>;
  fork(entryId: string): Promise<void>;
  forkBefore(entryId: string): Promise<void>;
  pendingFork: PendingFork | null;
  setPendingForkMode(mode: "branch" | "handoff"): void;
  setPendingForkNote(note: string): void;
  cancelPendingFork(): void;
  editAndResend(entryId: string, text: string): Promise<void>;
  clone(): Promise<void>;
  navigateTree(entryId: string): Promise<void>;
  openSessionStats(): Promise<void>;
  closeSessionStats(): void;
  renameSession(sessionId: string, name: string): Promise<void>;
  deleteSession(sessionId: string): Promise<void>;
  cancelConnection(): void;
  retry(): Promise<void>;
}

export interface PendingFork {
  mode: "branch" | "handoff";
  explicitHandoff: boolean;
  branchSupported: boolean;
  sourceSessionId: string;
  sourceTitle: string;
  sourceBackend: string;
  sourceCwd: string;
  sourceEntryId: string;
  position: "at" | "before";
  note: string;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

const emptyQueue: QueuedMessages = { steering: [], followUp: [] };

export interface AssistantGenerationSpeed {
  responseKey: string;
  tokensPerSecond: number;
}

interface ActiveGenerationTiming {
  sessionId: string;
  firstOutputAt: number | null;
}

function generationClockNow(): number {
  return globalThis.performance?.now?.() ?? Date.now();
}

function hasEffectiveAssistantDelta(event: ApplicationEventEnvelope["event"]): boolean {
  const value = event.assistantMessageEvent;
  if (!value || typeof value !== "object") return false;
  const update = value as Record<string, unknown>;
  const type = update.type;
  return (
    type === "text_delta"
    || type === "thinking_delta"
    || type === "toolcall_delta"
  ) && typeof update.delta === "string" && update.delta.length > 0;
}

function defaultModel(models: ModelsView | null): SelectedModel | null {
  if (models?.defaultModel) return models.defaultModel;
  const first = models?.modelList[0];
  return first ? { provider: first.provider, modelId: first.id } : null;
}

function sameProjectPath(left: string, right: string): boolean {
  const normalize = (value: string) => value.replace(/\\/g, "/").replace(/\/+$/, "");
  return normalize(left) === normalize(right);
}

export function useApplicationController(client: ApplicationClient): ApplicationController {
  const data = useMemo(() => applicationDataFor(client), [client]);
  const scopeOwner = useMemo(() => Symbol("workbench"), [client]);
  const imageCache = useMemo(() => new SessionImageCache((id, query, known) => client.readResource(id, "image", query, known), data.cache), [client, data]);
  const [historyWindow, setHistoryWindow] = useState<HistoryWindow | null>(null);
  const [toolProgress, setToolProgress] = useState<LiveSnapshot["toolsRunning"]>([]);
  const [status, setStatus] = useState<ControllerStatus>("connecting");
  const [error, setError] = useState("");
  const [snapshot, setSnapshot] = useState<ApplicationSnapshot | null>(null);
  const [nativeModels, setModels] = useState<ModelsView | null>(null);
  const [sessionView, setSessionView] = useState<WorkbenchSession | null>(null);
  const [sessionLoading, setSessionLoading] = useState(false);
  const [sessionRefreshing, setSessionRefreshing] = useState(false);
  const [runtimeState, setRuntimeState] = useState<SessionRuntimeState | null>(null);
  const [activeSessionId, setActiveSessionId] = useState<string | null>(null);
  const [newSessionCwd, setNewSessionCwd] = useState("");
  const [modelOverride, setModelOverride] = useState<SelectedModel | null>(null);
  const [backends, setBackends] = useState<BackendInfo[]>([]);
  const [draftBackend, setDraftBackend] = useState("");
  const [suggestions, setSuggestions] = useState<BackendModel[]>([]);
  const [backendLoading, setBackendLoading] = useState(false);
  const backend = activeSessionId ? runtimeState?.backend ?? sessionView?.info.backend ?? "" : draftBackend;
  const selectedBackend = backends.find((item) => item.id === backend);
  const backendOptions = activeSessionId ? runtimeState?.backendModels : suggestions;
  const models = useMemo(() => backend
    ? backendModels(backend, selectedBackend?.name ?? backend, backendOptions ?? [], selectedBackend?.settings.defaultModel)
    : nativeModels, [backend, selectedBackend, backendOptions, nativeModels]);
  const newSessionModel = useMemo(() => {
    if (backend) return modelOverride?.provider === backend ? modelOverride : models?.defaultModel ?? null;
    return modelOverride && models?.modelList.some((m) => m.provider === modelOverride.provider && m.id === modelOverride.modelId)
      ? modelOverride : defaultModel(models);
  }, [models, modelOverride, backend]);
  const [thinkingOverride, setThinkingOverride] = useState("");
  const draftThinking = backend
    ? { level: thinkingOverride, requested: thinkingOverride || undefined }
    : sessionDraftThinking(models, newSessionModel, thinkingOverride);
  const [toolPreset, setToolPresetState] = useState<ToolPreset>("default");
  const [slashCommands, setSlashCommands] = useState<SlashCommandInfo[]>([]);
  const [slashCommandsLoading, setSlashCommandsLoading] = useState(false);
  const [sessionStats, setSessionStats] = useState<SessionStatsInfo | null>(null);
  const [sessionStatsOpen, setSessionStatsOpen] = useState(false);
  const [messages, setMessages] = useState<AgentMessage[]>([]);
  const [streamingMessage, setStreamingMessage] = useState<AgentMessage | null>(null);
  const [latestGenerationSpeed, setLatestGenerationSpeed] = useState<AssistantGenerationSpeed | null>(null);
  const [busy, setBusy] = useState(false);
  const [pendingFork, setPendingForkState] = useState<PendingFork | null>(null);
  const pendingForkRef = useRef<PendingFork | null>(null);
  const updatePendingFork = useCallback((next: PendingFork | null | ((current: PendingFork | null) => PendingFork | null)) => {
    setPendingForkState((current) => {
      const value = typeof next === "function" ? next(current) : next;
      pendingForkRef.current = value;
      return value;
    });
  }, []);

  const activeSessionRef = useRef<string | null>(null);
  const selectionRef = useRef(0);
  const selection = selectionRef.current;
  const generationRef = useRef(0);
  const sessionStatsOpenRef = useRef(false);
  const activeGenerationTimingRef = useRef<ActiveGenerationTiming | null>(null);
  const modelsRequestRef = useRef(0);
  const modelsCwdRef = useRef("");
  const configurationRevisionRef = useRef(data.configurationVersion);
  const storeErrorRef = useRef("");

  const chooseBackend = useCallback((id: string) => {
    if (activeSessionRef.current) return;
    setDraftBackend(id);
    setModelOverride(null);
    setThinkingOverride("");
    if (id !== draftBackend) setSuggestions([]);
    const currentFork = pendingForkRef.current;
    if (currentFork && id === currentFork.sourceBackend) {
      setNewSessionCwd(currentFork.sourceCwd);
    }
    updatePendingFork((current) => {
      if (!current) return null;
      const sameBackend = id === current.sourceBackend;
      return {
        ...current,
        mode: sameBackend && current.branchSupported && !current.explicitHandoff ? "branch" : "handoff",
      };
    });
    setError("");
  }, [draftBackend, updatePendingFork]);

  const configRevision = data.configurationVersion;
  useEffect(() => {
    if (status !== "ready" || !client.backends) return;
    let current = true;
    void client.backends().then((items) => { if (current) setBackends(items); })
      .catch(() => { if (current) setBackends([]); }); // Older remote services have no backend API.
    return () => { current = false; };
  }, [client, status, configRevision]);
  useEffect(() => {
    if (!draftBackend || activeSessionId || !client.probeBackend) {
      setBackendLoading(false);
      return;
    }
    let current = true;
    setBackendLoading(true);
    void client.probeBackend(draftBackend).then((result) => {
      if (current) setSuggestions(result.models);
    }).catch((err) => { if (current) setError(errorMessage(err)); })
      .finally(() => { if (current) setBackendLoading(false); });
    return () => { current = false; };
  }, [client, draftBackend, activeSessionId, configRevision]);

  const loadModels = useCallback(async (cwd: string, generation = generationRef.current) => {
    const request = ++modelsRequestRef.current;
    modelsCwdRef.current = cwd;
    const value = await data.cached("models", cwd, () => client.models(cwd));
    if (generation !== generationRef.current || request !== modelsRequestRef.current) return null;
    setModels(value);
    return value;
  }, [client, data]);

  const loadSlashCommands = useCallback(async (
    sessionId: string,
    generation = generationRef.current,
  ) => {
    setSlashCommandsLoading(true);
    try {
      const result = await data.cached("commands", sessionId, () => client.dispatch<{ commands?: SlashCommandInfo[] }>(sessionId, { type: "get_commands" }));
      if (generation !== generationRef.current || activeSessionRef.current !== sessionId) return;
      setSlashCommands(result?.commands ?? []);
    } finally {
      if (generation === generationRef.current && activeSessionRef.current === sessionId) {
        setSlashCommandsLoading(false);
      }
    }
  }, [client, data]);

  const loadSessionStats = useCallback(async (
    sessionId: string,
    generation = generationRef.current,
  ) => {
    const cached = data.session(sessionId);
    const revision = cached?.live.state?.statsRevision;
    if (cached?.metadata.info.backend && revision === undefined) return null;
    const scope = revision === undefined ? "stats" : `stats:${cached?.window.version.generation}:${revision}`;
    const value = await data.cached(scope, sessionId, () => client.dispatch<SessionStatsInfo>(sessionId, { type: "get_session_stats" }));
    if (generation !== generationRef.current || activeSessionRef.current !== sessionId ||
        revision !== data.session(sessionId)?.live.state?.statsRevision) return null;
    setSessionStats(value);
    return value;
  }, [client, data]);

  // A versioned read projection can settle without a native turn_end event.
  useEffect(() => {
    if (!activeSessionId || runtimeState?.statsRevision === undefined || busy) return;
    void loadSessionStats(activeSessionId).catch((error) => {
      if (activeSessionRef.current === activeSessionId) setError(errorMessage(error));
    });
  }, [activeSessionId, runtimeState?.statsRevision, historyWindow?.version.generation, busy, loadSessionStats]);

  const loadSessionCapabilities = useCallback(async (id: string, retryReadOnly = false) => {
    const generation = generationRef.current;
    if (data.session(id)?.metadata.info.backend) return loadSlashCommands(id, generation);
    const tools = await data.sessionTools(id, retryReadOnly);
    if (generation !== generationRef.current || activeSessionRef.current !== id || tools === null) return;
    setToolPresetState(getPresetFromTools(tools));
    try { await Promise.all([loadSlashCommands(id, generation), loadSessionStats(id, generation)]); }
    catch (error) { if (!data.noteWriterConflict(id, error)) throw error; }
  }, [data, loadSlashCommands, loadSessionStats]);

  const applyCachedSession = useCallback((sessionId: string): WorkbenchSession | null => {
    const cached = data.session(sessionId);
    if (!cached || activeSessionRef.current !== sessionId) return null;
    const { metadata, live, window } = cached;
    const generation = window.version.generation;
    imageCache.selectSession(sessionId, generation);
    const loaded: AgentMessage[] = [], entryIds: string[] = [];
    for (const page of window.pages) {
      for (const item of page.items) {
        const message = data.messageFor(sessionId, generation, item);
        if (message) { loaded.push(message); entryIds.push(item.node.id); }
      }
    }
    for (const message of cached.pending) {
      imageCache.rememberMessage(sessionId, message.id, message.message);
      if (window.following && (!message.entryId || !entryIds.includes(message.entryId))) {
        loaded.push({ ...message.message, id: message.id });
        entryIds.push(message.entryId ?? "");
      }
    }
    const state = live.state;
    const view: WorkbenchSession = {
      sessionId, filePath: metadata.filePath, info: metadata.info,
      leafId: live.active && live.history ? live.history.leafId : metadata.leafId,
      context: { messages: loaded, entryIds, thinkingLevel: state?.thinkingLevel ?? "off",
        model: state?.model ? { provider: state.model.provider, modelId: state.model.id } : null },
      running: live.active, state,
    };
    setSessionView(view);
    setHistoryWindow(window);
    setMessages(loaded);
    setStreamingMessage(window.following && live.streaming ? { ...live.streaming.message, id: live.streaming.id } : null);
    setToolProgress(window.following ? live.toolsRunning : []);
    setRuntimeState(state ?? null);
    setBusy(Boolean(state && (state.isPromptRunning || state.isStreaming || state.isBashRunning || state.isCompacting || state.retryWaiting)));
    return view;
  }, [data, imageCache]);

  const loadSession = useCallback(async (
    sessionId: string,
    generation = generationRef.current,
    _leafId = "",
    force = true,
  ) => {
    await data.loadSession(sessionId, force);
    if (generation !== generationRef.current || activeSessionRef.current !== sessionId) return null;
    return applyCachedSession(sessionId);
  }, [data, applyCachedSession]);

  const refreshSnapshot = useCallback(async (generation = generationRef.current) => {
    const value = await data.refreshOverview(true);
    if (generation !== generationRef.current) return null;
    setSnapshot(value);
    return value;
  }, [data]);

  const refreshTurnProjection = useCallback(async (sessionId: string, generation = generationRef.current) => {
    data.cache.invalidate(JSON.stringify(["configuration", "stats", sessionId]));
    await loadSessionStats(sessionId, generation);
  }, [data, loadSessionStats]);

  useEffect(() => data.observe(() => {
    setSnapshot(data.snapshot);
    const activeId = activeSessionRef.current;
    if (activeId && data.isMissing(activeId)) {
      activeSessionRef.current = null;
      setActiveSessionId(null);
      setSessionView(null); setRuntimeState(null); setHistoryWindow(null);
      setMessages([]); setStreamingMessage(null); setBusy(false); setSessionLoading(false);
      setSlashCommands([]); setSessionStats(null); setLatestGenerationSpeed(null);
      sessionStatsOpenRef.current = false; setSessionStatsOpen(false);
    } else if (activeId) applyCachedSession(activeId);
    const previousError = storeErrorRef.current;
    storeErrorRef.current = data.lastError;
    if (data.lastError) setError(data.lastError);
    else if (previousError) setError((current) => current === previousError ? "" : current);
    if (configurationRevisionRef.current !== data.configurationVersion) {
      configurationRevisionRef.current = data.configurationVersion;
      const id = activeSessionRef.current;
      const cwd = id ? data.session(id)?.metadata.info.cwd : modelsCwdRef.current;
      const work: Promise<unknown>[] = [];
      if (cwd && (!id || !data.session(id)?.metadata.info.backend)) work.push(loadModels(cwd));
      if (id) work.push(loadSessionCapabilities(id));
      void Promise.allSettled(work).then((results) => {
        const failure = results.find((result) => result.status === "rejected");
        if (failure?.status === "rejected" && activeSessionRef.current === id) setError(errorMessage(failure.reason));
      });
    }
  }), [data, applyCachedSession, loadModels, loadSessionCapabilities]);

  const eventRefreshes = useMemo(() => new RefreshScheduler(async (requests) => {
    const generation = generationRef.current;
    const current = requests.filter((request) => request.generation === generation);
    const work: Promise<unknown>[] = [];
    if (current.some((request) => request.snapshot)) work.push(refreshSnapshot(generation));
    const sessionId = activeSessionRef.current;
    const sessionRequests = current.filter((request) => request.sessionId === sessionId);
    if (sessionId && sessionRequests.some((request) => request.session)) {
      work.push(loadSession(sessionId, generation), loadSessionStats(sessionId, generation));
    } else if (sessionId && sessionRequests.some((request) => request.turn)) {
      work.push(refreshTurnProjection(sessionId, generation));
    }
    const results = await Promise.allSettled(work);
    const failure = results.find((result) => result.status === "rejected");
    if (failure?.status === "rejected" && generation === generationRef.current && sessionId === activeSessionRef.current) {
      setError(errorMessage(failure.reason));
    }
  }), [loadSession, loadSessionStats, refreshSnapshot, refreshTurnProjection]);

  useEffect(() => {
    eventRefreshes.start();
    return () => eventRefreshes.dispose();
  }, [eventRefreshes]);

  const handleEvent = useCallback((envelope: ApplicationEventEnvelope) => {
    const event = envelope.event;
    if (event.type === "message_end" && typeof event.messageId === "string" && event.message && typeof event.message === "object") {
      imageCache.rememberMessage(envelope.sessionId, event.messageId, event.message as AgentMessage);
    }
    if (event.type === "message_receipt" && event.accepted && typeof event.messageId === "string" && typeof event.entryId === "string" && typeof event.generation === "string") {
      imageCache.associate(envelope.sessionId, event.messageId, event.entryId, event.generation);
    }
    if (envelope.sessionId !== activeSessionRef.current) return;
    if (event.type === "message_start" && (event.message as AgentMessage | undefined)?.role === "assistant") {
      activeGenerationTimingRef.current = { sessionId: envelope.sessionId, firstOutputAt: null };
    } else if (event.type === "message_update" && hasEffectiveAssistantDelta(event)) {
      const timing = activeGenerationTimingRef.current;
      if (!timing || timing.sessionId !== envelope.sessionId) activeGenerationTimingRef.current = { sessionId: envelope.sessionId, firstOutputAt: generationClockNow() };
      else if (timing.firstOutputAt === null) timing.firstOutputAt = generationClockNow();
    } else if (event.type === "message_end" && (event.message as AgentMessage | undefined)?.role === "assistant") {
      const message = event.message as AgentMessage, timing = activeGenerationTimingRef.current;
      activeGenerationTimingRef.current = null;
      const usage = assistantUsage(message), responseKey = assistantResponseKey(message);
      if (timing?.sessionId === envelope.sessionId && timing.firstOutputAt !== null && usage && responseKey && usage.output > 0) {
        const duration = generationClockNow() - timing.firstOutputAt;
        if (duration > 0) setLatestGenerationSpeed({ responseKey, tokensPerSecond: usage.output * 1000 / duration });
      }
    } else if (event.type === "turn_end" || event.type === "agent_settled" || event.type === "compaction_end" || (event.type === "operation" && event.status === "completed")) {
      eventRefreshes.request({ generation: generationRef.current, sessionId: envelope.sessionId, turn: true });
    } else if (event.type === "operation" && event.status === "failed") {
      setError(typeof event.errorMessage === "string" ? event.errorMessage : "指令执行失败");
    }
  }, [eventRefreshes, imageCache]);

  useEffect(() => data.observeEvents(handleEvent), [data, handleEvent]);

  const connect = useCallback(async () => {
    const generation = ++generationRef.current;
    data.stop();
    data.select(scopeOwner, null);
    activeSessionRef.current = null;
    setStatus("connecting");
    setError("");
    setSnapshot(null);
    setModels(null);
    setSessionView(null);
    setSessionLoading(false);
    setRuntimeState(null);
    setActiveSessionId(null);
    setDraftBackend("");
    setBackends([]);
    setSuggestions([]);
    setNewSessionCwd("");
    setModelOverride(null);
    setThinkingOverride("");
    setToolPresetState("default");
    setSlashCommands([]);
    setSlashCommandsLoading(false);
    setSessionStats(null);
    sessionStatsOpenRef.current = false;
    setSessionStatsOpen(false);
    setMessages([]);
    setStreamingMessage(null);
    updatePendingFork(null);
    activeGenerationTimingRef.current = null;
    setLatestGenerationSpeed(null);
    setBusy(false);
    try {
      const auth = await client.authStatus();
      if (generation !== generationRef.current) return;
      if (auth.authRequired && !auth.authenticated) {
        setStatus("auth");
        return;
      }
      await data.start();
      const value = data.snapshot;
      if (!value || generation !== generationRef.current) return;
      setSnapshot(value);
      setNewSessionCwd(value.defaultCwd);
      setStatus("ready");
      void loadModels(value.defaultCwd, generation).catch((modelsError) => {
        if (generation === generationRef.current) setError(errorMessage(modelsError));
      });
    } catch (connectError) {
      if (generation !== generationRef.current) return;
      setError(errorMessage(connectError));
      setStatus("error");
    }
  }, [client, data, scopeOwner, loadModels]);

  useEffect(() => {
    void connect();
    return () => {
      generationRef.current++;
      data.select(scopeOwner, null);
      data.stop();
    };
  }, [connect, data, scopeOwner]);

  const cancelConnection = useCallback(() => {
    generationRef.current++;
    data.stop();
    data.select(scopeOwner, null);
    client.close();
    setError("连接已停止");
    setStatus("error");
  }, [client, data]);

  const login = useCallback(async (password: string) => {
    const generation = generationRef.current;
    setError("");
    try {
      await client.login(password);
      if (generation !== generationRef.current) return;
      await connect();
    } catch (loginError) {
      if (generation !== generationRef.current) return;
      setError(errorMessage(loginError));
      throw loginError;
    }
  }, [client, connect]);

  const selectSession = useCallback(async (sessionId: string) => {
    selectionRef.current += 1;
    const refreshing = activeSessionRef.current === sessionId;
    activeSessionRef.current = sessionId;
    updatePendingFork(null);
    data.select(scopeOwner, sessionId);
    setActiveSessionId(sessionId);
    const cached = applyCachedSession(sessionId);
    setSessionLoading(!cached);
    setSessionRefreshing(refreshing && Boolean(cached));
    if (!cached) { setSessionView(null); setRuntimeState(null); setHistoryWindow(null); setMessages([]); setStreamingMessage(null); }
    setSlashCommands([]);
    setSlashCommandsLoading(false);
    setSessionStats(null);
    sessionStatsOpenRef.current = false;
    setSessionStatsOpen(false);
    activeGenerationTimingRef.current = null;
    setLatestGenerationSpeed(null);
    setError("");
    try {
      if (refreshing) await data.refreshSession(sessionId);
      const view = await loadSession(sessionId, generationRef.current, "", false);
      if (view) {
        setSessionLoading(false);
        const capabilities = await Promise.allSettled([
          view.info.backend ? undefined : loadModels(view.info.cwd),
          loadSessionCapabilities(sessionId, true),
        ]);
        if (activeSessionRef.current === sessionId) {
          // Capabilities may admit the Runtime. Validate its owner first, then
          // read the full metadata index once instead of downloading both generations.
          if (!data.isSessionReadOnly(sessionId)) await data.loadSession(sessionId, true);
          await data.ensureNavigation(sessionId);
        }
        const failure = capabilities.find((result) => result.status === "rejected");
        if (failure?.status === "rejected" && activeSessionRef.current === sessionId) {
          setError(errorMessage(failure.reason));
        }
      }
    } catch (sessionError) {
      if (activeSessionRef.current === sessionId) setError(errorMessage(sessionError));
    } finally {
      if (activeSessionRef.current === sessionId) { setSessionLoading(false); setSessionRefreshing(false); }
    }
  }, [data, scopeOwner, applyCachedSession, loadModels, loadSession, loadSessionCapabilities]);

  const beginNewSession = useCallback((cwd?: string) => {
    selectionRef.current += 1;
    const nextCwd = cwd?.trim() || sessionView?.info.cwd || newSessionCwd || snapshot?.defaultCwd || "";
    activeSessionRef.current = null;
    data.select(scopeOwner, null);
    setHistoryWindow(null);
    setActiveSessionId(null);
    setSessionLoading(false);
    setSessionView(null);
    setRuntimeState(null);
    setSlashCommands([]);
    setSlashCommandsLoading(false);
    setSessionStats(null);
    sessionStatsOpenRef.current = false;
    setSessionStatsOpen(false);
    setDraftBackend("");
    setSuggestions([]);
    setNewSessionCwd(nextCwd);
    setModelOverride(null);
    setThinkingOverride("");
    setToolPresetState("default");
    updatePendingFork(null);
    setMessages([]);
    setStreamingMessage(null);
    activeGenerationTimingRef.current = null;
    setLatestGenerationSpeed(null);
    setBusy(false);
    setError("");
    if (nextCwd) {
      void loadModels(nextCwd).catch((modelsError) => {
        if (activeSessionRef.current === null) setError(errorMessage(modelsError));
      });
    }
  }, [data, scopeOwner, loadModels, models, newSessionCwd, sessionView?.info.cwd, snapshot?.defaultCwd]);

  const runCompact = useCallback(async (sessionId: string, customInstructions = "") => {
    const finishActivity = data.beginLocalActivity(sessionId);
    try {
      await client.dispatch(sessionId, {
        type: "compact",
        async: true,
        ...(customInstructions ? { customInstructions } : {}),
      });
      await data.loadSession(sessionId, true).catch(() => undefined);
    } finally {
      finishActivity();
    }
  }, [client, data]);

  const reloadSessionResources = useCallback(async (sessionId: string) => {
    await client.dispatch(sessionId, { type: "reload" });
    data.invalidateConfiguration();
    const view = await loadSession(sessionId);
    if (!view) return;
    const capabilities = await Promise.allSettled([
      loadModels(view.info.cwd),
      loadSessionCapabilities(sessionId),
    ]);
    const failure = capabilities.find((result) => result.status === "rejected");
    if (failure?.status === "rejected") throw failure.reason;
  }, [client, data, loadModels, loadSession, loadSessionCapabilities]);

  const handleBuiltinSlashCommand = useCallback(async (sessionId: string, text: string) => {
    const match = text.match(/^\/([^\s]+)(?:\s+([\s\S]*))?$/);
    if (!match) return false;
    const command = match[1]?.toLocaleLowerCase();
    const argument = (match[2] ?? "").trim();

    switch (command) {
      case "compact":
        await runCompact(sessionId, argument);
        return true;
      case "abort": {
        const type = runtimeState?.isBashRunning
          ? "abort_bash"
          : runtimeState?.isCompacting
            ? "abort_compaction"
            : "abort";
        await client.dispatch(sessionId, { type });
        return true;
      }
      case "clear-queue":
      case "dequeue":
        await client.dispatch(sessionId, { type: "clear_queue" });
        setRuntimeState((current) => ({ ...current, queuedMessages: emptyQueue }));
        return true;
      case "reload":
        await reloadSessionResources(sessionId);
        return true;
      case "name":
        if (!argument) throw new Error("用法：/name <名称>");
        await client.dispatch(sessionId, { type: "set_session_name", name: argument });
        await Promise.all([refreshSnapshot(), loadSession(sessionId)]);
        return true;
      case "stats":
      case "session":
        setSessionStats(null);
        sessionStatsOpenRef.current = true;
        setSessionStatsOpen(true);
        await loadSessionStats(sessionId);
        return true;
      case "copy": {
        const result = await client.dispatch<{ text?: string | null }>(sessionId, {
          type: "get_last_assistant_text",
        });
        if (!result?.text) throw new Error("还没有可复制的助手消息");
        if (!navigator.clipboard) throw new Error("当前环境不支持剪贴板写入");
        await navigator.clipboard.writeText(result.text);
        return true;
      }
      case "model": {
        const slash = argument.indexOf("/");
        if (slash <= 0 || slash === argument.length - 1) throw new Error("用法：/model <提供商/模型>");
        const provider = argument.slice(0, slash).trim();
        const modelId = argument.slice(slash + 1).trim();
        const available = models?.modelList.some((model) => model.provider === provider && model.id === modelId);
        if (!available) throw new Error(`未找到模型：${provider}/${modelId}`);
        await client.dispatch(sessionId, { type: "set_model", provider, modelId });
        setRuntimeState((current) => ({
          ...current,
          model: { id: modelId, provider, name: models?.models[`${provider}:${modelId}`] },
        }));
        await loadSession(sessionId);
        return true;
      }
      case "thinking":
        if (!argument) throw new Error("用法：/thinking <等级>");
        await client.dispatch(sessionId, { type: "set_thinking_level", level: argument });
        setRuntimeState((current) => ({ ...current, thinkingLevel: argument }));
        return true;
      case "tools": {
        if (argument !== "none" && argument !== "default" && argument !== "full") {
          throw new Error("用法：/tools <none|default|full>");
        }
        await client.dispatch(sessionId, { type: "set_tools", toolNames: getToolNamesForPreset(argument) });
        setToolPresetState(argument);
        return true;
      }
      default:
        return false;
    }
  }, [client, loadSession, loadSessionStats, models, refreshSnapshot, reloadSessionResources, runCompact, runtimeState?.isBashRunning, runtimeState?.isCompacting]);

  const send = useCallback(async (
    rawText: string,
    behavior: SendBehavior = "prompt",
    images: ImageAttachment[] = [],
    onSessionCreated?: (sessionId: string) => void,
  ) => {
    const text = rawText.trim();
    if (!text || !snapshot) throw new Error("连接尚未就绪，消息未发送");
    setError("");
    // Bind the request to the composer that submitted it, even if attachment
    // loading or session creation completes after the user changes selection.
    let sessionID = activeSessionId;
    const generation = generationRef.current;
    const selected = () => generation === generationRef.current && activeSessionRef.current === sessionID;
    let createdSession = false;
    let pendingCleanupId: string | null = null;
    const forkDraft = !sessionID ? pendingForkRef.current : null;
    try {
      const dispatchInput = async (id: string, command: Record<string, unknown>) => {
        const finishActivity = data.beginLocalActivity(id);
        try {
          const result = await client.dispatch(id, command);
          // A failed follow-up read cannot turn an accepted input into a failed
          // submission. The shared cache/events keep reconciling independently.
          await data.loadSession(id, true).catch(() => undefined);
          return result;
        } finally { finishActivity(); }
      };

      const activateCreatedSession = async (
        id: string,
        nextState: { thinkingLevel: string; model: SelectedModel | null; running?: boolean },
      ) => {
        updatePendingFork(null);
        onSessionCreated?.(id);
        createdSession = true;
        if (selection === selectionRef.current && generation === generationRef.current) {
          activeSessionRef.current = id;
          data.select(scopeOwner, id);
          setActiveSessionId(id);
          const cached = nextState.running ? applyCachedSession(id) : null;
          if (nextState.running) setBusy(true);
          if (!cached) {
            setRuntimeState({
              sessionId: id,
              backend: backend || undefined,
              thinkingLevel: nextState.thinkingLevel,
              model: nextState.model ? {
                id: nextState.model.modelId,
                provider: nextState.model.provider,
              } : undefined,
              ...(nextState.running ? { isPromptRunning: true } : {}),
              queuedMessages: emptyQueue,
            });
          }
        }
        await refreshSnapshot();
      };

      const imagePayload = images.length
        ? { images: images.map((image) => ({ type: "image", data: image.data, mimeType: image.mimeType })) }
        : {};

      if (!sessionID) {
        if (behavior !== "prompt") throw new Error("请先打开会话");
        if (forkDraft) {
          const isBranch = forkDraft.mode === "branch" && forkDraft.branchSupported && backend === forkDraft.sourceBackend;
          let targetID = "";
          let initialModel: SelectedModel | null = newSessionModel;
          let initialThinking = draftThinking.requested ?? "";
          if (isBranch) {
            const forked = await client.dispatch<{ cancelled?: boolean; newSessionId?: string }>(forkDraft.sourceSessionId, {
              type: "fork",
              entryId: forkDraft.sourceEntryId,
              position: forkDraft.position,
            });
            if (forked?.cancelled || !forked?.newSessionId) {
              throw new Error("未能创建分支会话");
            }
            targetID = forked.newSessionId;
            pendingCleanupId = targetID;
            if (modelOverride) {
              await client.dispatch(targetID, {
                type: "set_model",
                provider: modelOverride.provider,
                modelId: modelOverride.modelId,
              });
              initialModel = modelOverride;
            }
            if (thinkingOverride) {
              await client.dispatch(targetID, backend
                ? { type: "set_backend_effort", level: thinkingOverride }
                : { type: "set_thinking_level", level: thinkingOverride });
              initialThinking = thinkingOverride;
            }
            if (!backend && toolPreset !== "default") {
              await client.dispatch(targetID, {
                type: "set_tools",
                toolNames: getToolNamesForPreset(toolPreset),
              });
            }
          } else {
            const created = await client.createSession({
              cwd: newSessionCwd || forkDraft.sourceCwd || snapshot.defaultCwd,
              ...(newSessionModel ? {
                provider: newSessionModel.provider,
                modelId: newSessionModel.modelId,
              } : {}),
              thinkingLevel: draftThinking.requested,
              ...(backend ? { backend } : { toolNames: getToolNamesForPreset(toolPreset) }),
              handoff: {
                sourceSessionId: forkDraft.sourceSessionId,
                sourceEntryId: forkDraft.sourceEntryId,
                position: forkDraft.position,
                ...(forkDraft.note.trim() ? { note: forkDraft.note.trim() } : {}),
              },
            });
            targetID = created.sessionId;
            pendingCleanupId = targetID;
            initialModel = created.model;
            initialThinking = created.thinkingLevel;
          }
          await dispatchInput(targetID, {
            type: "prompt",
            message: text,
            ...imagePayload,
          });
          pendingCleanupId = null;
          sessionID = targetID;
          await activateCreatedSession(sessionID, { thinkingLevel: initialThinking, model: initialModel, running: true });
          void loadSlashCommands(sessionID).catch(() => {
            if (activeSessionRef.current === sessionID) setSlashCommands([]);
          });
          return;
        }
        const created = await client.createSession({
          cwd: newSessionCwd || snapshot.defaultCwd,
          ...(newSessionModel ? {
            provider: newSessionModel.provider,
            modelId: newSessionModel.modelId,
          } : {}),
          thinkingLevel: draftThinking.requested,
          ...(backend ? { backend } : { toolNames: getToolNamesForPreset(toolPreset) }),
        });
        sessionID = created.sessionId;
        await activateCreatedSession(sessionID, { thinkingLevel: created.thinkingLevel, model: created.model });
      }

      if (behavior === "steer" || behavior === "follow_up") {
        await dispatchInput(sessionID, {
          // The server may have finished since the UI observed it running.
          // Prompt owns the atomic queue-or-start boundary, as in pi's TUI.
          type: "prompt", message: text,
          streamingBehavior: behavior === "follow_up" || backend ? "followUp" : "steer",
          ...imagePayload,
        });
        return;
      }

      if (
        !busy
        && behavior === "prompt"
        && images.length === 0
        && (!backend || externalCommand(text.trim().slice(1).split(/\s/)[0] ?? ""))
        && await handleBuiltinSlashCommand(sessionID, text)
      ) {
        return;
      }

      const bashExcluded = images.length === 0 && text.startsWith("!!");
      const bashCommand = images.length === 0 && text.startsWith("!")
        ? text.slice(bashExcluded ? 2 : 1).trim()
        : "";
      if (!backend && !busy && bashCommand) {
        await dispatchInput(sessionID, {
          type: "bash",
          command: bashCommand,
          excludeFromContext: bashExcluded,
          async: true,
        });
        return;
      }

      if (busy) {
        if (images.length) throw new Error("Agent 运行期间不能把图片加入队列");
        await dispatchInput(sessionID, {
          type: "prompt",
          message: text,
          streamingBehavior: backend ? "followUp" : "steer",
        });
        return;
      }

      if (selected()) {
        setBusy(true);
        setRuntimeState((current) => ({ ...current, isPromptRunning: true }));
      }
      await dispatchInput(sessionID, {
        type: "prompt",
        message: text,
        ...imagePayload,
      });
      if (createdSession) {
        void loadSlashCommands(sessionID).catch(() => {
          if (activeSessionRef.current === sessionID) setSlashCommands([]);
        });
      }
    } catch (sendError) {
      if (pendingCleanupId) {
        void client.deleteSession(pendingCleanupId).catch(() => undefined);
      }
      const locked = sessionID && data.noteWriterConflict(sessionID, sendError);
      if (selected() || (!sessionID && generation === generationRef.current)) {
        if (!busy) setBusy(false);
        if (!locked) setError(errorMessage(sendError));
      }
      throw sendError;
    }
  }, [
    busy,
    activeSessionId,
    selection,
    client,
    newSessionModel,
    modelOverride,
    thinkingOverride,
    backend,
    newSessionCwd,
    draftThinking.requested,
    handleBuiltinSlashCommand,
    loadSession,
    loadSlashCommands,
    refreshSnapshot,
    snapshot,
    toolPreset,
    data,
    scopeOwner,
    applyCachedSession,
    updatePendingFork,
  ]);

  const abort = useCallback(async () => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return;
    setError("");
    try {
      const type = runtimeState?.isBashRunning
        ? "abort_bash"
        : runtimeState?.isCompacting
          ? "abort_compaction"
          : "abort";
      await client.dispatch(sessionID, { type });
    } catch (abortError) {
      setError(errorMessage(abortError));
      throw abortError;
    }
  }, [client, runtimeState?.isBashRunning, runtimeState?.isCompacting]);

  const clearQueue = useCallback(async () => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return [];
    setError("");
    try {
      const queue = await client.dispatch<QueuedMessages>(sessionID, { type: "clear_queue" });
      setRuntimeState((current) => ({ ...current, queuedMessages: emptyQueue }));
      data.invalidateSession(sessionID, false);
      await data.loadSession(sessionID);
      return [...(queue?.steering ?? []), ...(queue?.followUp ?? [])];
    } catch (queueError) {
      setError(errorMessage(queueError));
      throw queueError;
    }
  }, [client, data]);

  const changeModel = useCallback(async (model: SelectedModel) => {
    setError("");
    const sessionID = activeSessionRef.current;
    if (!sessionID) {
      setModelOverride(model);
      setThinkingOverride("");
      return;
    }
    try {
      await client.dispatch(sessionID, {
        type: "set_model",
        provider: model.provider,
        modelId: model.modelId,
      });
      const modelName = models?.models[`${model.provider}:${model.modelId}`];
      setRuntimeState((current) => ({
        ...current,
        model: { id: model.modelId, provider: model.provider, name: modelName },
      }));
      await loadSession(sessionID);
    } catch (modelError) {
      setError(errorMessage(modelError));
      throw modelError;
    }
  }, [client, loadSession, models]);

  const changeThinkingLevel = useCallback(async (level: string) => {
    setError("");
    const sessionID = activeSessionRef.current;
    if (backend && sessionID) {
      try {
        await client.dispatch(sessionID, { type: "set_backend_effort", level });
        await data.loadSession(sessionID, true);
      } catch (err) {
        setError(errorMessage(err));
        throw err;
      }
      return;
    }
    if (!isThinkingLevel(level) || (!sessionID && !modelThinkingChoices(models, newSessionModel).includes(level))) {
      setError("请选择模型支持的思考强度");
      return;
    }
    if (!sessionID) {
      setThinkingOverride(level);
      return;
    }
    try {
      await client.dispatch(sessionID, { type: "set_thinking_level", level });
      setRuntimeState((current) => ({ ...current, thinkingLevel: level }));
    } catch (thinkingError) {
      setError(errorMessage(thinkingError));
      throw thinkingError;
    }
  }, [backend, client, data, models, newSessionModel]);

  const changeToolPreset = useCallback(async (preset: ToolPreset) => {
    setError("");
    const sessionID = activeSessionRef.current;
    setToolPresetState(preset);
    if (!sessionID) return;
    try {
      await client.dispatch(sessionID, {
        type: "set_tools",
        toolNames: getToolNamesForPreset(preset),
      });
    } catch (toolsError) {
      setError(errorMessage(toolsError));
      throw toolsError;
    }
  }, [client, data]);

  const browseDirectories = useCallback((path = "") => {
    return client.browseDirectories(path);
  }, [client, data]);

  const addProject = useCallback(async (path: string) => {
    setError("");
    try {
      const project = await client.addProject(path);
      await refreshSnapshot();
      return project;
    } catch (projectError) {
      setError(errorMessage(projectError));
      throw projectError;
    }
  }, [client, refreshSnapshot]);

  const removeProject = useCallback(async (path: string) => {
    setError("");
    try {
      await client.removeProject(path);
      const value = await refreshSnapshot();
      if (!activeSessionRef.current && sameProjectPath(newSessionCwd, path)) {
        const fallback = value?.projects[0]?.path || value?.defaultCwd || "";
        setNewSessionCwd(fallback);
        if (fallback) await loadModels(fallback);
      }
    } catch (projectError) {
      setError(errorMessage(projectError));
      throw projectError;
    }
  }, [client, loadModels, newSessionCwd, refreshSnapshot]);

  const changeWorkingDirectory = useCallback(async (path: string) => {
    if (activeSessionRef.current) return;
    setError("");
    setNewSessionCwd(path);
    try {
      await loadModels(path);
    } catch (directoryError) {
      setError(errorMessage(directoryError));
      throw directoryError;
    }
  }, [loadModels]);

  const compact = useCallback(async (customInstructions?: string) => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return;
    setError("");
    try {
      await runCompact(sessionID, customInstructions?.trim());
    } catch (compactError) {
      setError(errorMessage(compactError));
      throw compactError;
    }
  }, [runCompact]);

  const reload = useCallback(async () => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return;
    setError("");
    try {
      await reloadSessionResources(sessionID);
    } catch (reloadError) {
      setError(errorMessage(reloadError));
      throw reloadError;
    }
  }, [reloadSessionResources]);

  const copyLastAssistant = useCallback(async () => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return;
    setError("");
    try {
      const result = await client.dispatch<{ text?: string | null }>(sessionID, {
        type: "get_last_assistant_text",
      });
      if (!result?.text) throw new Error("还没有可复制的助手消息");
      if (!navigator.clipboard?.writeText) throw new Error("当前环境不支持剪贴板写入");
      await navigator.clipboard.writeText(result.text);
    } catch (copyError) {
      setError(errorMessage(copyError));
      throw copyError;
    }
  }, [client, data]);

  const forkAt = useCallback(async (entryId: string, position: "at" | "before") => {
    const sourceSessionId = activeSessionRef.current;
    if (!sourceSessionId || !entryId) return;
    const entryIds = sessionView?.context.entryIds ?? [];
    const index = entryIds.lastIndexOf(entryId);
    if (position === "before" && index === 0) {
      setError("该消息之前没有可分支的历史");
      return;
    }
    const previewMessages = index >= 0 ? messages.slice(0, position === "before" ? index : index + 1) : [];
    const sourceBackend = runtimeState?.backend ?? sessionView?.info.backend ?? "";
    const sourceCwd = sessionView?.info.cwd || runtimeState?.cwd || newSessionCwd || snapshot?.defaultCwd || "";
    const rawTitle = sessionView?.info.name?.trim() || sessionView?.info.firstMessage?.trim() || "";
    const sourceTitle = rawTitle && rawTitle !== "(no messages)" ? rawTitle : sourceSessionId;
    const lastEntryId = sessionView?.leafId || entryIds[entryIds.length - 1] || "";
    const branchSupported = !sourceBackend
      || (Boolean(runtimeState?.backendCapabilities?.fork) && position === "at" && Boolean(lastEntryId) && entryId === lastEntryId);
    const initialModel = runtimeState?.model
      ? { provider: runtimeState.model.provider, modelId: runtimeState.model.id }
      : sessionView?.context.model ?? null;
    const initialThinking = runtimeState?.thinkingLevel ?? sessionView?.context.thinkingLevel ?? "";
    const initialBackendModels = sourceBackend && runtimeState?.backendModels ? runtimeState.backendModels : [];

    selectionRef.current += 1;
    activeSessionRef.current = null;
    data.select(scopeOwner, null);
    setActiveSessionId(null);
    setHistoryWindow(null);
    setSessionLoading(false);
    setSessionRefreshing(false);
    setSessionView(null);
    setRuntimeState(null);
    setSlashCommands([]);
    setSlashCommandsLoading(false);
    setSessionStats(null);
    sessionStatsOpenRef.current = false;
    setSessionStatsOpen(false);
    setDraftBackend(sourceBackend);
    setSuggestions(initialBackendModels);
    setNewSessionCwd(sourceCwd);
    setModelOverride(initialModel);
    setThinkingOverride(initialThinking && initialThinking !== "off" ? initialThinking : "");
    setMessages(previewMessages);
    setStreamingMessage(null);
    setToolProgress([]);
    activeGenerationTimingRef.current = null;
    setLatestGenerationSpeed(null);
    setBusy(false);
    setError("");
    updatePendingFork({
      mode: branchSupported ? "branch" : "handoff",
      explicitHandoff: false,
      branchSupported,
      sourceSessionId,
      sourceTitle,
      sourceBackend,
      sourceCwd,
      sourceEntryId: entryId,
      position,
      note: "",
    });
    if (sourceCwd) {
      void loadModels(sourceCwd).catch(() => undefined);
    }
  }, [data, loadModels, messages, newSessionCwd, runtimeState, scopeOwner, sessionView, snapshot?.defaultCwd, updatePendingFork]);

  const setPendingForkMode = useCallback((mode: "branch" | "handoff") => {
    const currentFork = pendingForkRef.current;
    if (!currentFork) return;
    if (mode === "branch") {
      if (!currentFork.branchSupported || draftBackend !== currentFork.sourceBackend) return;
      setNewSessionCwd(currentFork.sourceCwd);
      updatePendingFork({ ...currentFork, mode: "branch", explicitHandoff: false });
      return;
    }
    updatePendingFork({ ...currentFork, mode: "handoff", explicitHandoff: true });
  }, [draftBackend, updatePendingFork]);

  const setPendingForkNote = useCallback((note: string) => {
    updatePendingFork((current) => (current ? { ...current, note } : null));
  }, [updatePendingFork]);

  const cancelPendingFork = useCallback(() => {
    const sourceSessionId = pendingForkRef.current?.sourceSessionId;
    updatePendingFork(null);
    if (sourceSessionId) {
      void selectSession(sourceSessionId);
      return;
    }
    beginNewSession();
  }, [beginNewSession, selectSession, updatePendingFork]);

  const fork = useCallback((entryId: string) => forkAt(entryId, "at"), [forkAt]);
  const forkBefore = useCallback((entryId: string) => forkAt(entryId, "before"), [forkAt]);

  const clone = useCallback(async () => {
    const leafId = sessionView?.leafId;
    if (!leafId) throw new Error("当前会话还没有可克隆的位置");
    await forkAt(leafId, "at");
  }, [forkAt, sessionView?.leafId]);

  const navigateTree = useCallback(async (entryId: string) => {
    const sessionID = activeSessionRef.current;
    if (!sessionID || !entryId || runtimeState?.isBashRunning) return;
    setError("");
    try {
      const result = await client.dispatch<{ cancelled?: boolean }>(sessionID, {
        type: "navigate_tree",
        targetId: entryId,
      });
      if (result?.cancelled) return;
      await Promise.all([
        loadSession(sessionID, generationRef.current, entryId),
        loadSessionStats(sessionID),
      ]);
      await data.pageHistory(sessionID, "latest");
    } catch (navigateError) {
      setError(errorMessage(navigateError));
      throw navigateError;
    }
  }, [client, data, loadSession, loadSessionStats, runtimeState?.isBashRunning]);

  const editAndResend = useCallback(async (entryId: string, text: string): Promise<void> => {
    const sessionID = activeSessionRef.current;
    if (!sessionID || !entryId || busy || runtimeState?.isBashRunning) return;
    setError("");
    setBusy(true);
    setRuntimeState((current) => ({ ...current, isPromptRunning: true }));
    try {
      await client.dispatch(sessionID, {
        type: "edit_and_resend",
        entryId,
        message: text,
      });
    } catch (editError) {
      setBusy(false);
      setRuntimeState((current) => ({ ...current, isPromptRunning: false, isStreaming: false }));
      if (data.noteWriterConflict(sessionID, editError)) throw editError;
      await Promise.allSettled([
        loadSession(sessionID),
        loadSessionStats(sessionID),
      ]);
      setError(errorMessage(editError));
      throw editError;
    }
    await Promise.allSettled([
      loadSession(sessionID),
      loadSessionStats(sessionID),
    ]);
    await data.pageHistory(sessionID, "latest");
  }, [busy, client, data, loadSession, loadSessionStats, runtimeState?.isBashRunning]);

  const openSessionStats = useCallback(async () => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return;
    setError("");
    sessionStatsOpenRef.current = true;
    setSessionStatsOpen(true);
    try {
      await loadSessionStats(sessionID);
    } catch (statsError) {
      setError(errorMessage(statsError));
      throw statsError;
    }
  }, [loadSessionStats]);

  const closeSessionStats = useCallback(() => {
    sessionStatsOpenRef.current = false;
    setSessionStatsOpen(false);
  }, []);

  const renameSession = useCallback(async (sessionId: string, rawName: string) => {
    const name = rawName.trim();
    if (!name) return;
    setError("");
    try {
      await client.renameSession(sessionId, name);
      await refreshSnapshot();
      if (activeSessionRef.current === sessionId) await loadSession(sessionId);
    } catch (renameError) {
      setError(errorMessage(renameError));
      throw renameError;
    }
  }, [client, loadSession, refreshSnapshot]);

  const deleteSession = useCallback(async (sessionId: string) => {
    setError("");
    try {
      await client.deleteSession(sessionId);
      if (activeSessionRef.current === sessionId) beginNewSession();
      await refreshSnapshot();
    } catch (deleteError) {
      setError(errorMessage(deleteError));
      throw deleteError;
    }
  }, [beginNewSession, client, refreshSnapshot]);

  const selectedModel = activeSessionId
    ? runtimeState?.model
      ? { provider: runtimeState.model.provider, modelId: runtimeState.model.id }
      : sessionView?.context.model ?? null
    : newSessionModel;
  const thinkingLevel = activeSessionId
    ? runtimeState?.thinkingLevel ?? sessionView?.context.thinkingLevel ?? "off"
    : draftThinking.level;
  const queuedMessages = runtimeState?.queuedMessages ?? emptyQueue;
  const pendingMessages: AgentMessage[] = activeSessionId
    ? [...queuedMessages.steering, ...queuedMessages.followUp].map((text, index) => ({ id: `queue-${index}`, role: "user", content: text, pending: true }))
    : [];
  const loadHistory = useCallback(async (direction: "older" | "newer" | "latest", aroundId?: string) => {
    const id = activeSessionRef.current;
    if (!id) return;
    try { await data.pageHistory(id, direction, aroundId); }
    catch (error) { setError(errorMessage(error)); throw error; }
  }, [data]);
  const loadNodes = useCallback((query: ReadResourceRequest = {}) => {
    const id = activeSessionRef.current;
    if (!id) return Promise.reject(new Error("请选择会话"));
    return data.nodes(id, query);
  }, [data]);
  const loadDirectory = useCallback(async (project: string, search = "", more = false, force = false) => {
    try { return await data.loadDirectory(project, search, more, force); }
    catch (error) { setError(errorMessage(error)); throw error; }
  }, [data]);

  const loadProjects = useCallback(async () => {
    try { await data.loadProjects(); }
    catch (error) { setError(errorMessage(error)); throw error; }
  }, [data]);
  const directory = useCallback((project: string, search = "") => data.directory(project, search), [data]);
  const watchDirectory = useCallback((project: string, search = "") => data.watchDirectory(project, search), [data]);

  return {
    data,
    historyWindow,
    toolProgress,
    loadHistory,
    loadNodes,
    loadDirectory,
    hasMoreProjects: data.hasMoreProjects,
    loadProjects,
    directory,
    watchDirectory,
    imageCache,
    status,
    error: error || (backend && activeSessionId ? data.session(activeSessionId)?.live.errorMessage || "" : ""),
    snapshot,
    models, backend, backends, chooseBackend, backendLoading,
    sessionView,
    sessionLoading,
    sessionRefreshing,
    runtimeState,
    activeSessionId,
    workingDirectory: activeSessionId
      ? sessionView?.info.cwd ?? runtimeState?.cwd ?? ""
      : newSessionCwd,
    selectedModel,
    thinkingLevel,
    toolPreset,
    queuedMessages,
    slashCommands,
    slashCommandsLoading,
    sessionStats,
    sessionStatsOpen,
    messages,
    pendingMessages,
    streamingMessage,
    latestGenerationSpeed,
    latestUsageInfo: activeSessionId ? data.latestUsage(activeSessionId) : null,
    busy,
    login,
    selectSession,
    beginNewSession,
    addProject,
    removeProject,
    send,
    abort,
    clearQueue,
    setModel: changeModel,
    setThinkingLevel: changeThinkingLevel,
    setToolPreset: changeToolPreset,
    browseDirectories,
    setWorkingDirectory: changeWorkingDirectory,
    compact,
    reload,
    copyLastAssistant,
    fork,
    forkBefore,
    pendingFork,
    setPendingForkMode,
    setPendingForkNote,
    cancelPendingFork,
    editAndResend,
    clone,
    navigateTree,
    openSessionStats,
    closeSessionStats,
    renameSession,
    deleteSession,
    cancelConnection,
    retry: connect,
  };
}
