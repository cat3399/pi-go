export type ClientKind = "local" | "remote";

export type EnvironmentDriverKind = "local" | "ssh" | "docker" | "worker";
export type EnvironmentStatus = "online" | "ready" | "offline" | "connecting" | "error";

export interface EnvironmentSSHConfig {
  host: string;
  port?: number;
  user?: string;
  identityFile?: string;
  password?: string;
  hasPassword?: boolean;
  knownHosts?: string;
  insecureIgnoreHostKey?: boolean;
  useSshConfig?: boolean;
}

export interface EnvironmentDockerConfig {
  container: string;
  host?: string;
  user?: string;
  binary?: string;
}

export interface EnvironmentWorkerConfig {
  hasToken?: boolean;
  allowedRoots?: string[];
}

export interface EnvironmentConfig {
  id: string;
  name?: string;
  description?: string;
  driver: EnvironmentDriverKind;
  defaultCwd?: string;
  shellPath?: string;
  commandPrefix?: string;
  env?: Record<string, string>;
  ssh?: EnvironmentSSHConfig;
  docker?: EnvironmentDockerConfig;
  worker?: EnvironmentWorkerConfig;
}

export interface EnvironmentCapabilities {
  exec: boolean;
  fileIo: boolean;
  pty: boolean;
  search: boolean;
}

export interface EnvironmentInfo {
  id: string;
  name: string;
  description?: string;
  driver: EnvironmentDriverKind;
  os?: string;
  arch?: string;
  pathStyle?: "posix" | "windows";
  defaultCwd?: string;
  homeDir?: string;
  status: EnvironmentStatus;
  lastError?: string;
  capabilities?: EnvironmentCapabilities;
  config: EnvironmentConfig;
}

export interface WorkerPairingResult {
  token: string;
  environment: EnvironmentInfo;
}

export interface ForkSessionToRequest {
  leafId?: string;
  environmentId: string;
  cwd: string;
}

export type SwitchEnvironmentCommand = {
  type: "switch_environment";
  environmentId: string;
  cwd?: string;
};

export interface SwitchEnvironmentResult {
  state: string;
  environmentId: string;
  cwd: string;
  error?: string;
}

export interface ProjectTrustStatus {
  requiresTrust: boolean;
  trusted: boolean;
}

export interface SkillSourceInfo {
  source: string;
  scope: string;
}

export interface SkillInstallInfo {
  package: string;
  scope: "global" | "project";
  source: string;
  sourceType?: string;
  skillsShUrl?: string;
  skillPath?: string;
  ref?: string;
  versionHash?: string;
  canCheckForUpdates: boolean;
}

export interface SkillInfo {
  name: string;
  description: string;
  filePath: string;
  baseDir: string;
  disableModelInvocation: boolean;
  editable?: boolean;
  removable?: boolean;
  sourceInfo: SkillSourceInfo;
  install?: SkillInstallInfo;
}

export interface ResourceCollision {
  resourceType: string;
  name: string;
  winnerPath: string;
  loserPath: string;
  winnerSource: string;
  loserSource: string;
}

export interface ResourceDiagnostic {
  type: string;
  message: string;
  path?: string;
  collision?: ResourceCollision;
}

export interface SkillsView {
  skills: SkillInfo[];
  diagnostics: ResourceDiagnostic[];
  projectResourcesLoaded: boolean;
}

export interface SkillSearchResult {
  package: string;
  installs: string;
  url?: string;
}

export type SkillUpdateState = "up-to-date" | "update-available" | "unsupported" | "error";

export interface SkillUpdateResult {
  package: string;
  scope: "global" | "project";
  state: SkillUpdateState;
  currentVersion?: string;
  latestVersion?: string;
  message?: string;
}

export interface CustomSkillSaveRequest {
  scope: "global" | "project";
  environmentId?: string;
  cwd?: string;
  name: string;
  description: string;
  disableModelInvocation?: boolean;
  body: string;
}

export interface InstructionResourceInfo {
  filePath: string;
  scope: string;
  source: string;
  bytes: number;
}

export interface PromptTemplateInfo {
  name: string;
  description?: string;
  argumentHint?: string;
  filePath: string;
  scope: string;
  source: string;
  editable: boolean;
}

export interface SystemPromptFileInfo {
  kind: "system" | "append";
  scope: string;
  filePath: string;
  exists: boolean;
  active: boolean;
  bytes: number;
}

