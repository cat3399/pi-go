package application

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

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
	AcceptWorkerWebSocket(http.ResponseWriter, *http.Request)
	ExecuteControl(context.Context, string, []string, string, func(string)) (string, error)

	BrowseDirectories(context.Context, string) (DirectoryBrowseResult, error)
	BrowseDirectoriesInEnv(context.Context, string, string) (DirectoryBrowseResult, error)
	ResolveFile(context.Context, string, string) (FileResource, error)
	ResolveFileInEnv(context.Context, string, string, string) (FileResource, error)
	OpenFileInEnv(context.Context, string, string) (io.ReadCloser, FileResource, error)
	ListFiles(context.Context, string) (FileList, error)
	ListFilesInEnv(context.Context, string, string) (FileList, error)
	DeleteFile(context.Context, string) error
	DeleteFileInEnv(context.Context, string, string) error
	InspectUploadTargets(context.Context, string, []string) (UploadTargetInspection, error)
	InspectUploadTargetsInEnv(context.Context, string, string, []string) (UploadTargetInspection, error)
	SaveUploads(context.Context, string, []UploadFile, UploadConflictStrategy) (UploadResult, error)
	SaveUploadsInEnv(context.Context, string, string, []UploadFile, UploadConflictStrategy) (UploadResult, error)
	QueryFileIndex(context.Context, string, string) (FileIndexResult, error)
	QueryFileIndexInEnv(context.Context, string, string, string) (FileIndexResult, error)
	GetGitStatus(context.Context, string) (GitStatus, error)
	GetGitStatusInEnv(context.Context, string, string) (GitStatus, error)
	GetGitFileDiff(context.Context, string, string) (GitFileDiff, error)
	GetGitFileDiffInEnv(context.Context, string, string, string) (GitFileDiff, error)
	ListWorktrees(context.Context, string) (WorktreeList, error)
	ListWorktreesInEnv(context.Context, string, string) (WorktreeList, error)
	AddWorktree(context.Context, string, string) (WorktreeCreated, error)
	AddWorktreeInEnv(context.Context, string, string, string) (WorktreeCreated, error)
	RemoveWorktree(context.Context, string, string, bool) error
	RemoveWorktreeInEnv(context.Context, string, string, string, bool) error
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
	AddProject(context.Context, string) (ProjectInfo, error)
	AddProjectInEnv(context.Context, string, string) (ProjectInfo, error)
	RemoveProject(context.Context, string) error
	RemoveProjectInEnv(context.Context, string, string) error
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
	ListModels(context.Context, string) (ModelsSnapshot, error)
	GetUISettings(context.Context, string) (UISettings, error)
	SetTheme(context.Context, string, string) (UISettings, error)
	SyncBuiltinModels(context.Context) (ModelSyncResult, error)
	ListModelProviders(context.Context, string) ([]ProviderAuthInfo, error)
	ListProviderModels(context.Context, string, string) ([]ProviderModelInfo, error)
	SetBuiltinProviderEnabled(context.Context, string, BuiltinProviderUpdate) error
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

	ProjectTrust(context.Context, string) (ProjectTrustStatus, error)
	ProjectTrustInEnv(context.Context, string, string) (ProjectTrustStatus, error)
	TrustProject(context.Context, string) (ProjectTrustStatus, error)
	TrustProjectInEnv(context.Context, string, string) (ProjectTrustStatus, error)
	ListSkills(context.Context, string) (SkillsSnapshot, error)
	SetSkillModelInvocation(context.Context, string, string, bool) error
	SearchSkills(context.Context, string, int) ([]SkillSearchResult, error)
	InstallSkill(context.Context, SkillInstallRequest) (SkillInfo, error)
	CheckSkillUpdates(context.Context, SkillUpdateRequest) ([]SkillUpdateResult, error)
	UpdateSkill(context.Context, SkillUpdateRequest) (SkillInfo, error)

	CurrentRevision() uint64
	SubscribeEvents(uint64) (*EventSubscription, error)
	CurrentCursor() EventCursor
	SubscribeReadEvents(ReadEventOptions) (*EventSubscription, error)
}

var _ API = (*Service)(nil)
