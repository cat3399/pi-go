package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	coreapp "github.com/cat3399/pi-go/internal/app"
	coreapplication "github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/surfacewire"
	"github.com/cat3399/pi-go/internal/translation"
	"github.com/cat3399/pi-go/surface/cli"
	wails "github.com/wailsapp/wails/v3/pkg/application"
)

const (
	guiApplicationEvent = "pi:application-event"
	guiStreamResetEvent = "pi:application-stream-reset"
)

type HostInfo struct {
	Version               string `json:"version"`
	LocalAvailable        bool   `json:"localAvailable"`
	LocalError            string `json:"localError,omitempty"`
	DefaultRemoteEndpoint string `json:"defaultRemoteEndpoint,omitempty"`
}

type EventStreamOpened struct {
	StreamID      uint64                      `json:"streamId"`
	Revision      uint64                      `json:"revision"`
	Cursor        string                      `json:"cursor"`
	ResetRequired bool                        `json:"resetRequired"`
	Replay        []surfacewire.EventEnvelope `json:"replay"`
}

type GUIApplicationEvent struct {
	StreamID uint64                    `json:"streamId"`
	Envelope surfacewire.EventEnvelope `json:"envelope"`
}

type GUIStreamReset struct {
	StreamID uint64 `json:"streamId"`
	Revision uint64 `json:"revision"`
	Cursor   string `json:"cursor"`
	Reason   string `json:"reason,omitempty"`
}

type UploadResponse struct {
	Uploaded       []string                          `json:"uploaded"`
	Skipped        []string                          `json:"skipped"`
	Errors         []coreapplication.UploadFileError `json:"errors"`
	Conflicts      []string                          `json:"conflicts,omitempty"`
	NonReplaceable []string                          `json:"nonReplaceable,omitempty"`
}

type WorkerPairingResult struct {
	Token       string   `json:"token"`
	Environment env.Info `json:"environment"`
}

type FileIndexView struct {
	Files     []string                         `json:"files,omitempty"`
	Truncated bool                             `json:"truncated,omitempty"`
	Matches   []coreapplication.FileIndexEntry `json:"matches,omitempty"`
	HasQuery  bool                             `json:"hasQuery,omitempty"`
}

type WorktreeListView struct {
	ProjectRoot string                         `json:"projectRoot"`
	IsGit       bool                           `json:"isGit"`
	IsTopLevel  bool                           `json:"isTopLevel"`
	Worktrees   []coreapplication.WorktreeInfo `json:"worktrees"`
}

type WorktreeCreatedView struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
}

type ProjectTrustView struct {
	RequiresTrust bool `json:"requiresTrust"`
	Trusted       bool `json:"trusted"`
}

type SkillSourceView struct {
	Source string `json:"source"`
	Scope  string `json:"scope"`
}

type SkillInstallView struct {
	Package            string                            `json:"package"`
	Scope              coreapplication.SkillInstallScope `json:"scope"`
	Source             string                            `json:"source"`
	SourceType         string                            `json:"sourceType,omitempty"`
	SkillsShURL        string                            `json:"skillsShUrl,omitempty"`
	SkillPath          string                            `json:"skillPath,omitempty"`
	Ref                string                            `json:"ref,omitempty"`
	VersionHash        string                            `json:"versionHash,omitempty"`
	CanCheckForUpdates bool                              `json:"canCheckForUpdates"`
}

type SkillView struct {
	Name                   string            `json:"name"`
	Description            string            `json:"description"`
	FilePath               string            `json:"filePath"`
	BaseDir                string            `json:"baseDir"`
	DisableModelInvocation bool              `json:"disableModelInvocation"`
	Editable               bool              `json:"editable"`
	Removable              bool              `json:"removable"`
	SourceInfo             SkillSourceView   `json:"sourceInfo"`
	Install                *SkillInstallView `json:"install,omitempty"`
}

type ResourceCollisionView struct {
	ResourceType string `json:"resourceType"`
	Name         string `json:"name"`
	WinnerPath   string `json:"winnerPath"`
	LoserPath    string `json:"loserPath"`
	WinnerSource string `json:"winnerSource"`
	LoserSource  string `json:"loserSource"`
}

type ResourceDiagnosticView struct {
	Type      string                 `json:"type"`
	Message   string                 `json:"message"`
	Path      string                 `json:"path,omitempty"`
	Collision *ResourceCollisionView `json:"collision,omitempty"`
}

type SkillsView struct {
	Skills                 []SkillView              `json:"skills"`
	Diagnostics            []ResourceDiagnosticView `json:"diagnostics"`
	ProjectResourcesLoaded bool                     `json:"projectResourcesLoaded"`
}

type encodedUploadFile struct {
	Name string `json:"name"`
	Data string `json:"data"`
}

type GUIBridge struct {
	production    coreapp.ProductionConfig
	defaultRemote string
	version       string

	mu                   sync.RWMutex
	ctx                  context.Context
	wailsApp             *wails.App
	local                *coreapplication.Service
	localError           error
	nextStream           uint64
	streams              map[uint64]*guiEventStream
	downloadMu           sync.Mutex
	downloads            map[string]*pendingDownload
	translationMu        sync.Mutex
	translationCancels   map[string]context.CancelFunc
	translationCancelled map[string]struct{}
	oauthMu              sync.Mutex
	oauthPending         map[string]guiOAuthPending
}

type guiOAuthPending struct {
	providerID string
	login      *coreapplication.ProviderOAuthLogin
	cancel     func()
}

type guiEventStream struct {
	id           uint64
	subscription *coreapplication.EventSubscription

	mu      sync.Mutex
	started bool
	closed  bool
}

