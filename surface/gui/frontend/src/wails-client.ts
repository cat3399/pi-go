import { Call, Events } from "@wailsio/runtime";
import type {
  ApplicationClient,
  ApplicationResources,
  ApplicationReadRequest,
  ApplicationEventEnvelope,
  ApplicationSnapshot,
  AuthState,
  BackendInfo, BackendSettings, BackendProbe,
  TranslationSettingsView, TranslationSettingsUpdate, TranslationTranslateRequest, TranslationTranslateResult, TranslationTestResult,
  CreateSessionRequest,
  CreateSessionResult,
  DirectoryView,
  DraftText,
  DraftTextUpdate,
  DraftTextWriteResult,
  EnvironmentConfig,
  EnvironmentInfo,
  EventObserver,
  EventSubscription,
  FileIndexResult,
  FileList,
  FilePreview,
  ForkSessionToRequest,
  GitFileDiff,
  GitStatus,
  ModelsView, ModelSyncResult,
  ModelProviderInfo, ProviderModelInfo, ModelsConfig, ModelProviderConfig, ModelDefinition, ModelDiscovery, DiscoveredModel, ModelPresetRequest,
  BuiltinProviderConfigUpdate, OAuthLoginBegin, OAuthLoginWaitResult, ModelCatalogResult, ModelProbeResult,
  RuntimeSettingsScope, RuntimeSettingsView, RuntimeSettingsSnapshot,
  ProjectInfo,
  ProjectTrustStatus,
  SessionView,
  SessionResources,
  SkillsView, SkillInfo, SkillSearchResult, SkillUpdateResult, CustomSkillSaveRequest,
  PromptResourcesView, PromptTemplateInfo, PromptTemplateSaveRequest,
  ResourceResponse,
  ReadResourceRequest,
  SwitchEnvironmentCommand,
  UploadConflictStrategy,
  UploadResult,
  UploadTargetInspection,
  WorkerPairingResult,
  WorktreeCreated,
  WorktreeList,
} from "@cat3399/pi-workbench";
import {
  BrowserRemoteTransport,
  RemoteApplicationClient,
  normalizeRemoteEndpoint,
  encodeUploadFiles,
  isRemoteEnvironment,
  normalizeEnvironmentId,
} from "@cat3399/pi-workbench";

const bridge = "main.GUIBridge";
const applicationEventName = "pi:application-event";
const streamResetEventName = "pi:application-stream-reset";

export interface GUIHostInfo {
  version: string;
  localAvailable: boolean;
  localError?: string;
  defaultRemoteEndpoint?: string;
}

interface OpenedEventStream {
  streamId: number;
  revision: number;
  cursor: string;
  resetRequired: boolean;
  replay: ApplicationEventEnvelope[];
}

interface GUIApplicationEvent {
  streamId: number;
  envelope: ApplicationEventEnvelope;
}

interface GUIStreamReset {
  streamId: number;
  revision: number;
  cursor: string;
  reason?: string;
}

function call<T>(method: string, ...args: unknown[]): Promise<T> {
  return Call.ByName(`${bridge}.${method}`, ...args) as Promise<T>;
}

export { call as callGUIBridge };

export function readGUIHostInfo(): Promise<GUIHostInfo> {
  return call("HostInfo");
}

class GUIRemoteTransport extends BrowserRemoteTransport {
  protected override async saveDownload(response: Response, name: string): Promise<void> {
    const id = await call<string>("BeginDownload", name);
    if (!id) { await response.body?.cancel(); return; }
    const reader = response.body?.getReader();
    try {
      if (reader) {
        for (;;) {
          const { done, value } = await reader.read();
          if (done) break;
          // Bound each IPC payload while retaining browser cookies and keeping
          // the complete download out of both JavaScript and Go memory.
          for (let offset = 0; offset < value.length; offset += 64 * 1024) {
            const chunk = value.subarray(offset, offset + 64 * 1024);
            let binary = "";
            for (const byte of chunk) binary += String.fromCharCode(byte);
            await call("WriteDownload", id, btoa(binary));
          }
        }
      }
      await call("CompleteDownload", id);
    } finally {
      await reader?.cancel().catch(() => undefined);
      await call("DiscardDownload", id);
    }
  }
}

