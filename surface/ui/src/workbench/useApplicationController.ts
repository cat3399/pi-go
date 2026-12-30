import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type {
  AgentMessage,
  ApplicationClient,
  BackendInfo, BackendModel,
  ApplicationEventEnvelope,
  ApplicationSnapshot,
  DirectoryView,
  EnvironmentInfo,
  ImageAttachment,
  ModelsView,
  ProjectInfo,
  ProjectTrustStatus,
  QueuedMessages,
  SelectedModel,
  SessionStatsInfo,
  SessionRuntimeState,
  SessionInfo,
  NodesPage,
  ReadResourceRequest,
  LiveSnapshot,
  SlashCommandInfo,
  SwitchEnvironmentCommand,
  SwitchEnvironmentResult,
} from "../contracts";
import {
  LOCAL_ENVIRONMENT_ID,
  isRemoteEnvironment,
  normalizeEnvironmentId,
  performForkSessionTo,
  resolveNewSessionCreateCwd,
  resolveNewSessionCwdForSwitch,
  sameProject,
  sortEnvironments,
} from "../environments";
import {
  DEFAULT_TOOL_CATALOG,
  PRESET_DEFAULT,
  getPresetFromTools,
  getToolNamesForPreset,
  type ToolEntry,
  type ToolPreset,
} from "../tool-presets";
import { backendModels, externalCommand } from "./backend-models";
import { isThinkingLevel, modelThinkingChoices, sessionDraftThinking } from "./model-thinking";
import { SessionImageCache } from "./session-images";
import { RefreshScheduler } from "./refresh-scheduler";
import { applicationDataFor, type ApplicationDataStore, type DirectoryWindow, type HistoryWindow } from "./application-data";

type ControllerStatus = "connecting" | "auth" | "ready" | "error";
export type SendBehavior = "prompt" | "steer" | "follow_up";

