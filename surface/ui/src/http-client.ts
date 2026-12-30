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
  AgentMessage,
  SwitchEnvironmentCommand,
  UploadConflictStrategy,
  UploadResult,
  UploadTargetInspection,
  WorkerPairingResult,
  WorktreeCreated,
  WorktreeList,
} from "./contracts";
import { isRemoteEnvironment, normalizeEnvironmentId } from "./environments.ts";
import { validateUploadFiles } from "./upload-files.ts";

type ErrorBody = {
  error?: string;
  retryAfterMs?: number;
};

export interface RemoteRequestInit {
  method?: "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
  body?: string;
  signal?: AbortSignal;
}

export interface RemoteTransportResponse {
  status: number;
  body: string;
  retryAfterMs?: number;
}

export interface RemoteApplicationTransport {
  /** Native hosts keep credentials out of the WebView and read media via IPC. */
  readonly mediaMode?: "embedded";
  download(endpoint: string, path: string, token: string, name: string): Promise<void>;
  request(
    endpoint: string,
    path: string,
    token: string,
    init?: RemoteRequestInit,
  ): Promise<RemoteTransportResponse>;
  upload(
    endpoint: string,
    path: string,
    token: string,
    files: File[],
  ): Promise<RemoteTransportResponse>;
  subscribe(
    endpoint: string,
    token: string,
    after: number | string,
    observer: EventObserver,
    sessionIds?: string[],
  ): EventSubscription;
  close(): void;
}

export class ApplicationRequestError extends Error {
  readonly status: number;
  readonly retryAfterMs: number;
  constructor(
    message: string,
    status: number,
    retryAfterMs = 0,
  ) {
    super(message);
    this.status = status;
    this.retryAfterMs = retryAfterMs;
    this.name = "ApplicationRequestError";
  }
}

export function normalizeRemoteEndpoint(value: string): string {
  const input = value.trim();
  if (!input) throw new Error("请输入远程地址");
  const url = new URL(input);
  if (url.protocol !== "http:" && url.protocol !== "https:") {
    throw new Error("远程地址必须使用 http 或 https");
  }
  if (url.username || url.password) {
    throw new Error("远程地址不能包含用户名或密码");
  }
  url.pathname = url.pathname.replace(/\/+$/, "");
  url.search = "";
  url.hash = "";
  return url.toString().replace(/\/$/, "");
}

function encodeFilePathForAPI(filePath: string): string {
  const normalized = /^[a-zA-Z]:[\\/]/.test(filePath) || filePath.startsWith("\\\\")
    ? filePath.replace(/\\/g, "/")
    : filePath;
  return normalized
    .split("/")
    .filter(Boolean)
    .map(encodeURIComponent)
    .join("/");
}

function needsQueryFilePath(filePath: string, environmentId?: string): boolean {
  return isRemoteEnvironment(environmentId) || filePath.includes(":") || filePath.includes("\\");
}

function buildFileAPIPath(
  filePath: string,
  params: Record<string, string | undefined> = {},
  environmentId?: string,
): string {
  const query = new URLSearchParams();
  const useQueryPath = needsQueryFilePath(filePath, environmentId);
  if (useQueryPath) {
    query.set("path", filePath);
    if (isRemoteEnvironment(environmentId)) {
      query.set("env", normalizeEnvironmentId(environmentId));
    }
  }
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== "") query.set(key, value);
  }
  const suffix = query.toString();
  const base = useQueryPath ? "/api/v1/files" : `/api/v1/files/${encodeFilePathForAPI(filePath)}`;
  return suffix ? `${base}?${suffix}` : base;
}

function appendEnvParam(query: URLSearchParams, environmentId?: string): void {
  if (isRemoteEnvironment(environmentId)) {
    query.set("env", normalizeEnvironmentId(environmentId));
  }
}

function fileName(filePath: string): string {
  const parts = filePath.replace(/\\/g, "/").split("/").filter(Boolean);
  return parts[parts.length - 1] ?? filePath;
}

function normalizedUploadResult(value: Partial<UploadResult> = {}): UploadResult {
  return {
    uploaded: value.uploaded ?? [],
    skipped: value.skipped ?? [],
    errors: value.errors ?? [],
    ...(value.conflicts ? { conflicts: value.conflicts } : {}),
    ...(value.nonReplaceable ? { nonReplaceable: value.nonReplaceable } : {}),
  };
}

async function sha256Hex(value: string): Promise<string> {
  if (!globalThis.crypto?.subtle) {
    throw new Error("当前 WebView 不支持密码摘要");
  }
  const digest = await globalThis.crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(value),
  );
  return Array.from(new Uint8Array(digest))
    .map((byte) => byte.toString(16).padStart(2, "0"))
    .join("");
}

export class RemoteApplicationClient implements ApplicationClient {
  readonly kind = "remote" as const;
  readonly endpoint: string;

  private token: string;
  private readonly transport: RemoteApplicationTransport;

  constructor(
    endpoint: string,
    transport: RemoteApplicationTransport,
    token = "",
  ) {
    this.endpoint = normalizeRemoteEndpoint(endpoint);
    this.transport = transport;
    this.token = token;
  }