func NewGUIBridge(production coreapp.ProductionConfig, defaultRemote, version string) *GUIBridge {
	return &GUIBridge{
		production: production, defaultRemote: defaultRemote, version: version,
		streams: make(map[uint64]*guiEventStream),
	}
}

// ServiceStartup assembles the complete pi-go Application Service in-process.
// A startup error remains visible to the frontend so the same desktop binary
// can still connect to a remote core for recovery.
func (b *GUIBridge) ServiceStartup(ctx context.Context, _ wails.ServiceOptions) error {
	service, err := coreapplication.NewService(coreapplication.ServiceOptions{
		Context: ctx, Production: b.production, AttachExternalSession: cli.AttachExternalSession,
	})
	b.mu.Lock()
	b.ctx = ctx
	b.wailsApp = wails.Get()
	b.local = service
	b.localError = err
	b.mu.Unlock()
	return nil
}

func (b *GUIBridge) ServiceShutdown() error {
	b.cancelOAuthLogins()
	b.cancelTranslations()
	b.discardDownloads()
	b.mu.Lock()
	streams := make([]*guiEventStream, 0, len(b.streams))
	for _, stream := range b.streams {
		streams = append(streams, stream)
	}
	b.streams = make(map[uint64]*guiEventStream)
	service := b.local
	b.local = nil
	b.mu.Unlock()

	for _, stream := range streams {
		stream.close()
	}
	if service == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return service.Close(ctx)
}

// Host settings belong to this desktop profile, independent of the selected server.
func (b *GUIBridge) LoginStart() *bool {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return nil
	}
	enabled := loginStartEnabled(b.production.AgentDir)
	return &enabled
}

func (b *GUIBridge) SetLoginStart(enabled bool) error {
	return setLoginStart(b.production.AgentDir, enabled)
}

func (b *GUIBridge) ChooseDirectory() (string, error) {
	return wails.Get().Dialog.OpenFile().CanChooseDirectories(true).CanChooseFiles(false).PromptForSingleSelection()
}

func (b *GUIBridge) HostInfo() HostInfo {
	b.mu.RLock()
	defer b.mu.RUnlock()
	info := HostInfo{
		Version: b.version, LocalAvailable: b.local != nil,
		DefaultRemoteEndpoint: b.defaultRemote,
	}
	if b.localError != nil {
		info.LocalError = b.localError.Error()
	}
	return info
}

func (b *GUIBridge) Snapshot() (surfacewire.ApplicationSnapshot, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.ApplicationSnapshot{}, err
	}
	return surfacewire.Snapshot(api)
}

func (b *GUIBridge) SessionView(sessionID, leafID string) (surfacewire.SessionView, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.SessionView{}, err
	}
	return surfacewire.SessionViewFor(api, sessionID, leafID, false, false)
}

func (b *GUIBridge) ReadSessionResource(sessionID, kind, requestJSON, known string) (surfacewire.ResourceResponse, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.ResourceResponse{}, err
	}
	var query surfacewire.ReadResourceRequest
	if len(requestJSON) > 16384 || json.Unmarshal([]byte(requestJSON), &query) != nil {
		return surfacewire.ResourceResponse{}, surfacewire.ErrInvalidRequest
	}
	return surfacewire.ReadSessionResource(b.context(), api, sessionID, kind, query, known)
}

func (b *GUIBridge) ReadApplicationResource(kind, requestJSON, known string) (surfacewire.ResourceResponse, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.ResourceResponse{}, err
	}
	var query surfacewire.ApplicationReadRequest
	if len(requestJSON) > 16384 || json.Unmarshal([]byte(requestJSON), &query) != nil {
		return surfacewire.ResourceResponse{}, surfacewire.ErrInvalidRequest
	}
	return surfacewire.ReadApplicationResource(api, kind, query, known)
}

func (b *GUIBridge) CreateSession(input surfacewire.CreateSessionRequest) (surfacewire.CreateSessionResult, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.CreateSessionResult{}, err
	}
	return surfacewire.CreateSession(b.context(), api, input)
}

func (b *GUIBridge) ForkSessionTo(sourceID, leafID, envID, cwd string) (surfacewire.CreateSessionResult, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.CreateSessionResult{}, err
	}
	targetCWD := strings.TrimSpace(cwd)
	if env.NormalizeID(envID) == env.LocalID && targetCWD != "" {
		resolved, normErr := surfacewire.NormalizeUserCWD(targetCWD)
		if normErr != nil {
			return surfacewire.CreateSessionResult{}, normErr
		}
		targetCWD = resolved
	}
	state, err := api.ForkSessionTo(b.context(), sourceID, leafID, envID, targetCWD)
	if err != nil {
		return surfacewire.CreateSessionResult{}, err
	}
	return surfacewire.CreateSessionResult{
		SessionID:     state.SessionID,
		EnvironmentID: env.NormalizeID(state.EnvironmentID),
		Revision:      api.CurrentRevision(),
		Model:         surfacewire.StateModel(state),
		ThinkingLevel: state.ThinkingLevel,
	}, nil
}

func (b *GUIBridge) ListEnvironments() ([]env.Info, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	envs := api.ListEnvironments()
	if envs == nil {
		return []env.Info{}, nil
	}
	return envs, nil
}

func (b *GUIBridge) SaveEnvironment(cfg env.Config) (env.Info, error) {
	api, err := b.localAPI()
	if err != nil {
		return env.Info{}, err
	}
	return api.SaveEnvironment(b.context(), cfg)
}

func (b *GUIBridge) DeleteEnvironment(id string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.DeleteEnvironment(b.context(), id)
}

func (b *GUIBridge) TestEnvironment(id string) (env.Info, error) {
	api, err := b.localAPI()
	if err != nil {
		return env.Info{}, err
	}
	return api.TestEnvironment(b.context(), id)
}

