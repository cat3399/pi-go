package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/env"
	modelcatalog "github.com/cat3399/pi-go/internal/model"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
)

type RuntimeSettingsScope string

const (
	SettingsScopeGlobal  RuntimeSettingsScope = "global"
	SettingsScopeProject RuntimeSettingsScope = "project"
)

var ErrInvalidRuntimeSettings = errors.New("invalid runtime settings")

type ThinkingBudgetsView struct {
	Minimal *uint64 `json:"minimal,omitempty"`
	Low     *uint64 `json:"low,omitempty"`
	Medium  *uint64 `json:"medium,omitempty"`
	High    *uint64 `json:"high,omitempty"`
}

type ProviderRetrySettingsView struct {
	TimeoutMS       *uint64 `json:"timeoutMs,omitempty"`
	MaxRetries      *uint64 `json:"maxRetries,omitempty"`
	MaxRetryDelayMS *uint64 `json:"maxRetryDelayMs,omitempty"`
}

type RetrySettingsView struct {
	Enabled     *bool                     `json:"enabled,omitempty"`
	MaxRetries  *uint64                   `json:"maxRetries,omitempty"`
	BaseDelayMS *uint64                   `json:"baseDelayMs,omitempty"`
	Provider    ProviderRetrySettingsView `json:"provider,omitempty"`
}

type RuntimeSettingsView struct {
	DefaultProvider           string                             `json:"defaultProvider,omitempty"`
	DefaultModel              string                             `json:"defaultModel,omitempty"`
	DefaultThinkingLevel      provider.ThinkingLevel             `json:"defaultThinkingLevel,omitempty"`
	Theme                     string                             `json:"theme,omitempty"`
	Transport                 provider.Transport                 `json:"transport,omitempty"`
	SteeringMode              string                             `json:"steeringMode,omitempty"`
	FollowUpMode              string                             `json:"followUpMode,omitempty"`
	ShellPath                 string                             `json:"shellPath,omitempty"`
	ShellCommandPrefix        string                             `json:"shellCommandPrefix,omitempty"`
	EnabledModels             []string                           `json:"enabledModels,omitempty"`
	Skills                    []string                           `json:"skills,omitempty"`
	Prompts                   []string                           `json:"prompts,omitempty"`
	Images                    modelcatalog.ImageSettings         `json:"images"`
	ThinkingBudgets           ThinkingBudgetsView                `json:"thinkingBudgets"`
	Compaction                modelcatalog.CompactionSettings    `json:"compaction"`
	BranchSummary             modelcatalog.BranchSummarySettings `json:"branchSummary"`
	Retry                     RetrySettingsView                  `json:"retry"`
	HTTPIdleTimeoutMS         *uint64                            `json:"httpIdleTimeoutMs,omitempty"`
	WebsocketConnectTimeoutMS *uint64                            `json:"websocketConnectTimeoutMs,omitempty"`
}

type RuntimeSettingsSnapshot struct {
	Global           RuntimeSettingsView `json:"global"`
	Project          RuntimeSettingsView `json:"project"`
	Effective        RuntimeSettingsView `json:"effective"`
	ProjectTrusted   bool                `json:"projectTrusted"`
	RequiresTrust    bool                `json:"requiresTrust"`
	GlobalError      string              `json:"globalError,omitempty"`
	ProjectError     string              `json:"projectError,omitempty"`
	ModelSourceError string              `json:"modelSourceError,omitempty"`
}

