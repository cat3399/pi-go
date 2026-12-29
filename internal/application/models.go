package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/auth"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/filelock"
	modelcatalog "github.com/cat3399/pi-go/internal/model"
	"github.com/cat3399/pi-go/internal/model/catalog"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
)

const maxModelsConfigBytes int64 = 4 << 20

var (
	ErrUnknownModelProvider    = errors.New("unknown model provider")
	ErrProviderAuthUnsupported = errors.New("provider does not support API key authentication")
	ErrCredentialTypeMismatch  = errors.New("provider uses a different credential type")
	ErrInvalidModelsConfig     = errors.New("invalid models configuration")
)

type ModelSelection struct {
	Provider string
	ModelID  string
}

type AvailableModel struct {
	Provider             string
	ProviderName         string
	ID                   string
	Name                 string
	ThinkingLevels       []provider.ThinkingLevel
	DefaultThinkingLevel provider.ThinkingLevel // Effective new-session level after scope and capability clamping.
	ThinkingLevelMap     map[provider.ThinkingLevel]*string
}

type ModelsSnapshot struct {
	Models             []AvailableModel
	DefaultModel       *ModelSelection
	ThinkingLevelPins  map[string]provider.ThinkingLevel
	ModelScopeWarnings []string
	Diagnostic         string
}

// UISettings is the surface-neutral subset of settings consumed directly by
// interactive clients rather than the Agent runtime.
type UISettings struct {
	Theme string
}

func (s *Service) GetUISettings(ctx context.Context, cwd string) (UISettings, error) {
	runtime, err := s.openModels(ctx, cwd)
	if err != nil {
		return UISettings{}, err
	}
	return UISettings{Theme: runtime.Snapshot().Settings.Theme}, nil
}

func (s *Service) SetTheme(ctx context.Context, cwd, theme string) (UISettings, error) {
	runtime, err := s.openModels(ctx, cwd)
	if err != nil {
		return UISettings{}, err
	}
	theme = strings.TrimSpace(theme)
	if err := runtime.SetGlobalSettings(normalizeContext(ctx), func(settings *modelcatalog.Settings) error {
		settings.Theme = theme
		return nil
	}); err != nil {
		return UISettings{}, err
	}
	return UISettings{Theme: runtime.Snapshot().Settings.Theme}, nil
}

type ProviderAuthInfo struct {
	ID             string
	Name           string
	Configured     bool
	Source         string
	CredentialType string
	ModelCount     int
	SupportsAPIKey bool
	SupportsOAuth  bool
	OAuthName      string
	Builtin        bool
	Enabled        bool
}

type ModelSyncResult = catalog.SyncResult

func (s *Service) SyncBuiltinModels(ctx context.Context) (ModelSyncResult, error) {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	result, err := modelcatalog.SyncBuiltinCatalog(normalizeContext(ctx), filepath.Join(s.paths.AgentDir, catalog.Filename), catalog.SyncOptions{Client: s.modelHTTP})
	if err != nil && !result.Published {
		return result, err
	}
	// An unchanged file may already have been updated by the CLI since startup.
	if reloadErr := s.refreshModelConfiguration(ctx); reloadErr != nil {
		err = errors.Join(err, fmt.Errorf("catalog is installed, but refreshing active models failed: %w", reloadErr))
	}
	return result, err
}

type BuiltinProviderUpdate struct {
	Enabled bool
	Only    bool
}

type ProviderModelInfo struct {
	ID            string
	Name          string
	API           string
	ContextWindow uint64
	MaxTokens     uint64
	Reasoning     bool
	ImageInput    bool
}

type ModelsConfigDocument map[string]json.RawMessage

func (s *Service) openModels(ctx context.Context, cwd string) (*modelcatalog.Runtime, error) {
	if s == nil {
		return nil, errors.New("application service is unavailable")
	}
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		trimmed = s.DefaultCWD()
	}
	resolved, err := ValidateCWD(trimmed)
	if err != nil {
		fallback := strings.TrimSpace(s.DefaultCWD())
		if fallback == "" || fallback == trimmed {
			return nil, err
		}
		resolved, err = ValidateCWD(fallback)
		if err != nil {
			return nil, err
		}
	}
	trust, err := s.ProjectTrust(ctx, env.LocalID, resolved)
	if err != nil {
		return nil, err
	}
	config := cloneProductionConfig(s.production)
	config.AgentDir = s.paths.AgentDir
	return app.OpenProductionModelRuntime(normalizeContext(ctx), config, resolved, trust.Trusted)
}