func (b *GUIBridge) TestEnvironmentConfig(cfg env.Config) (env.Info, error) {
	api, err := b.localAPI()
	if err != nil {
		return env.Info{}, err
	}
	return api.TestEnvironmentConfig(b.context(), cfg)
}

func (b *GUIBridge) CreateWorkerPairingToken(cfg env.Config) (WorkerPairingResult, error) {
	api, err := b.localAPI()
	if err != nil {
		return WorkerPairingResult{}, err
	}
	token, info, err := api.CreateWorkerPairingToken(b.context(), cfg)
	if err != nil {
		return WorkerPairingResult{}, err
	}
	return WorkerPairingResult{Token: token, Environment: info}, nil
}

func (b *GUIBridge) Models(cwd string) (surfacewire.ModelsView, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.ModelsView{}, err
	}
	return surfacewire.Models(b.context(), api, cwd)
}

func (b *GUIBridge) WorkspaceModels(envID, cwd string) (surfacewire.ModelsView, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.ModelsView{}, err
	}
	return surfacewire.WorkspaceModels(b.context(), api, envID, cwd)
}

func (b *GUIBridge) SyncBuiltinModels() (coreapplication.ModelSyncResult, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.ModelSyncResult{}, err
	}
	return api.SyncBuiltinModels(b.context())
}

func (b *GUIBridge) ModelProviders(cwd string) ([]surfacewire.ModelProviderInfo, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	return surfacewire.ModelProviders(b.context(), api, cwd)
}

func (b *GUIBridge) ProviderModels(cwd, providerID string) ([]surfacewire.ProviderModelInfo, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	return surfacewire.ProviderModels(b.context(), api, cwd, providerID)
}

func (b *GUIBridge) SetBuiltinProviderEnabled(providerID string, enabled, only bool) error {
	return b.SetProviderEnabled(providerID, enabled, only)
}

func (b *GUIBridge) SetProviderEnabled(providerID string, enabled, only bool) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.SetProviderEnabled(b.context(), providerID, coreapplication.BuiltinProviderUpdate{Enabled: enabled, Only: only})
}

func (b *GUIBridge) SetProviderModelEnabled(providerID, modelID string, enabled bool) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.SetProviderModelEnabled(b.context(), providerID, modelID, enabled)
}

func (b *GUIBridge) SetProviderEnabledModels(providerID string, modelIDs []string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.SetProviderEnabledModels(b.context(), providerID, modelIDs)
}

func (b *GUIBridge) PatchBuiltinProvider(providerID, updateJSON string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	var update coreapplication.BuiltinProviderConfigUpdate
	if json.Unmarshal([]byte(updateJSON), &update) != nil {
		return coreapplication.ErrInvalidModelsConfig
	}
	return api.PatchBuiltinProvider(b.context(), providerID, update)
}

func (b *GUIBridge) WriteModelOverride(providerID, modelID, overrideJSON string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if strings.TrimSpace(overrideJSON) != "" {
		raw = json.RawMessage(overrideJSON)
	}
	return api.WriteModelOverride(b.context(), providerID, modelID, raw)
}

func (b *GUIBridge) QueryModelCatalog(query, providerHint, baseURL string, limit int) (map[string]any, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	result, err := api.QueryModelCatalog(b.context(), query, providerHint, baseURL, limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"models":         result.Models,
		"recommendation": result.Recommendation,
		"source":         result.Source,
	}, nil
}

func (b *GUIBridge) TestModel(providerName, providerJSON, modelJSON string) (map[string]any, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	result, probeErr := api.TestModel(b.context(), providerName, json.RawMessage(providerJSON), json.RawMessage(modelJSON))
	response := map[string]any{"ok": probeErr == nil}
	if result.LatencyMS > 0 {
		response["latencyMs"] = result.LatencyMS
	}
	if result.Status > 0 {
		response["status"] = result.Status
	}
	if result.ResponseText != "" {
		response["responseText"] = result.ResponseText
	}
	if probeErr != nil {
		response["error"] = probeErr.Error()
	}
	return response, nil
}

