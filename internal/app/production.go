package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/auth"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/installation"
	modelcatalog "github.com/cat3399/pi-go/internal/model"
	"github.com/cat3399/pi-go/internal/product"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
	agentruntime "github.com/cat3399/pi-go/internal/runtime"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/terminal"
	"github.com/cat3399/pi-go/internal/tool"
)

const (
	openAIProviderID     = provider.OpenAIProviderID
	openAIResponsesAPI   = provider.OpenAIResponsesAPI
	openAICompletionsAPI = provider.OpenAICompletionsAPI
)

// ProductionConfig contains process-owned inputs and deterministic adapter
// seams. Ordinary users select only the documented CLI/config sources; these
// fields do not create hidden release flags or provider fallbacks.
type ProductionConfig struct {
	WorkingDir    string
	AgentDir      string
	DocsDir       string
	Environment   []string
	SourceBundles []installation.SourceBundle
	// EnvManager is an optional shared execution-environment manager (for
	// example owned by application.Service). When nil, each opened session
	// constructs a runtime-owned manager for AgentDir and closes it on shutdown.
	EnvManager *env.Manager
	// EnvironmentID selects the primary execution environment for newly created
	// sessions. Empty defaults to env.LocalID ("local").
	EnvironmentID string
	// AttachSession mounts optional host adapters after core construction.
	// Adapters register their cleanup with the session they borrow.
	AttachSession func(current *agent.AgentSession, agentDir, docsDir string) error

	OpenAIHTTPClient provider.HTTPDoer
	OpenAIClock      provider.Clock
	// Provider-specific clients fall back to OpenAIHTTPClient when omitted so
	// existing embedders can keep one transport seam while tests can isolate
	// dialects independently.
	AzureOpenAIHTTPClient provider.HTTPDoer
	AzureOpenAIClock      provider.Clock
	OpenAICodexHTTPClient provider.HTTPDoer
	OpenAICodexClock      provider.Clock
	AnthropicHTTPClient   provider.HTTPDoer
	AnthropicClock        provider.Clock
	// OpenAIOAuthHTTPClient/BaseURL configure the independent OpenAI Codex
	// OAuth token service. Empty values use auth.openai.com.
	OpenAIOAuthHTTPClient *http.Client
	OpenAIOAuthBaseURL    string
	OpenAIOAuthClock      func() time.Time
	// Anthropic OAuth seams cover Claude Pro/Max token exchange. Login UI is
	// outside production assembly, but stored credentials refresh here.
	AnthropicOAuthHTTPClient *http.Client
	AnthropicOAuthTokenURL   string
	AnthropicOAuthClock      func() time.Time

	SessionID         string
	SessionNow        session.Clock
	NewSessionEntryID session.IDGenerator
	AgentNow          func() time.Time
	SettlementTimeout time.Duration
	// Hooks is the transport-neutral extension contract wired into the same
	// AgentSession path used by injected application dependencies. Loading or
	// discovering extensions remains outside production assembly.
	Hooks agent.Hooks

	BashRunner            tool.Runner
	BashShellPath         string
	BashArtifactDirectory string
	BashMaxOutputLines    int
	BashMaxOutputBytes    int
}

// ProductionPaths is the normalized filesystem scope shared by long-lived
// product surfaces before they open any AgentSession. Resolving these paths is
// read-only; it does not create an agent directory or session.
type ProductionPaths struct {
	WorkingDir string
	AgentDir   string
}

// ResolveProductionPaths exposes production's canonical cwd/agent-dir rules to
// in-process surfaces such as WebUI. This prevents each surface from inventing
// its own directory or relative-path behavior.
func ResolveProductionPaths(config ProductionConfig) (ProductionPaths, error) {
	rawEnvID := strings.TrimSpace(config.EnvironmentID)
	if rawEnvID != "" {
		if err := env.ValidateID(rawEnvID); err != nil {
			return ProductionPaths{}, fmt.Errorf("%w: environment ID: %w", ErrInvalidProductionConfig, err)
		}
	}
	envID := env.NormalizeID(rawEnvID)
	environment := config.Environment
	if environment == nil {
		environment = os.Environ()
	}
	if envID != env.LocalID {
		hostBaseDir, err := os.Getwd()
		if err != nil {
			hostBaseDir = "."
		}
		agentDir, err := product.ResolveAgentDirectory(config.AgentDir, hostBaseDir, environment)
		if err != nil {
			return ProductionPaths{}, fmt.Errorf("%w: agent directory: %w", ErrInvalidProductionConfig, err)
		}
		return ProductionPaths{WorkingDir: strings.TrimSpace(config.WorkingDir), AgentDir: agentDir}, nil
	}
	workingDir, err := resolveWorkingDirectory(config.WorkingDir)
	if err != nil {
		return ProductionPaths{}, fmt.Errorf("%w: %w", ErrInvalidProductionConfig, err)
	}
	agentDir, err := product.ResolveAgentDirectory(config.AgentDir, workingDir, environment)
	if err != nil {
		return ProductionPaths{}, fmt.Errorf("%w: agent directory: %w", ErrInvalidProductionConfig, err)
	}
	return ProductionPaths{WorkingDir: workingDir, AgentDir: agentDir}, nil
}

// RunProduction admits product-facing model/auth flags, resolves the fixed
// OpenAI production configuration, and then executes the exact same lifecycle
// path as Run. Static argument/path assembly happens first; cwd-bound services
// are deliberately constructed only after the session manager is selected.
func RunProduction(
	ctx context.Context,
	config ProductionConfig,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	return runApplication(ctx, args, stdout, stderr, func(
		ctx context.Context,
		parsed options,
	) (runtimeDependencies, error) {
		return assembleProductionRuntime(ctx, config, parsed)
	})
}

func assembleProductionRuntime(
	ctx context.Context,
	config ProductionConfig,
	parsed options,
) (runtimeDependencies, error) {
	if cause := context.Cause(ctx); cause != nil {
		return runtimeDependencies{}, fmt.Errorf("production assembly cancelled: %w", cause)
	}
	explicitEnvID := strings.TrimSpace(config.EnvironmentID)
	if parsed.envID != "" {
		explicitEnvID = strings.TrimSpace(parsed.envID)
		config.EnvironmentID = explicitEnvID
	}
	explicitWorkingDir := strings.TrimSpace(config.WorkingDir)
	paths, err := PrepareProduction(ctx, config)
	if err != nil {
		return runtimeDependencies{}, err
	}
	workingDir := paths.WorkingDir
	environment := config.Environment
	if environment == nil {
		environment = os.Environ()
	} else {
		environment = append([]string(nil), environment...)
	}
	ambientEnvironment := environmentMap(environment)
	agentDir := paths.AgentDir
	sessionClock := config.SessionNow
	if sessionClock == nil {
		sessionClock = time.Now
	}
	createdAt := sessionClock()
	if createdAt.IsZero() {
		return runtimeDependencies{}, fmt.Errorf("%w: default session timestamp is zero", ErrInvalidProductionConfig)
	}
	sessionID := config.SessionID
	if sessionID == "" {
		sessionID, err = session.NewSessionID(createdAt)
		if err != nil {
			return runtimeDependencies{}, fmt.Errorf("%w: generate default session ID: %w", ErrInvalidProductionConfig, err)
		}
	}
	if err := validateProductionSessionID(sessionID); err != nil {
		return runtimeDependencies{}, err
	}
	envID := env.NormalizeID(config.EnvironmentID)
	hostWorkingDir := workingDir
	pathStyle := env.LocalPathStyle()
	effectiveEnvManager := config.EnvManager
	var ownedEnv *handoffEnvManager
	if envID != env.LocalID {
		if wd, wdErr := os.Getwd(); wdErr == nil && wd != "" {
			hostWorkingDir = wd
		} else {
			hostWorkingDir = "."
		}
		pathStyle = ""
		probeMgr := effectiveEnvManager
		if probeMgr == nil {
			if createdMgr, mgrErr := env.NewManager(env.ManagerOptions{
				AgentDir: agentDir,
				LocalCWD: hostWorkingDir,
			}); mgrErr == nil {
				ownedEnv = newHandoffEnvManager(createdMgr)
				effectiveEnvManager = createdMgr
				probeMgr = createdMgr
			}
		}
		needsNewSessionHeader := parsed.sessionPath == ""
		if !needsNewSessionHeader {
			if _, statErr := os.Stat(parsed.sessionPath); errors.Is(statErr, os.ErrNotExist) {
				needsNewSessionHeader = true
			}
		}
		if probeMgr != nil {
			if info, ok := probeMgr.GetInfo(envID); ok {
				if info.Status == env.StatusOnline {
					pathStyle = info.PathStyle
				}
				if workingDir == "" {
					workingDir = info.DefaultCWD
				}
				if workingDir == "" {
					workingDir = info.HomeDir
				}
			}
			if (workingDir == "" || pathStyle == "") && needsNewSessionHeader {
				if drv, acqErr := probeMgr.Acquire(ctx, envID); acqErr == nil {
					pathStyle = drv.PathStyle()
					if workingDir == "" {
						if resolved, resErr := env.ResolveEnvPath(ctx, drv, "", ""); resErr == nil {
							workingDir = resolved
						}
					}
				}
			}
			if pathStyle == "" {
				if info, ok := probeMgr.GetInfo(envID); ok && info.PathStyle != "" {
					pathStyle = info.PathStyle
				}
			}
		} else if workingDir == "" {
			if cfgs, cfgErr := env.LoadConfigs(agentDir); cfgErr == nil {
				for _, cfg := range cfgs {
					if cfg.ID == envID && cfg.DefaultCWD != "" {
						workingDir = cfg.DefaultCWD
						break
					}
				}
			}
		}
	}
	defaultPath := productionSessionPathFactoryForEnv(agentDir, envID, pathStyle, createdAt, sessionID)
	documentation, err := productionDocumentation(ctx, config, paths)
	if err != nil {
		if ownedEnv != nil {
			_ = ownedEnv.closeIfUnused()
		}
		return runtimeDependencies{}, err
	}
	plan := productionRuntimePlan{
		config: config, parsed: parsed, agentDir: agentDir, docsDir: documentation.DocsPath, readmePath: documentation.ReadmePath,
		hostWorkingDir: hostWorkingDir, environment: environment, ambientEnvironment: ambientEnvironment,
		ownedEnv: ownedEnv,
	}
	var closeOwned func() error
	if ownedEnv != nil {
		closeOwned = ownedEnv.closeIfUnused
	}
	return runtimeDependencies{
		workingDir: workingDir, hostWorkingDir: hostWorkingDir, environmentID: envID,
		explicitEnvironmentID: explicitEnvID, explicitWorkingDir: explicitWorkingDir,
		pathStyle:  pathStyle,
		envManager: effectiveEnvManager, closeOwned: closeOwned, agentDir: agentDir, defaultSessionPath: defaultPath,
		sessionID: sessionID, sessionNow: sessionClock, sessionCreateTime: createdAt,
		newSessionEntryID: config.NewSessionEntryID, factory: plan.create,
	}, nil
}