// One login per server within this Workbench window, shared by navigation
// and device registration. The window owns the lifetime of these clients.
export function createGUIConnections() {
  const clients = new Map<string, RemoteApplicationClient>();
  return {
    get(endpoint: string) {
      const key = normalizeRemoteEndpoint(endpoint);
      let client = clients.get(key);
      if (!client) {
        client = new RemoteApplicationClient(key, new GUIRemoteTransport());
        clients.set(key, client);
      }
      return client;
    },
    forget(endpoint: string) { clients.delete(normalizeRemoteEndpoint(endpoint)); },
    close() {
      for (const client of clients.values()) client.close();
      clients.clear();
    },
  };
}

export class WailsApplicationClient implements ApplicationClient {
  readonly kind = "local" as const;
  readonly endpoint = "local://embedded";

  private readonly subscriptions = new Set<() => void>();
  private readonly translationPrefix = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
  private translationSeq = 0;

  authStatus(): Promise<AuthState> {
    return Promise.resolve({ authRequired: false, authenticated: true });
  }

  login(): Promise<void> {
    return Promise.resolve();
  }

  snapshot(): Promise<ApplicationSnapshot> {
    return call("Snapshot");
  }

  sessionView(sessionId: string, leafId = ""): Promise<SessionView> {
    return call("SessionView", sessionId, leafId);
  }

  readResource<K extends keyof SessionResources>(sessionId: string, kind: K, query: ReadResourceRequest = {}, known = ""): Promise<ResourceResponse<SessionResources[K]>> {
    return call("ReadSessionResource", sessionId, kind, JSON.stringify(query), known);
  }

  readApplicationResource<K extends keyof ApplicationResources>(kind: K, query: ApplicationReadRequest = {}, known = ""): Promise<ResourceResponse<ApplicationResources[K]>> {
    return call("ReadApplicationResource", kind, JSON.stringify(query), known);
  }

  createSession(input: CreateSessionRequest): Promise<CreateSessionResult> {
    const { environmentId, ...rest } = input;
    const payload = isRemoteEnvironment(environmentId)
      ? { ...rest, environmentId: normalizeEnvironmentId(environmentId) }
      : rest;
    return call("CreateSession", payload);
  }

  environments(): Promise<EnvironmentInfo[]> {
    return call("ListEnvironments");
  }

  saveEnvironment(config: EnvironmentConfig): Promise<EnvironmentInfo> {
    return call("SaveEnvironment", config);
  }

  deleteEnvironment(id: string): Promise<void> {
    return call("DeleteEnvironment", id);
  }

  testEnvironment(id: string): Promise<EnvironmentInfo> {
    return call("TestEnvironment", id);
  }

  testEnvironmentConfig(config: EnvironmentConfig): Promise<EnvironmentInfo> {
    return call("TestEnvironmentConfig", config);
  }

  createWorkerPairingToken(config: EnvironmentConfig): Promise<WorkerPairingResult> {
    return call("CreateWorkerPairingToken", config);
  }

  forkSessionTo(sessionId: string, request: ForkSessionToRequest): Promise<CreateSessionResult> {
    return call("ForkSessionTo", sessionId, request.leafId ?? "", request.environmentId, request.cwd);
  }

  projectTrust(cwd: string, environmentId?: string): Promise<ProjectTrustStatus> {
    return call("ProjectTrust", normalizeEnvironmentId(environmentId), cwd);
  }

  trustProject(cwd: string, environmentId?: string): Promise<ProjectTrustStatus> {
    return call("TrustProject", normalizeEnvironmentId(environmentId), cwd);
  }

  untrustProject(cwd: string, environmentId?: string): Promise<ProjectTrustStatus> {
    return call("UntrustProject", normalizeEnvironmentId(environmentId), cwd);
  }

  skills(cwd: string, environmentId?: string): Promise<SkillsView> {
    return call("ListSkills", normalizeEnvironmentId(environmentId), cwd);
  }

  setSkillModelInvocation(
    cwd: string,
    filePath: string,
    disabled: boolean,
    environmentId?: string,
  ): Promise<void> {
    return call("SetSkillModelInvocation", normalizeEnvironmentId(environmentId), cwd, filePath, disabled);
  }