func (b *GUIBridge) BeginProviderOAuth(providerID string) (map[string]any, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(b.context(), 10*time.Minute)
	login, err := api.StartProviderOAuth(ctx, providerID)
	if err != nil {
		cancel()
		return nil, err
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		login.Close()
		cancel()
		return nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	b.oauthMu.Lock()
	if b.oauthPending == nil {
		b.oauthPending = make(map[string]guiOAuthPending)
	}
	b.oauthPending[token] = guiOAuthPending{providerID: providerID, login: login, cancel: func() {
		login.Close()
		cancel()
	}}
	b.oauthMu.Unlock()
	time.AfterFunc(10*time.Minute, func() { _ = b.CancelProviderOAuth(token) })
	return map[string]any{
		"token":        token,
		"url":          login.URL,
		"instructions": login.Instructions,
	}, nil
}

func (b *GUIBridge) WaitProviderOAuth(token string) (map[string]any, error) {
	b.oauthMu.Lock()
	pending, ok := b.oauthPending[token]
	b.oauthMu.Unlock()
	if !ok {
		return nil, errors.New("no pending OAuth login")
	}
	waitCtx, cancel := context.WithTimeout(b.context(), 25*time.Second)
	defer cancel()
	waitErr := pending.login.Wait(waitCtx)
	if waitErr == nil {
		_ = b.CancelProviderOAuth(token)
		return map[string]any{"status": "success"}, nil
	}
	if errors.Is(waitErr, context.DeadlineExceeded) && b.context().Err() == nil {
		return map[string]any{"status": "pending"}, nil
	}
	_ = b.CancelProviderOAuth(token)
	return map[string]any{"status": "error", "error": waitErr.Error()}, nil
}

func (b *GUIBridge) SubmitProviderOAuth(token, code string) error {
	b.oauthMu.Lock()
	pending, ok := b.oauthPending[token]
	b.oauthMu.Unlock()
	if !ok {
		return errors.New("no pending OAuth login")
	}
	return pending.login.Submit(code)
}

func (b *GUIBridge) CancelProviderOAuth(token string) error {
	b.oauthMu.Lock()
	pending, ok := b.oauthPending[token]
	delete(b.oauthPending, token)
	b.oauthMu.Unlock()
	if ok && pending.cancel != nil {
		pending.cancel()
	}
	return nil
}

func (b *GUIBridge) cancelOAuthLogins() {
	b.oauthMu.Lock()
	pending := b.oauthPending
	b.oauthPending = nil
	b.oauthMu.Unlock()
	for _, entry := range pending {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
}

func (b *GUIBridge) GetRuntimeSettings(envID, cwd string) (coreapplication.RuntimeSettingsSnapshot, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.RuntimeSettingsSnapshot{}, err
	}
	return api.GetRuntimeSettings(b.context(), envID, cwd)
}

func (b *GUIBridge) SaveRuntimeSettings(scope, envID, cwd, settingsJSON string) (coreapplication.RuntimeSettingsSnapshot, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.RuntimeSettingsSnapshot{}, err
	}
	var view coreapplication.RuntimeSettingsView
	if err := json.Unmarshal([]byte(settingsJSON), &view); err != nil {
		return coreapplication.RuntimeSettingsSnapshot{}, err
	}
	return api.SaveRuntimeSettings(b.context(), coreapplication.RuntimeSettingsScope(scope), envID, cwd, view)
}

func (b *GUIBridge) ReadModelsConfig() (coreapplication.ModelsConfigDocument, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	return api.ReadModelsConfig(b.context())
}

func (b *GUIBridge) WriteModelProvider(providerID, definition string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if definition != "" {
		raw = json.RawMessage(definition)
	}
	return api.WriteModelProvider(b.context(), providerID, raw)
}

func (b *GUIBridge) SetProviderAPIKey(providerID, key string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.SetProviderAPIKey(b.context(), providerID, key)
}

func (b *GUIBridge) DeleteProviderCredential(providerID, credentialType string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.DeleteProviderCredential(b.context(), providerID, credentialType)
}

func (b *GUIBridge) LookupModelPresets(query coreapplication.ModelPresetRequest) ([]coreapplication.DiscoveredModel, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	return api.LookupModelPresets(b.context(), query)
}

func (b *GUIBridge) DiscoverModels(providerID, definition string) (map[string]any, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	var draft coreapplication.ModelProviderDraft
	if json.Unmarshal([]byte(definition), &draft) != nil {
		return nil, coreapplication.ErrInvalidModelsConfig
	}
	result, err := api.DiscoverModels(b.context(), providerID, draft)
	if err != nil {
		return nil, err
	}
	return map[string]any{"models": result.Models, "endpoint": result.Endpoint}, nil
}

func (b *GUIBridge) ReadDraftText(key string) (surfacewire.DraftText, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.DraftText{}, err
	}
	return surfacewire.ReadDraftText(b.context(), api, key)
}

func (b *GUIBridge) WriteDraftText(key string, input surfacewire.DraftTextUpdate) (surfacewire.DraftTextWriteResult, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.DraftTextWriteResult{}, err
	}
	return surfacewire.WriteDraftText(b.context(), api, key, input)
}

func (b *GUIBridge) BrowseDirectories(envID, path string) (surfacewire.DirectoryView, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.DirectoryView{}, err
	}
	return surfacewire.BrowseDirectoriesInEnv(b.context(), api, envID, path)
}

func (b *GUIBridge) ListFiles(envID, path string) (surfacewire.FileList, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.FileList{}, err
	}
	return surfacewire.ListFilesInEnv(b.context(), api, envID, path)
}

func (b *GUIBridge) PreviewFile(envID, path string) (surfacewire.FilePreview, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.FilePreview{}, err
	}
	return surfacewire.PreviewFileInEnv(b.context(), api, envID, path)
}

func (b *GUIBridge) DeleteFile(envID, path string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.DeleteFile(b.context(), envID, path)
}

func (b *GUIBridge) InspectUploadTargets(envID, directory string, fileNames []string) (coreapplication.UploadTargetInspection, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.UploadTargetInspection{}, err
	}
	return api.InspectUploadTargets(b.context(), envID, directory, fileNames)
}

func (b *GUIBridge) UploadFiles(envID, directory, filesJSON, strategy string) (UploadResponse, error) {
	api, err := b.localAPI()
	if err != nil {
		return UploadResponse{}, err
	}
	files, err := decodeUploadFiles(filesJSON)
	if err != nil {
		return UploadResponse{}, err
	}
	result, err := api.SaveUploads(
		b.context(), envID, directory, files, coreapplication.UploadConflictStrategy(strategy),
	)
	response := UploadResponse{
		Uploaded: result.Uploaded, Skipped: result.Skipped, Errors: result.Errors,
	}
	if errors.Is(err, coreapplication.ErrUploadConflict) {
		response.Conflicts = result.Inspection.Conflicts
		response.NonReplaceable = result.Inspection.NonReplaceable
		return response, nil
	}
	return response, err
}

func (b *GUIBridge) QueryFileIndex(envID, cwd, query string) (FileIndexView, error) {
	api, err := b.localAPI()
	if err != nil {
		return FileIndexView{}, err
	}
	result, err := api.QueryFileIndex(b.context(), envID, cwd, query)
	if err != nil {
		return FileIndexView{}, err
	}
	return FileIndexView{
		Files:     result.Files,
		Truncated: result.Truncated,
		Matches:   result.Matches,
		HasQuery:  result.HasQuery,
	}, nil
}