  async authStatus(): Promise<AuthState> {
    return this.request<AuthState>("/api/v1/auth/status");
  }

  readDraftText(key: string): Promise<DraftText> {
    return this.request(`/api/v1/draft-text?key=${encodeURIComponent(key)}`);
  }

  writeDraftText(key: string, update: DraftTextUpdate): Promise<DraftTextWriteResult> {
    return this.request(`/api/v1/draft-text?key=${encodeURIComponent(key)}`, {
      method: "PUT", body: JSON.stringify(update),
    });
  }

  async login(password: string): Promise<void> {
    const response = await this.request<{ token?: string }>(
      "/api/v1/auth/login",
      {
        method: "POST",
        body: JSON.stringify({ passwordHash: await sha256Hex(password) }),
      },
    );
    this.token = response.token ?? "";
  }

  snapshot(): Promise<ApplicationSnapshot> {
    return this.request("/api/v1/snapshot");
  }

  readApplicationResource<K extends keyof ApplicationResources>(kind: K, input: ApplicationReadRequest = {}, known = ""): Promise<ResourceResponse<ApplicationResources[K]>> {
    const query = new URLSearchParams({ query: JSON.stringify(input) });
    if (known) query.set("known", known);
    return this.request(`/api/v1/resources/${kind}?${query}`);
  }

  async sessionView(sessionId: string, leafId = ""): Promise<SessionView> {
    const query = new URLSearchParams({ deferMedia: "1" });
    if (leafId) query.set("leafId", leafId);
    const view = await this.request<SessionView>(`/api/v1/sessions/${encodeURIComponent(sessionId)}?${query}`);
    // Resolve transport URLs without fetching any image bytes. The durable
    // reference remains usable independently of the current endpoint/token.
    for (const message of view.context.messages) {
      if (!Array.isArray(message.content)) continue;
      for (const block of message.content) {
        if (block.type !== "image" || !block.imageRef) continue;
        if (this.transport.mediaMode === "embedded") { delete block.url; continue; }
        const { entryId, blockIndex } = block.imageRef;
        const url = new URL(`${this.endpoint}/api/v1/sessions/${encodeURIComponent(sessionId)}/entries/${encodeURIComponent(entryId)}/image`);
        url.searchParams.set("blockIndex", String(blockIndex));
        if (this.token) url.searchParams.set("token", this.token);
        block.url = url.toString();
      }
    }
    return view;
  }

  async readResource<K extends keyof SessionResources>(sessionId: string, kind: K, input: ReadResourceRequest = {}, known = ""): Promise<ResourceResponse<SessionResources[K]>> {
    const query = new URLSearchParams({ query: JSON.stringify(input) });
    if (known) query.set("known", known);
    const response = await this.request<ResourceResponse<SessionResources[K]>>(`/api/v1/sessions/${encodeURIComponent(sessionId)}/resources/${kind}?${query}`);
    const attachImages = (message: AgentMessage | null | undefined) => {
      if (!Array.isArray(message?.content)) return;
      for (const block of message.content) {
        if (block.type !== "image" || !block.imageRef) continue;
        if (this.transport.mediaMode === "embedded") { delete block.url; continue; }
        const ref = block.imageRef;
        const url = new URL(`${this.endpoint}/api/v1/sessions/${encodeURIComponent(sessionId)}/entries/${encodeURIComponent(ref.entryId)}/image`);
        url.searchParams.set("blockIndex", String(ref.blockIndex));
        if (ref.generation) url.searchParams.set("generation", ref.generation);
        if (this.token) url.searchParams.set("token", this.token);
        block.url = url.toString();
      }
    };
    if ((kind === "history" || kind === "runs") && response.data) {
      for (const item of (response.data as SessionResources["history"]).items) attachImages(item.message);
    } else if (kind === "entry" && response.data) attachImages((response.data as SessionResources["entry"]).message);
    return response;
  }

  createSession(input: CreateSessionRequest): Promise<CreateSessionResult> {
    const { environmentId, ...rest } = input;
    const payload = isRemoteEnvironment(environmentId)
      ? { ...rest, environmentId: normalizeEnvironmentId(environmentId) }
      : rest;
    return this.request("/api/v1/sessions", {
      method: "POST",
      body: JSON.stringify(payload),
    });
  }

  async environments(): Promise<EnvironmentInfo[]> {
    const response = await this.request<{ environments?: EnvironmentInfo[] }>("/api/v1/environments");
    return response.environments ?? [];
  }

  async saveEnvironment(config: EnvironmentConfig): Promise<EnvironmentInfo> {
    const response = await this.request<{ environment: EnvironmentInfo }>("/api/v1/environments", {
      method: "POST",
      body: JSON.stringify(config),
    });
    return response.environment;
  }

  async deleteEnvironment(id: string): Promise<void> {
    await this.requestVoid(`/api/v1/environments/${encodeURIComponent(id)}`, {
      method: "DELETE",
    });
  }

  async testEnvironment(id: string): Promise<EnvironmentInfo> {
    const response = await this.request<{ environment: EnvironmentInfo }>(
      `/api/v1/environments/${encodeURIComponent(id)}/test`,
      { method: "POST", body: "{}" },
    );
    return response.environment;
  }

