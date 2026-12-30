import { type CSSProperties, lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Folder, LoaderCircle, PanelLeft, Settings } from "lucide-react";
import type { ApplicationClient, ImageAttachment, ProjectInfo, SessionInfo, TranslationSettingsView, TranslationTranslateRequest } from "../contracts";
import { HTTPApplicationClient, normalizeRemoteEndpoint } from "../http-client";
import { readRemoteConnections, writeRemoteConnections, type RemoteConnection, type RemoteConnections } from "../remote-connections";
import {
  readStreamingInputBehavior,
  writeStreamingInputBehavior,
  type StreamingInputBehavior,
} from "../streaming-input-behavior";
import { AuthGate } from "./AuthGate";
import { Composer, type ComposerHandle } from "./Composer";
import { ComposerInput, ComposerSendButton } from "./ComposerInput";
import { DirectoryPicker } from "./DirectoryPicker";
import { TopbarActionsMenu } from "./TopbarActionsMenu";
import { FilePreviewPanel } from "./FilePreviewPanel";
import { ForkSessionDialog } from "./ForkSessionDialog";
import {
  LOCAL_ENVIRONMENT_ID,
  isRemoteEnvironment,
  normalizeEnvironmentId,
  resolveNewSessionCreateCwd,
} from "../environments";
import { MessageList } from "./MessageList";
import { SessionPointPicker } from "./SessionPointPicker";
import { SessionStatsPanel } from "./SessionStatsPanel";
import { externalCommand } from "./backend-models";
import { SettingsDrawer, type SettingsPage } from "./SettingsDrawer";
import type { HostSharing } from "../host-sharing";
import type { HostUpdater } from "../host-update";
import { Sidebar } from "./Sidebar";
import { useApplicationController, type SendBehavior } from "./useApplicationController";
import { useMobilePanelGestures } from "./useMobilePanelGestures";
import { composerDraftKey, composerDraftsFor } from "./composer-drafts";
import { handleBackNavigation } from "../back-navigation";
import { useBackNavigation } from "../primitives/useBackNavigation";
import {
  SIDEBAR_MAX_WIDTH,
  SIDEBAR_MIN_WIDTH,
  useResizableSidebar,
} from "./useResizableSidebar";

export interface PiWorkbenchProps {
  localClient?: ApplicationClient;
  localAvailable: boolean;
  localError?: string;
  defaultRemoteEndpoint?: string;
  version: string;
  hostUpdater?: HostUpdater;
  hostSharing?: HostSharing;
  hostKind?: "desktop" | "web" | "mobile";
  sessionNavigation?: {
    read(): string | null;
    endpoint(): string;
    write(sessionId: string | null, endpoint: string): void;
    href(sessionId: string, endpoint: string): string;
    subscribe(listener: () => void): () => void;
  };
  createRemoteClient?(endpoint: string): ApplicationClient;
  onForgetRemote?(endpoint: string): void;
  onEdgeGesturesEnabledChange?(enabled: boolean): void;
}

const readOnlyHint = "此会话由其他进程持有，当前仅查看已保存的消息";
const emptyEntryIds: string[] = [];
const emptyProjects: ProjectInfo[] = [];
const emptySessions: SessionInfo[] = [];
const emptyRunningSessionIds: string[] = [];
const TerminalPanel = lazy(() => import("./TerminalPanel").then((module) => ({ default: module.TerminalPanel })));

const unavailableClient: ApplicationClient = {
  kind: "remote",
  endpoint: "",
  async authStatus() { throw new Error("请先配置远程地址"); },
  async login() { throw new Error("请先配置远程地址"); },
  async snapshot() { throw new Error("请先配置远程地址"); },
  async sessionView() { throw new Error("请先配置远程地址"); },
  async readResource() { throw new Error("请先配置远程地址"); },
  async readApplicationResource() { throw new Error("请先配置远程地址"); },
  async createSession() { throw new Error("请先配置远程地址"); },
  async models() { throw new Error("请先配置远程地址"); },
  async syncBuiltinModels() { throw new Error("请先配置远程地址"); },
  async modelProviders() { throw new Error("请先配置远程地址"); },
  async providerModels() { throw new Error("请先配置远程地址"); },
  async setBuiltinProviderEnabled() { throw new Error("请先配置远程地址"); },
  async readModelsConfig() { throw new Error("请先配置远程地址"); },
  async writeModelProvider() { throw new Error("请先配置远程地址"); },
  async setProviderAPIKey() { throw new Error("请先配置远程地址"); },
  async deleteProviderCredential() { throw new Error("请先配置远程地址"); },
  async lookupModelPresets() { throw new Error("请先配置远程地址"); },
  async discoverModels() { throw new Error("请先配置远程地址"); },
  async readDraftText() { throw new Error("请先配置远程地址"); },
  async writeDraftText() { throw new Error("请先配置远程地址"); },
  async browseDirectories() { throw new Error("请先配置远程地址"); },
  async listFiles() { throw new Error("请先配置远程地址"); },
  async previewFile() { throw new Error("请先配置远程地址"); },
  async downloadFile() { throw new Error("请先配置远程地址"); },
  async deleteFile() { throw new Error("请先配置远程地址"); },
  async inspectUploadTargets() { throw new Error("请先配置远程地址"); },
  async uploadFiles() { throw new Error("请先配置远程地址"); },
  async addProject() { throw new Error("请先配置远程地址"); },
  async removeProject() { throw new Error("请先配置远程地址"); },
  async renameSession() { throw new Error("请先配置远程地址"); },
  async deleteSession() { throw new Error("请先配置远程地址"); },
  async dispatch<T = unknown>(): Promise<T> { throw new Error("请先配置远程地址"); },
  subscribe() {
    return { ready: Promise.reject(new Error("请先配置远程地址")), close() {} };
  },
  close() {},
};