func (b *GUIBridge) GetGitStatus(envID, cwd string) (coreapplication.GitStatus, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.GitStatus{}, err
	}
	return api.GetGitStatus(b.context(), envID, cwd)
}

func (b *GUIBridge) GetGitFileDiff(envID, cwd, filePath string) (coreapplication.GitFileDiff, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.GitFileDiff{}, err
	}
	return api.GetGitFileDiff(b.context(), envID, cwd, filePath)
}

func (b *GUIBridge) ListWorktrees(envID, cwd string) (WorktreeListView, error) {
	api, err := b.localAPI()
	if err != nil {
		return WorktreeListView{}, err
	}
	result, err := api.ListWorktrees(b.context(), envID, cwd)
	if err != nil {
		return WorktreeListView{}, err
	}
	return WorktreeListView{
		ProjectRoot: result.ProjectRoot,
		IsGit:       result.IsGit,
		IsTopLevel:  result.IsTopLevel,
		Worktrees:   result.Worktrees,
	}, nil
}

func (b *GUIBridge) AddWorktree(envID, cwd, branch string) (WorktreeCreatedView, error) {
	api, err := b.localAPI()
	if err != nil {
		return WorktreeCreatedView{}, err
	}
	result, err := api.AddWorktree(b.context(), envID, cwd, branch)
	if err != nil {
		return WorktreeCreatedView{}, err
	}
	return WorktreeCreatedView{Path: result.Path, Branch: result.Branch}, nil
}

func (b *GUIBridge) RemoveWorktree(envID, cwd, path string, force bool) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.RemoveWorktree(b.context(), envID, cwd, path, force)
}

func (b *GUIBridge) AddProject(envID, path string) (surfacewire.ProjectInfo, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.ProjectInfo{}, err
	}
	return surfacewire.AddProjectInEnv(b.context(), api, envID, path)
}

func (b *GUIBridge) ProjectTrust(envID, cwd string) (ProjectTrustView, error) {
	api, err := b.localAPI()
	if err != nil {
		return ProjectTrustView{}, err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return ProjectTrustView{}, err
	}
	status, err := api.ProjectTrust(b.context(), envID, target)
	if err != nil {
		return ProjectTrustView{}, err
	}
	return ProjectTrustView{RequiresTrust: status.RequiresTrust, Trusted: status.Trusted}, nil
}

func (b *GUIBridge) TrustProject(envID, cwd string) (ProjectTrustView, error) {
	api, err := b.localAPI()
	if err != nil {
		return ProjectTrustView{}, err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return ProjectTrustView{}, err
	}
	status, err := api.TrustProject(b.context(), envID, target)
	if err != nil {
		return ProjectTrustView{}, err
	}
	return ProjectTrustView{RequiresTrust: status.RequiresTrust, Trusted: status.Trusted}, nil
}

func (b *GUIBridge) UntrustProject(envID, cwd string) (ProjectTrustView, error) {
	api, err := b.localAPI()
	if err != nil {
		return ProjectTrustView{}, err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return ProjectTrustView{}, err
	}
	status, err := api.UntrustProject(b.context(), envID, target)
	if err != nil {
		return ProjectTrustView{}, err
	}
	return ProjectTrustView{RequiresTrust: status.RequiresTrust, Trusted: status.Trusted}, nil
}

func (b *GUIBridge) ListSkills(envID, cwd string) (SkillsView, error) {
	api, err := b.localAPI()
	if err != nil {
		return SkillsView{}, err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return SkillsView{}, err
	}
	snapshot, err := api.ListSkills(b.context(), envID, target)
	if err != nil {
		return SkillsView{}, err
	}
	return skillsViewFromApplication(snapshot), nil
}

func (b *GUIBridge) SetSkillModelInvocation(envID, cwd, filePath string, disabled bool) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return err
	}
	if strings.TrimSpace(filePath) == "" {
		return errors.New("filePath is required")
	}
	return api.SetSkillModelInvocation(b.context(), envID, target, filePath, disabled)
}

func (b *GUIBridge) SearchSkills(query string, limit int) ([]map[string]any, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	results, err := api.SearchSkills(b.context(), query, limit)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(results))
	for i, item := range results {
		out[i] = map[string]any{"package": item.Package, "installs": item.Installs, "url": item.URL}
	}
	return out, nil
}

func (b *GUIBridge) InstallSkill(pkg, scope, cwd string) (SkillView, error) {
	api, err := b.localAPI()
	if err != nil {
		return SkillView{}, err
	}
	targetCWD := strings.TrimSpace(cwd)
	if targetCWD != "" {
		targetCWD, err = surfacewire.NormalizeUserCWD(targetCWD)
		if err != nil {
			return SkillView{}, err
		}
	}
	skill, err := api.InstallSkill(b.context(), coreapplication.SkillInstallRequest{
		Package: pkg, Scope: coreapplication.SkillInstallScope(scope), CWD: targetCWD,
	})
	if err != nil {
		return SkillView{}, err
	}
	return skillsViewFromApplication(coreapplication.SkillsSnapshot{Skills: []coreapplication.SkillInfo{skill}}).Skills[0], nil
}