  async testEnvironmentConfig(config: EnvironmentConfig): Promise<EnvironmentInfo> {
    const response = await this.request<{ environment: EnvironmentInfo }>("/api/v1/environments/test", {
      method: "POST",
      body: JSON.stringify(config),
    });
    return response.environment;
  }

  registerWorker(preferredId: string): Promise<WorkerPairingResult> {
    return this.request("/api/v1/environments/worker-register", {
      method: "POST",
      body: JSON.stringify({ id: preferredId }),
    });
  }

  rotateWorkerToken(id: string): Promise<WorkerPairingResult> {
    return this.request("/api/v1/environments/worker-rotate", {
      method: "POST",
      body: JSON.stringify({ id }),
    });
  }

  createWorkerPairingToken(config: EnvironmentConfig): Promise<WorkerPairingResult> {
    return this.request("/api/v1/environments/worker-token", {
      method: "POST",
      body: JSON.stringify(config),
    });
  }

  forkSessionTo(sessionId: string, request: ForkSessionToRequest): Promise<CreateSessionResult> {
    return this.request(`/api/v1/sessions/${encodeURIComponent(sessionId)}/fork-to`, {
      method: "POST",
      body: JSON.stringify(request),
    });
  }

  projectTrust(cwd: string, environmentId?: string): Promise<ProjectTrustStatus> {
    const query = new URLSearchParams({ cwd });
    appendEnvParam(query, environmentId);
    return this.request(`/api/v1/system/project-trust?${query.toString()}`);
  }

  trustProject(cwd: string, environmentId?: string): Promise<ProjectTrustStatus> {
    const payload = isRemoteEnvironment(environmentId)
      ? { cwd, environmentId: normalizeEnvironmentId(environmentId) }
      : { cwd };
    return this.request("/api/v1/system/project-trust", {
      method: "POST",
      body: JSON.stringify(payload),
    });
  }

  untrustProject(cwd: string, environmentId?: string): Promise<ProjectTrustStatus> {
    const payload = isRemoteEnvironment(environmentId)
      ? { cwd, environmentId: normalizeEnvironmentId(environmentId) }
      : { cwd };
    return this.request("/api/v1/system/project-trust", {
      method: "DELETE",
      body: JSON.stringify(payload),
    });
  }

  skills(cwd: string, environmentId?: string): Promise<SkillsView> {
    const query = new URLSearchParams({ cwd });
    appendEnvParam(query, environmentId);
    return this.request(`/api/v1/skills?${query.toString()}`);
  }

  async setSkillModelInvocation(
    cwd: string,
    filePath: string,
    disabled: boolean,
    environmentId?: string,
  ): Promise<void> {
    const payload = isRemoteEnvironment(environmentId)
      ? {
          cwd,
          filePath,
          disableModelInvocation: disabled,
          environmentId: normalizeEnvironmentId(environmentId),
        }
      : {
          cwd,
          filePath,
          disableModelInvocation: disabled,
        };
    await this.request("/api/v1/skills", {
      method: "PATCH",
      body: JSON.stringify(payload),
    });
  }

  async searchSkills(query: string, limit = 30): Promise<SkillSearchResult[]> {
    const response = await this.request<{ results?: SkillSearchResult[] }>("/api/v1/skills/search", {
      method: "POST",
      body: JSON.stringify({ query, limit }),
    });
    return response.results ?? [];
  }

  async installSkill(pkg: string, scope: "global" | "project", cwd = ""): Promise<SkillInfo> {
    const response = await this.request<{ skill: SkillInfo }>("/api/v1/skills/install", {
      method: "POST",
      body: JSON.stringify({ package: pkg, scope, cwd }),
    });
    return response.skill;
  }

  async checkSkillUpdates(cwd: string, pkg = "", scope?: "global" | "project"): Promise<SkillUpdateResult[]> {
    const payload: Record<string, unknown> = { cwd };
    if (pkg && scope) {
      payload.package = pkg;
      payload.scope = scope;
    }
    const response = await this.request<{ updates?: SkillUpdateResult[] }>("/api/v1/skills/check", {
      method: "POST",
      body: JSON.stringify(payload),
    });
    return response.updates ?? [];
  }

  async updateSkill(cwd: string, pkg: string, scope: "global" | "project"): Promise<SkillInfo> {
    const response = await this.request<{ skill: SkillInfo }>("/api/v1/skills/update", {
      method: "POST",
      body: JSON.stringify({ cwd, package: pkg, scope }),
    });
    return response.skill;
  }

  async saveCustomSkill(request: CustomSkillSaveRequest): Promise<SkillInfo> {
    const payload = isRemoteEnvironment(request.environmentId)
      ? { ...request, environmentId: normalizeEnvironmentId(request.environmentId) }
      : { ...request, environmentId: undefined };
    const response = await this.request<{ skill: SkillInfo }>("/api/v1/skills/custom", {
      method: "POST",
      body: JSON.stringify(payload),
    });
    return response.skill;
  }

  async uninstallSkill(cwd: string, filePath: string, environmentId?: string): Promise<void> {
    const payload = isRemoteEnvironment(environmentId)
      ? { cwd, filePath, environmentId: normalizeEnvironmentId(environmentId) }
      : { cwd, filePath };
    await this.request("/api/v1/skills", {
      method: "DELETE",
      body: JSON.stringify(payload),
    });
  }