interface WorkbenchSession {
  sessionId: string;
  environmentId: string;
  activeEnvironmentId: string;
  activeCwd: string;
  activeEnvOffline?: boolean;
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
  directory(project: string, search?: string, environmentId?: string): DirectoryWindow | undefined;
  watchDirectory(project: string, search?: string, environmentId?: string): () => void;
  loadDirectory(project: string, search?: string, more?: boolean, force?: boolean, environmentId?: string): Promise<DirectoryWindow>;
  hasMoreProjects: boolean;
  loadProjects(): Promise<void>;
  imageCache: SessionImageCache;
  status: ControllerStatus;
  error: string;
  snapshot: ApplicationSnapshot | null;
  environments: EnvironmentInfo[];
  refreshEnvironments(): Promise<EnvironmentInfo[]>;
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
  activeEnvironmentId: string;
  sessionEnvironmentId: string;
  workingDirectory: string;
  selectedModel: SelectedModel | null;
  thinkingLevel: string;
  toolPreset: ToolPreset;
  availableTools: ToolEntry[];
  activeToolNames: string[];
  projectTrust: ProjectTrustStatus | null;
  queuedMessages: QueuedMessages;
  slashCommands: SlashCommandInfo[];
  slashCommandsLoading: boolean;
  sessionStats: SessionStatsInfo | null;
  sessionStatsOpen: boolean;
  messages: AgentMessage[];
  pendingMessages: AgentMessage[];
  hasStreaming: boolean;
  dataRevision: number;
  busy: boolean;
  login(password: string): Promise<void>;
  selectSession(sessionId: string): Promise<void>;
  beginNewSession(cwd?: string, environmentId?: string): void;
  addProject(path: string, environmentId?: string): Promise<ProjectInfo>;
  removeProject(path: string, environmentId?: string): Promise<void>;
  send(text: string, behavior?: SendBehavior, images?: ImageAttachment[], onSessionCreated?: (sessionId: string) => void): Promise<void>;
  abort(): Promise<void>;
  clearQueue(): Promise<string[]>;
  setModel(model: SelectedModel): Promise<void>;
  setThinkingLevel(level: string): Promise<void>;
  setToolPreset(preset: ToolPreset): Promise<void>;
  setActiveTools(toolNames: string[]): Promise<void>;
  trustActiveProject(): Promise<void>;
  reloadConfiguration(): Promise<void>;
  browseDirectories(path?: string, environmentId?: string): Promise<DirectoryView>;
  setWorkingDirectory(path: string, environmentId?: string): Promise<void>;
  switchEnvironment(environmentId: string, cwd?: string): Promise<void>;
  compact(customInstructions?: string): Promise<void>;
  reload(): Promise<void>;
  copyLastAssistant(): Promise<void>;
  fork(entryId: string): Promise<void>;
  forkBefore(entryId: string): Promise<void>;
  forkSessionTo(sessionId: string, environmentId: string, cwd?: string): Promise<void>;
  editAndResend(entryId: string, text: string): Promise<void>;
  clone(): Promise<void>;
  navigateTree(entryId: string): Promise<void>;
  refreshSessionStats(): void;
  openSessionStats(): Promise<void>;
  closeSessionStats(): void;
  renameSession(sessionId: string, name: string): Promise<void>;
  deleteSession(sessionId: string): Promise<void>;
  cancelConnection(): void;
  retry(): Promise<void>;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

const emptyQueue: QueuedMessages = { steering: [], followUp: [] };
const emptyTools: LiveSnapshot["toolsRunning"] = [];
const emptyPendingMessages: AgentMessage[] = [];

function defaultModel(models: ModelsView | null): SelectedModel | null {
  if (models?.defaultModel) return models.defaultModel;
  const first = models?.modelList[0];
  return first ? { provider: first.provider, modelId: first.id } : null;
}

const emptyEnvironments: EnvironmentInfo[] = [];

export function useApplicationController(client: ApplicationClient): ApplicationController {
  const data = useMemo(() => applicationDataFor(client), [client]);
  const scopeOwner = useMemo(() => Symbol("workbench"), [client]);
  const imageCache = useMemo(() => new SessionImageCache((id, query, known) => client.readResource(id, "image", query, known), data.cache), [client, data]);
  const [historyWindow, setHistoryWindow] = useState<HistoryWindow | null>(null);
  const [toolProgress, setToolProgress] = useState<LiveSnapshot["toolsRunning"]>(emptyTools);
  const [status, setStatus] = useState<ControllerStatus>("connecting");
  const [error, setError] = useState("");
  const [snapshot, setSnapshot] = useState<ApplicationSnapshot | null>(null);
  const [nativeModels, setModels] = useState<ModelsView | null>(null);
  const [sessionView, setSessionView] = useState<WorkbenchSession | null>(null);
  const [sessionLoading, setSessionLoading] = useState(false);
  const [sessionRefreshing, setSessionRefreshing] = useState(false);
  const [runtimeState, setRuntimeState] = useState<SessionRuntimeState | null>(null);
  const [activeSessionId, setActiveSessionId] = useState<string | null>(null);
  const [newSessionEnvironmentId, setNewSessionEnvironmentId] = useState(LOCAL_ENVIRONMENT_ID);
  const [newSessionCwd, setNewSessionCwd] = useState("");
  const [fallbackEnvironments, setFallbackEnvironments] = useState<EnvironmentInfo[]>(emptyEnvironments);
  const environments = useMemo(
    () => sortEnvironments(snapshot?.environments ?? fallbackEnvironments),
    [snapshot?.environments, fallbackEnvironments],
  );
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
  const selectedOverride = modelOverride && models?.modelList.some((m) =>
    m.provider === modelOverride.provider && m.id === modelOverride.modelId
  ) ? modelOverride : null;
  const newSessionModel = backend
    ? (modelOverride?.provider === backend ? modelOverride : models?.defaultModel ?? null)
    : selectedOverride ?? defaultModel(models);
  const [thinkingOverride, setThinkingOverride] = useState("");
  const draftThinking = backend
    ? { level: thinkingOverride, requested: thinkingOverride || undefined }
    : sessionDraftThinking(models, newSessionModel, thinkingOverride);
  const [toolPreset, setToolPresetState] = useState<ToolPreset>("default");
  const [availableTools, setAvailableTools] = useState<ToolEntry[]>(() =>
    DEFAULT_TOOL_CATALOG.map((item) => ({ ...item, active: PRESET_DEFAULT.includes(item.name) })),
  );
  const availableToolsRef = useRef<ToolEntry[]>(availableTools);
  availableToolsRef.current = availableTools;
  const toolsMutationRef = useRef<{ seq: number; pending: number; tail: Promise<void> }>({
    seq: 0,
    pending: 0,
    tail: Promise.resolve(),
  });
  const [activeToolNames, setActiveToolNamesState] = useState<string[]>(() => [...PRESET_DEFAULT]);
  const [projectTrust, setProjectTrust] = useState<ProjectTrustStatus | null>(null);
  const [slashCommands, setSlashCommands] = useState<SlashCommandInfo[]>([]);
  const [slashCommandsLoading, setSlashCommandsLoading] = useState(false);
  const [sessionStats, setSessionStats] = useState<SessionStatsInfo | null>(null);
  const [sessionStatsOpen, setSessionStatsOpen] = useState(false);
  const [messages, setMessages] = useState<AgentMessage[]>([]);
  const [hasStreaming, setHasStreaming] = useState(false);
  const [dataRevision, setDataRevision] = useState(0);
  const [busy, setBusy] = useState(false);

  const activeSessionRef = useRef<string | null>(null);
  const selectionRef = useRef(0);
  const selection = selectionRef.current;
  const generationRef = useRef(0);
  const sessionStatsOpenRef = useRef(false);
  const modelsRequestRef = useRef(0);
  const modelWorkspace = useRef({ cwd: "", env: LOCAL_ENVIRONMENT_ID as string });
  const configurationRevisionRef = useRef(data.configurationVersion);
  const storeErrorRef = useRef("");
  const appliedSessionRef = useRef<{
    sessionId: string;
    generation: string;
    window: HistoryWindow;
    pending: unknown;
    metadata: unknown;
    leafId: string | null;
    running: boolean;
    state: SessionRuntimeState | undefined;
    loaded: AgentMessage[];
    entryIds: string[];
    view: WorkbenchSession;
  } | null>(null);

  const chooseBackend = useCallback((id: string) => {
    if (activeSessionRef.current) return;
    setDraftBackend(id);
    setModelOverride(null);
    setThinkingOverride("");
    if (id !== draftBackend) setSuggestions([]);
    setError("");
  }, [draftBackend]);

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

  useEffect(() => {
    if (status !== "ready" || snapshot?.environments || !client.environments) return;
    let current = true;
    void client.environments().then((items) => {
      if (!current) return;
      setFallbackEnvironments(items);
      data.setEnvironments(items);
    }).catch(() => {
      if (current) setFallbackEnvironments(emptyEnvironments);
    });
    return () => { current = false; };
  }, [client, data, snapshot?.environments, status]);

  const loadModels = useCallback(async (cwd: string, generation = generationRef.current, environmentId?: string) => {
    const env = normalizeEnvironmentId(environmentId);
    const resolvedCwd = cwd || (isRemoteEnvironment(env) ? "" : data.snapshot?.defaultCwd || "");
    const request = ++modelsRequestRef.current;
    modelWorkspace.current = { cwd: resolvedCwd, env };
    const scope = isRemoteEnvironment(env) ? `models:${env}` : "models";
    const value = await data.cached(scope, resolvedCwd, () => client.models(resolvedCwd, env));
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
    force = false,
  ) => {
    const cached = data.session(sessionId);
    const revision = cached?.live.state?.statsRevision;
    if (cached?.metadata.info.backend && revision === undefined) return null;
    const scope = revision === undefined ? "stats" : `stats:${cached?.window.version.generation}:${revision}`;
    const value = await data.cached(scope, sessionId, () => client.dispatch<SessionStatsInfo>(sessionId, { type: "get_session_stats" }), force);
    if (generation !== generationRef.current || activeSessionRef.current !== sessionId ||
        revision !== data.session(sessionId)?.live.state?.statsRevision) return null;
    setSessionStats(value);
    return value;
  }, [client, data]);

  // Keep session stats aligned with settled revisions for both native and
  // external sessions (including when switching back into a running session).
  useEffect(() => {
    if (!activeSessionId || runtimeState?.statsRevision === undefined) return;
    void loadSessionStats(activeSessionId).catch((error) => {
      if (activeSessionRef.current === activeSessionId) setError(errorMessage(error));
    });
  }, [activeSessionId, runtimeState?.statsRevision, historyWindow?.version.generation, busy, loadSessionStats]);

  const refreshSessionStats = useCallback(() => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return;
    void loadSessionStats(sessionID, generationRef.current, true).catch(() => undefined);
  }, [loadSessionStats]);