func (s *Service) ListModels(ctx context.Context, cwd string) (ModelsSnapshot, error) {
	runtime, err := s.openModels(ctx, cwd)
	if err != nil {
		return ModelsSnapshot{}, err
	}
	return projectModels(ctx, runtime)
}

// ListWorkspaceModels uses the primary workspace's trust decision and project
// settings. Global credential and provider management remains Core-local.
func (s *Service) ListWorkspaceModels(ctx context.Context, envID, cwd string) (ModelsSnapshot, error) {
	id, err := validateOptionalEnvID(envID)
	if err != nil {
		return ModelsSnapshot{}, err
	}
	if id == env.LocalID {
		return s.ListModels(ctx, cwd)
	}
	ctx = normalizeContext(ctx)
	style := s.envPathStyleNoIO(id, cwd)
	if cwd == "" {
		if info, ok := s.GetEnvironment(id); ok {
			cwd = info.DefaultCWD
			if cwd == "" {
				cwd = info.HomeDir
			}
		}
	}
	trusted := false
	if cwd != "" {
		cwd, err = s.normalizeProjectPathInEnv(id, style, cwd)
		if err != nil {
			return ModelsSnapshot{}, err
		}
		store, err := resource.NewTrustStore(s.AgentDir())
		if err != nil {
			return ModelsSnapshot{}, err
		}
		trusted, _, err = store.GetForEnv(ctx, id, style, cwd)
		if err != nil {
			return ModelsSnapshot{}, err
		}
	}
	config := cloneProductionConfig(s.production)
	config.AgentDir, config.EnvironmentID, config.EnvManager = s.AgentDir(), id, s.envs
	runtime, err := app.OpenProductionModelRuntime(ctx, config, cwd, trusted)
	if err != nil {
		return ModelsSnapshot{}, err
	}
	return projectModels(ctx, runtime)
}

func projectModels(ctx context.Context, runtime *modelcatalog.Runtime) (ModelsSnapshot, error) {
	available, err := runtime.GetAvailable(normalizeContext(ctx))
	if err != nil {
		return ModelsSnapshot{}, err
	}
	visible := make([]modelcatalog.Model, 0, len(available))
	for _, candidate := range available {
		if runtime.ValidateRoute(candidate) == nil {
			visible = append(visible, candidate)
		}
	}
	snapshot := runtime.Snapshot()
	providerNames := make(map[string]string)
	for _, candidate := range runtime.GetProviders() {
		providerNames[candidate.ID()] = candidate.Name()
	}
	pins := make(map[string]provider.ThinkingLevel)
	warnings := []string{}
	if len(snapshot.Settings.EnabledModels) != 0 {
		scope := modelcatalog.ResolveModelScope(snapshot.Settings.EnabledModels, visible)
		if len(scope.ScopedModels) != 0 {
			visible = visible[:0]
			for _, scoped := range scope.ScopedModels {
				visible = append(visible, scoped.Model)
				if scoped.ThinkingLevel != nil {
					pins[scoped.Model.Provider+"/"+scoped.Model.ID] = *scoped.ThinkingLevel
				}
			}
		}
		for _, diagnostic := range scope.Diagnostics {
			warnings = append(warnings, diagnostic.Message)
		}
	}
	sort.SliceStable(visible, func(left, right int) bool {
		leftName := strings.ToLower(visible[left].Name)
		rightName := strings.ToLower(visible[right].Name)
		if leftName != rightName {
			return leftName < rightName
		}
		if visible[left].Provider != visible[right].Provider {
			return visible[left].Provider < visible[right].Provider
		}
		return visible[left].ID < visible[right].ID
	})
	result := ModelsSnapshot{
		Models: make([]AvailableModel, 0, len(visible)), ThinkingLevelPins: pins,
		ModelScopeWarnings: warnings,
	}
	if runtimeError := runtime.Error(); runtimeError != nil {
		result.Diagnostic = runtimeError.Error()
	}
	for _, candidate := range visible {
		entry := AvailableModel{
			Provider: candidate.Provider, ProviderName: providerNames[candidate.Provider],
			ID: candidate.ID, Name: candidate.Name,
			ThinkingLevelMap: cloneApplicationThinkingMap(candidate.ThinkingLevelMap),
		}
		if ref, refErr := candidate.Ref(); refErr == nil {
			entry.ThinkingLevels = ref.SupportedThinkingLevels()
			desired := candidate.PreferredThinkingLevel(snapshot.Settings.DefaultThinkingLevel)
			if pinned := pins[candidate.Provider+"/"+candidate.ID]; pinned != "" {
				desired = pinned
			}
			entry.DefaultThinkingLevel = ref.ClampThinkingLevel(desired)
		}
		result.Models = append(result.Models, entry)
		if result.DefaultModel == nil && candidate.Provider == snapshot.Settings.DefaultProvider && candidate.ID == snapshot.Settings.DefaultModel {
			result.DefaultModel = &ModelSelection{Provider: candidate.Provider, ModelID: candidate.ID}
		}
	}
	return result, nil
}