func (s *Service) openWorkspaceModelRuntime(ctx context.Context, envID, cwd string) (*modelcatalog.Runtime, string, bool, bool, error) {
	if s == nil {
		return nil, "", false, false, errors.New("application service is unavailable")
	}
	ctx = normalizeContext(ctx)
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return nil, "", false, false, err
	}
	if normID == env.LocalID {
		trimmed := strings.TrimSpace(cwd)
		if trimmed == "" {
			trimmed = s.DefaultCWD()
		}
		resolved, valErr := ValidateCWD(trimmed)
		if valErr != nil {
			fallback := strings.TrimSpace(s.DefaultCWD())
			if fallback == "" || fallback == trimmed {
				return nil, "", false, false, valErr
			}
			resolved, valErr = ValidateCWD(fallback)
			if valErr != nil {
				return nil, "", false, false, valErr
			}
		}
		trust, trustErr := s.ProjectTrust(ctx, env.LocalID, resolved)
		if trustErr != nil {
			return nil, "", false, false, trustErr
		}
		config := cloneProductionConfig(s.production)
		config.AgentDir = s.paths.AgentDir
		rt, openErr := app.OpenProductionModelRuntime(ctx, config, resolved, trust.Trusted)
		if openErr != nil {
			return nil, "", false, false, openErr
		}
		return rt, resolved, trust.Trusted, trust.RequiresTrust, nil
	}

	style := s.envPathStyleNoIO(normID, cwd)
	if strings.TrimSpace(cwd) == "" {
		if info, ok := s.GetEnvironment(normID); ok {
			cwd = info.DefaultCWD
			if cwd == "" {
				cwd = info.HomeDir
			}
		}
	}
	trusted := false
	requiresTrust := false
	resolvedCWD := strings.TrimSpace(cwd)
	if resolvedCWD != "" {
		resolvedCWD, err = s.normalizeProjectPathInEnv(normID, style, resolvedCWD)
		if err != nil {
			return nil, "", false, false, err
		}
		if status, statusErr := s.ProjectTrust(ctx, normID, resolvedCWD); statusErr == nil {
			trusted = status.Trusted
			requiresTrust = status.RequiresTrust
		} else {
			store, storeErr := resource.NewTrustStore(s.AgentDir())
			if storeErr != nil {
				return nil, "", false, false, storeErr
			}
			trusted, _, err = store.GetForEnv(ctx, normID, style, resolvedCWD)
			if err != nil {
				return nil, "", false, false, err
			}
		}
	}
	config := cloneProductionConfig(s.production)
	config.AgentDir = s.AgentDir()
	config.EnvironmentID = normID
	config.EnvManager = s.envs
	rt, err := app.OpenProductionModelRuntime(ctx, config, resolvedCWD, trusted)
	if err != nil {
		return nil, "", false, false, err
	}
	return rt, resolvedCWD, trusted, requiresTrust, nil
}

func (s *Service) GetRuntimeSettings(ctx context.Context, envID, cwd string) (RuntimeSettingsSnapshot, error) {
	rt, _, trusted, requiresTrust, err := s.openWorkspaceModelRuntime(ctx, envID, cwd)
	if err != nil {
		return RuntimeSettingsSnapshot{}, err
	}
	return projectRuntimeSettingsSnapshot(rt, trusted, requiresTrust), nil
}

func (s *Service) SaveRuntimeSettings(
	ctx context.Context,
	scope RuntimeSettingsScope,
	envID, cwd string,
	update RuntimeSettingsView,
) (RuntimeSettingsSnapshot, error) {
	ctx = normalizeContext(ctx)
	if scope == "" {
		scope = SettingsScopeGlobal
	}
	if scope != SettingsScopeGlobal && scope != SettingsScopeProject {
		return RuntimeSettingsSnapshot{}, fmt.Errorf("%w: scope must be global or project", ErrInvalidRuntimeSettings)
	}
	rt, resolvedCWD, trusted, requiresTrust, err := s.openWorkspaceModelRuntime(ctx, envID, cwd)
	if err != nil {
		return RuntimeSettingsSnapshot{}, err
	}
	apply := func(target *modelcatalog.Settings) error {
		*target = settingsFromRuntimeView(update)
		return nil
	}
	var saveErr error
	if scope == SettingsScopeProject {
		if !trusted {
			return RuntimeSettingsSnapshot{}, fmt.Errorf("%w: project must be trusted before saving project settings", os.ErrPermission)
		}
		saveErr = rt.SetProjectSettings(ctx, apply)
	} else {
		saveErr = rt.SetGlobalSettings(ctx, apply)
	}
	if saveErr != nil {
		var diag modelcatalog.Diagnostic
		if errors.As(saveErr, &diag) || errors.Is(saveErr, modelcatalog.ErrInvalidConfig) {
			return RuntimeSettingsSnapshot{}, fmt.Errorf("%w: %w", ErrInvalidRuntimeSettings, saveErr)
		}
		return RuntimeSettingsSnapshot{}, saveErr
	}
	notifyScope := ""
	if scope == SettingsScopeProject {
		notifyScope = resolvedCWD
	}
	_ = s.refreshRuntimeAndResources(ctx, notifyScope)
	return projectRuntimeSettingsSnapshot(rt, trusted, requiresTrust), nil
}