  const loadSessionCapabilities = useCallback(async (id: string, retryReadOnly = false) => {
    const generation = generationRef.current;
    if (data.session(id)?.metadata.info.backend) return loadSlashCommands(id, generation);
    const readToolSeq = toolsMutationRef.current.seq;
    const tools = await data.sessionTools(id, retryReadOnly);
    if (generation !== generationRef.current || activeSessionRef.current !== id || tools === null) return;
    if (toolsMutationRef.current.pending === 0 && toolsMutationRef.current.seq === readToolSeq) {
      setAvailableTools(tools);
      setActiveToolNamesState(tools.filter((tool) => tool.active).map((tool) => tool.name));
      setToolPresetState(getPresetFromTools(tools));
    }
    try { await Promise.all([loadSlashCommands(id, generation), loadSessionStats(id, generation)]); }
    catch (error) { if (!data.noteWriterConflict(id, error)) throw error; }
  }, [data, loadSlashCommands, loadSessionStats]);

  const applyCachedSession = useCallback((sessionId: string): WorkbenchSession | null => {
    const cached = data.session(sessionId);
    if (!cached || activeSessionRef.current !== sessionId) return null;
    const { metadata, live, window } = cached;
    const generation = window.version.generation;
    imageCache.selectSession(sessionId, generation);
    const prev = appliedSessionRef.current;
    const sameMessages = Boolean(
      prev
      && prev.sessionId === sessionId
      && prev.generation === generation
      && prev.window === window
      && prev.pending === cached.pending,
    );
    let loaded: AgentMessage[];
    let entryIds: string[];
    if (sameMessages && prev) {
      loaded = prev.loaded;
      entryIds = prev.entryIds;
    } else {
      loaded = [];
      entryIds = [];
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
    }
    const state = live.state;
    const leafId = live.active && live.history ? live.history.leafId : metadata.leafId;
    const environmentId = normalizeEnvironmentId(state?.environmentId ?? metadata.environmentId ?? metadata.info.environmentId);
    const activeEnvironmentId = normalizeEnvironmentId(state?.activeEnvironmentId ?? metadata.activeEnvironmentId ?? environmentId);
    const activeCwd = state?.activeCwd || metadata.activeCwd || metadata.info.cwd || state?.cwd || "";
    const view: WorkbenchSession = (
      sameMessages
      && prev
      && prev.metadata === metadata
      && prev.leafId === leafId
      && prev.running === live.active
      && prev.state === state
    )
      ? prev.view
      : {
          sessionId,
          environmentId,
          activeEnvironmentId,
          activeCwd,
          activeEnvOffline: state ? state.activeEnvOffline : metadata.activeEnvOffline,
          filePath: metadata.filePath,
          info: metadata.info,
          leafId,
          context: { messages: loaded, entryIds, thinkingLevel: state?.thinkingLevel ?? "off",
            model: state?.model ? { provider: state.model.provider, modelId: state.model.id } : null },
          running: live.active, state,
        };
    appliedSessionRef.current = {
      sessionId, generation, window, pending: cached.pending, metadata, leafId,
      running: live.active, state, loaded, entryIds, view,
    };
    setSessionView(view);
    setHistoryWindow(window);
    setMessages(loaded);
    setHasStreaming(Boolean(window.following && live.streaming));
    setToolProgress(window.following && live.toolsRunning?.length ? live.toolsRunning : emptyTools);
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

  const refreshEnvironments = useCallback(async () => {
    if (client.environments) {
      try {
        const items = await client.environments();
        setFallbackEnvironments(items);
        data.setEnvironments(items);
        return sortEnvironments(items);
      } catch {
        // Fall through to overview refresh.
      }
    }
    const value = await refreshSnapshot();
    return sortEnvironments(value?.environments ?? []);
  }, [client, data, refreshSnapshot]);

  useEffect(() => data.observe(() => {
    setDataRevision(data.version);
    setSnapshot(data.snapshot);
    const activeId = activeSessionRef.current;
    if (activeId && data.isMissing(activeId)) {
      activeSessionRef.current = null;
      setActiveSessionId(null);
      setSessionView(null); setRuntimeState(null); setHistoryWindow(null);
      setMessages([]); appliedSessionRef.current = null; setHasStreaming(false); setBusy(false); setSessionLoading(false);
      setSlashCommands([]); setSessionStats(null);
      sessionStatsOpenRef.current = false; setSessionStatsOpen(false);
    } else if (activeId) applyCachedSession(activeId);
    const previousError = storeErrorRef.current;
    storeErrorRef.current = data.lastError;
    if (data.lastError) setError(data.lastError);
    else if (previousError) setError((current) => current === previousError ? "" : current);
    if (configurationRevisionRef.current !== data.configurationVersion) {
      configurationRevisionRef.current = data.configurationVersion;
      const id = activeSessionRef.current;
      const sessionMeta = id ? data.session(id)?.metadata : undefined;
      const cwd = id ? sessionMeta?.info.cwd : modelWorkspace.current.cwd;
      const envId = id ? (sessionMeta?.environmentId ?? sessionMeta?.info.environmentId) : modelWorkspace.current.env;
      const work: Promise<unknown>[] = [];
      if (cwd && (!id || !sessionMeta?.info.backend)) work.push(loadModels(cwd, generationRef.current, envId));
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
    if (event.type === "message_end" && (event.message as AgentMessage | undefined)?.role === "assistant") {
      void loadSessionStats(envelope.sessionId, generationRef.current, true).catch(() => undefined);
    } else if (event.type === "turn_end" || event.type === "agent_settled" || event.type === "compaction_end" || (event.type === "operation" && event.status === "completed")) {
      eventRefreshes.request({ generation: generationRef.current, sessionId: envelope.sessionId, turn: true });
    } else if (event.type === "operation" && event.status === "failed") {
      setError(typeof event.errorMessage === "string" ? event.errorMessage : "指令执行失败");
    }
  }, [eventRefreshes, imageCache, loadSessionStats]);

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
    setNewSessionEnvironmentId(LOCAL_ENVIRONMENT_ID);
    setNewSessionCwd("");
    setFallbackEnvironments(emptyEnvironments);
    setModelOverride(null);
    setThinkingOverride("");
    setToolPresetState("default");
    setAvailableTools(DEFAULT_TOOL_CATALOG.map((item) => ({ ...item, active: PRESET_DEFAULT.includes(item.name) })));
    setActiveToolNamesState([...PRESET_DEFAULT]);
    setProjectTrust(null);
    setSlashCommands([]);
    setSlashCommandsLoading(false);
    setSessionStats(null);
    sessionStatsOpenRef.current = false;
    setSessionStatsOpen(false);
    setMessages([]);
    appliedSessionRef.current = null; setHasStreaming(false);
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
    data.select(scopeOwner, sessionId);
    setActiveSessionId(sessionId);
    const cached = applyCachedSession(sessionId);
    setSessionLoading(!cached);
    setSessionRefreshing(refreshing && Boolean(cached));
    if (!cached) { setSessionView(null); setRuntimeState(null); setHistoryWindow(null); setMessages([]); appliedSessionRef.current = null; setHasStreaming(false); }
    setSlashCommands([]);
    setSlashCommandsLoading(false);
    setSessionStats(null);
    sessionStatsOpenRef.current = false;
    setSessionStatsOpen(false);
    setError("");
    try {
      if (refreshing) await data.refreshSession(sessionId);
      const view = await loadSession(sessionId, generationRef.current, "", false);
      if (view) {
        setSessionLoading(false);
        const capabilities = await Promise.allSettled([
          view.info.backend ? undefined : loadModels(view.info.cwd, generationRef.current, view.environmentId),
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

  const beginNewSession = useCallback((cwd?: string, environmentId?: string) => {
    selectionRef.current += 1;
    const currentEnvId = activeSessionRef.current
      ? normalizeEnvironmentId(
          runtimeState?.activeEnvironmentId
          ?? sessionView?.activeEnvironmentId
          ?? sessionView?.environmentId
          ?? sessionView?.info.environmentId,
        )
      : normalizeEnvironmentId(newSessionEnvironmentId);
    const nextEnvId = environmentId !== undefined
      ? normalizeEnvironmentId(environmentId)
      : currentEnvId;
    const currentCwd = activeSessionRef.current
      ? (runtimeState?.activeCwd || sessionView?.activeCwd || sessionView?.info.cwd || "")
      : newSessionCwd;
    const nextCwd = resolveNewSessionCwdForSwitch({
      currentEnvironmentId: currentEnvId,
      currentCwd: resolveNewSessionCreateCwd(currentCwd, currentEnvId, snapshot?.defaultCwd),
      targetEnvironmentId: nextEnvId,
      targetCwd: cwd,
      localDefaultCwd: snapshot?.defaultCwd,
      environments,
    });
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
    setNewSessionEnvironmentId(nextEnvId);
    setNewSessionCwd(nextCwd);
    setModelOverride(null);
    setThinkingOverride("");
    setToolPresetState("default");
    setAvailableTools(DEFAULT_TOOL_CATALOG.map((item) => ({ ...item, active: PRESET_DEFAULT.includes(item.name) })));
    setActiveToolNamesState([...PRESET_DEFAULT]);
    setMessages([]);
    appliedSessionRef.current = null; setHasStreaming(false);
    setBusy(false);
    setError("");
    if (nextCwd || isRemoteEnvironment(nextEnvId)) {
      void loadModels(nextCwd, generationRef.current, nextEnvId).catch((modelsError) => {
        if (activeSessionRef.current === null) setError(errorMessage(modelsError));
      });
    }
  }, [
    data,
    environments,
    scopeOwner,
    loadModels,
    newSessionCwd,
    newSessionEnvironmentId,
    runtimeState?.activeCwd,
    runtimeState?.activeEnvironmentId,
    sessionView?.activeCwd,
    sessionView?.activeEnvironmentId,
    sessionView?.environmentId,
    sessionView?.info.cwd,
    sessionView?.info.environmentId,
    snapshot?.defaultCwd,
  ]);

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
      loadModels(view.info.cwd, generationRef.current, view.environmentId),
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
        const type = backend
          ? "abort"
          : runtimeState?.isBashRunning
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
        await loadSessionStats(sessionId, generationRef.current, true);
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
        if (argument !== "none" && argument !== "readonly" && argument !== "default" && argument !== "full") {
          throw new Error("用法：/tools <none|readonly|default|full>");
        }
        const nextNames = getToolNamesForPreset(argument);
        await client.dispatch(sessionId, { type: "set_tools", toolNames: nextNames });
        setActiveToolNamesState(nextNames);
        setAvailableTools((current) => current.map((item) => ({ ...item, active: nextNames.includes(item.name) })));
        setToolPresetState(argument);
        return true;
      }
      default:
        return false;
    }
  }, [backend, client, loadSession, loadSessionStats, models, refreshSnapshot, reloadSessionResources, runCompact, runtimeState?.isBashRunning, runtimeState?.isCompacting]);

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

      const imagePayload = images.length
        ? { images: images.map((image) => ({ type: "image", data: image.data, mimeType: image.mimeType })) }
        : {};

      if (!sessionID) {
        if (behavior !== "prompt") throw new Error("请先打开会话");
        const targetEnvId = normalizeEnvironmentId(newSessionEnvironmentId);
        const targetCwd = resolveNewSessionCreateCwd(newSessionCwd, targetEnvId, snapshot.defaultCwd);
        const created = await client.createSession({
          cwd: targetCwd,
          ...(isRemoteEnvironment(targetEnvId) ? { environmentId: targetEnvId } : {}),
          ...(newSessionModel && (backend || selectedOverride) ? {
            provider: newSessionModel.provider,
            modelId: newSessionModel.modelId,
          } : {}),
          thinkingLevel: backend || thinkingOverride ? draftThinking.requested : undefined,
          ...(backend ? { backend } : { toolNames: activeToolNames }),
        });
        sessionID = created.sessionId;
        onSessionCreated?.(sessionID);
        createdSession = true;
        if (selection === selectionRef.current && generation === generationRef.current) {
          activeSessionRef.current = sessionID;
          data.select(scopeOwner, sessionID);
          setActiveSessionId(sessionID);
          const resolvedEnvId = normalizeEnvironmentId(created.environmentId ?? targetEnvId);
          setRuntimeState({
            sessionId: sessionID,
            environmentId: resolvedEnvId,
            activeEnvironmentId: resolvedEnvId,
            activeCwd: targetCwd,
            cwd: targetCwd,
            backend: backend || undefined,
            thinkingLevel: created.thinkingLevel,
            model: created.model ? {
              id: created.model.modelId,
              provider: created.model.provider,
            } : undefined,
            queuedMessages: emptyQueue,
          });
        }
        await refreshSnapshot();
      }

      const canSteer = !backend || Boolean(runtimeState?.backendCapabilities?.steer);
      if (behavior === "steer" || behavior === "follow_up") {
        await dispatchInput(sessionID, {
          // The server may have finished since the UI observed it running.
          // Prompt owns the atomic queue-or-start boundary, as in pi's TUI.
          type: "prompt", message: text,
          streamingBehavior: behavior === "follow_up" || !canSteer ? "followUp" : "steer",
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
          streamingBehavior: canSteer ? "steer" : "followUp",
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
    selectedOverride,
    thinkingOverride,
    backend,
    runtimeState?.backendCapabilities?.steer,
    newSessionCwd,
    newSessionEnvironmentId,
    draftThinking.requested,
    handleBuiltinSlashCommand,
    loadSession,
    loadSlashCommands,
    refreshSnapshot,
    snapshot,
    activeToolNames,
    data,
    scopeOwner,
  ]);

  const abort = useCallback(async () => {
    const sessionID = activeSessionRef.current;
    if (!sessionID) return;
    setError("");
    try {
      const type = backend
        ? "abort"
        : runtimeState?.isBashRunning
          ? "abort_bash"
          : runtimeState?.isCompacting
            ? "abort_compaction"
            : "abort";
      await client.dispatch(sessionID, { type });
    } catch (abortError) {
      setError(errorMessage(abortError));
      throw abortError;
    }
  }, [backend, client, runtimeState?.isBashRunning, runtimeState?.isCompacting]);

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

  const setActiveTools = useCallback((toolNames: string[]) => {
    setError("");
    const unique = [...new Set(toolNames)];
    const sessionID = activeSessionRef.current;
    const baseCatalog = availableToolsRef.current.length > 0 ? availableToolsRef.current : DEFAULT_TOOL_CATALOG;
    const nextCatalog = baseCatalog.map((item) => ({
      ...item,
      active: unique.includes(item.name),
    }));
    availableToolsRef.current = nextCatalog;
    setActiveToolNamesState(unique);
    setAvailableTools(nextCatalog);
    setToolPresetState(getPresetFromTools(nextCatalog));
    if (!sessionID) return Promise.resolve();

    const seq = ++toolsMutationRef.current.seq;
    toolsMutationRef.current.pending += 1;
    const step = async () => {
      try {
        await client.dispatch(sessionID, {
          type: "set_tools",
          toolNames: unique,
        });
        if (toolsMutationRef.current.seq === seq) {
          data.cache.put(JSON.stringify(["configuration", "tools", sessionID]), nextCatalog);
        }
      } catch (toolsError) {
        data.cache.invalidate(JSON.stringify(["configuration", "tools", sessionID]));
        if (activeSessionRef.current === sessionID) {
          setError(errorMessage(toolsError));
          void loadSessionCapabilities(sessionID).catch(() => undefined);
        }
        throw toolsError;
      } finally {
        toolsMutationRef.current.pending -= 1;
      }
    };
    const nextPromise = toolsMutationRef.current.tail.then(step, step);
    toolsMutationRef.current.tail = nextPromise.catch(() => undefined);
    return nextPromise;
  }, [client, data, loadSessionCapabilities]);

  const changeToolPreset = useCallback(async (preset: ToolPreset) => {
    await setActiveTools(getToolNamesForPreset(preset));
  }, [setActiveTools]);

  const browseDirectories = useCallback((path = "", environmentId?: string) => {
    return client.browseDirectories(path, environmentId);
  }, [client]);

  const addProject = useCallback(async (path: string, environmentId?: string) => {
    setError("");
    try {
      const project = await client.addProject(path, environmentId);
      await refreshSnapshot();
      return project;
    } catch (projectError) {
      setError(errorMessage(projectError));
      throw projectError;
    }
  }, [client, refreshSnapshot]);

  const removeProject = useCallback(async (path: string, environmentId?: string) => {
    setError("");
    try {
      await client.removeProject(path, environmentId);
      const value = await refreshSnapshot();
      if (!activeSessionRef.current && sameProject(newSessionCwd, newSessionEnvironmentId, path, environmentId)) {
        const fallbackProject = value?.projects[0];
        const fallbackEnv = normalizeEnvironmentId(fallbackProject?.environmentId);
        const fallbackPath = resolveNewSessionCreateCwd(fallbackProject?.path || "", fallbackEnv, value?.defaultCwd);
        setNewSessionEnvironmentId(fallbackEnv);
        setNewSessionCwd(fallbackPath);
        if (fallbackPath || isRemoteEnvironment(fallbackEnv)) await loadModels(fallbackPath, generationRef.current, fallbackEnv);
      }
    } catch (projectError) {
      setError(errorMessage(projectError));
      throw projectError;
    }
  }, [client, loadModels, newSessionCwd, newSessionEnvironmentId, refreshSnapshot]);

  const changeWorkingDirectory = useCallback(async (path: string, environmentId?: string) => {
    if (activeSessionRef.current) return;
    setError("");
    const nextEnvId = environmentId !== undefined
      ? normalizeEnvironmentId(environmentId)
      : normalizeEnvironmentId(newSessionEnvironmentId);
    setNewSessionEnvironmentId(nextEnvId);
    setNewSessionCwd(path);
    try {
      await loadModels(path, generationRef.current, nextEnvId);
    } catch (directoryError) {
      setError(errorMessage(directoryError));
      throw directoryError;
    }
  }, [loadModels, newSessionEnvironmentId]);

  const switchEnvironment = useCallback(async (environmentId: string, cwd?: string) => {
    setError("");
    const targetEnvId = normalizeEnvironmentId(environmentId);
    const targetCwd = cwd?.trim() || "";
    const sessionID = activeSessionRef.current;
    if (!sessionID) {
      const nextCwd = resolveNewSessionCwdForSwitch({
        currentEnvironmentId: newSessionEnvironmentId,
        currentCwd: newSessionCwd,
        targetEnvironmentId: targetEnvId,
        targetCwd,
        localDefaultCwd: snapshot?.defaultCwd,
        environments,
      });
      setNewSessionEnvironmentId(targetEnvId);
      setNewSessionCwd(nextCwd);
      try {
        await loadModels(nextCwd, generationRef.current, targetEnvId);
      } catch (modelsError) {
        setError(errorMessage(modelsError));
        throw modelsError;
      }
      return;
    }
    if (backend) {
      const err = new Error("外部 Agent 会话不支持切换执行环境");
      setError(err.message);
      throw err;
    }
    if (busy) {
      const err = new Error("当前任务正在运行，请等待空闲后再切换执行环境");
      setError(err.message);
      throw err;
    }
    try {
      const command: SwitchEnvironmentCommand = {
        type: "switch_environment",
        environmentId: targetEnvId,
        ...(targetCwd ? { cwd: targetCwd } : {}),
      };
      const result = await client.dispatch<SwitchEnvironmentResult>(sessionID, command);
      if (result?.error) {
        throw new Error(result.error);
      }
      if (result?.state === "accepted") return;
      const nextEnvId = normalizeEnvironmentId(result?.environmentId || targetEnvId);
      const nextCwd = result?.cwd || targetCwd;
      setRuntimeState((current) => ({
        ...current,
        activeEnvironmentId: nextEnvId,
        activeEnvOffline: false,
        ...(nextCwd ? { activeCwd: nextCwd } : {}),
      }));
      data.invalidateSession(sessionID, true);
      await loadSession(sessionID, generationRef.current, "", true);
    } catch (switchError) {
      setError(errorMessage(switchError));
      throw switchError;
    }
  }, [backend, busy, client, data, environments, loadModels, loadSession, newSessionCwd, newSessionEnvironmentId, snapshot?.defaultCwd]);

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
    const sessionID = activeSessionRef.current;
    if (!sessionID || !entryId) return;
    setError("");
    try {
      const result = await client.dispatch<{
        cancelled?: boolean;
        newSessionId?: string;
      }>(sessionID, {
        type: "fork",
        entryId,
        position,
      });
      if (!result?.newSessionId || result.cancelled) return;
      await refreshSnapshot();
      await selectSession(result.newSessionId);
    } catch (forkError) {
      setError(errorMessage(forkError));
      throw forkError;
    }
  }, [client, refreshSnapshot, selectSession]);

  const fork = useCallback((entryId: string) => forkAt(entryId, "at"), [forkAt]);
  const forkBefore = useCallback((entryId: string) => forkAt(entryId, "before"), [forkAt]);

  const forkSessionTo = useCallback(async (sessionId: string, environmentId: string, cwd?: string) => {
    if (!sessionId) return;
    setError("");
    try {
      await performForkSessionTo({
        client,
        sessionId,
        environmentId,
        cwd,
        localDefaultCwd: snapshot?.defaultCwd,
        environments,
        refreshSnapshot,
        selectSession,
      });
    } catch (forkError) {
      setError(errorMessage(forkError));
      throw forkError;
    }
  }, [client, environments, refreshSnapshot, selectSession, snapshot?.defaultCwd]);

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
      await loadSessionStats(sessionID, generationRef.current, true);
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
  const pendingMessages: AgentMessage[] = useMemo(() => (
    activeSessionId && (queuedMessages.steering.length > 0 || queuedMessages.followUp.length > 0)
      ? [...queuedMessages.steering, ...queuedMessages.followUp].map((text, index) => ({ id: `queue-${index}`, role: "user", content: text, pending: true }))
      : emptyPendingMessages
  ), [activeSessionId, queuedMessages]);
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
  const loadDirectory = useCallback(async (project: string, search = "", more = false, force = false, environmentId?: string) => {
    try { return await data.loadDirectory(project, search, more, force, environmentId); }
    catch (error) { setError(errorMessage(error)); throw error; }
  }, [data]);

  const loadProjects = useCallback(async () => {
    try { await data.loadProjects(); }
    catch (error) { setError(errorMessage(error)); throw error; }
  }, [data]);
  const directory = useCallback((project: string, search = "", environmentId?: string) => data.directory(project, search, environmentId), [data]);
  const watchDirectory = useCallback((project: string, search = "", environmentId?: string) => data.watchDirectory(project, search, environmentId), [data]);

  const sessionEnvironmentId = activeSessionId
    ? normalizeEnvironmentId(sessionView?.environmentId ?? sessionView?.info.environmentId ?? runtimeState?.environmentId)
    : normalizeEnvironmentId(newSessionEnvironmentId);
  const activeEnvironmentId = activeSessionId
    ? normalizeEnvironmentId(
        runtimeState?.activeEnvironmentId
        ?? sessionView?.activeEnvironmentId
        ?? runtimeState?.environmentId
        ?? sessionView?.environmentId
        ?? sessionView?.info.environmentId,
      )
    : normalizeEnvironmentId(newSessionEnvironmentId);
  const workingDirectory = activeSessionId
    ? runtimeState?.activeCwd || sessionView?.activeCwd || sessionView?.info.cwd || runtimeState?.cwd || ""
    : newSessionCwd;

  useEffect(() => {
    if (status !== "ready" || !client.projectTrust || !workingDirectory.trim() || isRemoteEnvironment(activeEnvironmentId)) {
      setProjectTrust(null);
      return;
    }
    let current = true;
    void client.projectTrust(workingDirectory, activeEnvironmentId)
      .then((res) => {
        if (current) setProjectTrust(res);
      })
      .catch(() => {
        if (current) setProjectTrust(null);
      });
    return () => {
      current = false;
    };
  }, [activeEnvironmentId, client, configRevision, status, workingDirectory]);

  const trustActiveProject = useCallback(async () => {
    if (!client.trustProject || !workingDirectory.trim()) return;
    setError("");
    try {
      const next = await client.trustProject(workingDirectory, activeEnvironmentId);
      setProjectTrust(next);
      data.invalidateConfiguration();
      const id = activeSessionRef.current;
      if (id && !backend) {
        await reloadSessionResources(id);
      } else {
        await loadModels(workingDirectory, generationRef.current, activeEnvironmentId);
      }
    } catch (trustError) {
      setError(errorMessage(trustError));
      throw trustError;
    }
  }, [activeEnvironmentId, backend, client, data, loadModels, reloadSessionResources, workingDirectory]);

  const reloadConfiguration = useCallback(async () => {
    data.cache.invalidate(
      (key) =>
        key.startsWith('["configuration","models') || key.startsWith('["configuration","commands"'),
    );
    const id = activeSessionRef.current;
    const cwd = workingDirectory || snapshot?.defaultCwd || "";
    const work: Promise<unknown>[] = [];
    if (cwd && !backend) {
      work.push(loadModels(cwd, generationRef.current, activeEnvironmentId));
    }
    if (cwd && client.projectTrust && !isRemoteEnvironment(activeEnvironmentId)) {
      work.push(
        client.projectTrust(cwd, activeEnvironmentId)
          .then((res) => setProjectTrust(res))
          .catch(() => setProjectTrust(null)),
      );
    }
    if (id) {
      work.push(loadSlashCommands(id, generationRef.current));
    }
    await Promise.allSettled(work);
  }, [activeEnvironmentId, backend, client, data, loadModels, loadSlashCommands, snapshot?.defaultCwd, workingDirectory]);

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
    environments,
    refreshEnvironments,
    models, backend, backends, chooseBackend, backendLoading,
    sessionView,
    sessionLoading,
    sessionRefreshing,
    runtimeState,
    activeSessionId,
    activeEnvironmentId,
    sessionEnvironmentId,
    workingDirectory,
    selectedModel,
    thinkingLevel,
    toolPreset,
    availableTools,
    activeToolNames,
    projectTrust,
    queuedMessages,
    slashCommands,
    slashCommandsLoading,
    sessionStats,
    sessionStatsOpen,
    messages,
    pendingMessages,
    hasStreaming,
    dataRevision,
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
    setActiveTools,
    trustActiveProject,
    reloadConfiguration,
    browseDirectories,
    setWorkingDirectory: changeWorkingDirectory,
    switchEnvironment,
    compact,
    reload,
    copyLastAssistant,
    fork,
    forkBefore,
    forkSessionTo,
    editAndResend,
    clone,
    navigateTree,
    refreshSessionStats,
    openSessionStats,
    closeSessionStats,
    renameSession,
    deleteSession,
    cancelConnection,
    retry: connect,
  };
}