export interface PromptResourcesView {
  projectResourcesLoaded: boolean;
  systemReplaced: boolean;
  appendCount: number;
  systemFiles: SystemPromptFileInfo[];
  instructions: InstructionResourceInfo[];
  templates: PromptTemplateInfo[];
  diagnostics: ResourceDiagnostic[];
}

export interface PromptTemplateSaveRequest {
  scope: "global" | "project";
  environmentId?: string;
  cwd?: string;
  name: string;
  description?: string;
  argumentHint?: string;
  content: string;
}

export type RuntimeSettingsScope = "global" | "project";

export interface RuntimeSettingsView {
  defaultProvider?: string;
  defaultModel?: string;
  defaultThinkingLevel?: string;
  theme?: string;
  transport?: "auto" | "sse" | "websocket" | "websocket-cached" | "";
  steeringMode?: "all" | "one-at-a-time" | "";
  followUpMode?: "all" | "one-at-a-time" | "";
  shellPath?: string;
  shellCommandPrefix?: string;
  enabledModels?: string[];
  skills?: string[];
  prompts?: string[];
  images?: {
    autoResize?: boolean;
    blockImages?: boolean;
  };
  thinkingBudgets?: {
    minimal?: number;
    low?: number;
    medium?: number;
    high?: number;
  };
  compaction?: {
    enabled?: boolean;
    reminderAtTokens?: number;
    handoffAtTokens?: number;
    reserveTokens?: number;
    keepRecentTokens?: number;
  };
  branchSummary?: {
    reserveTokens?: number;
    skipPrompt?: boolean;
  };
  retry?: {
    enabled?: boolean;
    maxRetries?: number;
    baseDelayMs?: number;
    provider?: {
      timeoutMs?: number;
      maxRetries?: number;
      maxRetryDelayMs?: number;
    };
  };
  httpIdleTimeoutMs?: number;
  websocketConnectTimeoutMs?: number;
}

export interface RuntimeSettingsSnapshot {
  global: RuntimeSettingsView;
  project: RuntimeSettingsView;
  effective: RuntimeSettingsView;
  projectTrusted: boolean;
  requiresTrust: boolean;
  globalError?: string;
  projectError?: string;
  modelSourceError?: string;
}

export interface ToolInfoView {
  name: string;
  description: string;
  active: boolean;
}

export interface TerminalInfo {
  id: string;
  environmentId?: string;
  title: string;
  cwd: string;
  shell?: string;
  state: "running" | "exited";
  exitCode?: number;
  error?: string;
  logPath: string;
}

export interface WorktreeInfo {
  path: string;
  branch: string | null;
  isMain: boolean;
}

export interface WorktreeList {
  projectRoot: string;
  isGit: boolean;
  isTopLevel: boolean;
  worktrees: WorktreeInfo[];
}

export interface WorktreeCreated {
  path: string;
  branch: string;
}

export interface FileIndexEntry {
  path: string;
  isDir: boolean;
}

export interface FileIndexResult {
  files?: string[];
  truncated?: boolean;
  matches?: FileIndexEntry[];
}

export type GitFileStatusKind = "modified" | "added" | "deleted" | "renamed" | "untracked" | "conflict";

export interface GitFileStatus {
  filePath: string;
  status: GitFileStatusKind;
  code: string;
  indexStatus: string;
  worktreeStatus: string;
}

export interface GitStatus {
  isGitRepository: boolean;
  repositoryRoot: string | null;
  files: GitFileStatus[];
  additions: number;
  deletions: number;
}

export interface GitFileDiff {
  supported: boolean;
  status?: GitFileStatusKind;
  patch?: string;
}

export interface SelectedModel {
  provider: string;
  modelId: string;
}

export interface BackendSettings {
  enabled: boolean;
  defaultModel?: string;
  executable?: string;
  arguments?: string[];
}

export interface BackendCapabilities {
  loadSession: boolean;
  image: boolean;
  embeddedContext: boolean;
  close: boolean;
  delete: boolean;
  fork: boolean;
  list: boolean;
  resume: boolean;
  systemPrompt: boolean;
  steer: boolean;
}

export interface BackendInfo {
  loginStatus?: "used" | "authenticated" | "required" | "";
  id: string;
  name: string;
  path: string;
  loginCommand: string;
  remoteDelete?: boolean;
  settings: BackendSettings;
}

export interface BackendModel {
  id: string;
  name: string;
  levels: string[] | null;
}