type productionRuntimePlan struct {
	config             ProductionConfig
	parsed             options
	agentDir           string
	docsDir            string
	readmePath         string
	hostWorkingDir     string
	environment        []string
	ambientEnvironment map[string]string
	ownedEnv           *handoffEnvManager
}

func (p productionRuntimePlan) effectiveArtifactDir() string {
	if strings.TrimSpace(p.config.BashArtifactDirectory) != "" {
		return p.config.BashArtifactDirectory
	}
	if strings.TrimSpace(p.agentDir) == "" {
		return ""
	}
	return filepath.Join(p.agentDir, "artifacts")
}

func (p productionRuntimePlan) toolRuntimeOptions(cwd string, settings modelcatalog.Settings) (productionToolRuntimeOptions, error) {
	return p.toolRuntimeOptionsForEnv(nil, env.LocalID, cwd, settings)
}

func (p productionRuntimePlan) toolRuntimeOptionsForEnv(
	envManager *env.Manager,
	envID string,
	cwd string,
	settings modelcatalog.Settings,
) (productionToolRuntimeOptions, error) {
	autoResizeImages := settings.Images.AutoResizeOrDefault()
	artifactDir := p.effectiveArtifactDir()
	normalizedID := env.NormalizeID(envID)
	var envResolver func(ctx context.Context) (env.Driver, error)
	if envManager != nil {
		targetID := normalizedID
		envResolver = func(ctx context.Context) (env.Driver, error) {
			return envManager.Acquire(ctx, targetID)
		}
	}
	if normalizedID != env.LocalID {
		// CRITICAL SECURITY INVARIANT: Never pass Core's p.environment or
		// os.Environ() into non-local BashOptions. Leave ShellPath and
		// CommandPrefix unset so every execution reads live config from the
		// freshly acquired driver via EnvResolver (including Config.Env).
		return productionToolRuntimeOptions{
			Bash: tool.BashOptions{
				WorkingDir:        cwd,
				EnvResolver:       envResolver,
				EnvID:             normalizedID,
				Environment:       nil,
				ArtifactDirectory: artifactDir,
				MaxOutputLines:    p.config.BashMaxOutputLines,
				MaxOutputBytes:    p.config.BashMaxOutputBytes,
			},
			Filesystem: tool.FilesystemOptions{
				WorkingDir:       cwd,
				EnvResolver:      envResolver,
				EnvID:            normalizedID,
				AutoResizeImages: &autoResizeImages,
			},
		}, nil
	}
	shellPath := p.config.BashShellPath
	if shellPath == "" {
		shellPath = settings.ShellPath
	}
	resolvedShellPath, err := resolveProductionShellPath(shellPath)
	if err != nil {
		return productionToolRuntimeOptions{}, err
	}
	commandPrefix := settings.ShellCommandPrefix
	if p.config.BashRunner != nil && envManager != nil {
		if info, ok := envManager.GetInfo(env.LocalID); ok {
			if resolvedShellPath == "" {
				resolvedShellPath, err = resolveProductionShellPath(info.Config.ShellPath)
				if err != nil {
					return productionToolRuntimeOptions{}, err
				}
			}
			if commandPrefix == "" {
				commandPrefix = info.Config.CommandPrefix
			}
		}
	}
	localEnv := append([]string(nil), p.environment...)
	return productionToolRuntimeOptions{
		Bash: tool.BashOptions{
			WorkingDir:        cwd,
			EnvResolver:       envResolver,
			EnvID:             env.LocalID,
			Environment:       localEnv,
			Runner:            p.config.BashRunner,
			ShellPath:         resolvedShellPath,
			CommandPrefix:     commandPrefix,
			ArtifactDirectory: artifactDir,
			MaxOutputLines:    p.config.BashMaxOutputLines,
			MaxOutputBytes:    p.config.BashMaxOutputBytes,
		},
		Filesystem: tool.FilesystemOptions{
			WorkingDir:       cwd,
			EnvResolver:      envResolver,
			EnvID:            env.LocalID,
			AutoResizeImages: &autoResizeImages,
		},
	}, nil
}

func (p productionRuntimePlan) terminalDefaultsForEnv(
	envManager *env.Manager,
	envID string,
	cwd string,
	settings modelcatalog.Settings,
) (terminal.Defaults, error) {
	normalizedID := env.NormalizeID(envID)
	if normalizedID != env.LocalID {
		// CRITICAL SECURITY INVARIANT: Never forward Core host environment to
		// non-local terminals. Leave Shell/Environment empty so
		// terminal.Service reads live Config.ShellPath and Config.Env from the
		// driver acquired via ResolveDriver.
		return terminal.Defaults{
			CWD:           cwd,
			EnvironmentID: normalizedID,
		}, nil
	}
	opts, err := p.toolRuntimeOptionsForEnv(envManager, env.LocalID, cwd, settings)
	if err != nil {
		return terminal.Defaults{}, err
	}
	return terminal.Defaults{
		CWD:           cwd,
		Shell:         opts.Bash.ShellPath,
		Environment:   opts.Bash.Environment,
		EnvironmentID: env.LocalID,
	}, nil
}

func (p productionRuntimePlan) buildToolRuntimeForEnv(
	envManager *env.Manager,
	envID string,
	cwd string,
	settings modelcatalog.Settings,
	terminals *terminal.Service,
	controlTool *controlToolBundle,
) (agent.ToolExecutor, []provider.ToolDefinition, []resource.Tool, agent.StandaloneBashExecutor, error) {
	options, err := p.toolRuntimeOptionsForEnv(envManager, envID, cwd, settings)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	options.Terminals = terminals
	options.ControlTool = controlTool
	return buildProductionToolRuntime(options)
}

func (p productionRuntimePlan) buildStandaloneBashForEnv(
	envManager *env.Manager,
	envID string,
	cwd string,
	settings modelcatalog.Settings,
) (agent.StandaloneBashExecutor, error) {
	options, err := p.toolRuntimeOptionsForEnv(envManager, envID, cwd, settings)
	if err != nil {
		return nil, err
	}
	bash, err := tool.NewBash(options.Bash)
	if err != nil {
		return nil, err
	}
	return agent.NewBashExecutor(bash)
}