  promptResources(cwd: string, environmentId?: string): Promise<PromptResourcesView> {
    const query = new URLSearchParams({ cwd });
    appendEnvParam(query, environmentId);
    return this.request(`/api/v1/prompt-resources?${query.toString()}`);
  }

  async readPromptResource(cwd: string, filePath: string, environmentId?: string): Promise<string> {
    const query = new URLSearchParams({ cwd, filePath });
    appendEnvParam(query, environmentId);
    const response = await this.request<{ content: string }>(`/api/v1/prompt-resources/content?${query.toString()}`);
    return response.content;
  }

  async savePromptTemplate(request: PromptTemplateSaveRequest): Promise<PromptTemplateInfo> {
    const payload = isRemoteEnvironment(request.environmentId)
      ? { ...request, environmentId: normalizeEnvironmentId(request.environmentId) }
      : { ...request, environmentId: undefined };
    const response = await this.request<{ template: PromptTemplateInfo }>("/api/v1/prompt-templates", {
      method: "POST",
      body: JSON.stringify(payload),
    });
    return response.template;
  }

  async deletePromptTemplate(cwd: string, filePath: string, environmentId?: string): Promise<void> {
    const payload = isRemoteEnvironment(environmentId)
      ? { cwd, filePath, environmentId: normalizeEnvironmentId(environmentId) }
      : { cwd, filePath };
    await this.request("/api/v1/prompt-templates", {
      method: "DELETE",
      body: JSON.stringify(payload),
    });
  }

  listWorktrees(cwd: string, environmentId?: string): Promise<WorktreeList> {
    const query = new URLSearchParams({ cwd });
    appendEnvParam(query, environmentId);
    return this.request(`/api/v1/worktrees?${query.toString()}`);
  }

  addWorktree(cwd: string, branch: string, environmentId?: string): Promise<WorktreeCreated> {
    const payload = isRemoteEnvironment(environmentId)
      ? { cwd, branch, environmentId: normalizeEnvironmentId(environmentId) }
      : { cwd, branch };
    return this.request("/api/v1/worktrees", {
      method: "POST",
      body: JSON.stringify(payload),
    });
  }

  async removeWorktree(cwd: string, path: string, force = false, environmentId?: string): Promise<void> {
    const payload = isRemoteEnvironment(environmentId)
      ? { cwd, path, force, environmentId: normalizeEnvironmentId(environmentId) }
      : { cwd, path, force };
    await this.request("/api/v1/worktrees", {
      method: "DELETE",
      body: JSON.stringify(payload),
    });
  }

  queryFileIndex(root: string, query = "", environmentId?: string): Promise<FileIndexResult> {
    const params = new URLSearchParams({ cwd: root });
    if (query) params.set("q", query);
    appendEnvParam(params, environmentId);
    return this.request(`/api/v1/file-index?${params.toString()}`);
  }

  gitStatus(cwd: string, environmentId?: string): Promise<GitStatus> {
    const query = new URLSearchParams({ cwd });
    appendEnvParam(query, environmentId);
    return this.request(`/api/v1/git/status?${query.toString()}`);
  }

  gitDiff(cwd: string, path: string, environmentId?: string): Promise<GitFileDiff> {
    const query = new URLSearchParams({ cwd, path });
    appendEnvParam(query, environmentId);
    return this.request(`/api/v1/git/diff?${query.toString()}`);
  }

  backends(): Promise<BackendInfo[]> {
    return this.request("/api/v1/backends");
  }

  saveBackend(id: string, settings: BackendSettings): Promise<void> {
    return this.request(`/api/v1/backends/${encodeURIComponent(id)}`, { method: "PUT", body: JSON.stringify(settings) });
  }

  probeBackend(id: string, login?: string): Promise<BackendProbe> {
    return this.request(`/api/v1/backends/${encodeURIComponent(id)}/probe`, { method: "POST", body: JSON.stringify({ login }) });
  }

  translationSettings(): Promise<TranslationSettingsView> {
    return this.request("/api/v1/translation/settings");
  }

  saveTranslationSettings(settings: TranslationSettingsUpdate): Promise<TranslationSettingsView> {
    return this.request("/api/v1/translation/settings", { method: "PUT", body: JSON.stringify(settings) });
  }

  translateThinking(request: TranslationTranslateRequest, signal?: AbortSignal): Promise<TranslationTranslateResult> {
    return this.request("/api/v1/translation/translate", { method: "POST", body: JSON.stringify(request), signal });
  }

  testTranslation(settings: TranslationSettingsUpdate, sample?: string): Promise<TranslationTestResult> {
    return this.request("/api/v1/translation/test", { method: "POST", body: JSON.stringify({ settings, sample }) });
  }

  models(cwd: string, environmentId?: string): Promise<ModelsView> {
    const query = new URLSearchParams({ cwd });
    appendEnvParam(query, environmentId);
    return this.request(`/api/v1/models?${query.toString()}`);
  }