function activeTitle(
  sessionId: string | null,
  sessions: { id: string; name?: string; firstMessage: string }[],
): string {
  if (!sessionId) return "新会话";
  const session = sessions.find((value) => value.id === sessionId);
  return session?.name?.trim() || session?.firstMessage?.trim() || "会话";
}

function createLocalImageLoader(client: ApplicationClient, environmentId: string) {
  const resolved = new Map<string, string>();
  const inflight = new Map<string, Promise<string | null>>();
  return {
    peek(path: string): string | null {
      return resolved.get(path) ?? null;
    },
    resolve(path: string): Promise<string | null> {
      const hit = resolved.get(path);
      if (hit) return Promise.resolve(hit);
      const pending = inflight.get(path);
      if (pending) return pending;
      const promise = client.previewFile(path, environmentId)
        .then((result) => {
          if (result.kind === "image" && result.sourceUrl) {
            if (resolved.size >= 128) {
              const oldest = resolved.keys().next().value;
              if (oldest !== undefined) resolved.delete(oldest);
            }
            resolved.set(path, result.sourceUrl);
            return result.sourceUrl;
          }
          return null;
        })
        .catch(() => null)
        .finally(() => {
          inflight.delete(path);
        });
      inflight.set(path, promise);
      return promise;
    },
  };
}