export type TranslationMode = "machine" | "llm";
export type TranslationMachineProvider = "google" | "deepl" | "microsoft" | "custom";
export type TranslationCustomFormat = "deeplx" | "deepl" | "libretranslate";

export interface TranslationLanguageOption {
  code: string;
  label: string;
}

export interface TranslationMachineConfigView {
  hasApiKey: boolean;
  apiKeyHint?: string;
  endpoint?: string;
  region?: string;
  format?: TranslationCustomFormat | "";
}

export interface TranslationSettingsView {
  enabled: boolean;
  configured: boolean;
  fingerprint: string;
  targetLang: string;
  mode: TranslationMode;
  machine: { provider: TranslationMachineProvider };
  llm: {
    provider?: string;
    modelId?: string;
    customPrompt?: string;
  };
  providers: Record<TranslationMachineProvider, TranslationMachineConfigView>;
  languages: TranslationLanguageOption[];
}

export interface TranslationMachineConfigUpdate {
  apiKey?: string;
  clearApiKey?: boolean;
  endpoint?: string;
  region?: string;
  format?: TranslationCustomFormat;
}

export interface TranslationSettingsUpdate {
  enabled: boolean;
  targetLang: string;
  mode: TranslationMode;
  machine: { provider: TranslationMachineProvider };
  llm: {
    provider?: string;
    modelId?: string;
    customPrompt?: string;
  };
  providers: Partial<Record<TranslationMachineProvider, TranslationMachineConfigUpdate>>;
}

export interface TranslationTranslateRequest {
  text: string;
  skipSameLanguage?: boolean;
}

export interface TranslationTranslateResult {
  text: string;
  cached?: boolean;
  skipped?: boolean;
  mode: TranslationMode;
  provider: string;
  modelId?: string;
  latencyMs?: number;
}

export interface TranslationTestResult {
  sample: string;
  text: string;
  mode: TranslationMode;
  provider: string;
  modelId?: string;
  latencyMs: number;
}

export interface BackendProbe {
  loginStatus?: "used" | "authenticated" | "required" | "";
  version: string;
  loadSession: boolean;
  capabilities?: BackendCapabilities;
  models: BackendModel[];
  modelError: string;
  logins: { id: string; name: string }[];
}

export interface SessionInfo {
  backend?: string;
  environmentId?: string;
  path: string;
  id: string;
  cwd: string;
  name?: string;
  created: string;
  modified: string;
  messageCount: number;
  firstMessage: string;
  parentSessionId?: string;
  projectRoot: string;
  lastAssistantMessageId?: string;
}

export interface ProjectInfo {
  environmentId?: string;
  path: string;
  modified: string;
  sessionCount: number;
}

export interface ApplicationSnapshot {
  revision: number;
	cursor: string;
  agentDir: string;
  defaultCwd: string;
  environments?: EnvironmentInfo[];
  projects: ProjectInfo[];
  sessions: SessionInfo[];
  runningSessionIds: string[];
}

export interface ModelListItem {
  id: string;
  name: string;
  provider: string;
  providerName?: string;
  contextWindow?: number;
  maxTokens?: number;
  reasoning?: boolean;
  imageInput?: boolean;
  defaultThinkingLevel?: string;
}

export interface ModelsView {
  models: Record<string, string>;
  modelList: ModelListItem[];
  defaultModel: SelectedModel | null;
  thinkingLevels: Record<string, string[]>;
  thinkingLevelMaps: Record<string, Record<string, string | null>>;
  thinkingLevelPins: Record<string, string>;
  modelError?: string;
  modelScopeWarnings?: string[];
}

export interface DirectoryEntry {
  name: string;
  path: string;
}

export interface DirectoryView {
  path: string;
  parentPath: string | null;
  directories: DirectoryEntry[];
  drives?: DirectoryEntry[];
}

export interface FileEntry {
  name: string;
  isDir: boolean;
  size: number;
  modified: string;
}

export interface FileList {
  path: string;
  entries: FileEntry[];
}

export type FilePreviewKind = "text" | "image" | "audio" | "pdf" | "docx";

export interface FilePreview {
  environmentId?: string;
  path: string;
  name: string;
  kind: FilePreviewKind;
  mimeType: string;
  language: string;
  size: number;
  content?: string;
  sourceUrl?: string;
}

export type UploadConflictStrategy = "error" | "overwrite" | "skip";

export interface UploadTargetInspection {
  conflicts: string[];
  nonReplaceable: string[];
}

export interface UploadFileError {
  name: string;
  error: string;
}