func resolveProductionShellPath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("%w: expand shell path: %w", ErrInvalidProductionConfig, err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

func (p productionRuntimePlan) create(ctx context.Context, options agentruntime.CreateOptions) (agentruntime.CreateResult, error) {
	envManager := p.config.EnvManager
	ownsEnvManager := false
	envManagerAttached := false
	if envManager == nil {
		if handedOff := p.ownedEnv.take(); handedOff != nil {
			envManager = handedOff
		} else {
			localCWD := p.hostWorkingDir
			if options.SessionManager.EnvironmentID() == env.LocalID && options.SessionManager.Cwd() != "" {
				localCWD = options.SessionManager.Cwd()
			}
			var mgrErr error
			envManager, mgrErr = env.NewManager(env.ManagerOptions{
				AgentDir: p.agentDir,
				LocalCWD: localCWD,
			})
			if mgrErr != nil {
				return agentruntime.CreateResult{}, fmt.Errorf("initialize environment manager: %w", mgrErr)
			}
		}
		ownsEnvManager = true
		defer func() {
			if ownsEnvManager && !envManagerAttached {
				_ = envManager.Close()
			}
		}()
	}

	primaryEnvID := env.NormalizeID(options.SessionManager.EnvironmentID())
	primaryCWD := options.SessionManager.Cwd()

	activeEnvID, activeCWD, activePathStyle := options.SessionManager.ActiveEnvironment()
	activeEnvID = env.NormalizeID(activeEnvID)
	if activeCWD == "" {
		activeCWD = primaryCWD
	}

	var (
		activeDriver     env.Driver
		activeOfflineErr error
		err              error
	)
	activeDriver, err = envManager.Acquire(ctx, activeEnvID)
	if err != nil {
		if isCallerCancelled(ctx, err) || activeEnvID == env.LocalID {
			return agentruntime.CreateResult{}, fmt.Errorf("acquire environment %q: %w", activeEnvID, err)
		}
		activeOfflineErr = err
	}
	if activeOfflineErr == nil && activeCWD == "" {
		activeCWD, err = env.ResolveEnvPath(ctx, activeDriver, "", "")
		if err != nil {
			if isCallerCancelled(ctx, err) || activeEnvID == env.LocalID {
				return agentruntime.CreateResult{}, fmt.Errorf("resolve working directory for environment %q: %w", activeEnvID, err)
			}
			activeOfflineErr = err
			activeDriver = nil
		}
	}
	if activeOfflineErr == nil {
		if activeEnvID == env.LocalID {
			if err := installation.InitializeProject(ctx, activeCWD); err != nil {
				return agentruntime.CreateResult{}, fmt.Errorf("initialize project directory: %w", err)
			}
		} else if fio := activeDriver.FileIO(); fio != nil && activeCWD != "" {
			info, statErr := fio.Stat(ctx, activeCWD)
			if statErr != nil {
				if isCallerCancelled(ctx, statErr) {
					return agentruntime.CreateResult{}, statErr
				}
				if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, env.ErrNotFound) || errors.Is(statErr, env.ErrNotRegularFile) {
					sessionFile, _ := options.SessionManager.SessionFile()
					return agentruntime.CreateResult{}, &agentruntime.MissingSessionCwdError{Issue: agentruntime.SessionCwdIssue{
						SessionFile:   sessionFile,
						SessionCWD:    activeCWD,
						FallbackCWD:   p.hostWorkingDir,
						EnvironmentID: activeEnvID,
					}}
				}
				// Remote stat failed with an offline/transport error rather than
				// missing directory: open fail-closed offline so history and
				// environment switching remain accessible.
				activeOfflineErr = statErr
				activeDriver = nil
			} else if !info.IsDir {
				sessionFile, _ := options.SessionManager.SessionFile()
				return agentruntime.CreateResult{}, &agentruntime.MissingSessionCwdError{Issue: agentruntime.SessionCwdIssue{
					SessionFile:   sessionFile,
					SessionCWD:    activeCWD,
					FallbackCWD:   p.hostWorkingDir,
					EnvironmentID: activeEnvID,
				}}
			}
		}
	}
	if activeCWD == "" {
		if info, ok := envManager.GetInfo(activeEnvID); ok {
			if info.DefaultCWD != "" {
				activeCWD = info.DefaultCWD
			} else if info.HomeDir != "" {
				activeCWD = info.HomeDir
			}
		}
	}

	// Anchor static session resources, project settings, and Services.CWD/EnvironmentID
	// strictly to the PRIMARY session workspace (SessionManager.EnvironmentID/Cwd),
	// even when reopening a session whose active branch switched elsewhere.
	var (
		primaryDriver     env.Driver
		primaryOfflineErr error
	)
	if primaryEnvID == activeEnvID {
		primaryDriver = activeDriver
		primaryOfflineErr = activeOfflineErr
	} else {
		primaryDriver, err = envManager.Acquire(ctx, primaryEnvID)
		if err != nil {
			if isCallerCancelled(ctx, err) || primaryEnvID == env.LocalID {
				return agentruntime.CreateResult{}, fmt.Errorf("acquire primary environment %q: %w", primaryEnvID, err)
			}
			primaryOfflineErr = err
		}
	}
	if primaryCWD == "" {
		if primaryEnvID == activeEnvID && activeCWD != "" {
			primaryCWD = activeCWD
		} else if primaryOfflineErr == nil && primaryDriver != nil {
			primaryCWD, err = env.ResolveEnvPath(ctx, primaryDriver, "", "")
			if err != nil {
				if isCallerCancelled(ctx, err) || primaryEnvID == env.LocalID {
					return agentruntime.CreateResult{}, fmt.Errorf("resolve primary working directory for environment %q: %w", primaryEnvID, err)
				}
				primaryOfflineErr = err
				primaryDriver = nil
			}
		}
	}
	if primaryCWD == "" {
		if info, ok := envManager.GetInfo(primaryEnvID); ok {
			if info.DefaultCWD != "" {
				primaryCWD = info.DefaultCWD
			} else if info.HomeDir != "" {
				primaryCWD = info.HomeDir
			}
		}
	}
	if primaryOfflineErr == nil && primaryEnvID == env.LocalID && primaryCWD != activeCWD && primaryCWD != "" {
		if err := installation.InitializeProject(ctx, primaryCWD); err != nil {
			return agentruntime.CreateResult{}, fmt.Errorf("initialize primary project directory: %w", err)
		}
	}

	var diagnostics []agentruntime.Diagnostic
	if primaryOfflineErr != nil {
		diagnostics = append(diagnostics, agentruntime.Diagnostic{
			Kind:    agentruntime.DiagnosticWarning,
			Message: fmt.Sprintf("Primary environment %q is offline (%v); using Core-only resources and settings.", primaryEnvID, primaryOfflineErr),
		})
	}
	if activeOfflineErr != nil && activeEnvID != primaryEnvID {
		diagnostics = append(diagnostics, agentruntime.Diagnostic{
			Kind:    agentruntime.DiagnosticWarning,
			Message: fmt.Sprintf("Active environment %q is offline (%v); workspace tools are disabled until you switch environments.", activeEnvID, activeOfflineErr),
		})
	}

	var primaryKind env.DriverKind
	var primaryPathStyle env.PathStyle
	if primaryDriver != nil {
		primaryKind = primaryDriver.Kind()
		primaryPathStyle = primaryDriver.PathStyle()
	}
	if info, ok := envManager.GetInfo(primaryEnvID); ok {
		if primaryKind == "" {
			primaryKind = info.Driver
		}
		if primaryPathStyle == "" {
			primaryPathStyle = info.PathStyle
		}
	}
	if primaryEnvID == env.LocalID {
		if primaryKind == "" {
			primaryKind = env.DriverLocal
		}
		if primaryPathStyle == "" {
			primaryPathStyle = env.LocalPathStyle()
		}
	} else {
		if primaryPathStyle == "" && primaryEnvID == activeEnvID && activePathStyle != "" {
			primaryPathStyle = activePathStyle
		}
		if primaryPathStyle == "" {
			if env.IsAbsPath(env.PathStyleWindows, primaryCWD) {
				primaryPathStyle = env.PathStyleWindows
			} else {
				primaryPathStyle = env.PathStylePOSIX
			}
		}
	}
	var primaryRemoteHint env.Driver
	if primaryEnvID != env.LocalID {
		primaryRemoteHint = newOfflineResourceDriver(primaryEnvID, primaryKind, primaryPathStyle, primaryOfflineErr)
	}

	trustStore, err := resource.NewTrustStore(p.agentDir)
	if err != nil {
		return agentruntime.CreateResult{}, fmt.Errorf("%w: initialize trusted prompt assets: %w", ErrInvalidProductionConfig, err)
	}
	trusted, known, err := trustStore.GetForEnv(ctx, primaryEnvID, primaryPathStyle, primaryCWD)
	if err != nil {
		return agentruntime.CreateResult{}, fmt.Errorf("%w: load trusted prompt assets: %w", ErrInvalidProductionConfig, err)
	}
	projectTrusted := trusted && known

	var startupDone atomic.Bool
	startupPrimaryDriver := primaryDriver
	startupPrimaryOfflineErr := primaryOfflineErr
	primaryModelEnvResolver := func(resolveCtx context.Context) (env.Driver, error) {
		if !startupDone.Load() {
			if startupPrimaryOfflineErr != nil {
				return nil, startupPrimaryOfflineErr
			}
			if startupPrimaryDriver != nil {
				return startupPrimaryDriver, nil
			}
		}
		return envManager.Acquire(resolveCtx, primaryEnvID)
	}
	primaryResourceEnvResolver := func(resolveCtx context.Context) (env.Driver, error) {
		if !startupDone.Load() {
			if startupPrimaryOfflineErr != nil {
				if primaryEnvID != env.LocalID {
					return newOfflineResourceDriver(primaryEnvID, primaryKind, primaryPathStyle, startupPrimaryOfflineErr), nil
				}
				return nil, startupPrimaryOfflineErr
			}
			if startupPrimaryDriver != nil {
				return startupPrimaryDriver, nil
			}
		}
		drv, acqErr := envManager.Acquire(resolveCtx, primaryEnvID)
		if acqErr != nil {
			if isCallerCancelled(resolveCtx, acqErr) || primaryEnvID == env.LocalID {
				return nil, acqErr
			}
			return newOfflineResourceDriver(primaryEnvID, primaryKind, primaryPathStyle, acqErr), nil
		}
		return drv, nil
	}

	adapters, err := newProductionProviderAdapters(p.config)
	if err != nil {
		return agentruntime.CreateResult{}, err
	}
	authResolver, err := newProductionProviderAuthResolver(p.agentDir, p.ambientEnvironment, p.config)
	if err != nil {
		return agentruntime.CreateResult{}, err
	}
	catalog, err := modelcatalog.NewRuntime(modelcatalog.Options{
		AgentDir: p.agentDir, WorkingDir: primaryCWD, ProjectTrusted: projectTrusted,
		Env:         primaryRemoteHint,
		EnvResolver: primaryModelEnvResolver,
		Adapters:    adapters, AuthResolver: authResolver,
	})
	if err != nil {
		if strings.Contains(err.Error(), "models.json") {
			return agentruntime.CreateResult{}, fmt.Errorf("%w: parse models.json", ErrInvalidProductionConfig)
		}
		return agentruntime.CreateResult{}, fmt.Errorf("%w: %w", ErrInvalidProductionConfig, err)
	}
	snapshot := catalog.Snapshot()

	initialActiveEnvID := activeEnvID
	initialActiveCWD := activeCWD
	initialActiveOfflineErr := activeOfflineErr
	var liveSession atomic.Pointer[agent.AgentSession]
	readActiveEnv := func() (envID, cwd string, offline bool, offlineReason string) {
		if current := liveSession.Load(); current != nil {
			envID, cwd = current.ActiveEnvironment()
			offline, offlineReason = current.ActiveEnvironmentOffline()
			envID = env.NormalizeID(envID)
			if cwd == "" {
				cwd = initialActiveCWD
			}
			return envID, cwd, offline, offlineReason
		}
		if initialActiveOfflineErr != nil {
			return initialActiveEnvID, initialActiveCWD, true, initialActiveOfflineErr.Error()
		}
		return initialActiveEnvID, initialActiveCWD, false, ""
	}

	coreAssets := productionCoreAssets{
		agentDir:    p.agentDir,
		docsDir:     p.docsDir,
		readmePath:  p.readmePath,
		artifactDir: p.effectiveArtifactDir(),
	}
	controlBundle := newProductionControlTool(
		envManager,
		liveSession.Load,
		options.SessionManager,
		coreAssets,
		p.agentDir,
	)

	terminals := terminal.New(terminal.Options{
		ArtifactDir: p.effectiveArtifactDir(),
		Resolve: func() (terminal.Defaults, error) {
			curEnvID, curCWD, offline, offlineReason := readActiveEnv()
			if offline {
				if offlineReason != "" {
					return terminal.Defaults{}, fmt.Errorf("%w: environment %q is unavailable (%s)", env.ErrOffline, curEnvID, offlineReason)
				}
				return terminal.Defaults{}, fmt.Errorf("%w: environment %q is unavailable", env.ErrOffline, curEnvID)
			}
			return p.terminalDefaultsForEnv(envManager, curEnvID, curCWD, catalog.Snapshot().Settings)
		},
		ResolveDriver: func(resolveCtx context.Context, targetEnvID string) (env.Driver, error) {
			return envManager.Acquire(resolveCtx, targetEnvID)
		},
	})

	toolBuildCWD := activeCWD
	if toolBuildCWD == "" {
		toolBuildCWD = primaryCWD
	}
	if toolBuildCWD == "" {
		toolBuildCWD = p.hostWorkingDir
	}
	if toolBuildCWD == "" {
		toolBuildCWD = "."
	}
	executor, definitions, resourceTools, standaloneBash, err := p.buildToolRuntimeForEnv(envManager, activeEnvID, toolBuildCWD, snapshot.Settings, terminals, controlBundle)
	if err != nil {
		return agentruntime.CreateResult{}, fmt.Errorf("%w: initialize session tool runtime: %w", ErrInvalidProductionConfig, err)
	}
	knownToolNames := make(map[string]struct{}, len(definitions))
	for _, def := range definitions {
		knownToolNames[def.Name()] = struct{}{}
	}
	if activeOfflineErr != nil {
		executor = agent.NewOfflineEnvironmentToolExecutor(activeEnvID, activeCWD, activeOfflineErr, controlBundle.executor, knownToolNames)
		standaloneBash = agent.NewOfflineStandaloneBashExecutor(activeEnvID, activeOfflineErr)
	}

	activeToolNames := defaultActiveToolNames()
	resources, err := resource.New(resource.Config{
		CWD: primaryCWD, AgentDir: p.agentDir,
		EnvResolver: primaryResourceEnvResolver, EnvironmentID: primaryEnvID, PathStyle: primaryPathStyle,
		HasControlTool: true,
		ReadmePath:     p.readmePath, DocsPath: p.docsDir,
		Tools: resourceTools, SelectedTools: activeToolNames,
		SkillPaths:  append([]string(nil), snapshot.Settings.Skills...),
		PromptPaths: append([]string(nil), snapshot.Settings.Prompts...),
	})
	if err != nil {
		return agentruntime.CreateResult{}, fmt.Errorf("%w: initialize configured prompt assets: %w", ErrInvalidProductionConfig, err)
	}
	if err := resources.Reload(ctx); err != nil {
		return agentruntime.CreateResult{}, fmt.Errorf("%w: load configured prompt assets: %w", ErrInvalidProductionConfig, err)
	}
	resourceSnapshot, err := resources.Snapshot()
	if err != nil {
		return agentruntime.CreateResult{}, fmt.Errorf("%w: configured prompt assets unavailable", ErrInvalidProductionConfig)
	}
	// Startup initialization is complete; subsequent reloads and operations
	// acquire live drivers directly from envManager.
	startupDone.Store(true)

	activeDefinitions := selectProductionToolDefinitions(definitions, activeToolNames)
	availability := catalog.Availability()
	var explicit *modelcatalog.Model
	var explicitThinking *provider.ThinkingLevel
	hooksBlockedByDiagnostic := false
	if settingsError := catalog.SettingsError(); settingsError != nil {
		diagnostics = append(diagnostics, agentruntime.Diagnostic{
			Kind: agentruntime.DiagnosticWarning, Message: "Settings configuration: " + settingsError.Error(),
		})
	}
	if catalogError := catalog.ModelSourceError(); catalogError != nil {
		diagnostics = append(diagnostics, agentruntime.Diagnostic{
			// Model source files are catalog inputs, not the selected request
			// contract. A malformed unrelated provider must remain observable
			// without preventing a healthy explicit route from starting.
			Kind: agentruntime.DiagnosticWarning, Message: "Model configuration: " + catalogError.Error(),
		})
	}
	if p.parsed.hasAPIKey && p.parsed.modelID == "" {
		hooksBlockedByDiagnostic = true
		diagnostics = append(diagnostics, agentruntime.Diagnostic{
			Kind:    agentruntime.DiagnosticError,
			Message: "--api-key requires a model to be specified via --model, --provider/--model, or --models",
		})
	}
	if p.parsed.providerID != "" && p.parsed.modelID == "" {
		return agentruntime.CreateResult{}, fmt.Errorf("%w: provider requires a model", ErrInvalidArguments)
	}
	if p.parsed.modelID != "" {
		resolved := modelcatalog.ResolveCLIModel(modelcatalog.CLIModelOptions{
			Provider: p.parsed.providerID, Model: p.parsed.modelID, AllModels: snapshot.Models, ProviderDefaults: snapshot.ProviderDefaults,
			HasConfiguredAuth: availability.HasConfiguredAuth, HasConfiguredModelAuth: availability.HasConfiguredModelAuth,
		})
		if resolved.Warning != "" {
			diagnostics = append(diagnostics, agentruntime.Diagnostic{Kind: agentruntime.DiagnosticWarning, Message: resolved.Warning})
		}
		if resolved.Error != "" || resolved.Model == nil {
			return agentruntime.CreateResult{}, fmt.Errorf("%w: %s", ErrInvalidArguments, resolved.Error)
		}
		if !availability.SupportsRoute(*resolved.Model) {
			return agentruntime.CreateResult{}, fmt.Errorf("%w: selected provider/API is not supported by this production assembly", ErrUnsupportedProductionValue)
		}
		explicit = resolved.Model
		explicitThinking = resolved.ThinkingLevel
	}
	if p.parsed.hasAPIKey && explicit != nil {
		if err := catalog.SetRuntimeAPIKey(explicit.Provider, p.parsed.apiKey); err != nil {
			return agentruntime.CreateResult{}, productionAuthError(err)
		}
	}
	providersToCheck := snapshot.Providers
	if explicit != nil {
		providersToCheck = []string{explicit.Provider}
	}
	for _, providerID := range providersToCheck {
		if explicit == nil && !catalog.ProviderSelectionEnabled(providerID) {
			continue
		}
		if _, err := catalog.CheckAuth(ctx, providerID); err != nil {
			return agentruntime.CreateResult{}, productionAuthError(err)
		}
	}
	// Selection is best-effort across unrelated providers. A broken credential
	// for one provider must not hide a CLI-overridden provider; explicit startup
	// checks above still surface errors for the provider actually being used.
	availableModels := modelcatalog.FilterAvailableModels(snapshot.Models, availability)
	scope := modelcatalog.ResolveModelScope(snapshot.Settings.EnabledModels, availableModels)
	for _, diagnostic := range scope.Diagnostics {
		diagnostics = append(diagnostics, agentruntime.Diagnostic{Kind: agentruntime.DiagnosticWarning, Message: diagnostic.Message})
	}
	resolveAndValidateEnvTarget := func(targetCtx context.Context, targetEnvID, targetCWD string) (env.Driver, string, string, error) {
		normalizedID := env.NormalizeID(targetEnvID)
		targetDriver, acquireErr := envManager.Acquire(targetCtx, normalizedID)
		if acquireErr != nil {
			return nil, "", "", acquireErr
		}
		baseDir := ""
		curEnvID, curCWD, _, _ := readActiveEnv()
		if normalizedID == curEnvID {
			baseDir = curCWD
		}
		resolvedCWD, resolveErr := env.ResolveEnvPath(targetCtx, targetDriver, baseDir, strings.TrimSpace(targetCWD))
		if resolveErr != nil {
			return nil, "", "", resolveErr
		}
		fio := targetDriver.FileIO()
		if fio == nil {
			return nil, "", "", fmt.Errorf("%w: environment %q does not support filesystem inspection", env.ErrUnsupported, normalizedID)
		}
		info, statErr := fio.Stat(targetCtx, resolvedCWD)
		if statErr != nil {
			return nil, "", "", fmt.Errorf("working directory %q on environment %q: %w", resolvedCWD, normalizedID, statErr)
		}
		if !info.IsDir {
			return nil, "", "", fmt.Errorf("working directory %q on environment %q is not a directory", resolvedCWD, normalizedID)
		}
		if normalizedID == env.LocalID {
			if absLocal, absErr := filepath.Abs(resolvedCWD); absErr == nil {
				resolvedCWD = filepath.Clean(absLocal)
			}
		}
		return targetDriver, normalizedID, resolvedCWD, nil
	}
	envPreflight := func(preflightCtx context.Context, targetEnvID, targetCWD string) (string, error) {
		_, _, resolvedCWD, err := resolveAndValidateEnvTarget(preflightCtx, targetEnvID, targetCWD)
		return resolvedCWD, err
	}
	envSwitcher := func(switchCtx context.Context, targetEnvID, targetCWD string) (agent.EnvironmentSwitchTarget, error) {
		targetDriver, normalizedID, resolvedCWD, valErr := resolveAndValidateEnvTarget(switchCtx, targetEnvID, targetCWD)
		if valErr != nil {
			return agent.EnvironmentSwitchTarget{}, valErr
		}
		nextExecutor, _, _, nextStandalone, buildErr := p.buildToolRuntimeForEnv(envManager, normalizedID, resolvedCWD, catalog.Snapshot().Settings, terminals, controlBundle)
		if buildErr != nil {
			return agent.EnvironmentSwitchTarget{}, buildErr
		}
		if cause := context.Cause(switchCtx); cause != nil {
			return agent.EnvironmentSwitchTarget{}, cause
		}
		return agent.EnvironmentSwitchTarget{
			EnvironmentID:  normalizedID,
			CWD:            resolvedCWD,
			PathStyle:      targetDriver.PathStyle(),
			Executor:       nextExecutor,
			StandaloneBash: nextStandalone,
		}, nil
	}
	services := &agentruntime.Services{
		CWD: primaryCWD, EnvironmentID: primaryEnvID, AgentDir: p.agentDir,
		Envs: envManager, ModelRuntime: catalog, ResourceService: resources,
		ResolveResourcePaths: func() ([]string, []string) {
			settings := catalog.Snapshot().Settings
			return append([]string(nil), settings.Skills...), append([]string(nil), settings.Prompts...)
		},
		AuthRuntime: authResolver.runtime, Provider: catalog, Tool: executor,
		Tools: append([]provider.ToolDefinition(nil), definitions...), StandaloneBash: standaloneBash,
		Terminals: terminals, EnvironmentSwitcher: envSwitcher,
		ReloadTools: func(reloadCtx context.Context) (agent.ToolRuntime, error) {
			if reloadCtx == nil {
				reloadCtx = context.Background()
			}
			curEnvID, curCWD, _, _ := readActiveEnv()
			drv, acqErr := envManager.Acquire(reloadCtx, curEnvID)
			if acqErr != nil {
				if isCallerCancelled(reloadCtx, acqErr) {
					return agent.ToolRuntime{}, acqErr
				}
				return agent.ToolRuntime{
					Executor:               agent.NewOfflineEnvironmentToolExecutor(curEnvID, curCWD, acqErr, controlBundle.executor, knownToolNames),
					Tools:                  append([]provider.ToolDefinition(nil), definitions...),
					Metadata:               productionToolMetadata(resourceTools),
					StandaloneBash:         agent.NewOfflineStandaloneBashExecutor(curEnvID, acqErr),
					HasEnvAvailability:     true,
					ActiveEnvOffline:       true,
					ActiveEnvOfflineReason: acqErr.Error(),
				}, nil
			}
			if curCWD == "" && drv != nil {
				if resolved, resErr := env.ResolveEnvPath(reloadCtx, drv, "", ""); resErr == nil {
					curCWD = resolved
				}
			}
			reloadedExecutor, reloadedDefinitions, reloadedResources, reloadedStandalone, reloadErr := p.buildToolRuntimeForEnv(envManager, curEnvID, curCWD, catalog.Snapshot().Settings, terminals, controlBundle)
			if reloadErr != nil {
				return agent.ToolRuntime{}, reloadErr
			}
			return agent.ToolRuntime{
				Executor:               reloadedExecutor,
				Tools:                  reloadedDefinitions,
				Metadata:               productionToolMetadata(reloadedResources),
				StandaloneBash:         reloadedStandalone,
				HasEnvAvailability:     true,
				ActiveEnvOffline:       false,
				ActiveEnvOfflineReason: "",
			}, nil
		},
	}
	stream, err := productionProviderStreamOptions(snapshot.Settings, options.SessionManager.SessionID())
	stream.DiagnosticsDir = filepath.Join(p.agentDir, "diagnostics", "providers")
	if err != nil {
		return agentruntime.CreateResult{}, err
	}
	compactionEnabled := snapshot.Settings.Compaction.EnabledOrDefault()
	retryPolicy, err := productionRetryPolicy(snapshot.Settings.Retry)
	if err != nil {
		return agentruntime.CreateResult{}, err
	}
	// Source diagnostics (for example, an unrelated malformed models-store
	// entry) are reported by the caller before prompt dispatch. They do not
	// invalidate the selected route and must not disable healthy extension
	// hooks. Actual session-construction failures return above.
	runtimeHooks := p.config.Hooks
	if hooksBlockedByDiagnostic {
		runtimeHooks = agent.Hooks{}
	}
	requirePromptAccess := func(accessCtx context.Context, selected provider.Model) error {
		resolved, authErr := catalog.GetAuth(accessCtx, selected, modelcatalog.AuthOverrides{})
		if authErr != nil {
			return authErr
		}
		if resolved == nil {
			return &agent.ModelAccessError{Message: agentruntime.FormatNoAPIKeyFoundMessage(selected.Provider(), p.docsDir)}
		}
		return nil
	}
	initialOfflineReason := ""
	if activeOfflineErr != nil {
		initialOfflineReason = activeOfflineErr.Error()
	}
	created, err := agentruntime.CreateAgentSession(ctx, agentruntime.SessionFactoryOptions{
		Services: services, Provider: catalog, SessionManager: options.SessionManager,
		AllModels: snapshot.Models, ProviderDefaults: snapshot.ProviderDefaults, Availability: availability, ExplicitModel: explicit,
		ExplicitThinkingLevel: explicitThinking, ScopedModels: scope.ScopedModels, Settings: snapshot.Settings,
		BaseConfig: agent.SessionConfig{
			SystemPrompt: resourceSnapshot.SystemPrompt, Tool: executor, Tools: activeDefinitions,
			AllTools: definitions, ActiveToolNames: activeToolNames,
			ToolMetadata: productionToolMetadata(resourceTools), Stream: stream,
			EnvironmentSwitcher:           envSwitcher,
			EnvironmentPreflight:          envPreflight,
			InitialActiveEnvOffline:       activeOfflineErr != nil,
			InitialActiveEnvOfflineReason: initialOfflineReason,
			ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
				curEnvID, curCWD, curOffline, curOfflineReason := readActiveEnv()
				execInfo := agent.ExecutionEnvironmentInfo{
					ID:            curEnvID,
					CWD:           curCWD,
					Offline:       curOffline,
					OfflineReason: curOfflineReason,
				}
				info, ok := envManager.GetInfo(curEnvID)
				if !ok {
					execInfo.Status = env.StatusOffline
					execInfo.Offline = true
					execInfo.OfflineReason = fmt.Sprintf("environment %q is not configured", curEnvID)
				} else {
					execInfo.Status = info.Status
					execInfo.Driver = info.Driver
					execInfo.OS = info.OS
					execInfo.Arch = info.Arch
					execInfo.PathStyle = info.PathStyle
					if info.Status == env.StatusOffline || (info.Status == env.StatusError && curOffline) {
						execInfo.Offline = true
						if reason := strings.TrimSpace(info.LastError); reason != "" {
							execInfo.OfflineReason = reason
						} else if strings.TrimSpace(execInfo.OfflineReason) == "" {
							execInfo.OfflineReason = "environment offline"
						}
					} else if info.Status == env.StatusError {
						if reason := strings.TrimSpace(info.LastError); reason != "" {
							execInfo.OfflineReason = reason
						}
					} else if curOffline && (info.Status == env.StatusOnline || info.Status == env.StatusReady) {
						execInfo.Offline = false
						execInfo.OfflineReason = ""
					}
				}
				if execInfo.Driver == "" && curEnvID == env.LocalID {
					execInfo.Driver = env.DriverLocal
				}
				if execInfo.PathStyle == "" && curEnvID == env.LocalID {
					execInfo.PathStyle = env.LocalPathStyle()
				}
				return execInfo
			},
			ResolveBashCommandPrefix: func() string {
				curEnvID, _, offline, _ := readActiveEnv()
				if offline {
					return ""
				}
				if curEnvID != env.LocalID {
					if info, ok := envManager.GetInfo(curEnvID); ok {
						return info.Config.CommandPrefix
					}
					return ""
				}
				prefix := catalog.Snapshot().Settings.ShellCommandPrefix
				if prefix == "" {
					if info, ok := envManager.GetInfo(env.LocalID); ok {
						prefix = info.Config.CommandPrefix
					}
				}
				return prefix
			},
			ResolveStandaloneBash: func(resolveCtx context.Context) (agent.StandaloneBashExecutor, error) {
				if cause := context.Cause(resolveCtx); cause != nil {
					return nil, cause
				}
				curEnvID, curCWD, offline, offlineReason := readActiveEnv()
				if offline {
					if offlineReason != "" {
						return nil, fmt.Errorf("%w: environment %q is unavailable: %s", env.ErrOffline, curEnvID, offlineReason)
					}
					return nil, fmt.Errorf("%w: environment %q is unavailable", env.ErrOffline, curEnvID)
				}
				return p.buildStandaloneBashForEnv(envManager, curEnvID, curCWD, catalog.Snapshot().Settings)
			},
			CompactionEnabled: &compactionEnabled,
			ContextReserve:    snapshot.Settings.Compaction.ReserveTokensOrDefault(),
			ReminderAtTokens:  snapshot.Settings.Compaction.ReminderAtTokens,
			HandoffAtTokens:   snapshot.Settings.Compaction.HandoffAtTokens,
			KeepRecentTokens:  snapshot.Settings.Compaction.KeepRecentTokensOrDefault(),
			ContextReserveSet: true, KeepRecentTokensSet: true,
			BranchSummaryReserveTokens: snapshot.Settings.BranchSummary.ReserveTokensOrDefault(), BranchSummaryReserveSet: true,
			Retry: retryPolicy,
			ResolveStreamOptions: func(turnCtx context.Context, _ provider.Model) (provider.StreamOptions, error) {
				// SettingsManager is live in upstream: transport and provider retry/
				// timeout values are read for every actual provider call, not frozen
				// when the session is created. Authentication is resolved by Models
				// after AgentSession applies later explicit turn/request overlays.
				if cause := context.Cause(turnCtx); cause != nil {
					return provider.StreamOptions{}, cause
				}
				turnStream, streamErr := productionProviderStreamOptions(catalog.Snapshot().Settings, "")
				turnStream.DiagnosticsDir = filepath.Join(p.agentDir, "diagnostics", "providers")
				if streamErr != nil {
					return provider.StreamOptions{}, streamErr
				}
				return turnStream, nil
			},
			ResolveBranchSummarizer: func(resolveCtx context.Context, request agent.SummarizerResolveRequest) (session.BranchSummarizer, error) {
				if accessErr := requirePromptAccess(resolveCtx, request.Model); accessErr != nil {
					return nil, accessErr
				}
				return provider.NewContextSummarizerWithOptions(catalog, request.Model, p.config.AgentNow, provider.ContextSummarizerOptions{
					ThinkingLevel: request.ThinkingLevel,
					Stream:        request.Stream,
					Retry:         request.Retry,
				})
			},
			ValidateModelAccess: func(accessCtx context.Context, selected provider.Model) error {
				return requirePromptAccess(accessCtx, selected)
			},
			ValidateModelSelection: func(accessCtx context.Context, selected provider.Model) error {
				resolved, authErr := catalog.GetAuth(accessCtx, selected, modelcatalog.AuthOverrides{})
				if authErr != nil {
					return authErr
				}
				if resolved == nil {
					return &agent.ModelAccessError{Message: "No API key for " + selected.Provider() + "/" + selected.ID()}
				}
				return nil
			},
			Hooks: runtimeHooks, Now: p.config.AgentNow, SettlementTimeout: p.config.SettlementTimeout,
		},
		SessionStartEvent: options.SessionStartEvent, Diagnostics: diagnostics, DocsDir: p.docsDir,
	})
	if err == nil {
		liveSession.Store(created.Session)
		if ownsEnvManager {
			created.Session.AddCloser(envManager)
			envManagerAttached = true
		}
	}
	if err == nil && p.config.AttachSession != nil {
		if err = p.config.AttachSession(created.Session, p.agentDir, p.docsDir); err != nil {
			_ = created.Session.Close(context.Background())
		}
	}
	return created, err
}