  searchSkills(query: string, limit = 30): Promise<SkillSearchResult[]> {
    return call("SearchSkills", query, limit);
  }

  installSkill(pkg: string, scope: "global" | "project", cwd = ""): Promise<SkillInfo> {
    return call("InstallSkill", pkg, scope, cwd);
  }

  checkSkillUpdates(cwd: string, pkg = "", scope?: "global" | "project"): Promise<SkillUpdateResult[]> {
    return call("CheckSkillUpdates", cwd, pkg, scope ?? "");
  }

  updateSkill(cwd: string, pkg: string, scope: "global" | "project"): Promise<SkillInfo> {
    return call("UpdateSkill", cwd, pkg, scope);
  }

  saveCustomSkill(request: CustomSkillSaveRequest): Promise<SkillInfo> {
    return call("SaveCustomSkill", JSON.stringify({
      ...request,
      environmentId: normalizeEnvironmentId(request.environmentId),
    }));
  }

  uninstallSkill(cwd: string, filePath: string, environmentId?: string): Promise<void> {
    return call("UninstallSkill", normalizeEnvironmentId(environmentId), cwd, filePath);
  }

  promptResources(cwd: string, environmentId?: string): Promise<PromptResourcesView> {
    return call("ListPromptResources", normalizeEnvironmentId(environmentId), cwd);
  }

  readPromptResource(cwd: string, filePath: string, environmentId?: string): Promise<string> {
    return call("ReadPromptResource", normalizeEnvironmentId(environmentId), cwd, filePath);
  }

  savePromptTemplate(request: PromptTemplateSaveRequest): Promise<PromptTemplateInfo> {
    return call("SavePromptTemplate", JSON.stringify({
      ...request,
      environmentId: normalizeEnvironmentId(request.environmentId),
    }));
  }

  deletePromptTemplate(cwd: string, filePath: string, environmentId?: string): Promise<void> {
    return call("DeletePromptTemplate", normalizeEnvironmentId(environmentId), cwd, filePath);
  }

  listWorktrees(cwd: string, environmentId?: string): Promise<WorktreeList> {
    return call("ListWorktrees", normalizeEnvironmentId(environmentId), cwd);
  }

  addWorktree(cwd: string, branch: string, environmentId?: string): Promise<WorktreeCreated> {
    return call("AddWorktree", normalizeEnvironmentId(environmentId), cwd, branch);
  }

  removeWorktree(cwd: string, path: string, force = false, environmentId?: string): Promise<void> {
    return call("RemoveWorktree", normalizeEnvironmentId(environmentId), cwd, path, force);
  }

  queryFileIndex(root: string, query = "", environmentId?: string): Promise<FileIndexResult> {
    return call("QueryFileIndex", normalizeEnvironmentId(environmentId), root, query);
  }

  gitStatus(cwd: string, environmentId?: string): Promise<GitStatus> {
    return call("GetGitStatus", normalizeEnvironmentId(environmentId), cwd);
  }

  gitDiff(cwd: string, path: string, environmentId?: string): Promise<GitFileDiff> {
    return call("GetGitFileDiff", normalizeEnvironmentId(environmentId), cwd, path);
  }

  backends(): Promise<BackendInfo[]> {
    return call("Backends");
  }

  saveBackend(id: string, settings: BackendSettings): Promise<void> {
    return call("SaveBackend", id, settings);
  }

  probeBackend(id: string, login?: string): Promise<BackendProbe> {
    return call("ProbeBackend", id, login || "");
  }

  translationSettings(): Promise<TranslationSettingsView> {
    return call("TranslationSettings");
  }

  saveTranslationSettings(settings: TranslationSettingsUpdate): Promise<TranslationSettingsView> {
    return call("SaveTranslationSettings", JSON.stringify(settings));
  }

  async translateThinking(request: TranslationTranslateRequest, signal?: AbortSignal): Promise<TranslationTranslateResult> {
    if (signal?.aborted) {
      throw new DOMException("The operation was aborted.", "AbortError");
    }
    const requestId = `${this.translationPrefix}-${++this.translationSeq}`;
    const onAbort = () => { void call("CancelTranslation", requestId); };
    signal?.addEventListener("abort", onAbort, { once: true });
    try {
      return await call("TranslateThinkingWithID", requestId, JSON.stringify(request));
    } catch (error) {
      if (signal?.aborted) {
        throw new DOMException("The operation was aborted.", "AbortError");
      }
      throw error;
    } finally {
      signal?.removeEventListener("abort", onAbort);
    }
  }