export interface UploadResult {
  uploaded: string[];
  skipped: string[];
  errors: UploadFileError[];
  conflicts?: string[];
  nonReplaceable?: string[];
}

export interface QueuedMessages {
  steering: string[];
  followUp: string[];
}

export interface ContextUsage {
  percent: number | null;
  contextWindow: number;
  tokens: number | null;
}

export interface TokenCostInfo {
  input: number;
  output: number;
  cacheRead: number;
  cacheWrite: number;
  total: number;
}

export interface TokenUsageInfo {
  input: number;
  output: number;
  cacheRead: number;
  cacheWrite: number;
  totalTokens?: number;
  cost?: TokenCostInfo;
}

export interface SessionRuntimeState {
  statsRevision?: number;
  backend?: string;
  backendCapabilities?: BackendCapabilities;
  backendModels?: BackendModel[];
  sessionId?: string;
  environmentId?: string;
  activeEnvironmentId?: string;
  activeCwd?: string;
  activeEnvOffline?: boolean;
  activeEnvOfflineReason?: string;
  cwd?: string;
  thinkingLevel?: string;
  phase?: string;
  isStreaming?: boolean;
  isPromptRunning?: boolean;
  isBashRunning?: boolean;
  isCompacting?: boolean;
  retryAttempt?: number;
  retryWaiting?: boolean;
  queuedMessages?: QueuedMessages;
  contextUsage?: ContextUsage | null;
  model?: {
    id: string;
    name?: string;
    provider: string;
  };
  [key: string]: unknown;
}

export interface SessionContext {
  messages: AgentMessage[];
  entryIds: string[];
  thinkingLevel: string;
  model: SelectedModel | null;
}

export interface SessionTreeEntry {
  id: string;
  type: string;
  message?: AgentMessage;
  [key: string]: unknown;
}

export interface SessionTreeNode {
  entry: SessionTreeEntry;
  children: SessionTreeNode[];
  label?: string;
  compressedEntryIds?: string[];
}

export interface SessionView {
  revision: number;
  sessionId: string;
  environmentId?: string;
  activeEnvironmentId?: string;
  activeCwd?: string;
  activeEnvOffline?: boolean;
  activeEnvOfflineReason?: string;
  filePath: string;
  info: SessionInfo;
  leafId: string | null;
  tree: SessionTreeNode[];
  context: SessionContext;
  running: boolean;
  state?: SessionRuntimeState;
}

export interface SessionVersion {
  generation: string;
  log: number;
  view: number;
}

export interface AgentReadVersion {
  generation: string;
  state: number;
  configuration: number;
  queue: number;
}

export interface ReadResourceRequest {
  leafId?: string;
  at?: SessionVersion;
  cursor?: string;
  aroundId?: string;
  afterId?: string;
  direction?: "older" | "newer";
  limit?: number;
  maxBytes?: number;
  parentId?: string;
  tree?: boolean;
  entryType?: string;
  role?: string;
  search?: string;
  entryId?: string;
  generation?: string;
  blockIndex?: number;
  runId?: string;
  metadataOnly?: boolean;
}

export interface ResourceResponse<T> {
  token: string;
	cursor?: string;
  unchanged?: boolean;
  data?: T;
}

export interface ApplicationReadRequest {
  environmentId?: string;
  project?: string;
  search?: string;
  cursor?: string;
  limit?: number;
  sessionLimit?: number;
}

export interface ApplicationOverview {
  agentDir: string;
  defaultCwd: string;
  environments?: EnvironmentInfo[];
  projects: ProjectInfo[];
  sessionCount: number;
  runningSessionIds: string[];
  directory?: ProjectDirectoryPage;
}

export interface ProjectDirectoryPage {
  version: string;
  projects: { project: ProjectInfo; sessions: SessionDirectoryPage }[];
  start: number;
  total: number;
  next?: string;
}

export interface SessionDirectoryPage {
  version: string;
  sessions: SessionInfo[];
  total: number;
  start: number;
  next?: string;
}

export interface ApplicationResources {
  overview: ApplicationOverview;
  directory: SessionDirectoryPage;
  projects: ProjectDirectoryPage;
}

export interface EntryNode {
  id: string;
  parentId: string | null;
  type: string;
  role?: string;
  timestamp: string;
  preview: string;
  label?: string;
  hasChildren: boolean;
  rawBytes: number;
  contentToken?: string;
  branchDepth?: number;
  position?: number;
}