func (s *Service) ListModelProviders(ctx context.Context, cwd string) ([]ProviderAuthInfo, error) {
	ctx = normalizeContext(ctx)
	runtime, err := s.openModels(ctx, cwd)
	if err != nil {
		return nil, err
	}
	store, err := auth.NewStore(auth.Options{Path: filepath.Join(s.paths.AgentDir, "auth.json")})
	if err != nil {
		return nil, err
	}
	credentials, err := store.List(normalizeContext(ctx))
	if err != nil {
		return nil, err
	}
	credentialTypes := make(map[string]string, len(credentials))
	for _, credential := range credentials {
		credentialTypes[credential.ProviderID] = credential.Type
	}
	providers := runtime.GetProviders()
	result := make([]ProviderAuthInfo, 0, len(providers))
	for _, entry := range providers {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		check, checkErr := entry.CheckAuth(ctx)
		if checkErr != nil {
			if cause := context.Cause(ctx); cause != nil {
				return nil, cause
			}
			// Provider cards are an observational catalog. A broken credential for
			// one unrelated provider must not prevent users from seeing or managing
			// healthy providers. Deliberately omit the failed check (and its error,
			// which may describe local credential state) from this entry. Operations
			// that actually select a provider continue to resolve and return its auth
			// error through their normal strict paths.
			check = nil
		}
		configured, _ := runtime.Provider(entry.ID())
		supportsOAuth, oauthName := productionOAuthInfo(entry.ID())
		info := ProviderAuthInfo{
			ID: entry.ID(), Name: entry.Name(), Configured: check != nil,
			CredentialType: credentialTypes[entry.ID()], ModelCount: len(entry.GetModels()),
			SupportsAPIKey: !configured.Keyless, SupportsOAuth: supportsOAuth, OAuthName: oauthName,
			Builtin: modelcatalog.IsBuiltinProvider(entry.ID()),
			Enabled: runtime.ProviderSelectionEnabled(entry.ID()),
		}
		if check != nil {
			info.Source = check.Source
		}
		result = append(result, info)
	}
	return result, nil
}

func (s *Service) ListProviderModels(ctx context.Context, cwd, providerID string) ([]ProviderModelInfo, error) {
	runtime, err := s.openModels(ctx, cwd)
	if err != nil {
		return nil, err
	}
	entry, ok := runtime.GetProvider(providerID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownModelProvider, providerID)
	}
	result := make([]ProviderModelInfo, 0)
	for _, candidate := range entry.GetModels() {
		info := ProviderModelInfo{ID: candidate.ID, Name: candidate.Name, API: candidate.API,
			ContextWindow: candidate.ContextWindow, MaxTokens: candidate.MaxTokens, Reasoning: candidate.Reasoning}
		for _, input := range candidate.Input {
			if input == provider.InputImage {
				info.ImageInput = true
			}
		}
		result = append(result, info)
	}
	return result, nil
}