func productionRetryPolicy(settings modelcatalog.RetrySettings) (agent.RetryPolicy, error) {
	maxRetries := settings.MaxRetriesOrDefault()
	if maxRetries > uint64(^uint32(0)-1) {
		return agent.RetryPolicy{}, fmt.Errorf("%w: retry.maxRetries is too large", ErrInvalidProductionConfig)
	}
	baseDelayMS := settings.BaseDelayMSOrDefault()
	if baseDelayMS > uint64(time.Duration(1<<63-1)/time.Millisecond) {
		return agent.RetryPolicy{}, fmt.Errorf("%w: retry.baseDelayMs is too large", ErrInvalidProductionConfig)
	}
	return agent.RetryPolicy{MaxAttempts: uint32(maxRetries) + 1, InitialDelay: time.Duration(baseDelayMS) * time.Millisecond}, nil
}

func productionProviderStreamOptions(settings modelcatalog.Settings, sessionID string) (provider.StreamOptions, error) {
	httpIdleTimeoutMS := settings.HTTPIdleTimeoutMSOrDefault()
	// Provider SDKs treat timeout=0 as immediate expiry; upstream maps the
	// user-facing disabled value to max int32 milliseconds.
	effectiveTimeoutMS := httpIdleTimeoutMS
	if effectiveTimeoutMS == 0 {
		effectiveTimeoutMS = uint64(1<<31 - 1)
	}
	if settings.Retry.Provider.TimeoutMS != nil {
		effectiveTimeoutMS = *settings.Retry.Provider.TimeoutMS
	}
	options := provider.StreamOptions{SessionID: sessionID, Transport: settings.TransportOrDefault(), TimeoutMS: &effectiveTimeoutMS}
	if settings.WebsocketConnectTimeoutMS != nil {
		value := *settings.WebsocketConnectTimeoutMS
		options.WebsocketConnectTimeoutMS = &value
	}
	if settings.Retry.Provider.MaxRetries != nil {
		if *settings.Retry.Provider.MaxRetries > uint64(^uint32(0)) {
			return provider.StreamOptions{}, fmt.Errorf("%w: retry.provider.maxRetries is too large", ErrInvalidProductionConfig)
		}
		value := uint32(*settings.Retry.Provider.MaxRetries)
		options.MaxRetries = &value
	}
	maxRetryDelayMS := settings.Retry.Provider.MaxRetryDelayMSOrDefault()
	options.MaxRetryDelayMS = &maxRetryDelayMS
	return options, nil
}