export interface HistoryItem {
  node: EntryNode;
  message?: AgentMessage;
  projection?: "answer";
}

export interface HistoryRun {
  id: string;
  header: EntryNode;
  result?: EntryNode;
  start: number;
  end: number;
  lastEntryId: string;
  lastActivity: string;
  processCount: number;
  resultHasProcess: boolean;
  stopReason?: string;
  anchors: EntryNode[];
}

export interface HistoryPage {
  sessionId: string;
  version: SessionVersion;
  anchorId: string;
  items: HistoryItem[];
  start: number;
  end: number;
  total: number;
  connected: boolean;
  older?: string;
  newer?: string;
  run?: HistoryRun;
}

export interface RunsPage extends HistoryPage { runs: HistoryRun[] }

export interface NodesPage {
  connected: boolean;
  sessionId: string;
  version: SessionVersion;
  items: EntryNode[];
  next?: string;
}

export interface SessionMetadata {
  sessionId: string;
  environmentId?: string;
  activeEnvironmentId?: string;
  activeCwd?: string;
  activeEnvOffline?: boolean;
  activeEnvOfflineReason?: string;
  version: SessionVersion;
  info: SessionInfo;
  filePath: string;
  leafId: string | null;
  latestUsage?: AssistantUsageSnapshot | null;
}

export interface AssistantUsageSnapshot {
  entryId: string;
  timestamp: number;
  provider: string;
  api: string;
  model: string;
  usage: TokenUsageInfo;
}

export interface ReadMessage {
  id: string;
  message: AgentMessage;
}

export interface LiveSnapshot {
  sessionId: string;
  active: boolean;
  version?: AgentReadVersion;
  activityVersion?: ResourceRevision;
  bashVersion?: ResourceRevision;
  history?: SessionVersion & { leafId: string | null };
  latestUsage?: AssistantUsageSnapshot | null;
  state?: SessionRuntimeState;
  streaming?: ReadMessage | null;
  pending?: ReadMessage[];
  toolsRunning?: { toolCallId: string; toolName: string; args: unknown; partialResult?: Record<string, unknown> }[];
  runId?: number;
  turn?: number;
  errorMessage?: string;
}

export interface ResourceRevision {
  generation: string;
  revision: number;
}

export interface SessionResources {
  "tool-output": { text: string };
  runs: RunsPage;
  history: HistoryPage;
  nodes: NodesPage;
  metadata: SessionMetadata;
  live: LiveSnapshot;
  entry: { sessionId: string; generation: string; entryId: string; contentToken: string; message: AgentMessage | null };
  image: { sessionId: string; generation: string; entryId: string; mimeType: string; data: string };
}

export interface CreateSessionRequest {
  backend?: string;
  environmentId?: string;
  cwd: string;
  provider?: string;
  modelId?: string;
  toolNames?: string[];
  thinkingLevel?: string;
}

export interface CreateSessionResult {
  sessionId: string;
  environmentId?: string;
  revision: number;
  model: SelectedModel | null;
  thinkingLevel: string;
}

export interface ImageAttachment {
  data: string;
  mimeType: string;
  previewUrl: string;
}

export interface ApplicationEvent {
  type: string;
  [key: string]: unknown;
}

export interface ApplicationEventEnvelope {
  sequence: number;
  cursor?: string;
  sessionId: string;
  event: ApplicationEvent;
}

export interface AuthState {
  authRequired: boolean;
  authenticated: boolean;
  expiresAtMs?: number | null;
}

export type SlashCommandSource = "extension" | "prompt" | "skill";

export interface SlashCommandInfo {
  name: string;
  description?: string;
  argumentHint?: string;
  source: SlashCommandSource;
  sourceInfo?: {
    path: string;
    source: string;
    scope: "user" | "project" | "temporary";
    origin: "package" | "top-level";
    baseDir?: string;
  };
}

export interface SessionStatsInfo {
  sessionFile?: string;
  sessionId: string;
  sessionName?: string;
  userMessages: number;
  assistantMessages: number;
  toolCalls: number;
  toolResults: number;
  totalMessages: number;
  tokens: {
    input: number;
    output: number;
    cacheRead: number;
    cacheWrite: number;
    total: number;
  };
  cost: number | null;
  costCurrency?: string;
  usageCoverage?: { reported: number; turns: number };
  latestRequest?: {
    usage: TokenUsageInfo | null;
    generationSeconds: number | null;
    tokensPerSecond: number | null;
  } | null;
  latestTurn?: {
    usage: TokenUsageInfo | null;
    tokensPerSecond: number | null;
    averageTokensPerSecond: number | null;
    requests?: { output: number; generationSeconds: number; tokensPerSecond: number | null; usage?: TokenUsageInfo | null }[];
  };
  contextUsage?: ContextUsage;
}