func (b *GUIBridge) CheckSkillUpdates(cwd, pkg, scope string) ([]map[string]any, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	targetCWD, err := surfacewire.NormalizeUserCWD(cwd)
	if err != nil {
		return nil, err
	}
	updates, err := api.CheckSkillUpdates(b.context(), coreapplication.SkillUpdateRequest{
		CWD: targetCWD, Package: pkg, Scope: coreapplication.SkillInstallScope(scope),
	})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(updates))
	for i, u := range updates {
		out[i] = map[string]any{
			"package": u.Package, "scope": u.Scope, "state": u.State,
			"currentVersion": u.CurrentVersion, "latestVersion": u.LatestVersion, "message": u.Message,
		}
	}
	return out, nil
}

func (b *GUIBridge) UpdateSkill(cwd, pkg, scope string) (SkillView, error) {
	api, err := b.localAPI()
	if err != nil {
		return SkillView{}, err
	}
	targetCWD, err := surfacewire.NormalizeUserCWD(cwd)
	if err != nil {
		return SkillView{}, err
	}
	skill, err := api.UpdateSkill(b.context(), coreapplication.SkillUpdateRequest{
		CWD: targetCWD, Package: pkg, Scope: coreapplication.SkillInstallScope(scope),
	})
	if err != nil {
		return SkillView{}, err
	}
	return skillsViewFromApplication(coreapplication.SkillsSnapshot{Skills: []coreapplication.SkillInfo{skill}}).Skills[0], nil
}

func (b *GUIBridge) SaveCustomSkill(payloadJSON string) (SkillView, error) {
	api, err := b.localAPI()
	if err != nil {
		return SkillView{}, err
	}
	var req coreapplication.CustomSkillSaveRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return SkillView{}, err
	}
	skill, err := api.SaveCustomSkill(b.context(), req)
	if err != nil {
		return SkillView{}, err
	}
	return skillsViewFromApplication(coreapplication.SkillsSnapshot{Skills: []coreapplication.SkillInfo{skill}}).Skills[0], nil
}

func (b *GUIBridge) UninstallSkill(envID, cwd, filePath string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return err
	}
	return api.UninstallSkill(b.context(), envID, target, filePath)
}

func (b *GUIBridge) ListPromptResources(envID, cwd string) (coreapplication.PromptResourcesSnapshot, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.PromptResourcesSnapshot{}, err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return coreapplication.PromptResourcesSnapshot{}, err
	}
	return api.ListPromptResources(b.context(), envID, target)
}

func (b *GUIBridge) ReadPromptResource(envID, cwd, filePath string) (string, error) {
	api, err := b.localAPI()
	if err != nil {
		return "", err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return "", err
	}
	return api.ReadPromptResource(b.context(), envID, target, filePath)
}

func (b *GUIBridge) SavePromptTemplate(payloadJSON string) (coreapplication.PromptTemplateInfo, error) {
	api, err := b.localAPI()
	if err != nil {
		return coreapplication.PromptTemplateInfo{}, err
	}
	var req coreapplication.PromptTemplateSaveRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return coreapplication.PromptTemplateInfo{}, err
	}
	return api.SavePromptTemplate(b.context(), req)
}

func (b *GUIBridge) DeletePromptTemplate(envID, cwd, filePath string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	target, err := normalizeEnvCWD(envID, cwd)
	if err != nil {
		return err
	}
	return api.DeletePromptTemplate(b.context(), envID, target, filePath)
}

func normalizeEnvCWD(envID, cwd string) (string, error) {
	target := strings.TrimSpace(cwd)
	if env.NormalizeID(envID) == env.LocalID {
		return surfacewire.NormalizeUserCWD(target)
	}
	if target == "" {
		return "", errors.New("cwd is required")
	}
	return target, nil
}

func skillsViewFromApplication(snapshot coreapplication.SkillsSnapshot) SkillsView {
	skills := make([]SkillView, 0, len(snapshot.Skills))
	for _, skill := range snapshot.Skills {
		item := SkillView{
			Name:                   skill.Name,
			Description:            skill.Description,
			FilePath:               skill.FilePath,
			BaseDir:                skill.BaseDir,
			DisableModelInvocation: skill.DisableModelInvocation,
			Editable:               skill.Editable,
			Removable:              skill.Removable,
			SourceInfo: SkillSourceView{
				Source: skill.SourceInfo.Source,
				Scope:  skill.SourceInfo.Scope,
			},
		}
		if skill.Install != nil {
			item.Install = &SkillInstallView{
				Package:            skill.Install.Package,
				Scope:              skill.Install.Scope,
				Source:             skill.Install.Source,
				SourceType:         skill.Install.SourceType,
				SkillsShURL:        skill.Install.SkillsShURL,
				SkillPath:          skill.Install.SkillPath,
				Ref:                skill.Install.Ref,
				VersionHash:        skill.Install.VersionHash,
				CanCheckForUpdates: skill.Install.CanCheckForUpdates,
			}
		}
		skills = append(skills, item)
	}
	diagnostics := make([]ResourceDiagnosticView, 0, len(snapshot.Diagnostics))
	for _, diagnostic := range snapshot.Diagnostics {
		item := ResourceDiagnosticView{
			Type:    diagnostic.Type,
			Message: diagnostic.Message,
			Path:    diagnostic.Path,
		}
		if diagnostic.Collision != nil {
			item.Collision = &ResourceCollisionView{
				ResourceType: diagnostic.Collision.ResourceType,
				Name:         diagnostic.Collision.Name,
				WinnerPath:   diagnostic.Collision.WinnerPath,
				LoserPath:    diagnostic.Collision.LoserPath,
				WinnerSource: diagnostic.Collision.WinnerSource,
				LoserSource:  diagnostic.Collision.LoserSource,
			}
		}
		diagnostics = append(diagnostics, item)
	}
	return SkillsView{
		Skills:                 skills,
		Diagnostics:            diagnostics,
		ProjectResourcesLoaded: snapshot.ProjectResourcesLoaded,
	}
}