func clockBeginningWith(first time.Time, subsequent session.Clock) session.Clock {
	var delivered atomic.Bool
	return func() time.Time {
		if delivered.CompareAndSwap(false, true) {
			return first
		}
		return subsequent()
	}
}

func newProductionProviderAdapters(config ProductionConfig) (map[string]provider.Streamer, error) {
	azureClient := config.AzureOpenAIHTTPClient
	if azureClient == nil {
		azureClient = config.OpenAIHTTPClient
	}
	azureClock := config.AzureOpenAIClock
	if azureClock == nil {
		azureClock = config.OpenAIClock
	}
	codexClient := config.OpenAICodexHTTPClient
	if codexClient == nil {
		codexClient = config.OpenAIHTTPClient
	}
	codeClock := config.OpenAICodexClock
	if codeClock == nil {
		codeClock = config.OpenAIClock
	}
	anthropicClient := config.AnthropicHTTPClient
	if anthropicClient == nil {
		anthropicClient = config.OpenAIHTTPClient
	}
	anthropicClock := config.AnthropicClock
	if anthropicClock == nil {
		anthropicClock = config.OpenAIClock
	}
	responses, err := provider.NewOpenAIResponsesProvider(provider.OpenAIResponsesConfig{Client: config.OpenAIHTTPClient, Clock: config.OpenAIClock})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize OpenAI Responses provider: %w", ErrInvalidProductionConfig, err)
	}
	azure, err := provider.NewAzureOpenAIResponsesProvider(provider.AzureOpenAIResponsesConfig{Client: azureClient, Clock: azureClock})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize Azure OpenAI Responses provider: %w", ErrInvalidProductionConfig, err)
	}
	completions, err := provider.NewOpenAICompletionsProvider(provider.OpenAICompletionsConfig{Client: config.OpenAIHTTPClient, Clock: config.OpenAIClock})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize OpenAI Chat Completions provider: %w", ErrInvalidProductionConfig, err)
	}
	codex, err := provider.NewOpenAICodexResponsesProvider(provider.OpenAICodexResponsesConfig{Client: codexClient, Clock: codeClock})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize OpenAI Codex provider: %w", ErrInvalidProductionConfig, err)
	}
	anthropic, err := provider.NewAnthropicProvider(provider.AnthropicConfig{Client: anthropicClient, Clock: anthropicClock})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize Anthropic provider: %w", ErrInvalidProductionConfig, err)
	}
	return map[string]provider.Streamer{
		provider.OpenAIResponsesAPI: responses, provider.AzureOpenAIResponsesAPI: azure,
		provider.OpenAICompletionsAPI:    completions,
		provider.OpenAICodexResponsesAPI: codex, provider.AnthropicMessagesAPI: anthropic,
	}, nil
}