export interface EventObserver {
  onEvent(envelope: ApplicationEventEnvelope): void;
  onReset(revision: number, reason?: string, cursor?: string): void;
  onConnected?(cursor: string): void;
}

export interface EventSubscription {
  ready: Promise<void>;
  close(): void;
}

export interface ApplicationClient {
  readonly kind: ClientKind;
  readonly endpoint: string;
  authStatus(): Promise<AuthState>;
  login(password: string): Promise<void>;
  snapshot(): Promise<ApplicationSnapshot>;
  readApplicationResource<K extends keyof ApplicationResources>(kind: K, query?: ApplicationReadRequest, known?: string): Promise<ResourceResponse<ApplicationResources[K]>>;
  sessionView(sessionId: string, leafId?: string): Promise<SessionView>;
  readResource<K extends keyof SessionResources>(sessionId: string, kind: K, query?: ReadResourceRequest, known?: string): Promise<ResourceResponse<SessionResources[K]>>;
  createSession(input: CreateSessionRequest): Promise<CreateSessionResult>;
  backends?(): Promise<BackendInfo[]>;
  saveBackend?(id: string, settings: BackendSettings): Promise<void>;
  probeBackend?(id: string, login?: string): Promise<BackendProbe>;
  translationSettings?(): Promise<TranslationSettingsView>;
  saveTranslationSettings?(settings: TranslationSettingsUpdate): Promise<TranslationSettingsView>;
  translateThinking?(request: TranslationTranslateRequest, signal?: AbortSignal): Promise<TranslationTranslateResult>;
  testTranslation?(settings: TranslationSettingsUpdate, sample?: string): Promise<TranslationTestResult>;
  models(cwd: string, environmentId?: string): Promise<ModelsView>;
  runtimeSettings?(cwd: string, environmentId?: string): Promise<RuntimeSettingsSnapshot>;
  saveRuntimeSettings?(scope: RuntimeSettingsScope, settings: RuntimeSettingsView, cwd?: string, environmentId?: string): Promise<RuntimeSettingsSnapshot>;
  syncBuiltinModels(): Promise<ModelSyncResult>;
  modelProviders(cwd: string): Promise<ModelProviderInfo[]>;
  providerModels(cwd: string, providerId: string): Promise<ProviderModelInfo[]>;
  setBuiltinProviderEnabled(providerId: string, enabled: boolean, only?: boolean): Promise<void>;
  setProviderEnabled?(providerId: string, enabled: boolean, only?: boolean): Promise<void>;
  setProviderModelEnabled?(providerId: string, modelId: string, enabled: boolean): Promise<void>;
  setProviderEnabledModels?(providerId: string, modelIds: string[]): Promise<void>;
  patchBuiltinProvider?(providerId: string, update: BuiltinProviderConfigUpdate): Promise<void>;
  writeModelOverride?(providerId: string, modelId: string, override: ModelDefinition | null): Promise<void>;
  readModelsConfig(): Promise<ModelsConfig>;
  writeModelProvider(providerId: string, definition: ModelProviderConfig | null): Promise<void>;
  setProviderAPIKey(providerId: string, key: string): Promise<void>;
  deleteProviderCredential(providerId: string, credentialType: string): Promise<void>;
  beginProviderOAuth?(providerId: string): Promise<OAuthLoginBegin>;
  waitProviderOAuth?(providerId: string, token: string): Promise<OAuthLoginWaitResult>;
  submitProviderOAuth?(providerId: string, token: string, code: string): Promise<void>;
  cancelProviderOAuth?(providerId: string, token: string): Promise<void>;
  lookupModelPresets(request: ModelPresetRequest): Promise<DiscoveredModel[]>;
  discoverModels(providerId: string, definition: ModelProviderConfig): Promise<ModelDiscovery>;
  queryModelCatalog?(query: string, providerHint?: string, baseUrl?: string, limit?: number): Promise<ModelCatalogResult>;
  testModel?(providerId: string, provider: Record<string, unknown>, model: Record<string, unknown>): Promise<ModelProbeResult>;
  readDraftText(key: string): Promise<DraftText>;
  writeDraftText(key: string, update: DraftTextUpdate): Promise<DraftTextWriteResult>;
  environments?(): Promise<EnvironmentInfo[]>;
  saveEnvironment?(config: EnvironmentConfig): Promise<EnvironmentInfo>;
  deleteEnvironment?(id: string): Promise<void>;
  testEnvironment?(id: string): Promise<EnvironmentInfo>;
  testEnvironmentConfig?(config: EnvironmentConfig): Promise<EnvironmentInfo>;
  rotateWorkerToken?(id: string): Promise<WorkerPairingResult>;
  createWorkerPairingToken?(config: EnvironmentConfig): Promise<WorkerPairingResult>;
  forkSessionTo?(sessionId: string, request: ForkSessionToRequest): Promise<CreateSessionResult>;
  projectTrust?(cwd: string, environmentId?: string): Promise<ProjectTrustStatus>;
  trustProject?(cwd: string, environmentId?: string): Promise<ProjectTrustStatus>;
  untrustProject?(cwd: string, environmentId?: string): Promise<ProjectTrustStatus>;
  skills?(cwd: string, environmentId?: string): Promise<SkillsView>;
  setSkillModelInvocation?(cwd: string, filePath: string, disabled: boolean, environmentId?: string): Promise<void>;
  searchSkills?(query: string, limit?: number): Promise<SkillSearchResult[]>;
  installSkill?(pkg: string, scope: "global" | "project", cwd?: string): Promise<SkillInfo>;
  checkSkillUpdates?(cwd: string, pkg?: string, scope?: "global" | "project"): Promise<SkillUpdateResult[]>;
  updateSkill?(cwd: string, pkg: string, scope: "global" | "project"): Promise<SkillInfo>;
  saveCustomSkill?(request: CustomSkillSaveRequest): Promise<SkillInfo>;
  uninstallSkill?(cwd: string, filePath: string, environmentId?: string): Promise<void>;
  promptResources?(cwd: string, environmentId?: string): Promise<PromptResourcesView>;
  readPromptResource?(cwd: string, filePath: string, environmentId?: string): Promise<string>;
  savePromptTemplate?(request: PromptTemplateSaveRequest): Promise<PromptTemplateInfo>;
  deletePromptTemplate?(cwd: string, filePath: string, environmentId?: string): Promise<void>;
  listWorktrees?(cwd: string, environmentId?: string): Promise<WorktreeList>;
  addWorktree?(cwd: string, branch: string, environmentId?: string): Promise<WorktreeCreated>;
  removeWorktree?(cwd: string, path: string, force?: boolean, environmentId?: string): Promise<void>;
  queryFileIndex?(root: string, query?: string, environmentId?: string): Promise<FileIndexResult>;
  gitStatus?(cwd: string, environmentId?: string): Promise<GitStatus>;
  gitDiff?(cwd: string, path: string, environmentId?: string): Promise<GitFileDiff>;
  browseDirectories(path?: string, environmentId?: string): Promise<DirectoryView>;
  listFiles(path: string, environmentId?: string): Promise<FileList>;
  previewFile(path: string, environmentId?: string): Promise<FilePreview>;
  downloadFile(path: string, environmentId?: string): Promise<void>;
  deleteFile(path: string, environmentId?: string): Promise<void>;
  inspectUploadTargets(directory: string, fileNames: string[], environmentId?: string): Promise<UploadTargetInspection>;
  uploadFiles(directory: string, files: File[], strategy: UploadConflictStrategy, environmentId?: string): Promise<UploadResult>;
  addProject(path: string, environmentId?: string): Promise<ProjectInfo>;
  removeProject(path: string, environmentId?: string): Promise<void>;
  renameSession(sessionId: string, name: string): Promise<void>;
  deleteSession(sessionId: string): Promise<void>;
  dispatch<T = unknown>(sessionId: string, command: Record<string, unknown> | SwitchEnvironmentCommand): Promise<T>;
  subscribe(after: number | string, observer: EventObserver, sessionIds?: string[]): EventSubscription;
  close(): void;
}

