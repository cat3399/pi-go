package application

import (
	"context"
	"encoding/json"
	"io"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/translation"
)

// API is the process-local boundary consumed by GUI, TUI, WebUI, and CLI
// surfaces. A transport adapter may project it, but product code should depend
// on this interface instead of HTTP, SSE, or JSON wire types.
type API interface {
	AgentDir() string
	DefaultCWD() string

	ListEnvironments() []env.Info
	GetEnvironment(string) (env.Info, bool)
	SaveEnvironment(context.Context, env.Config) (env.Info, error)
	DeleteEnvironment(context.Context, string) error
	TestEnvironment(context.Context, string) (env.Info, error)
	TestEnvironmentConfig(context.Context, env.Config) (env.Info, error)
	CreateWorkerPairingToken(context.Context, env.Config) (string, env.Info, error)
	RotateWorkerToken(context.Context, string) (string, env.Info, error)
	RegisterWorker(context.Context, string) (string, env.Info, error)
	RevokeWorker(context.Context, string) error
	ExecuteControl(context.Context, string, []string, string, func(string)) (string, error)

	BrowseDirectories(ctx context.Context, envID, path string) (DirectoryBrowseResult, error)
	ResolveFile(ctx context.Context, envID, target, ref string) (FileResource, error)
	OpenFile(ctx context.Context, envID, path string) (io.ReadCloser, FileResource, error)
	ListFiles(ctx context.Context, envID, path string) (FileList, error)
	DeleteFile(ctx context.Context, envID, path string) error
	InspectUploadTargets(ctx context.Context, envID, directory string, fileNames []string) (UploadTargetInspection, error)
	SaveUploads(ctx context.Context, envID, directory string, files []UploadFile, strategy UploadConflictStrategy) (UploadResult, error)
	QueryFileIndex(ctx context.Context, envID, cwd, query string) (FileIndexResult, error)
	GetGitStatus(ctx context.Context, envID, cwd string) (GitStatus, error)
	GetGitFileDiff(ctx context.Context, envID, cwd, path string) (GitFileDiff, error)
	ListWorktrees(ctx context.Context, envID, cwd string) (WorktreeList, error)
	AddWorktree(ctx context.Context, envID, cwd, branch string) (WorktreeCreated, error)
	RemoveWorktree(ctx context.Context, envID, cwd, path string, force bool) error
	ReadDraftText(context.Context, string) (DraftText, error)
	WriteDraftText(context.Context, string, DraftTextUpdate) (DraftTextWriteResult, error)

	ListBackends() ([]BackendInfo, error)
	SaveBackend(string, BackendSettings) error
	ProbeBackend(context.Context, string, string) (BackendProbe, error)
	GetTranslationSettings() (translation.SettingsView, error)
	SaveTranslationSettings(translation.SettingsUpdate) (translation.SettingsView, error)
	TranslateThinking(context.Context, translation.TranslateRequest) (translation.TranslateResult, error)
	TestTranslation(context.Context, translation.SettingsUpdate, string) (translation.TestResult, error)
	NewSession(context.Context, NewSessionOptions) (State, error)
	ForkSessionTo(context.Context, string, string, string, string) (State, error)
	Dispatch(context.Context, string, Command) (CommandResult, error)
	LiveState(string) (State, bool, error)
	ReadLiveSession(string) (LiveSnapshot, bool, error)
	ReadHistory(string, session.HistoryQuery) (HistorySnapshot, error)
	ReadHistoryView(string, session.HistoryViewQuery) (session.HistoryView, error)
	ReadRuns(string, session.RunsQuery) (RunsSnapshot, error)
	ReadNodes(string, session.NodeQuery) (NodesSnapshot, error)
	ReadSessionMetadata(string) (SessionSnapshot, error)
	ReadEntry(string, string, string) (session.EntrySnapshot, error)
	ReadToolOutput(context.Context, string, string, string) (string, error)

	ListSessions() ([]SessionInfo, error)
	ReadSessionDirectory(SessionDirectoryQuery) (SessionDirectoryPage, error)
	ReadProjectDirectory(ProjectDirectoryQuery) (ProjectDirectoryPage, error)
	ReadOverview() (Overview, error)
	ListProjects() ([]ProjectInfo, error)
	Snapshot() (Snapshot, error)
	AddProject(ctx context.Context, envID, path string) (ProjectInfo, error)
	RemoveProject(ctx context.Context, envID, path string) error
	SnapshotSession(string, string) (SessionSnapshot, error)
	SessionExists(string) (bool, error)
	RenameSession(context.Context, string, string) error
	DeleteSession(context.Context, string) error
	ExportSession(context.Context, string) (SessionExport, error)
	ExportSessionJSONL(context.Context, string) (SessionJSONLExport, error)
	ImportSession(context.Context, string, string, string) (SessionImportResult, error)
	GenerateSessionTitle(context.Context, string) (GeneratedSessionTitle, error)
	SessionThinking(context.Context, string, string, int) (string, error)
	SessionImage(context.Context, string, string, int) (SessionImage, error)
	SessionThinkingAt(context.Context, string, string, string, int) (string, error)
	SessionImageAt(context.Context, string, string, string, int) (SessionImage, error)
	OpenBashOutput(context.Context, string, string) (BashOutput, error)
	RunningIDs() []string
	ListWorkspaceModels(ctx context.Context, envID, cwd string) (ModelsSnapshot, error)
	ListModels(context.Context, string) (ModelsSnapshot, error)
	GetUISettings(context.Context, string) (UISettings, error)
	SetTheme(context.Context, string, string) (UISettings, error)
	GetRuntimeSettings(ctx context.Context, envID, cwd string) (RuntimeSettingsSnapshot, error)
	SaveRuntimeSettings(ctx context.Context, scope RuntimeSettingsScope, envID, cwd string, update RuntimeSettingsView) (RuntimeSettingsSnapshot, error)
	SyncBuiltinModels(context.Context) (ModelSyncResult, error)
	ListModelProviders(context.Context, string) ([]ProviderAuthInfo, error)
	ListProviderModels(context.Context, string, string) ([]ProviderModelInfo, error)
	SetBuiltinProviderEnabled(context.Context, string, BuiltinProviderUpdate) error
	SetProviderEnabled(context.Context, string, BuiltinProviderUpdate) error
	SetProviderModelEnabled(ctx context.Context, providerID, modelID string, enabled bool) error
	SetProviderEnabledModels(ctx context.Context, providerID string, modelIDs []string) error
	PatchBuiltinProvider(ctx context.Context, providerID string, update BuiltinProviderConfigUpdate) error
	WriteModelOverride(ctx context.Context, providerID, modelID string, override json.RawMessage) error
	WriteModelProvider(context.Context, string, json.RawMessage) error
	SetProviderAPIKey(context.Context, string, string) error
	DeleteProviderCredential(context.Context, string, string) error
	StartProviderOAuth(context.Context, string) (*ProviderOAuthLogin, error)
	ReadModelsConfig(context.Context) (ModelsConfigDocument, error)
	WriteModelsConfig(context.Context, ModelsConfigDocument) error
	LookupModelPresets(context.Context, ModelPresetRequest) ([]DiscoveredModel, error)
	DiscoverModels(context.Context, string, ModelProviderDraft) (ModelDiscoveryResult, error)
	QueryModelCatalog(context.Context, string, string, string, int) (ModelCatalogResult, error)
	TestModel(context.Context, string, json.RawMessage, json.RawMessage) (ModelProbeResult, error)

	ProjectTrust(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error)
	TrustProject(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error)
	UntrustProject(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error)
	ListSkills(ctx context.Context, envID, cwd string) (SkillsSnapshot, error)
	SetSkillModelInvocation(ctx context.Context, envID, cwd, filePath string, disabled bool) error
	SearchSkills(context.Context, string, int) ([]SkillSearchResult, error)
	InstallSkill(context.Context, SkillInstallRequest) (SkillInfo, error)
	CheckSkillUpdates(context.Context, SkillUpdateRequest) ([]SkillUpdateResult, error)
	UpdateSkill(context.Context, SkillUpdateRequest) (SkillInfo, error)
	SaveCustomSkill(context.Context, CustomSkillSaveRequest) (SkillInfo, error)
	UninstallSkill(ctx context.Context, envID, cwd, filePath string) error
	ListPromptResources(ctx context.Context, envID, cwd string) (PromptResourcesSnapshot, error)
	ReadPromptResource(ctx context.Context, envID, cwd, filePath string) (string, error)
	SavePromptTemplate(context.Context, PromptTemplateSaveRequest) (PromptTemplateInfo, error)
	DeletePromptTemplate(ctx context.Context, envID, cwd, filePath string) error

	CurrentRevision() uint64
	SubscribeEvents(uint64) (*EventSubscription, error)
	CurrentCursor() EventCursor
	SubscribeReadEvents(ReadEventOptions) (*EventSubscription, error)
}

var _ API = (*Service)(nil)