  runtimeSettings(cwd: string, environmentId?: string): Promise<RuntimeSettingsSnapshot> {
    const query = new URLSearchParams();
    if (cwd) query.set("cwd", cwd);
    appendEnvParam(query, environmentId);
    const suffix = query.toString();
    return this.request(`/api/v1/settings${suffix ? `?${suffix}` : ""}`);
  }

  saveRuntimeSettings(
    scope: RuntimeSettingsScope,
    settings: RuntimeSettingsView,
    cwd = "",
    environmentId?: string,
  ): Promise<RuntimeSettingsSnapshot> {
    const payload: Record<string, unknown> = { scope, settings };
    if (cwd) payload.cwd = cwd;
    if (isRemoteEnvironment(environmentId)) payload.environmentId = normalizeEnvironmentId(environmentId);
    return this.request("/api/v1/settings", {
      method: "PUT",
      body: JSON.stringify(payload),
    });
  }

  syncBuiltinModels(): Promise<ModelSyncResult> {
    return this.request("/api/v1/models/update", { method: "POST", body: "{}" });
  }

  modelProviders(cwd: string): Promise<ModelProviderInfo[]> {
    return this.request(`/api/v1/model-providers?${new URLSearchParams({ cwd })}`);
  }

  providerModels(cwd: string, providerId: string): Promise<ProviderModelInfo[]> {
    return this.request(`/api/v1/model-providers/${encodeURIComponent(providerId)}/models?${new URLSearchParams({ cwd })}`);
  }

  async setBuiltinProviderEnabled(providerId: string, enabled: boolean, only = false): Promise<void> {
    await this.setProviderEnabled(providerId, enabled, only);
  }

  async setProviderEnabled(providerId: string, enabled: boolean, only = false): Promise<void> {
    await this.request(`/api/v1/model-providers/${encodeURIComponent(providerId)}`, { method: "PATCH", body: JSON.stringify({ enabled, only }) });
  }

  async setProviderModelEnabled(providerId: string, modelId: string, enabled: boolean): Promise<void> {
    await this.request(`/api/v1/model-providers/${encodeURIComponent(providerId)}/models`, {
      method: "PATCH",
      body: JSON.stringify({ modelId, enabled }),
    });
  }

  async setProviderEnabledModels(providerId: string, modelIds: string[]): Promise<void> {
    await this.request(`/api/v1/model-providers/${encodeURIComponent(providerId)}/models`, {
      method: "PATCH",
      body: JSON.stringify({ enabledModels: modelIds }),
    });
  }

  async patchBuiltinProvider(providerId: string, update: BuiltinProviderConfigUpdate): Promise<void> {
    await this.request(`/api/v1/model-providers/${encodeURIComponent(providerId)}/builtin-config`, {
      method: "PUT",
      body: JSON.stringify(update),
    });
  }

  async writeModelOverride(providerId: string, modelId: string, override: ModelDefinition | null): Promise<void> {
    const url = `/api/v1/model-providers/${encodeURIComponent(providerId)}/model-overrides/${encodeURIComponent(modelId)}`;
    await this.request(url, override ? { method: "PUT", body: JSON.stringify(override) } : { method: "DELETE" });
  }

  readModelsConfig(): Promise<ModelsConfig> { return this.request("/api/v1/models-config"); }

  async writeModelProvider(providerId: string, definition: ModelProviderConfig | null): Promise<void> {
    await this.request(`/api/v1/model-providers/${encodeURIComponent(providerId)}/config`, definition
      ? { method: "PUT", body: JSON.stringify(definition) } : { method: "DELETE" });
  }

  async setProviderAPIKey(providerId: string, key: string): Promise<void> {
    await this.request(`/api/v1/auth/api-key/${encodeURIComponent(providerId)}`, { method: "POST", body: JSON.stringify({ apiKey: key }) });
  }

  async deleteProviderCredential(providerId: string, credentialType: string): Promise<void> {
    await this.request(credentialType === "oauth" ? `/api/v1/auth/logout/${encodeURIComponent(providerId)}` : `/api/v1/auth/api-key/${encodeURIComponent(providerId)}`,
      { method: credentialType === "oauth" ? "POST" : "DELETE" });
  }

  lookupModelPresets(request: ModelPresetRequest): Promise<DiscoveredModel[]> {
    return this.request("/api/v1/models-config/presets", { method: "POST", body: JSON.stringify(request) });
  }

  discoverModels(providerId: string, definition: ModelProviderConfig): Promise<ModelDiscovery> {
    return this.request("/api/v1/models-config/discover", { method: "POST", body: JSON.stringify({ providerName: providerId, provider: definition }) });
  }

  queryModelCatalog(query: string, providerHint = "", baseUrl = "", limit = 40): Promise<ModelCatalogResult> {
    const params = new URLSearchParams({ q: query, limit: String(limit) });
    if (providerHint) params.set("provider", providerHint);
    if (baseUrl) params.set("baseUrl", baseUrl);
    return this.request(`/api/v1/models-config/catalog?${params.toString()}`);
  }

  testModel(providerId: string, provider: Record<string, unknown>, model: Record<string, unknown>): Promise<ModelProbeResult> {
    return this.request("/api/v1/models-config/test", {
      method: "POST",
      body: JSON.stringify({ providerName: providerId, provider, model }),
    });
  }