export interface ModelSyncResult {
  published: boolean;
  summary: string;
  fullOutputPath?: string;
}

export interface ModelCostRates {
  input?: number;
  output?: number;
  cacheRead?: number;
  cacheWrite?: number;
}

export interface BuiltinProviderConfigUpdate {
  baseUrl?: string;
  headers?: Record<string, string>;
  headersSet?: boolean;
  supportsWebsockets?: boolean;
  clearWebsockets?: boolean;
}

export interface OAuthLoginBegin {
  token: string;
  url: string;
  instructions: string;
}

export interface OAuthLoginWaitResult {
  status: "pending" | "success" | "error";
  error?: string;
}

export interface ModelProbeResult {
  ok: boolean;
  latencyMs?: number;
  status?: number;
  responseText?: string;
  error?: string;
}

export interface ModelCatalogEntry {
  key: string;
  providerId: string;
  providerName: string;
  providerBaseUrl?: string;
  id: string;
  name: string;
  reasoning?: boolean;
  input?: string[];
  contextWindow?: number;
  maxTokens?: number;
  cost: ModelCostRates;
}

export interface ModelCatalogPreset {
  name?: string;
  reasoning?: boolean;
  input?: string[];
  contextWindow?: number;
  maxTokens?: number;
  cost?: ModelCostRates;
}