type productionProviderAuthResolver struct {
	runtime            *auth.Runtime
	ambientEnvironment map[string]string
	codexOAuth         *auth.OpenAICodexOAuth
	codexClock         func() time.Time
	anthropicOAuth     *auth.AnthropicOAuth
	anthropicClock     func() time.Time
}

func newProductionProviderAuthResolver(agentDir string, ambientEnvironment map[string]string, config ProductionConfig) (*productionProviderAuthResolver, error) {
	store, err := auth.NewStore(auth.Options{Path: filepath.Join(agentDir, "auth.json")})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize auth storage", ErrInvalidProductionConfig)
	}
	codexOAuth, err := auth.NewOpenAICodexOAuth(auth.OpenAICodexOAuthConfig{
		HTTPClient: config.OpenAIOAuthHTTPClient, AuthBaseURL: config.OpenAIOAuthBaseURL, Clock: config.OpenAIOAuthClock,
	})
	if err != nil {
		return nil, productionAuthError(err)
	}
	anthropicOAuth, err := auth.NewAnthropicOAuth(auth.AnthropicOAuthConfig{
		HTTPClient: config.AnthropicOAuthHTTPClient, TokenURL: config.AnthropicOAuthTokenURL,
		Clock: config.AnthropicOAuthClock, CallbackHost: ambientEnvironment["PI_OAUTH_CALLBACK_HOST"],
	})
	if err != nil {
		return nil, productionAuthError(err)
	}
	return &productionProviderAuthResolver{
		runtime: auth.NewRuntime(store), ambientEnvironment: cloneStringMap(ambientEnvironment),
		codexOAuth: codexOAuth, codexClock: config.OpenAIOAuthClock,
		anthropicOAuth: anthropicOAuth, anthropicClock: config.AnthropicOAuthClock,
	}, nil
}