func (s *Service) refreshRuntimeAndResources(ctx context.Context, scopeCWD string) error {
	ctx = context.WithoutCancel(normalizeContext(ctx))
	var err error
	for _, managed := range s.activeSessions() {
		if managed.external != nil {
			continue
		}
		services := managed.session.Runtime().Services()
		if services == nil {
			continue
		}
		if services.ModelRuntime != nil {
			err = errors.Join(err, services.ModelRuntime.Reload(ctx))
		}
		if services.ResourceService != nil && services.ModelRuntime != nil {
			settings := services.ModelRuntime.Snapshot().Settings
			err = errors.Join(err, services.ResourceService.ReloadAdditionalPaths(ctx, settings.Skills, settings.Prompts))
		}
	}
	s.publishConfiguration(scopeCWD, true, true)
	return err
}

func projectRuntimeSettingsSnapshot(rt *modelcatalog.Runtime, trusted, requiresTrust bool) RuntimeSettingsSnapshot {
	layers := rt.SettingsLayers()
	result := RuntimeSettingsSnapshot{
		Global:         runtimeViewFromSettings(layers.Global),
		Project:        runtimeViewFromSettings(layers.Project),
		Effective:      runtimeViewFromSettings(layers.Effective),
		ProjectTrusted: trusted,
		RequiresTrust:  requiresTrust,
	}
	if layers.GlobalError != nil {
		result.GlobalError = layers.GlobalError.Error()
	}
	if layers.ProjectError != nil {
		result.ProjectError = layers.ProjectError.Error()
	}
	if modelErr := rt.ModelSourceError(); modelErr != nil {
		result.ModelSourceError = modelErr.Error()
	}
	return result
}

func runtimeViewFromSettings(value modelcatalog.Settings) RuntimeSettingsView {
	return RuntimeSettingsView{
		DefaultProvider:      value.DefaultProvider,
		DefaultModel:         value.DefaultModel,
		DefaultThinkingLevel: value.DefaultThinkingLevel,
		Theme:                value.Theme,
		Transport:            value.Transport,
		SteeringMode:         value.SteeringMode,
		FollowUpMode:         value.FollowUpMode,
		ShellPath:            value.ShellPath,
		ShellCommandPrefix:   value.ShellCommandPrefix,
		EnabledModels:        append([]string(nil), value.EnabledModels...),
		Skills:               append([]string(nil), value.Skills...),
		Prompts:              append([]string(nil), value.Prompts...),
		Images: modelcatalog.ImageSettings{
			AutoResize:  cloneBoolPointer(value.Images.AutoResize),
			BlockImages: cloneBoolPointer(value.Images.BlockImages),
		},
		ThinkingBudgets: ThinkingBudgetsView{
			Minimal: cloneUint64Pointer(value.ThinkingBudgets.Minimal),
			Low:     cloneUint64Pointer(value.ThinkingBudgets.Low),
			Medium:  cloneUint64Pointer(value.ThinkingBudgets.Medium),
			High:    cloneUint64Pointer(value.ThinkingBudgets.High),
		},
		Compaction: modelcatalog.CompactionSettings{
			Enabled:          cloneBoolPointer(value.Compaction.Enabled),
			ReminderAtTokens: cloneUint64Pointer(value.Compaction.ReminderAtTokens),
			HandoffAtTokens:  cloneUint64Pointer(value.Compaction.HandoffAtTokens),
			ReserveTokens:    cloneUint64Pointer(value.Compaction.ReserveTokens),
			KeepRecentTokens: cloneUint64Pointer(value.Compaction.KeepRecentTokens),
		},
		BranchSummary: modelcatalog.BranchSummarySettings{
			ReserveTokens: cloneUint64Pointer(value.BranchSummary.ReserveTokens),
			SkipPrompt:    cloneBoolPointer(value.BranchSummary.SkipPrompt),
		},
		Retry: RetrySettingsView{
			Enabled:     cloneBoolPointer(value.Retry.Enabled),
			MaxRetries:  cloneUint64Pointer(value.Retry.MaxRetries),
			BaseDelayMS: cloneUint64Pointer(value.Retry.BaseDelayMS),
			Provider: ProviderRetrySettingsView{
				TimeoutMS:       cloneUint64Pointer(value.Retry.Provider.TimeoutMS),
				MaxRetries:      cloneUint64Pointer(value.Retry.Provider.MaxRetries),
				MaxRetryDelayMS: cloneUint64Pointer(value.Retry.Provider.MaxRetryDelayMS),
			},
		},
		HTTPIdleTimeoutMS:         cloneUint64Pointer(value.HTTPIdleTimeoutMS),
		WebsocketConnectTimeoutMS: cloneUint64Pointer(value.WebsocketConnectTimeoutMS),
	}
}