  testTranslation(settings: TranslationSettingsUpdate, sample?: string): Promise<TranslationTestResult> {
    return call("TestTranslation", JSON.stringify({ settings, sample }));
  }

  models(cwd: string, environmentId?: string): Promise<ModelsView> {
    return call("WorkspaceModels", environmentId || "local", cwd);
  }

  runtimeSettings(cwd: string, environmentId?: string): Promise<RuntimeSettingsSnapshot> {
    return call("GetRuntimeSettings", normalizeEnvironmentId(environmentId), cwd);
  }

  saveRuntimeSettings(
    scope: RuntimeSettingsScope,
    settings: RuntimeSettingsView,
    cwd = "",
    environmentId?: string,
  ): Promise<RuntimeSettingsSnapshot> {
    return call("SaveRuntimeSettings", scope, normalizeEnvironmentId(environmentId), cwd, JSON.stringify(settings));
  }

  syncBuiltinModels(): Promise<ModelSyncResult> { return call("SyncBuiltinModels"); }
  modelProviders(cwd: string): Promise<ModelProviderInfo[]> { return call("ModelProviders", cwd); }
  providerModels(cwd: string, providerId: string): Promise<ProviderModelInfo[]> { return call("ProviderModels", cwd, providerId); }
  setBuiltinProviderEnabled(providerId: string, enabled: boolean, only = false): Promise<void> { return call("SetProviderEnabled", providerId, enabled, only); }
  setProviderEnabled(providerId: string, enabled: boolean, only = false): Promise<void> { return call("SetProviderEnabled", providerId, enabled, only); }
  setProviderModelEnabled(providerId: string, modelId: string, enabled: boolean): Promise<void> { return call("SetProviderModelEnabled", providerId, modelId, enabled); }
  setProviderEnabledModels(providerId: string, modelIds: string[]): Promise<void> { return call("SetProviderEnabledModels", providerId, modelIds); }
  patchBuiltinProvider(providerId: string, update: BuiltinProviderConfigUpdate): Promise<void> { return call("PatchBuiltinProvider", providerId, JSON.stringify(update)); }
  writeModelOverride(providerId: string, modelId: string, override: ModelDefinition | null): Promise<void> { return call("WriteModelOverride", providerId, modelId, override ? JSON.stringify(override) : ""); }
  readModelsConfig(): Promise<ModelsConfig> { return call("ReadModelsConfig"); }
  writeModelProvider(providerId: string, definition: ModelProviderConfig | null): Promise<void> { return call("WriteModelProvider", providerId, definition ? JSON.stringify(definition) : ""); }
  setProviderAPIKey(providerId: string, key: string): Promise<void> { return call("SetProviderAPIKey", providerId, key); }
  deleteProviderCredential(providerId: string, credentialType: string): Promise<void> { return call("DeleteProviderCredential", providerId, credentialType); }
  beginProviderOAuth(providerId: string): Promise<OAuthLoginBegin> { return call("BeginProviderOAuth", providerId); }
  waitProviderOAuth(_providerId: string, token: string): Promise<OAuthLoginWaitResult> { return call("WaitProviderOAuth", token); }
  submitProviderOAuth(_providerId: string, token: string, code: string): Promise<void> { return call("SubmitProviderOAuth", token, code); }
  cancelProviderOAuth(_providerId: string, token: string): Promise<void> { return call("CancelProviderOAuth", token); }
  lookupModelPresets(request: ModelPresetRequest): Promise<DiscoveredModel[]> { return call("LookupModelPresets", request); }
  discoverModels(providerId: string, definition: ModelProviderConfig): Promise<ModelDiscovery> { return call("DiscoverModels", providerId, JSON.stringify(definition)); }
  queryModelCatalog(query: string, providerHint = "", baseUrl = "", limit = 40): Promise<ModelCatalogResult> { return call("QueryModelCatalog", query, providerHint, baseUrl, limit); }
  testModel(providerId: string, provider: Record<string, unknown>, model: Record<string, unknown>): Promise<ModelProbeResult> { return call("TestModel", providerId, JSON.stringify(provider), JSON.stringify(model)); }