func decodeUploadFiles(payload string) ([]coreapplication.UploadFile, error) {
	var encoded []encodedUploadFile
	if err := json.Unmarshal([]byte(payload), &encoded); err != nil {
		return nil, fmt.Errorf("decode upload files: %w", err)
	}
	if len(encoded) == 0 {
		return nil, errors.New("no files selected")
	}
	files := make([]coreapplication.UploadFile, 0, len(encoded))
	var total int64
	for _, input := range encoded {
		if len(input.Data) > base64.StdEncoding.EncodedLen(int(coreapplication.MaxUploadFileBytes)) {
			return nil, fmt.Errorf("upload file %q exceeds 25MB", input.Name)
		}
		data, err := base64.StdEncoding.DecodeString(input.Data)
		if err != nil {
			return nil, fmt.Errorf("decode upload file %q: %w", input.Name, err)
		}
		if total += int64(len(data)); total > coreapplication.MaxUploadTotalBytes {
			return nil, errors.New("uploads exceed 100MB total")
		}
		files = append(files, coreapplication.UploadFile{Name: input.Name, Data: data})
	}
	return files, nil
}

func (b *GUIBridge) RemoveProject(envID, path string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return surfacewire.RemoveProjectInEnv(b.context(), api, envID, path)
}

func (b *GUIBridge) RenameSession(sessionID, name string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return surfacewire.RenameSession(b.context(), api, sessionID, name)
}

func (b *GUIBridge) DeleteSession(sessionID string) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return surfacewire.DeleteSession(b.context(), api, sessionID)
}

func (b *GUIBridge) Dispatch(sessionID, commandJSON string) (surfacewire.CommandResponse, error) {
	api, err := b.localAPI()
	if err != nil {
		return surfacewire.CommandResponse{}, err
	}
	payload, err := surfacewire.DecodeCommandPayload(commandJSON)
	if err != nil {
		return surfacewire.CommandResponse{}, err
	}
	return surfacewire.DispatchJSON(b.context(), api, sessionID, payload, agent.InputInteractive)
}

func (b *GUIBridge) OpenEventStream(after uint64) (EventStreamOpened, error) {
	api, err := b.localAPI()
	if err != nil {
		return EventStreamOpened{}, err
	}
	subscription, err := api.SubscribeEvents(after)
	resetRequired := errors.Is(err, coreapplication.ErrEventCursorUnavailable)
	if resetRequired {
		after = api.CurrentRevision()
		subscription, err = api.SubscribeEvents(after)
	}
	if err != nil {
		return EventStreamOpened{}, err
	}
	return b.registerEventStream(subscription, resetRequired)
}

func (b *GUIBridge) OpenReadEventStream(after, sessionsJSON string) (EventStreamOpened, error) {
	api, err := b.localAPI()
	if err != nil {
		return EventStreamOpened{}, err
	}
	cursor, err := surfacewire.DecodeEventCursor(after)
	if err != nil {
		return EventStreamOpened{}, err
	}
	options := coreapplication.ReadEventOptions{After: cursor}
	if sessionsJSON != "" {
		var selected []string
		if err := json.Unmarshal([]byte(sessionsJSON), &selected); err != nil {
			return EventStreamOpened{}, surfacewire.ErrInvalidRequest
		}
		options.Sessions = &selected
	}
	subscription, err := api.SubscribeReadEvents(options)
	reset := errors.Is(err, coreapplication.ErrEventCursorUnavailable)
	if reset {
		options.After = nil
		subscription, err = api.SubscribeReadEvents(options)
	}
	if err != nil {
		return EventStreamOpened{}, err
	}
	return b.registerEventStream(subscription, reset)
}

func (b *GUIBridge) registerEventStream(subscription *coreapplication.EventSubscription, resetRequired bool) (EventStreamOpened, error) {
	replay := make([]surfacewire.EventEnvelope, 0, len(subscription.Replay))
	for _, event := range subscription.Replay {
		envelope, encodeErr := surfacewire.EncodeEvent(event)
		if encodeErr != nil {
			subscription.Close()
			return EventStreamOpened{}, encodeErr
		}
		replay = append(replay, envelope)
	}

	b.mu.Lock()
	b.nextStream++
	streamID := b.nextStream
	stream := &guiEventStream{id: streamID, subscription: subscription}
	b.streams[streamID] = stream
	b.mu.Unlock()
	return EventStreamOpened{
		StreamID: streamID, Revision: subscription.Revision,
		Cursor:        surfacewire.EncodeEventCursor(subscription.Cursor),
		ResetRequired: resetRequired, Replay: replay,
	}, nil
}

// ResumeEventStream is deliberately separate from OpenEventStream: the
// frontend applies the replay first while the core subscription buffers live
// events, then starts delivery without a replay/live ordering race.
func (b *GUIBridge) ResumeEventStream(streamID uint64) error {
	b.mu.RLock()
	stream := b.streams[streamID]
	b.mu.RUnlock()
	if stream == nil {
		return fmt.Errorf("event stream %d is not open", streamID)
	}
	if !stream.start() {
		return fmt.Errorf("event stream %d is already started or closed", streamID)
	}
	go b.pumpEventStream(stream)
	return nil
}

func (b *GUIBridge) CloseEventStream(streamID uint64) {
	b.mu.Lock()
	stream := b.streams[streamID]
	delete(b.streams, streamID)
	b.mu.Unlock()
	if stream != nil {
		stream.close()
	}
}