func (s *Service) SetBuiltinProviderEnabled(ctx context.Context, providerID string, update BuiltinProviderUpdate) error {
	if !modelcatalog.IsBuiltinProvider(providerID) {
		return fmt.Errorf("%w: %s is not builtin", ErrUnknownModelProvider, providerID)
	}
	if update.Only && !update.Enabled {
		return fmt.Errorf("%w: only requires enabled", ErrInvalidModelsConfig)
	}
	runtime, err := s.openModels(ctx, s.DefaultCWD())
	if err != nil {
		return err
	}
	return s.editModelProviders(ctx, func(providers map[string]json.RawMessage) error {
		for _, candidate := range runtime.GetProviders() {
			id := candidate.ID()
			if !modelcatalog.IsBuiltinProvider(id) || id != providerID && !update.Only {
				continue
			}
			config := make(map[string]json.RawMessage)
			if raw, exists := providers[id]; exists && (json.Unmarshal(raw, &config) != nil || config == nil) {
				return ErrInvalidModelsConfig
			}
			enabled := id == providerID && update.Enabled
			config["enabled"], _ = json.Marshal(enabled)
			providers[id], _ = json.Marshal(config)
		}
		return nil
	})
}

// WriteModelProvider updates one provider while retaining unrelated settings.
// A nil definition removes a custom provider from models.json.
func (s *Service) WriteModelProvider(ctx context.Context, providerID string, definition json.RawMessage) error {
	if definition == nil && modelcatalog.IsBuiltinProvider(providerID) {
		return fmt.Errorf("%w: cannot remove builtin provider", ErrInvalidModelsConfig)
	}
	if definition != nil {
		runtime, err := s.openModels(ctx, s.DefaultCWD())
		if err != nil {
			return err
		}
		if _, _, err := runtime.ParseProviderDraft(providerID, definition); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidModelsConfig, err)
		}
	}
	return s.editModelProviders(ctx, func(providers map[string]json.RawMessage) error {
		if definition == nil {
			delete(providers, providerID)
		} else {
			providers[providerID] = append(json.RawMessage(nil), definition...)
		}
		return nil
	})
}

func productionOAuthInfo(providerID string) (bool, string) {
	switch providerID {
	case auth.OpenAICodexProviderID:
		return true, "ChatGPT Plus/Pro"
	case auth.AnthropicProviderID:
		return true, "Anthropic (Claude Pro/Max)"
	default:
		return false, ""
	}
}

func (s *Service) SetProviderAPIKey(ctx context.Context, providerID, apiKey string) error {
	providerID, apiKey = strings.TrimSpace(providerID), strings.TrimSpace(apiKey)
	if providerID == "" || apiKey == "" {
		return fmt.Errorf("%w: provider and API key are required", ErrInvalidModelsConfig)
	}
	runtime, err := s.openModels(ctx, s.DefaultCWD())
	if err != nil {
		return err
	}
	if _, exists := runtime.GetProvider(providerID); !exists {
		return fmt.Errorf("%w: %s", ErrUnknownModelProvider, providerID)
	}
	configured, exists := runtime.Provider(providerID)
	if !exists || configured.Keyless {
		return fmt.Errorf("%w: %s", ErrProviderAuthUnsupported, providerID)
	}
	store, err := auth.NewStore(auth.Options{Path: filepath.Join(s.paths.AgentDir, "auth.json")})
	if err != nil {
		return err
	}
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	err = store.SetAPIKey(normalizeContext(ctx), providerID, apiKey, nil)
	if err == nil {
		s.publishConfiguration("", true, false)
	}
	return err
}

func (s *Service) DeleteProviderCredential(ctx context.Context, providerID, expectedType string) error {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return fmt.Errorf("%w: provider is required", ErrInvalidModelsConfig)
	}
	store, err := auth.NewStore(auth.Options{Path: filepath.Join(s.paths.AgentDir, "auth.json")})
	if err != nil {
		return err
	}
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	credential, exists, err := store.Read(normalizeContext(ctx), providerID)
	if err != nil || !exists {
		return err
	}
	if expectedType != "" && credential.Type != expectedType {
		return fmt.Errorf("%w: %s is authenticated with %s", ErrCredentialTypeMismatch, providerID, credential.Type)
	}
	err = store.Delete(normalizeContext(ctx), providerID)
	if err == nil {
		s.publishConfiguration("", true, false)
	}
	return err
}

func (s *Service) ReadModelsConfig(ctx context.Context) (ModelsConfigDocument, error) {
	if cause := context.Cause(normalizeContext(ctx)); cause != nil {
		return nil, cause
	}
	path := filepath.Join(s.paths.AgentDir, "models.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ModelsConfigDocument{"providers": json.RawMessage(`{}`)}, nil
	}
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxModelsConfigBytes {
		return nil, fmt.Errorf("%w: models.json exceeds %d bytes", ErrInvalidModelsConfig, maxModelsConfigBytes)
	}
	var document ModelsConfigDocument
	if err := json.Unmarshal(data, &document); err != nil || document == nil {
		return nil, fmt.Errorf("%w: models.json must contain a JSON object", ErrInvalidModelsConfig)
	}
	if _, exists := document["providers"]; !exists {
		document["providers"] = json.RawMessage(`{}`)
	}
	return cloneModelsConfigDocument(document), nil
}