  readDraftText(key: string): Promise<DraftText> {
    return call("ReadDraftText", key);
  }

  writeDraftText(key: string, update: DraftTextUpdate): Promise<DraftTextWriteResult> {
    return call("WriteDraftText", key, update);
  }

  browseDirectories(path = "", environmentId?: string): Promise<DirectoryView> {
    return call("BrowseDirectories", normalizeEnvironmentId(environmentId), path);
  }

  listFiles(path: string, environmentId?: string): Promise<FileList> {
    return call("ListFiles", normalizeEnvironmentId(environmentId), path);
  }

  previewFile(path: string, environmentId?: string): Promise<FilePreview> {
    return call("PreviewFile", normalizeEnvironmentId(environmentId), path);
  }

  downloadFile(path: string, environmentId?: string): Promise<void> {
    return call("DownloadFile", normalizeEnvironmentId(environmentId), path);
  }

  deleteFile(path: string, environmentId?: string): Promise<void> {
    return call("DeleteFile", normalizeEnvironmentId(environmentId), path);
  }

  inspectUploadTargets(directory: string, fileNames: string[], environmentId?: string): Promise<UploadTargetInspection> {
    return call("InspectUploadTargets", normalizeEnvironmentId(environmentId), directory, fileNames);
  }

  async uploadFiles(
    directory: string,
    files: File[],
    strategy: UploadConflictStrategy,
    environmentId?: string,
  ): Promise<UploadResult> {
    const encoded = await encodeUploadFiles(files);
    return call("UploadFiles", normalizeEnvironmentId(environmentId), directory, JSON.stringify(encoded), strategy);
  }

  addProject(path: string, environmentId?: string): Promise<ProjectInfo> {
    return call("AddProject", normalizeEnvironmentId(environmentId), path);
  }

  removeProject(path: string, environmentId?: string): Promise<void> {
    return call("RemoveProject", normalizeEnvironmentId(environmentId), path);
  }

  renameSession(sessionId: string, name: string): Promise<void> {
    return call("RenameSession", sessionId, name);
  }

  deleteSession(sessionId: string): Promise<void> {
    return call("DeleteSession", sessionId);
  }

  async dispatch<T>(sessionId: string, command: Record<string, unknown> | SwitchEnvironmentCommand): Promise<T> {
    const response = await call<{ data: T }>("Dispatch", sessionId, JSON.stringify(command));
    return response.data;
  }

  subscribe(after: number | string, observer: EventObserver, sessionIds?: string[]): EventSubscription {
    let closed = false;
    let streamId = 0;
    const offApplicationEvent = Events.On(applicationEventName, (event) => {
      const payload = event.data as GUIApplicationEvent;
      if (!closed && payload.streamId === streamId) observer.onEvent(payload.envelope);
    });
    const offReset = Events.On(streamResetEventName, (event) => {
      const payload = event.data as GUIStreamReset;
      if (!closed && payload.streamId === streamId) {
        observer.onReset(payload.revision, payload.reason, payload.cursor);
      }
    });

    const close = () => {
      if (closed) return;
      closed = true;
      offApplicationEvent();
      offReset();
      this.subscriptions.delete(close);
      if (streamId) void call("CloseEventStream", streamId);
    };
    this.subscriptions.add(close);

    const opening = typeof after === "string"
      ? call<OpenedEventStream>("OpenReadEventStream", after, sessionIds ? JSON.stringify(sessionIds) : "")
      : sessionIds ? Promise.reject(new Error("详情订阅需要包含流代次的游标")) : call<OpenedEventStream>("OpenEventStream", after);
    const ready = opening.then(async (opened) => {
      if (closed) {
        await call("CloseEventStream", opened.streamId);
        return;
      }
      streamId = opened.streamId;
      if (opened.resetRequired) observer.onReset(opened.revision, "本地事件游标已过期", opened.cursor);
      if (closed) return;
      for (const envelope of opened.replay) observer.onEvent(envelope);
      observer.onConnected?.(opened.cursor);
      if (closed) return;
      await call("ResumeEventStream", streamId);
    });

    return { ready, close };
  }

  close(): void {
    for (const close of [...this.subscriptions]) close();
  }
}