func (b *GUIBridge) pumpEventStream(stream *guiEventStream) {
	defer func() {
		b.mu.Lock()
		if b.streams[stream.id] == stream {
			delete(b.streams, stream.id)
		}
		b.mu.Unlock()
		stream.close()
	}()

	for {
		select {
		case <-b.context().Done():
			return
		case event, ok := <-stream.subscription.Events:
			if !ok {
				if !stream.isClosed() {
					b.emitReset(stream.id, "application event cursor must be refreshed")
				}
				return
			}
			envelope, err := surfacewire.EncodeEvent(event)
			if err != nil {
				b.emitReset(stream.id, err.Error())
				return
			}
			b.emit(guiApplicationEvent, GUIApplicationEvent{StreamID: stream.id, Envelope: envelope})
		}
	}
}

func (b *GUIBridge) emitReset(streamID uint64, reason string) {
	api, err := b.localAPI()
	if err != nil {
		return
	}
	b.emit(guiStreamResetEvent, GUIStreamReset{
		StreamID: streamID, Revision: api.CurrentRevision(), Cursor: surfacewire.EncodeEventCursor(api.CurrentCursor()), Reason: reason,
	})
}

func (b *GUIBridge) emit(name string, payload any) {
	b.mu.RLock()
	application := b.wailsApp
	b.mu.RUnlock()
	if application != nil {
		application.Event.Emit(name, payload)
	}
}

func (b *GUIBridge) localAPI() (coreapplication.API, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.local != nil {
		return b.local, nil
	}
	if b.localError != nil {
		return nil, fmt.Errorf("embedded pi-go core is unavailable: %w", b.localError)
	}
	return nil, errors.New("embedded pi-go core has not started")
}

func (b *GUIBridge) context() context.Context {
	b.mu.RLock()
	ctx := b.ctx
	b.mu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (s *guiEventStream) start() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.closed {
		return false
	}
	s.started = true
	return true
}

func (s *guiEventStream) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	subscription := s.subscription
	s.mu.Unlock()
	if subscription != nil {
		subscription.Close()
	}
}

func (s *guiEventStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (b *GUIBridge) Backends() ([]surfacewire.BackendInfo, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	return surfacewire.Backends(api)
}
func (b *GUIBridge) SaveBackend(id string, settings coreapplication.BackendSettings) error {
	api, err := b.localAPI()
	if err != nil {
		return err
	}
	return api.SaveBackend(id, settings)
}
func (b *GUIBridge) ProbeBackend(id, login string) (map[string]any, error) {
	api, err := b.localAPI()
	if err != nil {
		return nil, err
	}
	return surfacewire.ProbeBackend(b.context(), api, id, login)
}

func (b *GUIBridge) beginTranslation(requestID string) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(b.context())
	if requestID == "" {
		return ctx, cancel, nil
	}
	b.translationMu.Lock()
	if b.translationCancels == nil {
		b.translationCancels = make(map[string]context.CancelFunc)
	}
	if b.translationCancelled == nil {
		b.translationCancelled = make(map[string]struct{})
	}
	if _, already := b.translationCancelled[requestID]; already {
		delete(b.translationCancelled, requestID)
		b.translationMu.Unlock()
		cancel()
		return nil, nil, context.Canceled
	}
	b.translationCancels[requestID] = cancel
	b.translationMu.Unlock()
	finish := func() {
		b.translationMu.Lock()
		delete(b.translationCancels, requestID)
		delete(b.translationCancelled, requestID)
		b.translationMu.Unlock()
		cancel()
	}
	return ctx, finish, nil
}

func (b *GUIBridge) CancelTranslation(requestID string) {
	if requestID == "" {
		return
	}
	b.translationMu.Lock()
	cancel := b.translationCancels[requestID]
	delete(b.translationCancels, requestID)
	if cancel == nil {
		if b.translationCancelled == nil {
			b.translationCancelled = make(map[string]struct{})
		}
		b.translationCancelled[requestID] = struct{}{}
	}
	b.translationMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (b *GUIBridge) cancelTranslations() {
	b.translationMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(b.translationCancels))
	for _, cancel := range b.translationCancels {
		cancels = append(cancels, cancel)
	}
	b.translationCancels = nil
	b.translationCancelled = nil
	b.translationMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (b *GUIBridge) TranslationSettings() (translation.SettingsView, error) {
	api, err := b.localAPI()
	if err != nil {
		return translation.SettingsView{}, err
	}
	return api.GetTranslationSettings()
}

func (b *GUIBridge) SaveTranslationSettings(updateJSON string) (translation.SettingsView, error) {
	api, err := b.localAPI()
	if err != nil {
		return translation.SettingsView{}, err
	}
	var update translation.SettingsUpdate
	if err := json.Unmarshal([]byte(updateJSON), &update); err != nil {
		return translation.SettingsView{}, errors.New("翻译配置 JSON 无效")
	}
	return api.SaveTranslationSettings(update)
}

func (b *GUIBridge) TranslateThinkingWithID(requestID, reqJSON string) (translation.TranslateResult, error) {
	api, err := b.localAPI()
	if err != nil {
		return translation.TranslateResult{}, err
	}
	var req translation.TranslateRequest
	if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
		return translation.TranslateResult{}, errors.New("翻译请求 JSON 无效")
	}
	ctx, finish, err := b.beginTranslation(requestID)
	if err != nil {
		return translation.TranslateResult{}, err
	}
	defer finish()
	return api.TranslateThinking(ctx, req)
}

func (b *GUIBridge) TestTranslation(payloadJSON string) (translation.TestResult, error) {
	api, err := b.localAPI()
	if err != nil {
		return translation.TestResult{}, err
	}
	var payload struct {
		Settings translation.SettingsUpdate `json:"settings"`
		Sample   string                     `json:"sample,omitempty"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		return translation.TestResult{}, errors.New("测试请求 JSON 无效")
	}
	return api.TestTranslation(b.context(), payload.Settings, payload.Sample)
}