func (s *Service) editModelProviders(ctx context.Context, edit func(map[string]json.RawMessage) error) error {
	return s.commitModelsConfig(ctx, func() (ModelsConfigDocument, error) {
		document, err := s.ReadModelsConfig(ctx)
		if err != nil {
			return nil, err
		}
		var providers map[string]json.RawMessage
		if json.Unmarshal(document["providers"], &providers) != nil || providers == nil {
			return nil, ErrInvalidModelsConfig
		}
		if err := edit(providers); err != nil {
			return nil, err
		}
		document["providers"], err = json.Marshal(providers)
		return document, err
	})
}

func (s *Service) WriteModelsConfig(ctx context.Context, document ModelsConfigDocument) error {
	return s.commitModelsConfig(ctx, func() (ModelsConfigDocument, error) { return document, nil })
}

// A partial edit must read the current document under the same lock as its
// write. Session reloads run after publication, without holding the file lock.
func (s *Service) commitModelsConfig(ctx context.Context, build func() (ModelsConfigDocument, error)) error {
	ctx = normalizeContext(ctx)
	unlock, err := filelock.Acquire(ctx, filepath.Join(s.paths.AgentDir, "models.json.lock"))
	if err != nil {
		return err
	}
	document, err := build()
	if err == nil {
		err = s.writeModelsConfigLocked(ctx, document)
	}
	unlock()
	if err != nil {
		return err
	}
	return s.refreshModelConfiguration(ctx)
}

func (s *Service) writeModelsConfigLocked(ctx context.Context, document ModelsConfigDocument) error {
	if cause := context.Cause(normalizeContext(ctx)); cause != nil {
		return cause
	}
	if document == nil {
		return fmt.Errorf("%w: root must be an object", ErrInvalidModelsConfig)
	}
	providers, exists := document["providers"]
	if !exists {
		providers = json.RawMessage(`{}`)
		document = cloneModelsConfigDocument(document)
		document["providers"] = providers
	}
	var providerObject map[string]json.RawMessage
	if json.Unmarshal(providers, &providerObject) != nil || providerObject == nil {
		return fmt.Errorf("%w: providers must be an object", ErrInvalidModelsConfig)
	}
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return fmt.Errorf("%w: encode models.json", ErrInvalidModelsConfig)
	}
	encoded = append(encoded, '\n')
	if int64(len(encoded)) > maxModelsConfigBytes {
		return fmt.Errorf("%w: models.json exceeds %d bytes", ErrInvalidModelsConfig, maxModelsConfigBytes)
	}
	if err := os.MkdirAll(s.paths.AgentDir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.paths.AgentDir, "models.json"), encoded, 0o600)
}

// Refresh future selection only. AgentState keeps the current model, queues and
// running provider call. Finish notifying readers even if the caller disconnects.
func (s *Service) refreshModelConfiguration(ctx context.Context) error {
	ctx = context.WithoutCancel(normalizeContext(ctx))
	var err error
	for _, managed := range s.activeSessions() {
		if managed.external != nil {
			continue
		}
		if services := managed.session.Runtime().Services(); services != nil && services.ModelRuntime != nil {
			err = errors.Join(err, services.ModelRuntime.Reload(ctx))
		}
	}
	s.publishConfiguration("", true, false)
	return err
}

func cloneApplicationThinkingMap(values map[provider.ThinkingLevel]*string) map[provider.ThinkingLevel]*string {
	if len(values) == 0 {
		return nil
	}
	result := make(map[provider.ThinkingLevel]*string, len(values))
	for level, value := range values {
		if value == nil {
			result[level] = nil
			continue
		}
		copy := *value
		result[level] = &copy
	}
	return result
}

func cloneModelsConfigDocument(document ModelsConfigDocument) ModelsConfigDocument {
	result := make(ModelsConfigDocument, len(document))
	for key, value := range document {
		result[key] = append(json.RawMessage(nil), value...)
	}
	return result
}