func settingsFromRuntimeView(view RuntimeSettingsView) modelcatalog.Settings {
	var enabledModels []string
	for _, item := range view.EnabledModels {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			enabledModels = append(enabledModels, trimmed)
		}
	}
	var skills []string
	for _, item := range view.Skills {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			skills = append(skills, trimmed)
		}
	}
	var prompts []string
	for _, item := range view.Prompts {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			prompts = append(prompts, trimmed)
		}
	}
	return modelcatalog.Settings{
		DefaultProvider:      strings.TrimSpace(view.DefaultProvider),
		DefaultModel:         strings.TrimSpace(view.DefaultModel),
		DefaultThinkingLevel: provider.ThinkingLevel(strings.TrimSpace(string(view.DefaultThinkingLevel))),
		Theme:                strings.TrimSpace(view.Theme),
		Transport:            provider.Transport(strings.TrimSpace(string(view.Transport))),
		SteeringMode:         strings.TrimSpace(view.SteeringMode),
		FollowUpMode:         strings.TrimSpace(view.FollowUpMode),
		ShellPath:            strings.TrimSpace(view.ShellPath),
		ShellCommandPrefix:   strings.TrimSpace(view.ShellCommandPrefix),
		EnabledModels:        enabledModels,
		Skills:               skills,
		Prompts:              prompts,
		Images: modelcatalog.ImageSettings{
			AutoResize:  cloneBoolPointer(view.Images.AutoResize),
			BlockImages: cloneBoolPointer(view.Images.BlockImages),
		},
		ThinkingBudgets: modelcatalog.ThinkingBudgetSettings{
			Minimal: cloneUint64Pointer(view.ThinkingBudgets.Minimal),
			Low:     cloneUint64Pointer(view.ThinkingBudgets.Low),
			Medium:  cloneUint64Pointer(view.ThinkingBudgets.Medium),
			High:    cloneUint64Pointer(view.ThinkingBudgets.High),
		},
		Compaction: modelcatalog.CompactionSettings{
			Enabled:          cloneBoolPointer(view.Compaction.Enabled),
			ReminderAtTokens: cloneUint64Pointer(view.Compaction.ReminderAtTokens),
			HandoffAtTokens:  cloneUint64Pointer(view.Compaction.HandoffAtTokens),
			ReserveTokens:    cloneUint64Pointer(view.Compaction.ReserveTokens),
			KeepRecentTokens: cloneUint64Pointer(view.Compaction.KeepRecentTokens),
		},
		BranchSummary: modelcatalog.BranchSummarySettings{
			ReserveTokens: cloneUint64Pointer(view.BranchSummary.ReserveTokens),
			SkipPrompt:    cloneBoolPointer(view.BranchSummary.SkipPrompt),
		},
		Retry: modelcatalog.RetrySettings{
			Enabled:     cloneBoolPointer(view.Retry.Enabled),
			MaxRetries:  cloneUint64Pointer(view.Retry.MaxRetries),
			BaseDelayMS: cloneUint64Pointer(view.Retry.BaseDelayMS),
			Provider: modelcatalog.ProviderRetrySettings{
				TimeoutMS:       cloneUint64Pointer(view.Retry.Provider.TimeoutMS),
				MaxRetries:      cloneUint64Pointer(view.Retry.Provider.MaxRetries),
				MaxRetryDelayMS: cloneUint64Pointer(view.Retry.Provider.MaxRetryDelayMS),
			},
		},
		HTTPIdleTimeoutMS:         cloneUint64Pointer(view.HTTPIdleTimeoutMS),
		WebsocketConnectTimeoutMS: cloneUint64Pointer(view.WebsocketConnectTimeoutMS),
	}
}