  beginProviderOAuth(providerId: string): Promise<OAuthLoginBegin> {
    return this.request(`/api/v1/auth/oauth/${encodeURIComponent(providerId)}/begin`, {
      method: "POST",
      body: "{}",
    });
  }

  waitProviderOAuth(providerId: string, token: string): Promise<OAuthLoginWaitResult> {
    return this.request(`/api/v1/auth/oauth/${encodeURIComponent(providerId)}/wait`, {
      method: "POST",
      body: JSON.stringify({ token }),
    });
  }

  async submitProviderOAuth(providerId: string, token: string, code: string): Promise<void> {
    await this.request(`/api/v1/auth/oauth/${encodeURIComponent(providerId)}/submit`, {
      method: "POST",
      body: JSON.stringify({ token, code }),
    });
  }

  async cancelProviderOAuth(providerId: string, token: string): Promise<void> {
    await this.request(`/api/v1/auth/oauth/${encodeURIComponent(providerId)}/cancel`, {
      method: "POST",
      body: JSON.stringify({ token }),
    });
  }

  browseDirectories(path = "", environmentId?: string): Promise<DirectoryView> {
    const query = new URLSearchParams();
    if (path) query.set("path", path);
    appendEnvParam(query, environmentId);
    const suffix = query.toString();
    return this.request(`/api/v1/system/cwd/browse${suffix ? `?${suffix}` : ""}`);
  }

  listFiles(path: string, environmentId?: string): Promise<FileList> {
    return this.request(buildFileAPIPath(path, { type: "list" }, environmentId));
  }

  async previewFile(path: string, environmentId?: string): Promise<FilePreview> {
    if (this.transport.mediaMode === "embedded") {
      return this.request(this.filePath(path, "embedded-preview", environmentId));
    }
    const metadata = await this.request<{
      size: number;
      language: string;
      mime: string;
      previewKind?: "pdf" | "docx" | null;
    }>(this.filePath(path, "meta", environmentId));
    const base = {
      ...(isRemoteEnvironment(environmentId) ? { environmentId: normalizeEnvironmentId(environmentId) } : {}),
      path,
      name: fileName(path),
      mimeType: metadata.mime,
      language: metadata.language,
      size: metadata.size,
    };

    if (metadata.previewKind === "docx") {
      return {
        ...base,
        kind: "docx",
        content: await this.requestText(this.filePath(path, "preview", environmentId)),
      };
    }
    if (metadata.previewKind === "pdf") {
      return { ...base, kind: "pdf", sourceUrl: this.fileURL(path, "read", environmentId) };
    }
    if (metadata.mime.startsWith("image/")) {
      return { ...base, kind: "image", sourceUrl: this.fileURL(path, "read", environmentId) };
    }
    if (metadata.mime.startsWith("audio/")) {
      return { ...base, kind: "audio", sourceUrl: this.fileURL(path, "read", environmentId) };
    }

    const data = await this.request<{ content: string; language: string; size: number }>(
      this.filePath(path, "read", environmentId),
    );
    return {
      ...base,
      kind: "text",
      content: data.content,
      language: data.language,
      size: data.size,
    };
  }

  async deleteFile(path: string, environmentId?: string): Promise<void> {
    await this.request<{ ok: boolean }>(buildFileAPIPath(path, {}, environmentId), {
      method: "DELETE",
    });
  }

  downloadFile(path: string, environmentId?: string): Promise<void> {
    return this.transport.download(
      this.endpoint,
      this.filePath(path, "download", environmentId),
      this.token,
      fileName(path),
    );
  }

  inspectUploadTargets(directory: string, fileNames: string[], environmentId?: string): Promise<UploadTargetInspection> {
    return this.request(buildFileAPIPath(directory, { type: "upload-check" }, environmentId), {
      method: "POST",
      body: JSON.stringify({ fileNames }),
    });
  }

  async uploadFiles(
    directory: string,
    files: File[],
    strategy: UploadConflictStrategy,
    environmentId?: string,
  ): Promise<UploadResult> {
    validateUploadFiles(files);
    const response = await this.transport.upload(
      this.endpoint,
      buildFileAPIPath(directory, { type: "upload", conflict: strategy }, environmentId),
      this.token,
      files,
    );
    let body: (Partial<UploadResult> & ErrorBody) | null = null;
    if (response.body.trim()) {
      try {
        body = JSON.parse(response.body) as Partial<UploadResult> & ErrorBody;
      } catch {
        if (response.status >= 200 && response.status < 300) {
          throw new Error("远程返回了无效 JSON");
        }
      }
    }
    if (response.status === 409 && body?.conflicts?.length) {
      return normalizedUploadResult(body);
    }
    if (response.status < 200 || response.status >= 300) {
      throw new ApplicationRequestError(
        body?.error || `HTTP ${response.status}`,
        response.status,
        body?.retryAfterMs ?? response.retryAfterMs ?? 0,
      );
    }
    if (body === null) throw new Error("远程返回了无效 JSON");
    return normalizedUploadResult(body);
  }

  async addProject(path: string, environmentId?: string): Promise<ProjectInfo> {
    const body = isRemoteEnvironment(environmentId)
      ? { path, environmentId: normalizeEnvironmentId(environmentId) }
      : { path };
    const response = await this.request<{ project: ProjectInfo }>("/api/v1/projects", {
      method: "POST",
      body: JSON.stringify(body),
    });
    return response.project;
  }