export function PiWorkbench(props: PiWorkbenchProps) {
  const hostKind = props.hostKind ?? "desktop";
  const mobile = hostKind === "mobile";
  const [remoteConnections, setRemoteConnections] = useState(readRemoteConnections);
  const initialRemote = props.sessionNavigation?.endpoint() || remoteConnections.selectedEndpoint || props.defaultRemoteEndpoint?.trim() || "";
  const createRemoteClient = props.createRemoteClient ?? ((endpoint: string) => new HTTPApplicationClient(endpoint));
  const [remoteEndpoint, setRemoteEndpoint] = useState(() => initialRemote ? normalizeRemoteEndpoint(initialRemote) : "");
  const [client, setClient] = useState<ApplicationClient>(() => {
    if (props.defaultRemoteEndpoint && initialRemote) return createRemoteClient(initialRemote);
    if (props.localAvailable && props.localClient) return props.localClient;
    if (initialRemote) return createRemoteClient(initialRemote);
    return unavailableClient;
  });
  const [sidebarOpen, setSidebarOpen] = useState(() => !mobile && window.innerWidth >= 800);
  const [sidebarSection, setSidebarSection] = useState<"sessions" | "files">("sessions");
  const [sidePanel, setSidePanel] = useState<
    { kind: "file"; path: string; environmentId?: string } | { kind: "terminal"; id: string | null } | null
  >(null);
  const previewPath = sidePanel?.kind === "file" ? sidePanel.path : "";
  const previewExplicitEnvId = sidePanel?.kind === "file" ? sidePanel.environmentId : undefined;
  const [previewAnchorsAvailable, setPreviewAnchorsAvailable] = useState(false);
  const openFileInEnvironment = useCallback(
    (path: string, environmentId?: string) => setSidePanel(
      path
        ? { kind: "file", path, ...(environmentId !== undefined ? { environmentId: normalizeEnvironmentId(environmentId) } : {}) }
        : null,
    ),
    [],
  );
  const openFile = useCallback((path: string) => openFileInEnvironment(path), [openFileInEnvironment]);
  const openLocalFile = useCallback((path: string) => openFileInEnvironment(path, LOCAL_ENVIRONMENT_ID), [openFileInEnvironment]);
  const openPreviewFile = useCallback(
    (path: string) => openFileInEnvironment(path, previewExplicitEnvId),
    [openFileInEnvironment, previewExplicitEnvId],
  );
  const openTerminal = useCallback((id: string | null) => setSidePanel({ kind: "terminal", id }), []);
  const toggleTerminal = useCallback(() => setSidePanel((current) => (current?.kind === "terminal" ? null : { kind: "terminal", id: null })), []);
  const [fileRefreshKey, setFileRefreshKey] = useState(0);
  const [projectPickerOpen, setProjectPickerOpen] = useState(false);
  const [forkTargetSession, setForkTargetSession] = useState<SessionInfo | null>(null);
  const [pointPicker, setPointPicker] = useState<"tree" | "fork" | null>(null);
  const [settingsOpen, setSettingsOpen] = useState(hostKind === "mobile" && !initialRemote);
  const [requestedSettingsPage, setRequestedSettingsPage] = useState<{ page: SettingsPage; nonce: number } | null>(null);
  const [streamingInputBehavior, setStreamingInputBehavior] = useState(readStreamingInputBehavior);
  const [translationSettings, setTranslationSettings] = useState<TranslationSettingsView | null>(null);
  const composerRef = useRef<ComposerHandle>(null);
  const controller = useApplicationController(client);
  const readOnly = controller.activeSessionId !== null && controller.data.isSessionReadOnly(controller.activeSessionId);
  const navigationActions = useRef(controller);
  navigationActions.current = controller;
  const navigationApplying = useRef(true);
  const navigationSource = useRef<string | undefined>(undefined);
  const [navigationRevision, setNavigationRevision] = useState(0);
  const navigation = props.sessionNavigation;
  useEffect(() => {
    if (!navigation || controller.status !== "ready") return;
    const source = `${client.kind}:${client.endpoint}`;
    if (navigationSource.current && navigationSource.current !== source) navigation.write(null, client.endpoint);
    navigationSource.current = source;
    let generation = 0;
    const open = async () => {
      const request = ++generation;
      navigationApplying.current = true;
      const id = navigation.read();
      if (id) await navigationActions.current.selectSession(id);
      else if (navigationActions.current.activeSessionId) navigationActions.current.beginNewSession();
      if (request === generation) {
        navigationApplying.current = false;
        setNavigationRevision((value) => value + 1);
      }
    };
    const unsubscribe = navigation.subscribe(() => { void open(); });
    void open();
    return () => { generation++; navigationApplying.current = true; unsubscribe(); };
  }, [client, controller.status, navigation]);
  useEffect(() => {
    if (navigation && controller.status === "ready" && !navigationApplying.current) navigation.write(controller.activeSessionId, client.endpoint);
  }, [client, navigation, navigationRevision, controller.activeSessionId, controller.status]);
  const activeEnvId = controller.activeEnvironmentId;
  const previewEnvId = previewExplicitEnvId ?? activeEnvId;
  const drafts = useMemo(() => composerDraftsFor(client, controller.snapshot?.agentDir ?? ""), [client, controller.snapshot?.agentDir]);
  const draftCwd = resolveNewSessionCreateCwd(controller.workingDirectory, activeEnvId, controller.snapshot?.defaultCwd);
  const draftKey = composerDraftKey(controller.activeSessionId, draftCwd, activeEnvId);
  const draft = useMemo(() => drafts.open(draftKey), [drafts, draftKey]);
  useBackNavigation(mobile && sidebarOpen, () => setSidebarOpen(false), 10);
  const sidebar = useResizableSidebar();
  const workbenchStyle = {
    "--pi-sidebar-width": `${sidebar.width}px`,
  } as CSSProperties;
  const workbenchClass = `pi-workbench is-${hostKind} ${sidebar.resizing ? "is-resizing" : ""}`;

  useEffect(() => () => client.close(), [client]);
  useEffect(() => {
    if (controller.status !== "ready" || !client.translationSettings) {
      if (controller.status !== "ready") setTranslationSettings(null);
      return;
    }
    let active = true;
    client.translationSettings()
      .then((view) => { if (active) setTranslationSettings(view); })
      .catch(() => undefined);
    return () => { active = false; };
  }, [client, controller.status, settingsOpen]);
  const translateThinking = useMemo(() => {
    if (!client.translateThinking) return undefined;
    return (request: TranslationTranslateRequest, signal?: AbortSignal) => client.translateThinking!(request, signal);
  }, [client]);
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !(event.target instanceof Element && event.target.closest(".pi-terminal-screen")) && handleBackNavigation()) {
        event.preventDefault();
        event.stopImmediatePropagation();
      }
    };
    document.addEventListener("keydown", onKeyDown, true);
    return () => document.removeEventListener("keydown", onKeyDown, true);
  }, []);

  const sessions = controller.snapshot?.sessions ?? emptySessions;
  const projects = controller.snapshot?.projects ?? emptyProjects;
  const runningSessionIds = controller.snapshot?.runningSessionIds ?? emptyRunningSessionIds;
  const title = useMemo(
    () => activeTitle(controller.activeSessionId, sessions),
    [controller.activeSessionId, sessions],
  );
  const empty = controller.messages.length === 0 && !controller.hasStreaming;
  const externalForkLeaf = controller.backend
    ? (controller.runtimeState?.backendCapabilities?.fork ? (controller.sessionView?.leafId ?? null) : null)
    : undefined;
  const mobileGesturesAvailable = mobile
    && controller.status === "ready"
    && !settingsOpen
    && !projectPickerOpen
    && forkTargetSession === null
    && pointPicker === null
    && !controller.sessionStatsOpen;
  const mobileGesturesEnabled = mobileGesturesAvailable && !sidePanel;
  const anchorGesturesEnabled = mobileGesturesEnabled && !sidebarOpen;
  const previewAnchorGesturesEnabled = mobileGesturesAvailable && Boolean(previewPath) && !sidebarOpen;
  const nativeEdgeGesturesEnabled = mobileGesturesEnabled || (previewAnchorGesturesEnabled && previewAnchorsAvailable);
  const listFiles = useCallback((path: string) => client.listFiles(path, activeEnvId), [client, activeEnvId]);
  const previewFile = useCallback((path: string) => client.previewFile(path, previewEnvId), [client, previewEnvId]);
  const downloadFile = useCallback((path: string) => client.downloadFile(path, activeEnvId), [client, activeEnvId]);
  const downloadPreviewFile = useCallback((path: string) => client.downloadFile(path, previewEnvId), [client, previewEnvId]);
  const deleteFile = useCallback((path: string) => client.deleteFile(path, activeEnvId), [client, activeEnvId]);
  const inspectUploadTargets = useCallback(
    (directory: string, fileNames: string[]) => client.inspectUploadTargets(directory, fileNames, activeEnvId),
    [client, activeEnvId],
  );
  const uploadFiles = useCallback(
    (directory: string, files: File[], strategy: Parameters<ApplicationClient["uploadFiles"]>[2]) =>
      client.uploadFiles(directory, files, strategy, activeEnvId),
    [client, activeEnvId],
  );
  const onFilesUploaded = useCallback(() => setFileRefreshKey((value) => value + 1), []);
  const isSessionReadOnly = useCallback((id: string) => controller.data.isSessionReadOnly(id), [controller.data]);
  const sessionHref = useMemo(
    () => (navigation ? (id: string) => navigation.href(id, client.endpoint) : undefined),
    [navigation, client.endpoint],
  );
  const localImageLoader = useMemo(
    () => createLocalImageLoader(client, activeEnvId),
    [client, activeEnvId, fileRefreshKey],
  );
  const previewImageLoader = useMemo(
    () => (previewEnvId === activeEnvId ? localImageLoader : createLocalImageLoader(client, previewEnvId)),
    [client, activeEnvId, previewEnvId, localImageLoader, fileRefreshKey],
  );
  const gestures = useMobilePanelGestures({
    enabled: mobileGesturesEnabled,
    sidebarOpen,
    setSidebarOpen,
  });

  useEffect(() => {
    props.onEdgeGesturesEnabledChange?.(nativeEdgeGesturesEnabled);
  }, [nativeEdgeGesturesEnabled, props.onEdgeGesturesEnabledChange]);

  useEffect(() => () => {
    props.onEdgeGesturesEnabledChange?.(false);
  }, [props.onEdgeGesturesEnabledChange]);

  useEffect(() => {
    setSidePanel(null);
    setForkTargetSession(null);
  }, [client]);

  useEffect(() => {
    setSidePanel((current) => (current?.kind === "file" ? null : current));
  }, [activeEnvId, controller.workingDirectory]);

  useEffect(() => {
    setSidePanel((current) => current?.kind === "terminal" ? null : current);
  }, [controller.activeSessionId, readOnly]);

  const closeMobileSidebar = useCallback(() => {
    if (mobile || window.innerWidth < 800) setSidebarOpen(false);
  }, [mobile]);
  const closeSidebar = useCallback(() => setSidebarOpen(false), []);
  const openProjectPicker = useCallback(() => setProjectPickerOpen(true), []);
  const openSettingsPage = useCallback((page?: SettingsPage) => {
    if (page) setRequestedSettingsPage({ page, nonce: Date.now() + Math.random() });
    setSettingsOpen(true);
  }, []);
  const openSettings = useCallback(() => openSettingsPage(), [openSettingsPage]);
  const openModelSettings = useCallback(() => openSettingsPage("models"), [openSettingsPage]);
  const openSkillsSettings = useCallback(() => openSettingsPage("skills"), [openSettingsPage]);
  const onSettingsChanged = useCallback(() => {
    void navigationActions.current.reloadConfiguration();
  }, []);
  const previewPathRef = useRef(previewPath);
  previewPathRef.current = previewPath;
  const previewEnvIdRef = useRef(previewEnvId);
  previewEnvIdRef.current = previewEnvId;
  const activeEnvIdRef = useRef(activeEnvId);
  activeEnvIdRef.current = activeEnvId;
  const onMentionFile = useCallback((value: string) => {
    composerRef.current?.insertText(value, { focus: false });
  }, []);
  const onSidebarPreviewFile = useCallback((path: string) => {
    openFile(path);
    closeMobileSidebar();
  }, [openFile, closeMobileSidebar]);
  const onSidebarFileDeleted = useCallback((path: string) => {
    const normalizedDeleted = path.replace(/\\/g, "/").replace(/\/+$/, "");
    const normalizedPreview = previewPathRef.current.replace(/\\/g, "/").replace(/\/+$/, "");
    if (
      previewEnvIdRef.current === activeEnvIdRef.current
      && (normalizedPreview === normalizedDeleted || normalizedPreview.startsWith(`${normalizedDeleted}/`))
    ) {
      setSidePanel(null);
    }
    composerRef.current?.removeWorkspaceFile(path);
    setFileRefreshKey((value) => value + 1);
  }, []);
  const onSidebarNewSession = useCallback((cwd?: string, environmentId?: string) => {
    navigationActions.current.beginNewSession(cwd, environmentId);
    closeMobileSidebar();
  }, [closeMobileSidebar]);
  const onSidebarSelectSession = useCallback((sessionId: string) => {
    void navigationActions.current.selectSession(sessionId);
    closeMobileSidebar();
  }, [closeMobileSidebar]);

  const useLocal = () => {
    if (!props.localAvailable || !props.localClient) return;
    setClient(props.localClient);
    setSettingsOpen(false);
  };

  const saveConnections = (next: RemoteConnections) => {
    writeRemoteConnections(next);
    setRemoteConnections(next);
  };

  const useRemote = (endpoint: string) => {
    const normalized = normalizeRemoteEndpoint(endpoint);
    const nextClient = createRemoteClient(normalized);
    saveConnections({ ...remoteConnections, selectedEndpoint: normalized });
    setRemoteEndpoint(normalized);
    setClient(nextClient);
    setSettingsOpen(false);
  };

  const saveRemote = (node: RemoteConnection, previousEndpoint?: string) => {
    const endpoint = normalizeRemoteEndpoint(node.endpoint);
    const nextClient = createRemoteClient(endpoint);
    if (previousEndpoint && previousEndpoint !== endpoint) props.onForgetRemote?.(previousEndpoint);
    const saved = { endpoint, name: node.name.trim() || endpoint };
    const nodes = remoteConnections.nodes.filter((value) => value.endpoint !== previousEndpoint);
    const index = nodes.findIndex((value) => value.endpoint === endpoint);
    if (index < 0) nodes.push(saved);
    else nodes[index] = saved;
    saveConnections({ nodes, selectedEndpoint: endpoint });
    setRemoteEndpoint(endpoint);
    setClient(nextClient);
    setSettingsOpen(false);
  };

  const removeRemote = (endpoint: string) => {
    props.onForgetRemote?.(endpoint);
    if (endpoint === remoteEndpoint) setRemoteEndpoint("");
    saveConnections({
      nodes: remoteConnections.nodes.filter((node) => node.endpoint !== endpoint),
      selectedEndpoint: remoteConnections.selectedEndpoint === endpoint ? "" : remoteConnections.selectedEndpoint,
    });
  };

  const closePointPicker = useCallback(() => setPointPicker(null), []);
  const changeStreamingInputBehavior = useCallback((value: StreamingInputBehavior) => {
    setStreamingInputBehavior(value);
    writeStreamingInputBehavior(value);
  }, []);
  const send = useCallback(async (
    text: string,
    behavior?: SendBehavior,
    images: ImageAttachment[] = [],
    onSessionCreated?: (sessionId: string) => void,
  ) => {
    if (controller.activeSessionId && controller.data.isSessionReadOnly(controller.activeSessionId)) throw new Error(readOnlyHint);
    const match = images.length === 0 ? text.trim().match(/^\/([^\s]+)(?:\s+([\s\S]*))?$/) : null;
    const command = match?.[1]?.toLocaleLowerCase();
    const argument = (match?.[2] ?? "").trim();

    const localCommand = controller.backend && command && !externalCommand(command) ? undefined : command;
    switch (localCommand) {
      case "help":
      case "hotkeys":
        composerRef.current?.setDraft("/");
        return;
      case "new":
        controller.beginNewSession();
        setSidebarOpen(false);
        return;
      case "resume":
        if (argument) {
          await controller.selectSession(argument);
        } else {
          setSidebarSection("sessions");
          setSidebarOpen(true);
        }
        return;
      case "tree":
      case "fork":
        if (controller.activeSessionId) setPointPicker(localCommand);
        return;
      case "clone":
        if (controller.activeSessionId) await controller.clone();
        return;
      case "model": {
        if (!argument) {
          composerRef.current?.setDraft("/model ");
          return;
        }
        const separator = argument.indexOf("/");
        const model = separator > 0
          ? { provider: argument.slice(0, separator), modelId: argument.slice(separator + 1) }
          : null;
        if (!model || !controller.models?.modelList.some((item) => item.provider === model.provider && item.id === model.modelId)) {
          composerRef.current?.setDraft("/model ");
          return;
        }
        await controller.setModel(model);
        return;
      }
      case "thinking":
        if (!argument) {
          composerRef.current?.setDraft("/thinking ");
          return;
        }
        await controller.setThinkingLevel(argument);
        return;
      case "tools":
        if (argument !== "none" && argument !== "readonly" && argument !== "default" && argument !== "full") {
          composerRef.current?.setDraft("/tools ");
          return;
        }
        await controller.setToolPreset(argument);
        return;
      case "settings":
        setSettingsOpen(true);
        return;
      case "abort":
        await controller.abort();
        return;
      case "clear-queue":
      case "dequeue": {
        const recalled = await controller.clearQueue();
        if (recalled.length > 0) composerRef.current?.setDraft(recalled.join("\n\n"));
        return;
      }
      case "stats":
      case "session":
        await controller.openSessionStats();
        return;
      case "compact":
        await controller.compact(argument);
        return;
      case "reload":
        await controller.reload();
        return;
      case "name":
        if (!argument) {
          composerRef.current?.setDraft("/name ");
          return;
        }
        if (controller.activeSessionId) await controller.renameSession(controller.activeSessionId, argument);
        return;
      case "copy":
        await controller.copyLastAssistant();
        return;
      default:
        await controller.send(text, behavior, images, onSessionCreated);
    }
  }, [controller]);
  const composerAgents = useMemo(() => ({
    backend: controller.backend,
    backends: controller.backends,
    loading: controller.backendLoading,
    onSelect: controller.activeSessionId ? undefined : controller.chooseBackend,
  }), [controller.backend, controller.backends, controller.backendLoading, controller.activeSessionId, controller.chooseBackend]);
  const onComposerSend = useCallback(
    (text: string, behavior?: SendBehavior, images?: ImageAttachment[]) =>
      send(text, behavior, images, (sessionId) => drafts.move(draftKey, composerDraftKey(sessionId, ""))),
    [send, drafts, draftKey],
  );

  const settingsCwd = isRemoteEnvironment(activeEnvId)
    ? (controller.snapshot?.defaultCwd || "")
    : (controller.workingDirectory || controller.snapshot?.defaultCwd || "");
  const executionInterrupted = controller.runtimeState ? controller.runtimeState.activeEnvOffline : controller.sessionView?.activeEnvOffline;
  const showEnvironmentSwitcher = !controller.backend
    && (executionInterrupted || controller.environments.length > 1 || isRemoteEnvironment(activeEnvId));
  const showTerminalAction = Boolean(controller.activeSessionId && !readOnly && !controller.backend);

  const settings = (
    <SettingsDrawer
      open={settingsOpen}
      requestedPage={requestedSettingsPage}
      client={client}
      cwd={settingsCwd}
      environmentId={activeEnvId}
      kind={client.kind}
      endpoint={remoteEndpoint}
      hubEndpoint={client.kind === "remote" ? client.endpoint : ""}
      environments={controller.environments}
      nodes={remoteConnections.nodes}
      version={props.version}
      hostUpdater={props.hostUpdater}
      hostSharing={props.hostSharing}
      localAvailable={props.localAvailable}
      localError={props.localError}
      hostKind={hostKind}
      streamingInputBehavior={streamingInputBehavior}
      onClose={() => setSettingsOpen(false)}
      onUseLocal={useLocal}
      onUseRemote={useRemote}
      onSaveRemote={saveRemote}
      onRemoveRemote={removeRemote}
      onStreamingInputBehaviorChange={changeStreamingInputBehavior}
      onTranslationSettingsChange={setTranslationSettings}
      onRefreshEnvironments={controller.refreshEnvironments}
      onSettingsChanged={onSettingsChanged}
    />
  );

  if (controller.status === "auth") {
    return (
      <div className={workbenchClass} style={workbenchStyle}>
        <AuthGate
          key={client.endpoint}
          title={`连接 ${remoteConnections.nodes.find((node) => node.endpoint === client.endpoint)?.name || client.endpoint}`}
          error={controller.error}
          onLogin={controller.login}
          onOpenSettings={() => openSettingsPage("connection")}
        />
        {settings}
      </div>
    );
  }

  if (controller.status === "connecting") {
    return (
      <div className={workbenchClass} style={workbenchStyle}>
        <main className="pi-entry" aria-live="polite">
          <section className="pi-entry-panel">
            <h1>pi</h1>
            <div className="pi-entry-connecting">
              <LoaderCircle size={16} />
              <p className="pi-entry-status">正在连接 {client.kind === "local" ? "此设备" : client.endpoint}…</p>
            </div>
            <div className="pi-entry-actions">
              <button type="button" onClick={controller.cancelConnection}>停止连接</button>
              <button
                type="button"
                onClick={() => {
                  controller.cancelConnection();
                  openSettingsPage("connection");
                }}
              >
                {mobile ? "切换节点" : "连接设置"}
              </button>
            </div>
          </section>
        </main>
        {settings}
      </div>
    );
  }

  if (controller.status === "error" && !controller.snapshot) {
    return (
      <div className={workbenchClass} style={workbenchStyle}>
        <main className="pi-entry" aria-live="polite">
          <button className="pi-floating-settings" type="button" aria-label="打开设置" onClick={() => openSettingsPage("connection")}>
            <Settings size={17} />
          </button>
          <section className="pi-entry-panel">
            <h1>pi</h1>
            <p className="pi-entry-status">无法连接</p>
            <p className="pi-entry-error">{controller.error}</p>
            <button type="button" onClick={() => void controller.retry()}>重试</button>
          </section>
        </main>
        {settings}
      </div>
    );
  }

  return (
    <div {...gestures} className={workbenchClass} style={workbenchStyle}>
      <button
        className={`pi-sidebar-toggle ${sidebarOpen ? "is-sidebar" : "is-main"}`}
        type="button"
        aria-label={sidebarOpen ? "收起侧栏" : "展开侧栏"}
        aria-controls="pi-workbench-sidebar"
        aria-expanded={sidebarOpen}
        onClick={() => setSidebarOpen((open) => !open)}
      >
        <PanelLeft size={18} strokeWidth={1.8} />
      </button>
      <Sidebar
        open={sidebarOpen}
        section={sidebarSection}
        projects={projects}
        sessions={sessions}
        environments={controller.environments}
        backends={controller.backends}
        runningSessionIds={runningSessionIds}
        unreadSessionIds={controller.data.unreadSessionIds}
        directory={controller.directory}
        watchDirectory={controller.watchDirectory}
        loadDirectory={controller.loadDirectory}
        hasMoreProjects={controller.hasMoreProjects}
        loadProjects={controller.loadProjects}
        activeSessionId={controller.activeSessionId}
        activeEnvironmentId={activeEnvId}
        isSessionReadOnly={isSessionReadOnly}
        sessionHref={sessionHref}
        activePreviewPath={previewEnvId === activeEnvId ? previewPath : ""}
        workingDirectory={controller.workingDirectory}
        fileRefreshKey={fileRefreshKey}
        listFiles={listFiles}
        downloadFile={downloadFile}
        deleteFile={deleteFile}
        onMentionFile={onMentionFile}
        onPreviewFile={onSidebarPreviewFile}
        onFileDeleted={onSidebarFileDeleted}
        onSectionChange={setSidebarSection}
        onClose={closeSidebar}
        onAddProject={openProjectPicker}
        onRemoveProject={controller.removeProject}
        onNewSession={onSidebarNewSession}
        onSelect={onSidebarSelectSession}
        onRename={controller.renameSession}
        onDelete={controller.deleteSession}
        onForkTo={client.forkSessionTo ? setForkTargetSession : undefined}
        onOpenSettings={openSettings}
      />
      {sidebarOpen && (
        <div
          {...sidebar.separatorProps}
          className="pi-sidebar-resizer"
          role="separator"
          tabIndex={0}
          aria-label="调整侧栏宽度"
          aria-controls="pi-workbench-sidebar"
          aria-orientation="vertical"
          aria-valuemin={SIDEBAR_MIN_WIDTH}
          aria-valuemax={SIDEBAR_MAX_WIDTH}
          aria-valuenow={sidebar.width}
        />
      )}
      <main className={`pi-main ${sidebarOpen ? "has-sidebar" : ""} ${sidePanel ? "has-preview" : ""}`}>
        <header className="pi-topbar">
          <div className="pi-topbar-heading">
            {!mobile && <Folder size={18} />}
            <div className="pi-topbar-title" title={title}>{title}</div>
            {controller.sessionRefreshing && <LoaderCircle className="pi-loading-spinner" size={15} aria-label="正在刷新会话" />}
          </div>
          <TopbarActionsMenu
            showTerminal={showTerminalAction}
            terminalOpen={sidePanel?.kind === "terminal"}
            onToggleTerminal={toggleTerminal}
            showEnvironment={showEnvironmentSwitcher}
            interrupted={executionInterrupted}
            environments={controller.environments}
            activeEnvironmentId={activeEnvId}
            sessionEnvironmentId={controller.sessionEnvironmentId}
            workingDirectory={controller.workingDirectory}
            hasActiveSession={controller.activeSessionId !== null}
            busy={controller.busy}
            readOnly={readOnly}
            browseDirectories={controller.browseDirectories}
            onSwitchEnvironment={controller.switchEnvironment}
          />
        </header>

        <section className={`pi-conversation ${empty ? "is-empty" : ""}`}>
          {controller.sessionLoading ? (
            <div className="pi-session-loading" role="status" aria-live="polite">
              <LoaderCircle size={20} />
              <span>正在加载会话…</span>
            </div>
          ) : !empty && controller.activeSessionId ? (
            <MessageList
              cwd={controller.workingDirectory}
              environments={controller.environments}
              onPreviewFile={openFile}
              peekLocalImage={localImageLoader.peek}
              resolveLocalImage={localImageLoader.resolve}
              imageCache={controller.imageCache}
              data={controller.data}
              historyWindow={controller.historyWindow}
              toolProgress={controller.toolProgress}
              onLoadHistory={controller.loadHistory}
              sessionId={controller.activeSessionId}
              messages={controller.messages}
              pendingMessages={controller.pendingMessages}
              entryIds={controller.sessionView?.context.entryIds ?? emptyEntryIds}
              hasStreaming={controller.hasStreaming}
              dataRevision={controller.dataRevision}
              busy={controller.busy && controller.historyWindow?.following !== false}
              compacting={Boolean(controller.runtimeState?.isCompacting)}
              mobile={mobile}
              anchorsEnabled={!mobile || anchorGesturesEnabled}
              onFork={readOnly || (Boolean(controller.backend) && !externalForkLeaf) ? undefined : controller.fork}
              forkableEntryId={externalForkLeaf}
              onEdit={readOnly || controller.backend ? undefined : controller.editAndResend}
              onOpenTerminal={readOnly || controller.backend ? undefined : openTerminal}
              translationSettings={translationSettings}
              onTranslateThinking={translateThinking}
            />
          ) : null}
          {!controller.sessionLoading && (readOnly ? (
            <div className={`pi-composer-wrap ${empty ? "is-centered" : ""}`}>
              <ComposerInput value="" readOnly rows={1} aria-label="消息" placeholder={readOnlyHint}
                toolbarRight={<ComposerSendButton disabled aria-label="发送" />} />
            </div>
          ) : (
            <Composer
              key={`${client.kind}:${client.endpoint}:${controller.snapshot?.agentDir}:${draftKey}`}
              draft={draft}
              ref={composerRef}
              centered={empty}
              active={controller.activeSessionId !== null}
              mobile={mobile}
              agents={composerAgents}
              models={controller.models}
              model={controller.selectedModel}
              thinkingLevel={controller.thinkingLevel}
              contextUsage={controller.runtimeState?.contextUsage ?? controller.sessionStats?.contextUsage ?? null}
              sessionStats={controller.sessionStats}
              onRefreshStats={controller.refreshSessionStats}
              busy={controller.busy}
              canSteer={!controller.backend || Boolean(controller.runtimeState?.backendCapabilities?.steer)}
              streamingInputBehavior={streamingInputBehavior}
              sessions={sessions}
              projects={projects}
              environments={controller.environments}
              environmentId={activeEnvId}
              workingDirectory={controller.workingDirectory}
              toolPreset={controller.toolPreset}
              availableTools={controller.availableTools}
              activeToolNames={controller.activeToolNames}
              projectTrust={controller.projectTrust}
              slashCommands={controller.slashCommands}
              onSend={onComposerSend}
              onAbort={controller.abort}
              onModelChange={controller.setModel}
              onThinkingLevelChange={controller.setThinkingLevel}
              onChangeTools={controller.setActiveTools}
              onTrustProject={controller.trustActiveProject}
              onOpenModelSettings={openModelSettings}
              onOpenSkillsSettings={openSkillsSettings}
              onProjectChange={controller.setWorkingDirectory}
              onInspectUploadTargets={inspectUploadTargets}
              onUploadFiles={uploadFiles}
              onPreviewFile={openFile}
              onFilesUploaded={onFilesUploaded}
            />
          ))}
          {!controller.error && !controller.busy && controller.runtimeState?.stopReason === "cancelled" && (
            <div className="pi-turn-status" role="status">已停止当前任务</div>
          )}
          {controller.error && <div className="pi-inline-error" role="alert">{controller.error}</div>}
        </section>
      </main>
      {previewPath && (
        <FilePreviewPanel
          key={`${previewEnvId}:${previewPath}:${fileRefreshKey}`}
          path={previewPath}
          previewFile={previewFile}
          downloadFile={downloadPreviewFile}
          onPreviewFile={openPreviewFile}
          peekLocalImage={previewImageLoader.peek}
          resolveLocalImage={previewImageLoader.resolve}
          mobile={mobile}
          anchorsEnabled={!mobile || previewAnchorGesturesEnabled}
          onAnchorsAvailableChange={setPreviewAnchorsAvailable}
          onClose={() => setSidePanel(null)}
        />
      )}
      {sidePanel?.kind === "terminal" && controller.activeSessionId && !readOnly && (
        <Suspense fallback={null}>
        <TerminalPanel
          key={controller.activeSessionId}
          client={client}
          sessionId={controller.activeSessionId}
          selectedId={sidePanel.id}
          environments={controller.environments}
          readOnly={Boolean(controller.runtimeState?.isPromptRunning || controller.runtimeState?.isStreaming || controller.runtimeState?.isCompacting || controller.runtimeState?.retryWaiting)}
          onSelect={openTerminal}
          onClose={() => setSidePanel(null)}
          onPreviewFile={openLocalFile}
        />
        </Suspense>
      )}
      <SessionPointPicker
        mode={readOnly ? null : pointPicker}
        sessionId={controller.activeSessionId}
        loadNodes={controller.loadNodes}
        activeLeafId={controller.sessionView?.leafId ?? null}
        onClose={closePointPicker}
        onSelect={(entryId) => pointPicker === "fork" ? controller.forkBefore(entryId) : controller.navigateTree(entryId)}
      />
      <SessionStatsPanel
        open={controller.sessionStatsOpen}
        stats={controller.sessionStats}
        onClose={controller.closeSessionStats}
      />
      {projectPickerOpen && (
        <DirectoryPicker
          initialPath={draftCwd}
          initialEnvironmentId={activeEnvId}
          environments={controller.environments}
          title="添加项目"
          selectLabel="添加此文件夹"
          load={controller.browseDirectories}
          onCancel={() => setProjectPickerOpen(false)}
          onSelect={async (path, envId) => {
            await controller.addProject(path, envId);
            controller.beginNewSession(path, envId);
            setProjectPickerOpen(false);
            closeMobileSidebar();
          }}
        />
      )}
      {forkTargetSession && (
        <ForkSessionDialog
          session={forkTargetSession}
          environments={controller.environments}
          localDefaultCwd={controller.snapshot?.defaultCwd}
          browseDirectories={controller.browseDirectories}
          onCancel={() => setForkTargetSession(null)}
          onConfirm={async (envId, cwd) => {
            await controller.forkSessionTo(forkTargetSession.id, envId, cwd);
            setForkTargetSession(null);
            closeMobileSidebar();
          }}
        />
      )}
      {settings}
    </div>
  );
}