func (r *productionProviderAuthResolver) Check(ctx context.Context, configured modelcatalog.ProviderConfig) (*modelcatalog.AuthCheck, error) {
	providerID := configured.ID
	credential, exists, err := r.runtime.Read(ctx, providerID)
	if err != nil {
		return nil, err
	}
	if exists {
		switch credential.Type {
		case "api_key":
			return &modelcatalog.AuthCheck{Source: "stored credential", Type: "api_key"}, nil
		case "oauth":
			if providerID == auth.OpenAICodexProviderID || providerID == auth.AnthropicProviderID {
				return &modelcatalog.AuthCheck{Source: "OAuth", Type: "oauth"}, nil
			}
			return nil, nil
		default:
			return nil, &auth.Error{Kind: auth.KindUnsupported, Operation: "check stored credential", Provider: providerID, Cause: auth.ErrCredentialType}
		}
	}
	if configured.ConfiguredAPIKey != nil {
		if auth.ValueConfigured(*configured.ConfiguredAPIKey, nil, r.ambientEnvironment) {
			return &modelcatalog.AuthCheck{Source: "configured API key", Type: "api_key"}, nil
		}
		return nil, nil
	}
	for _, name := range configured.APIKeyEnvironment {
		if strings.TrimSpace(r.ambientEnvironment[name]) != "" {
			return &modelcatalog.AuthCheck{Source: name, Type: "api_key"}, nil
		}
	}
	if configured.Keyless {
		return &modelcatalog.AuthCheck{Source: "keyless provider", Type: "api_key"}, nil
	}
	return nil, nil
}

func (r *productionProviderAuthResolver) ReadCredential(ctx context.Context, configured modelcatalog.ProviderConfig) (*modelcatalog.ProviderCredential, error) {
	credential, exists, err := r.runtime.Read(ctx, configured.ID)
	if err != nil || !exists {
		return nil, err
	}
	switch credential.Type {
	case "api_key":
		return &modelcatalog.ProviderCredential{Type: "api_key", Key: credential.Key, Env: cloneStringMap(credential.Env)}, nil
	case "oauth":
		extra := make(map[string]json.RawMessage, len(credential.OAuth.Extra))
		for key, raw := range credential.OAuth.Extra {
			extra[key] = append(json.RawMessage(nil), raw...)
		}
		return &modelcatalog.ProviderCredential{
			Type: "oauth", Access: credential.OAuth.Access, Refresh: credential.OAuth.Refresh,
			Expires: credential.OAuth.Expires, AccountID: credential.OAuth.AccountID, Extra: extra,
		}, nil
	default:
		return nil, &auth.Error{Kind: auth.KindUnsupported, Operation: "read stored credential", Provider: configured.ID, Cause: auth.ErrCredentialType}
	}
}

func (r *productionProviderAuthResolver) CheckModel(ctx context.Context, providerConfig modelcatalog.ProviderConfig, candidate modelcatalog.Model) (*modelcatalog.AuthCheck, error) {
	configured, err := r.Check(ctx, providerConfig)
	if err != nil || configured != nil {
		return configured, err
	}
	if providerConfig.AuthHeader != nil && *providerConfig.AuthHeader {
		return nil, nil
	}
	selected, err := candidate.Ref()
	if err != nil {
		return nil, err
	}
	providerHeaders, err := auth.ResolveHeaders(ctx, providerConfig.Headers, "provider "+candidate.Provider, nil, r.ambientEnvironment)
	if err != nil {
		return nil, err
	}
	modelHeaders, err := auth.ResolveHeaders(ctx, selected.Headers(), "model "+candidate.Provider+"/"+candidate.ID, nil, r.ambientEnvironment)
	if err != nil {
		return nil, err
	}
	if authHeadersAuthorizeModel(candidate.API, mergeProductionHeaders(providerHeaders, modelHeaders)) {
		return &modelcatalog.AuthCheck{Source: "configured headers", Type: "api_key"}, nil
	}
	return nil, nil
}