  async removeProject(path: string, environmentId?: string): Promise<void> {
    const body = isRemoteEnvironment(environmentId)
      ? { path, environmentId: normalizeEnvironmentId(environmentId) }
      : { path };
    await this.request("/api/v1/projects", {
      method: "DELETE",
      body: JSON.stringify(body),
    });
  }

  async renameSession(sessionId: string, name: string): Promise<void> {
    await this.request(`/api/v1/sessions/${encodeURIComponent(sessionId)}`, {
      method: "PATCH",
      body: JSON.stringify({ name }),
    });
  }

  async deleteSession(sessionId: string): Promise<void> {
    await this.request(`/api/v1/sessions/${encodeURIComponent(sessionId)}`, {
      method: "DELETE",
    });
  }

  async dispatch<T>(sessionId: string, command: Record<string, unknown> | SwitchEnvironmentCommand): Promise<T> {
    const response = await this.request<{ data: T }>(
      `/api/v1/sessions/${encodeURIComponent(sessionId)}/commands`,
      {
        method: "POST",
        body: JSON.stringify(command),
      },
    );
    return response.data;
  }

  subscribe(after: number | string, observer: EventObserver, sessionIds?: string[]): EventSubscription {
    return this.transport.subscribe(this.endpoint, this.token, after, observer, sessionIds);
  }

  close(): void {
    this.transport.close();
  }

  private filePath(
    path: string,
    type: "read" | "meta" | "preview" | "embedded-preview" | "download",
    environmentId?: string,
  ): string {
    return buildFileAPIPath(path, { type }, environmentId);
  }

  private fileURL(path: string, type: "read", environmentId?: string): string {
    const url = new URL(`${this.endpoint}${this.filePath(path, type, environmentId)}`);
    if (this.token) url.searchParams.set("token", this.token);
    return url.toString();
  }

  private async requestVoid(path: string, init: RemoteRequestInit = {}): Promise<void> {
    const response = await this.transport.request(this.endpoint, path, this.token, init);
    if (response.status >= 200 && response.status < 300) return;
    let body: ErrorBody | null = null;
    if (response.body.trim()) {
      try {
        body = JSON.parse(response.body) as ErrorBody;
      } catch {
        // Non-JSON error body falls back to HTTP status.
      }
    }
    throw new ApplicationRequestError(
      body?.error || `HTTP ${response.status}`,
      response.status,
      body?.retryAfterMs ?? response.retryAfterMs ?? 0,
    );
  }

  private async requestText(path: string): Promise<string> {
    const response = await this.transport.request(this.endpoint, path, this.token);
    if (response.status < 200 || response.status >= 300) {
      let message = `HTTP ${response.status}`;
      try {
        const body = JSON.parse(response.body) as ErrorBody;
        if (body.error) message = body.error;
      } catch {
        // A non-JSON error body still retains the status as its useful message.
      }
      throw new ApplicationRequestError(message, response.status, response.retryAfterMs ?? 0);
    }
    return response.body;
  }

  private async request<T>(
    path: string,
    init: RemoteRequestInit = {},
  ): Promise<T> {
    const response = await this.transport.request(
      this.endpoint,
      path,
      this.token,
      init,
    );
    let body: (T & ErrorBody) | null = null;
    if (response.body.trim()) {
      try {
        body = JSON.parse(response.body) as T & ErrorBody;
      } catch {
        if (response.status >= 200 && response.status < 300) {
          throw new Error("远程返回了无效 JSON");
        }
      }
    }
    if (response.status < 200 || response.status >= 300) {
      throw new ApplicationRequestError(
        body?.error || `HTTP ${response.status}`,
        response.status,
        body?.retryAfterMs ?? response.retryAfterMs ?? 0,
      );
    }
    if (body === null) throw new Error("远程返回了无效 JSON");
    return body;
  }
}

export class BrowserRemoteTransport implements RemoteApplicationTransport {
  private readonly sources = new Set<EventSource>();
  private readonly requests = new Set<AbortController>();

  async download(endpoint: string, path: string, token: string, name: string): Promise<void> {
    const controller = new AbortController();
    this.requests.add(controller);
    try {
      const headers = new Headers();
      if (token) headers.set("Authorization", `Bearer ${token}`);
      const response = await fetch(`${endpoint}${path}`, {
        headers, credentials: "include", cache: "no-store", signal: controller.signal,
      });
      if (!response.ok) {
        const body = await response.json().catch(() => null) as ErrorBody | null;
        throw new ApplicationRequestError(body?.error || `HTTP ${response.status}`, response.status);
      }
      await this.saveDownload(response, name);
    } finally {
      this.requests.delete(controller);
    }
  }

  protected async saveDownload(response: Response, name: string): Promise<void> {
    const url = URL.createObjectURL(await response.blob());
    const link = document.createElement("a");
    link.href = url;
    link.download = name;
    document.body.append(link);
    link.click();
    link.remove();
    // Leave time for the browser's download process to acquire the blob.
    window.setTimeout(() => URL.revokeObjectURL(url), 60_000);
  }