export interface ModelCatalogResult {
  models: ModelCatalogEntry[];
  recommendation: {
    exactMatches: number;
    metadataMethod: string;
    matchedProviderId?: string;
    matchedProviderName?: string;
    preset: ModelCatalogPreset;
    price: {
      status: string;
      method?: string;
      reason?: string;
      cost?: ModelCostRates;
    };
  };
  source: string;
}

export interface ModelProviderInfo {
  id: string;
  name: string;
  configured: boolean;
  source?: string;
  credentialType?: string;
  modelCount: number;
  enabledModelCount?: number;
  supportsApiKey: boolean;
  supportsOAuth: boolean;
  oauthName?: string;
  builtin: boolean;
  enabled: boolean;
  baseUrl?: string;
  defaultBaseUrl?: string;
  headers?: Record<string, string>;
  supportsWebsockets?: boolean;
}

export interface ProviderModelInfo {
  id: string;
  name: string;
  api: string;
  contextWindow: number;
  maxTokens: number;
  reasoning: boolean;
  imageInput: boolean;
  enabled?: boolean;
  custom?: boolean;
  overridden?: boolean;
  defaultThinkingLevel?: string;
  thinkingLevelMap?: Record<string, string | null>;
  cost?: ModelCostRates;
}

export interface ModelDefinition {
  id: string;
  enabled?: boolean;
  name?: string;
  api?: string;
  baseUrl?: string;
  contextWindow?: number;
  maxTokens?: number;
  reasoning?: boolean;
  thinkingLevelMap?: Record<string, string | null>;
  defaultThinkingLevel?: string;
  input?: string[];
  cost?: ModelCostRates;
  headers?: Record<string, string>;
  compat?: Record<string, unknown>;
  [key: string]: unknown;
}

export interface ModelProviderConfig {
  name?: string;
  api?: string;
  baseUrl?: string;
  apiKey?: string;
  enabled?: boolean;
  enabledModels?: string[];
  headers?: Record<string, string>;
  authHeader?: boolean;
  compat?: Record<string, unknown>;
  models?: ModelDefinition[];
  modelOverrides?: Record<string, ModelDefinition>;
  [key: string]: unknown;
}

export interface ModelsConfig {
  providers: Record<string, ModelProviderConfig>;
  [key: string]: unknown;
}

export type DiscoveredModel = Pick<ModelDefinition, "id" | "name" | "reasoning" | "thinkingLevelMap" | "input" | "contextWindow" | "maxTokens">;

export interface ModelPresetRequest {
  providerId: string;
  models: { id: string; api: string; baseUrl: string }[];
}

export interface ModelDiscovery {
  models: DiscoveredModel[];
  endpoint: string;
}

export interface DraftText {
  revision: string;
  text: string;
  updatedAt?: string;
}

export interface DraftTextUpdate {
  baseRevision: string;
  revision: string;
  text: string;
}

export interface DraftTextWriteResult {
  saved: boolean;
  draft: DraftText;
}

export type MessageContentBlock = {
  imageRef?: { entryId: string; blockIndex: number; generation?: string };
  byteSize?: number;
  type?: string;
  text?: string;
  thinking?: string;
  name?: string;
  toolName?: string;
  [key: string]: unknown;
};

export interface AgentMessage {
  role?: string;
  content?: string | MessageContentBlock[];
  customType?: string;
  display?: boolean;
  timestamp?: number;
  api?: string;
  provider?: string;
  model?: string;
  usage?: TokenUsageInfo;
  stopReason?: string;
  [key: string]: unknown;
}