func (r *productionProviderAuthResolver) Resolve(ctx context.Context, configured modelcatalog.ProviderConfig, selected provider.Model, overrides modelcatalog.AuthOverrides) (*modelcatalog.AuthResult, error) {
	var result auth.OpenAIAuthResult
	var err error
	providerID := selected.Provider()
	if providerID == "" {
		providerID = configured.ID
	}
	api := selected.API()
	if api == "" {
		api = configured.API
	}
	ambient := cloneStringMap(r.ambientEnvironment)
	if ambient == nil {
		ambient = make(map[string]string)
	}
	for name, value := range overrides.Env {
		ambient[name] = value
	}
	var explicit *string
	if overrides.APIKey != "" {
		value := overrides.APIKey
		explicit = &value
	}
	switch providerID {
	case auth.OpenAIProviderID:
		result, err = auth.ResolveOpenAIAuth(ctx, r.runtime, explicit, configured.ConfiguredAPIKey, ambient, auth.OpenAIResolveOptions{})
	case auth.OpenAICodexProviderID:
		result, err = auth.ResolveOpenAICodexAuth(ctx, r.runtime, explicit, configured.ConfiguredAPIKey, ambient, auth.OpenAIResolveOptions{OAuth: r.codexOAuth, Clock: r.codexClock})
	case auth.AnthropicProviderID:
		result, err = auth.ResolveAnthropicAuth(ctx, r.runtime, explicit, configured.ConfiguredAPIKey, ambient, auth.AnthropicResolveOptions{OAuth: r.anthropicOAuth, Clock: r.anthropicClock})
	default:
		configuredKey := configured.ConfiguredAPIKey
		if configuredKey == nil {
			for _, name := range configured.APIKeyEnvironment {
				if ambient[name] != "" {
					value := "$" + name
					configuredKey = &value
					break
				}
			}
		}
		result, err = auth.ResolveProviderAPIKey(ctx, r.runtime, providerID, explicit, configuredKey, ambient)
	}
	if err != nil {
		var typed *auth.Error
		if auth.IsKind(err, auth.KindNotConfigured) && errors.As(err, &typed) && isMissingProviderCredentialOperation(typed.Operation) {
			// pi's model registry still resolves provider/model headers when the
			// provider credential resolver has no API key. This is required for
			// gateways whose Authorization (or cf-aig-authorization) header owns
			// authentication independently of an SDK-style apiKey.
			result = auth.OpenAIAuthResult{}
			err = nil
		} else {
			return nil, productionAuthError(err)
		}
	}
	if result.APIKey != "" {
		key, validationErr := validateResolvedAPIKey(result.APIKey, "resolved "+providerID+" API key")
		if validationErr != nil {
			return nil, validationErr
		}
		result.APIKey = key
	}
	headerEnvironment := cloneStringMap(result.Env)
	if headerEnvironment == nil {
		headerEnvironment = make(map[string]string)
	}
	for name, value := range overrides.Env {
		headerEnvironment[name] = value
	}
	providerHeaders, headerErr := auth.ResolveHeaders(ctx, configured.Headers, "provider "+providerID, headerEnvironment, ambient)
	if headerErr != nil {
		return nil, productionAuthError(headerErr)
	}
	result.Headers = mergeProductionHeaders(result.Headers, providerHeaders)
	if configured.AuthHeader != nil && *configured.AuthHeader {
		if result.APIKey == "" {
			return nil, productionAuthError(&auth.Error{Kind: auth.KindNotConfigured, Operation: "resolve authHeader API key", Provider: providerID})
		}
		result.Headers = mergeProductionHeaders(result.Headers, map[string]string{"Authorization": "Bearer " + result.APIKey})
	}
	if selected.Provider() != "" {
		modelHeaders, headerErr := auth.ResolveHeaders(ctx, selected.Headers(), "model "+providerID+"/"+selected.ID(), headerEnvironment, ambient)
		if headerErr != nil {
			return nil, productionAuthError(headerErr)
		}
		result.Headers = mergeProductionHeaders(result.Headers, modelHeaders)
	}
	if result.APIKey == "" && !configured.Keyless && !authHeadersAuthorizeModel(api, result.Headers) {
		return nil, nil
	}
	authType := "api_key"
	if result.Source == "OAuth" {
		authType = "oauth"
	}
	return &modelcatalog.AuthResult{
		APIKey: result.APIKey, Headers: result.Headers, Env: productionProviderEnv(headerEnvironment, ambient),
		Source: result.Source, Type: authType,
	}, nil
}

func (r *productionProviderAuthResolver) SetRuntimeAPIKey(providerID, apiKey string) error {
	return r.runtime.SetAPIKey(providerID, apiKey)
}

func (r *productionProviderAuthResolver) RemoveRuntimeAPIKey(providerID string) {
	r.runtime.RemoveAPIKey(providerID)
}

func (r *productionProviderAuthResolver) Logout(ctx context.Context, providerID string) error {
	return r.runtime.Delete(ctx, providerID)
}

func isMissingProviderCredentialOperation(operation string) bool {
	switch operation {
	case "resolve OpenAI API key", "resolve OpenAI Codex credential", "resolve Anthropic credential", "resolve provider API key":
		return true
	default:
		return false
	}
}

func mergeProductionHeaders(groups ...map[string]string) map[string]string {
	result := map[string]string{}
	for _, group := range groups {
		for name, value := range group {
			for existing := range result {
				if strings.EqualFold(existing, name) {
					delete(result, existing)
				}
			}
			result[name] = value
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func authHeadersAuthorizeModel(api string, headers map[string]string) bool {
	for name, value := range headers {
		if strings.TrimSpace(value) == "" {
			continue
		}
		switch api {
		case modelcatalog.AnthropicMessagesAPI:
			if strings.EqualFold(name, "authorization") || strings.EqualFold(name, "x-api-key") || strings.EqualFold(name, "cf-aig-authorization") {
				return true
			}
		case modelcatalog.OpenAIResponsesAPI, modelcatalog.OpenAICompletionsAPI:
			if strings.EqualFold(name, "authorization") || strings.EqualFold(name, "cf-aig-authorization") {
				return true
			}
		case modelcatalog.AzureOpenAIResponsesAPI:
			if strings.EqualFold(name, "api-key") {
				return true
			}
		}
	}
	return false
}

func productionProviderEnv(authEnv, ambient map[string]string) map[string]string {
	result := cloneStringMap(authEnv)
	if result == nil {
		result = make(map[string]string)
	}
	for _, name := range []string{
		"PI_CACHE_RETENTION",
		"AZURE_OPENAI_API_VERSION",
		"AZURE_OPENAI_BASE_URL",
		"AZURE_OPENAI_RESOURCE_NAME",
		"AZURE_OPENAI_DEPLOYMENT_NAME_MAP",
	} {
		if _, explicit := result[name]; !explicit && ambient[name] != "" {
			result[name] = ambient[name]
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// productionAuthError maps service categories to the existing product error
// vocabulary without including the rejected value, raw file bytes, or a key.
func productionAuthError(err error) error {
	var typed *auth.Error
	_ = errors.As(err, &typed)
	providerID := "provider"
	if typed != nil && typed.Provider != "" {
		providerID = typed.Provider
	}
	description := providerID + " credential"
	if typed != nil && strings.Contains(typed.Operation, "stored") {
		description = "stored " + providerID + " credential"
	} else if typed != nil && strings.Contains(typed.Operation, "configured") {
		description = "configured " + providerID + " credential"
	}
	switch {
	case errors.Is(err, auth.ErrCredentialType):
		return fmt.Errorf("%w: auth.json credential type is unsupported for %s", ErrUnsupportedProductionValue, providerID)
	case errors.Is(err, auth.ErrCommandFailed):
		return fmt.Errorf("%w: cannot resolve command-backed %s", ErrInvalidProductionConfig, description)
	case auth.IsKind(err, auth.KindNotConfigured):
		return fmt.Errorf("%w: %s references missing environment variable", ErrInvalidProductionConfig, description)
	case auth.IsKind(err, auth.KindPermission):
		return fmt.Errorf("%w: auth.json credential file permissions are unsafe", ErrInvalidProductionConfig)
	case auth.IsKind(err, auth.KindMalformed):
		return fmt.Errorf("%w: auth.json is malformed", ErrInvalidProductionConfig)
	case auth.IsKind(err, auth.KindCancelled):
		return fmt.Errorf("%w: resolve %s cancelled", ErrInvalidProductionConfig, description)
	case auth.IsKind(err, auth.KindTimeout):
		return fmt.Errorf("%w: resolve %s timed out", ErrInvalidProductionConfig, description)
	case auth.IsKind(err, auth.KindOAuth):
		return fmt.Errorf("%w: OAuth failed for %s", ErrInvalidProductionConfig, providerID)
	default:
		return fmt.Errorf("%w: cannot resolve %s", ErrInvalidProductionConfig, description)
	}
}

func validateResolvedAPIKey(value string, description string) (string, error) {
	if !utf8.ValidString(value) || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%w: %s is empty or invalid", ErrInvalidProductionConfig, description)
	}
	if strings.ContainsFunc(value, unicode.IsControl) {
		return "", fmt.Errorf("%w: %s contains a control character", ErrInvalidProductionConfig, description)
	}
	return value, nil
}

func validateProductionSessionID(value string) error {
	if err := session.ValidateSessionID(value); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidProductionConfig, err)
	}
	for _, character := range value {
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			character == '-' || character == '_' || character == '.' {
			continue
		}
		return fmt.Errorf("%w: session ID cannot be used in a default filename", ErrInvalidProductionConfig)
	}
	return nil
}

func productionSessionPathFactory(agentDir string, createdAt time.Time, sessionID string) SessionPathFactory {
	return productionSessionPathFactoryForEnv(agentDir, env.LocalID, env.LocalPathStyle(), createdAt, sessionID)
}

func productionSessionPathFactoryForEnv(agentDir, envID string, style env.PathStyle, createdAt time.Time, sessionID string) SessionPathFactory {
	fileTimestamp := createdAt.UTC().Truncate(time.Millisecond).Format("2006-01-02T15-04-05.000Z")
	fileTimestamp = strings.ReplaceAll(fileTimestamp, ".", "-")
	fileName := fileTimestamp + "_" + sessionID + ".jsonl"
	normalizedEnvID := env.NormalizeID(envID)
	return func(workingDir string) (string, error) {
		if normalizedEnvID == env.LocalID {
			resolvedWorkingDir, err := filepath.Abs(workingDir)
			if err != nil {
				return "", err
			}
			projectDirectory := env.EncodePathBucket(env.LocalID, env.LocalPathStyle(), resolvedWorkingDir)
			return filepath.Join(agentDir, "sessions", projectDirectory, fileName), nil
		}
		effectiveStyle := style
		if effectiveStyle == "" {
			effectiveStyle = env.PathStylePOSIX
		}
		projectDirectory := env.EncodePathBucket(normalizedEnvID, effectiveStyle, workingDir)
		return filepath.Join(agentDir, "sessions", projectDirectory, fileName), nil
	}
}