  async request(
    endpoint: string,
    path: string,
    token: string,
    init: RemoteRequestInit = {},
  ): Promise<RemoteTransportResponse> {
    if (init.signal?.aborted) {
      throw new DOMException("The operation was aborted.", "AbortError");
    }
    const controller = new AbortController();
    const onAbort = () => controller.abort();
    init.signal?.addEventListener("abort", onAbort, { once: true });
    this.requests.add(controller);
    const headers = new Headers({ Accept: "application/json" });
    if (init.body !== undefined) headers.set("Content-Type", "application/json");
    if (token) headers.set("Authorization", `Bearer ${token}`);
    try {
      const response = await fetch(new URL(`${endpoint}${path}`), {
        method: init.method ?? "GET",
        body: init.body,
        headers,
        cache: "no-store",
        credentials: "include",
        signal: controller.signal,
      });
      const retryAfterSeconds = Number.parseInt(response.headers.get("Retry-After") ?? "", 10);
      return {
        status: response.status,
        body: await response.text(),
        retryAfterMs: Number.isFinite(retryAfterSeconds) ? retryAfterSeconds * 1000 : undefined,
      };
    } finally {
      init.signal?.removeEventListener("abort", onAbort);
      this.requests.delete(controller);
    }
  }

  async upload(
    endpoint: string,
    path: string,
    token: string,
    files: File[],
  ): Promise<RemoteTransportResponse> {
    const controller = new AbortController();
    this.requests.add(controller);
    const form = new FormData();
    for (const file of files) form.append("files", file, file.name);
    const headers = new Headers({ Accept: "application/json" });
    if (token) headers.set("Authorization", `Bearer ${token}`);
    try {
      const response = await fetch(new URL(`${endpoint}${path}`), {
        method: "POST",
        body: form,
        headers,
        cache: "no-store",
        credentials: "include",
        signal: controller.signal,
      });
      const retryAfterSeconds = Number.parseInt(response.headers.get("Retry-After") ?? "", 10);
      return {
        status: response.status,
        body: await response.text(),
        retryAfterMs: Number.isFinite(retryAfterSeconds) ? retryAfterSeconds * 1000 : undefined,
      };
    } finally {
      this.requests.delete(controller);
    }
  }

  subscribe(
    endpoint: string,
    token: string,
    after: number | string,
    observer: EventObserver,
    sessionIds?: string[],
  ): EventSubscription {
    let closed = false;
    let source: EventSource | null = null;
    let resolveReady: () => void = () => undefined;
    let rejectReady: (error: unknown) => void = () => undefined;
    const ready = new Promise<void>((resolve, reject) => {
      resolveReady = resolve;
      rejectReady = reject;
    });

    try {
      const url = new URL(`${endpoint}/api/v1/events`);
      if (typeof after === "string") {
        url.searchParams.set("cursor", after);
        if (sessionIds) url.searchParams.set("sessions", JSON.stringify(sessionIds));
      } else {
        if (sessionIds) throw new Error("详情订阅需要包含流代次的游标");
        url.searchParams.set("after", String(after));
      }
      if (token) url.searchParams.set("token", token);
      source = new EventSource(url, { withCredentials: true });
      this.sources.add(source);
      source.onopen = () => resolveReady();
      source.onmessage = (message) => {
        if (closed) return;
        applyEventData(message.data, observer, resolveReady);
      };
      source.onerror = () => {
        if (!closed && source?.readyState === EventSource.CLOSED) {
          rejectReady(new Error("远程事件连接失败"));
        }
      };
    } catch (error) {
      rejectReady(error);
    }

    return {
      ready,
      close: () => {
        if (closed) return;
        closed = true;
        if (source) {
          this.sources.delete(source);
          source.close();
        }
      },
    };
  }

  close(): void {
    for (const controller of this.requests) controller.abort();
    this.requests.clear();
    for (const source of this.sources) source.close();
    this.sources.clear();
  }
}

export function applyEventData(
  data: string,
  observer: EventObserver,
  onConnected: () => void = () => undefined,
): void {
  let value: unknown;
  try {
    value = JSON.parse(data);
  } catch {
    observer.onReset(0, "事件数据无法解析，正在恢复同步");
    return;
  }
  if (!value || typeof value !== "object") { observer.onReset(0, "事件格式无效，正在恢复同步"); return; }
  const object = value as Record<string, unknown>;
  if (object.type === "connected") {
    if (typeof object.cursor === "string") observer.onConnected?.(object.cursor);
    onConnected();
    return;
  }
  if (object.type === "reset_required") {
    observer.onReset(
      typeof object.revision === "number" ? object.revision : 0,
      "远程事件游标已过期",
      typeof object.cursor === "string" ? object.cursor : undefined,
    );
    return;
  }
  if (
    typeof object.sequence === "number"
    && typeof object.sessionId === "string"
    && object.event
    && typeof object.event === "object"
  ) {
    observer.onEvent(object as unknown as ApplicationEventEnvelope);
  }
}

export class HTTPApplicationClient extends RemoteApplicationClient {
  constructor(endpoint: string, token = "") {
    super(endpoint, new BrowserRemoteTransport(), token);
  }
}
