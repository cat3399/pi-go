package application

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
	"github.com/cat3399/pi-go/internal/session"
)

// EnvManager returns the service's shared execution-environment manager.
func (s *Service) EnvManager() *env.Manager {
	if s == nil {
		return nil
	}
	return s.envs
}

func validateOptionalEnvID(envID string) (string, error) {
	trimmed := strings.TrimSpace(envID)
	if trimmed != "" {
		if err := env.ValidateID(trimmed); err != nil {
			return "", err
		}
	}
	return env.NormalizeID(trimmed), nil
}

func (s *Service) acquireEnvDriver(ctx context.Context, normID string) (env.Driver, error) {
	if s == nil || s.envs == nil {
		return nil, errors.New("environment manager is unavailable")
	}
	return s.envs.Acquire(normalizeContext(ctx), normID)
}

// ListEnvironments returns redacted Info snapshots for all configured execution
// environments with strictly zero remote network I/O.
func (s *Service) ListEnvironments() []env.Info {
	if s == nil || s.envs == nil {
		return []env.Info{}
	}
	return s.envs.List()
}

// GetEnvironment returns the redacted Info snapshot for id with strictly zero
// remote network I/O.
func (s *Service) GetEnvironment(id string) (env.Info, bool) {
	if s == nil || s.envs == nil {
		return env.Info{}, false
	}
	return s.envs.GetInfo(id)
}

// Serialize configuration changes through event delivery. A request cancelled
// while waiting must not issue a fresh credential or modify another device.
func (s *Service) lockEnvironmentConfig(ctx context.Context) error {
	if s == nil || s.envs == nil {
		return errors.New("application service is unavailable")
	}
	s.envConfigMu.Lock()
	if err := normalizeContext(ctx).Err(); err != nil {
		s.envConfigMu.Unlock()
		return err
	}
	return nil
}

// SaveEnvironment creates or updates an environment configuration in
// environments.json and publishes an EnvironmentChangedEvent.
func (s *Service) SaveEnvironment(ctx context.Context, cfg env.Config) (env.Info, error) {
	if err := s.lockEnvironmentConfig(ctx); err != nil {
		return env.Info{}, err
	}
	defer s.envConfigMu.Unlock()
	return s.envs.SaveConfig(cfg)
}

// DeleteEnvironment removes a non-local environment configuration and closes
// its driver.
func (s *Service) DeleteEnvironment(ctx context.Context, id string) error {
	if err := s.lockEnvironmentConfig(ctx); err != nil {
		return err
	}
	defer s.envConfigMu.Unlock()
	return s.envs.DeleteConfig(id)
}

// TestEnvironment probes an existing environment via Driver.Ping.
func (s *Service) TestEnvironment(ctx context.Context, id string) (env.Info, error) {
	if s == nil || s.envs == nil {
		return env.Info{}, errors.New("application service is unavailable")
	}
	return s.envs.Test(normalizeContext(ctx), id)
}

// TestEnvironmentConfig probes a candidate environment configuration without
// mutating persisted state.
func (s *Service) TestEnvironmentConfig(ctx context.Context, cfg env.Config) (env.Info, error) {
	if s == nil || s.envs == nil {
		return env.Info{}, errors.New("application service is unavailable")
	}
	return s.envs.TestConfig(normalizeContext(ctx), cfg)
}

// Manual create, automatic ID allocation and explicit rotation have distinct
// collision policies. Serialize with environment edits and their event delivery.
func (s *Service) CreateWorkerPairingToken(ctx context.Context, cfg env.Config) (string, env.Info, error) {
	if err := s.lockEnvironmentConfig(ctx); err != nil {
		return "", env.Info{}, err
	}
	defer s.envConfigMu.Unlock()
	return s.envs.CreateWorker(cfg)
}

func (s *Service) RotateWorkerToken(ctx context.Context, id string) (string, env.Info, error) {
	if err := s.lockEnvironmentConfig(ctx); err != nil {
		return "", env.Info{}, err
	}
	defer s.envConfigMu.Unlock()
	return s.envs.RotateWorkerToken(env.Config{ID: id})
}

func (s *Service) CancelWorkerRegistration(ctx context.Context, id, token string) error {
	if err := s.lockEnvironmentConfig(ctx); err != nil {
		return err
	}
	defer s.envConfigMu.Unlock()
	return s.envs.CancelWorkerRegistration(id, token)
}

func (s *Service) RegisterWorker(ctx context.Context, preferredID string) (string, env.Info, error) {
	if err := s.lockEnvironmentConfig(ctx); err != nil {
		return "", env.Info{}, err
	}
	defer s.envConfigMu.Unlock()
	return s.envs.RegisterWorker(preferredID)
}

func (s *Service) RevokeWorker(ctx context.Context, token string) error {
	if err := s.lockEnvironmentConfig(ctx); err != nil {
		return err
	}
	defer s.envConfigMu.Unlock()
	return s.envs.RevokeWorker(token)
}

func externalEnvironmentOffline(envs *env.Manager, activeEnvID string) bool {
	normID := env.NormalizeID(activeEnvID)
	if envs == nil || normID == env.LocalID {
		return false
	}
	info, ok := envs.GetInfo(normID)
	if !ok {
		return true
	}
	return info.Status == env.StatusOffline || info.Status == env.StatusError
}

// ExecuteControl runs an in-process internal/control command (env, session,
// docs, artifact) against Service's pooled env.Manager, live sessions,
// and Core assets.
func (s *Service) ExecuteControl(ctx context.Context, sessionID string, args []string, stdin string, report func(string)) (string, error) {
	if s == nil {
		return "", errors.New("application service is unavailable")
	}
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	deps := control.Deps{
		Envs:            s.envs,
		Assets:          s.coreAssets(ctx),
		TestEnvironment: s.TestEnvironment,
		ListSessions: func() ([]session.SessionInfo, error) {
			values, err := s.ListSessions()
			if err != nil {
				return nil, err
			}
			out := make([]session.SessionInfo, 0, len(values))
			for _, item := range values {
				out = append(out, session.SessionInfo{
					Path:                   item.Path,
					ID:                     item.ID,
					Cwd:                    item.CWD,
					EnvironmentID:          env.NormalizeID(item.EnvironmentID),
					Name:                   item.Name,
					HasName:                item.Name != "",
					Created:                item.Created,
					Modified:               item.Modified,
					MessageCount:           item.MessageCount,
					FirstMessage:           item.FirstMessage,
					LastAssistantMessageID: item.LastAssistantMessageID,
				})
			}
			return out, nil
		},
		ReadHistoryByID: func(id string, query session.HistoryViewQuery) (session.HistoryView, error) {
			return s.ReadHistoryView(id, query)
		},
	}
	if trimmedID := strings.TrimSpace(sessionID); trimmedID != "" {
		access, disableEnvSwitch := s.controlSessionDeps(trimmedID)
		if access == nil {
			return "", fmt.Errorf("%w: %q", ErrSessionUnavailable, trimmedID)
		}
		deps.Session = access
		deps.DisableEnvSwitch = disableEnvSwitch
	}
	return control.Execute(ctx, deps, args, stdin, report)
}

type serviceCoreAssets struct {
	agentDir    string
	docsDir     string
	readmePath  string
	artifactDir string
}

func (a serviceCoreAssets) AgentDir() string    { return a.agentDir }
func (a serviceCoreAssets) DocsDir() string     { return a.docsDir }
func (a serviceCoreAssets) ReadmePath() string  { return a.readmePath }
func (a serviceCoreAssets) ArtifactDir() string { return a.artifactDir }

func (s *Service) artifactDirectory() string {
	if s == nil {
		return ""
	}
	if dir := strings.TrimSpace(s.production.BashArtifactDirectory); dir != "" {
		return dir
	}
	if strings.TrimSpace(s.paths.AgentDir) == "" {
		return ""
	}
	return filepath.Join(s.paths.AgentDir, "artifacts")
}

func (s *Service) coreAssets(ctx context.Context) control.CoreAssetAccess {
	assets := serviceCoreAssets{
		agentDir:    s.paths.AgentDir,
		docsDir:     s.production.DocsDir,
		artifactDir: s.artifactDirectory(),
	}
	if docs, err := app.ProductionDocumentation(ctx, s.production, s.paths); err == nil {
		if docs.DocsPath != "" {
			assets.docsDir = docs.DocsPath
		}
		if docs.ReadmePath != "" {
			assets.readmePath = docs.ReadmePath
		}
	}
	return assets
}

func (s *Service) controlSessionDeps(sessionID string) (control.SessionAccess, bool) {
	if managed, ok := s.active(sessionID); ok {
		if managed.external != nil {
			return &serviceExternalControlSession{ext: managed.external}, true
		}
		if managed.session != nil && managed.session.Runtime() != nil {
			rt := managed.session.Runtime()
			if current := rt.Session(); current != nil {
				access := control.NewAgentSessionAccess(func() *agent.AgentSession {
					return rt.Session()
				}, current.SessionManager())
				return access, false
			}
		}
	}
	if !s.nativeOnly && backendID(sessionID) {
		if b, err := s.binding(sessionID); err == nil {
			return &serviceReadonlyControlSession{service: s, info: b.Info}, true
		}
	}
	if snapshot, err := s.ReadSessionMetadata(sessionID); err == nil {
		return &serviceReadonlyControlSession{service: s, info: snapshot.Info, activeID: snapshot.ActiveEnvironmentID, activeCWD: snapshot.ActiveCWD, interruption: snapshot.Interruption}, true
	}
	return nil, false
}

type serviceExternalControlSession struct {
	ext *externalSession
}

func (a *serviceExternalControlSession) SessionID() string { return a.ext.id }

func (a *serviceExternalControlSession) EnvironmentID() string {
	a.ext.mu.Lock()
	defer a.ext.mu.Unlock()
	if a.ext.view == nil {
		return env.LocalID
	}
	return env.NormalizeID(a.ext.view.binding.Info.EnvironmentID)
}

func (a *serviceExternalControlSession) ActiveEnvironment() (string, string) {
	a.ext.mu.Lock()
	defer a.ext.mu.Unlock()
	if a.ext.view == nil {
		return env.LocalID, ""
	}
	return env.NormalizeID(a.ext.view.binding.Info.EnvironmentID), a.ext.view.binding.Info.CWD
}

// External runtimes own their own execution context. The bridge supports
// explicit, stateless environment commands only.
func (a *serviceExternalControlSession) AdmitExecution(ctx context.Context) (context.Context, error) {
	return ctx, nil
}

func (a *serviceExternalControlSession) SwitchEnvironment(context.Context, string, string) (agent.EnvironmentChangeResult, error) {
	return agent.EnvironmentChangeResult{}, errors.New("external ACP sessions do not support switching native tool execution environment")
}

func (a *serviceExternalControlSession) ContextStatus() (agent.ContextStatus, error) {
	return agent.ContextStatus{}, errors.New("external ACP sessions do not support native context status or window handoff commands")
}

func (a *serviceExternalControlSession) RequestContextChange(context.Context, agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
	return agent.ContextChangeResult{}, errors.New("external ACP sessions do not support native context status or window handoff commands")
}

func (a *serviceExternalControlSession) ReadHistoryView(query session.HistoryViewQuery) (session.HistoryView, error) {
	a.ext.mu.Lock()
	v := a.ext.view
	a.ext.mu.Unlock()
	if v == nil {
		return session.HistoryView{}, ErrSessionUnavailable
	}
	return v.history.manager.ReadHistoryView(query)
}

func (a *serviceExternalControlSession) LiveInfo() control.SessionLiveInfo {
	a.ext.mu.Lock()
	defer a.ext.mu.Unlock()
	if a.ext.view == nil {
		return control.SessionLiveInfo{SessionID: a.ext.id, EnvironmentID: env.LocalID, ActiveEnvironmentID: env.LocalID}
	}
	state := a.ext.stateLocked()
	info := control.SessionLiveInfo{
		SessionID:           state.SessionID,
		EnvironmentID:       env.NormalizeID(state.EnvironmentID),
		ActiveEnvironmentID: env.NormalizeID(state.ActiveEnvironmentID),
		ActiveCWD:           state.ActiveCWD,
		ThinkingLevel:       string(state.ThinkingLevel),
		Phase:               state.Phase.String(),
		MessageCount:        state.MessageCount,
		ContextUsage:        state.ContextUsage,
	}
	if state.SessionName != nil {
		info.SessionName = *state.SessionName
	}
	if state.Backend != nil {
		info.Provider = state.Backend.ID
		info.Model = state.Backend.Model
	}
	return info
}

type serviceReadonlyControlSession struct {
	activeID, activeCWD, interruption string
	service                           *Service
	info                              SessionInfo
}

func (a *serviceReadonlyControlSession) SessionID() string { return a.info.ID }
func (a *serviceReadonlyControlSession) EnvironmentID() string {
	return env.NormalizeID(a.info.EnvironmentID)
}
func (a *serviceReadonlyControlSession) ActiveEnvironment() (string, string) {
	if a.activeID != "" {
		return a.activeID, a.activeCWD
	}
	return env.NormalizeID(a.info.EnvironmentID), a.info.CWD
}
func (a *serviceReadonlyControlSession) SwitchEnvironment(context.Context, string, string) (agent.EnvironmentChangeResult, error) {
	return agent.EnvironmentChangeResult{}, errors.New("session is not currently active")
}
func (a *serviceReadonlyControlSession) AdmitExecution(ctx context.Context) (context.Context, error) {
	if a.interruption != "" {
		return ctx, fmt.Errorf("%w: %s. Explicitly select an environment with env use", env.ErrOffline, a.interruption)
	}
	return ctx, nil
}
func (a *serviceReadonlyControlSession) ContextStatus() (agent.ContextStatus, error) {
	return agent.ContextStatus{}, errors.New("session is not currently active")
}
func (a *serviceReadonlyControlSession) RequestContextChange(context.Context, agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
	return agent.ContextChangeResult{}, errors.New("session is not currently active")
}
func (a *serviceReadonlyControlSession) ReadHistoryView(query session.HistoryViewQuery) (session.HistoryView, error) {
	return a.service.ReadHistoryView(a.info.ID, query)
}
func (a *serviceReadonlyControlSession) LiveInfo() control.SessionLiveInfo {
	envID := env.NormalizeID(a.info.EnvironmentID)
	activeID, cwd := a.ActiveEnvironment()
	return control.SessionLiveInfo{
		SessionID:           a.info.ID,
		EnvironmentID:       envID,
		ActiveEnvironmentID: activeID,
		ActiveCWD:           cwd, ActiveOffline: a.interruption != "", ActiveOfflineReason: a.interruption,
		SessionName:  a.info.Name,
		MessageCount: a.info.MessageCount,
	}
}

func (s *Service) validateCWDInEnv(ctx context.Context, envID, value string) (string, env.PathStyle, error) {
	rawEnvID := strings.TrimSpace(envID)
	if rawEnvID != "" {
		if err := env.ValidateID(rawEnvID); err != nil {
			return "", "", err
		}
	}
	normID := env.NormalizeID(rawEnvID)
	if normID == env.LocalID {
		resolved, err := ValidateCWD(value)
		if err != nil {
			return "", "", err
		}
		return resolved, env.LocalPathStyle(), nil
	}
	ctx = normalizeContext(ctx)
	if s == nil || s.envs == nil {
		return "", "", errors.New("environment manager is unavailable")
	}
	driver, err := s.envs.Acquire(ctx, normID)
	if err != nil {
		return "", "", err
	}
	return validateCWDWithDriver(ctx, normID, driver, value)
}

func validateCWDWithDriver(ctx context.Context, normID string, driver env.Driver, value string) (string, env.PathStyle, error) {
	ctx = normalizeContext(ctx)
	value = strings.TrimSpace(value)
	if value == "" {
		snap := driver.SnapshotInfo()
		value = strings.TrimSpace(snap.DefaultCWD)
		if value == "" {
			value = strings.TrimSpace(snap.Config.DefaultCWD)
		}
		if value == "" {
			value = strings.TrimSpace(snap.HomeDir)
		}
		if value == "" {
			if probed, pingErr := driver.Ping(ctx); pingErr == nil {
				value = strings.TrimSpace(probed.DefaultCWD)
				if value == "" {
					value = strings.TrimSpace(probed.Config.DefaultCWD)
				}
				if value == "" {
					value = strings.TrimSpace(probed.HomeDir)
				}
			} else if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
		}
		if value == "" {
			return "", "", errors.New("cwd is required")
		}
	}
	target, err := env.ResolveTarget(ctx, driver, "", value)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("directory does not exist: %s", value)
	}
	return target.CWD, target.PathStyle, err
}

// envPathStyleNoIO resolves the PathStyle for envID with strictly zero network
// I/O, consulting Manager.GetInfo first and falling back to lexical path hints.
func (s *Service) envPathStyleNoIO(envID, samplePath string) env.PathStyle {
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		return env.LocalPathStyle()
	}
	if s != nil && s.envs != nil {
		if info, ok := s.envs.GetInfo(normID); ok && info.PathStyle != "" {
			return info.PathStyle
		}
	}
	if looksLikeWindowsPath(samplePath) {
		return env.PathStyleWindows
	}
	return env.PathStylePOSIX
}

func looksLikeWindowsPath(p string) bool {
	if len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' {
		return true
	}
	return strings.HasPrefix(p, `\\`)
}

func (s *Service) normalizeProjectPathInEnv(envID string, style env.PathStyle, value string) (string, error) {
	normID := env.NormalizeID(envID)
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("project path is required")
	}
	if normID == env.LocalID {
		return normalizeProjectPath(value)
	}
	if style == "" {
		style = s.envPathStyleNoIO(normID, value)
	}
	cleaned := env.CleanPath(style, value)
	if !env.IsAbsPath(style, cleaned) {
		return "", fmt.Errorf("project path must be absolute for environment %q: %s", normID, value)
	}
	return cleaned, nil
}

func (s *Service) projectKeyInEnv(envID string, style env.PathStyle, value string) string {
	normID := env.NormalizeID(envID)
	cleaned, err := s.normalizeProjectPathInEnv(normID, style, value)
	if err != nil {
		return ""
	}
	if normID == env.LocalID {
		return env.LocalID + "\x00" + cleaned
	}
	if style == "" {
		style = s.envPathStyleNoIO(normID, cleaned)
	}
	return normID + "\x00" + env.PathKey(style, cleaned)
}

func envCacheKey(envID string, style env.PathStyle, path string) string {
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		return env.LocalID + "\x00" + filepath.Clean(path)
	}
	if style == "" {
		if looksLikeWindowsPath(path) {
			style = env.PathStyleWindows
		} else {
			style = env.PathStylePOSIX
		}
	}
	return normID + "\x00" + env.PathKey(style, path)
}

var (
	errEnvExecOutputExceeded = errors.New("env exec output exceeded limit")
	errEnvExecTimedOut       = errors.New("env exec operation timed out")
)

func runEnvArgs(ctx context.Context, driver env.Driver, cwd string, timeout time.Duration, maxBytes int, stdoutOnly bool, args ...string) ([]byte, env.ExitStatus, error) {
	if driver == nil {
		return nil, env.ExitStatus{}, errors.New("environment driver is unavailable")
	}
	opCtx, cancel := context.WithTimeout(normalizeContext(ctx), timeout)
	defer cancel()
	var buf bytes.Buffer
	exceeded := false
	status, err := driver.Exec(opCtx, env.ExecRequest{
		Args:       append([]string(nil), args...),
		WorkingDir: cwd,
		EnvOverlay: []string{"LC_ALL=C"},
		UnsetEnv:   product.SessionEnvKeys(),
		StdoutOnly: stdoutOnly,
	}, func(chunk []byte) error {
		if maxBytes > 0 && buf.Len()+len(chunk) > maxBytes {
			exceeded = true
			return errEnvExecOutputExceeded
		}
		_, _ = buf.Write(chunk)
		return nil
	})
	if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
		return nil, status, errEnvExecTimedOut
	}
	if exceeded {
		return nil, status, fmt.Errorf("%w (%d bytes)", errEnvExecOutputExceeded, maxBytes)
	}
	if err != nil {
		return buf.Bytes(), status, err
	}
	return buf.Bytes(), status, nil
}

func runGitRawInEnv(ctx context.Context, driver env.Driver, cwd string, maxBytes int, args ...string) ([]byte, error) {

	argv := make([]string, 0, len(args)+1)
	argv = append(argv, "git")
	argv = append(argv, args...)
	output, status, err := runEnvArgs(ctx, driver, cwd, gitChangesTimeout, maxBytes, true, argv...)
	if err != nil {
		if errors.Is(err, errEnvExecTimedOut) {
			return nil, errors.New("git operation timed out")
		}
		if errors.Is(err, errEnvExecOutputExceeded) {
			return nil, fmt.Errorf("git output exceeded %d bytes", maxBytes)
		}
		return nil, err
	}
	if status.HasCode && status.Code != 0 {
		if msg := strings.TrimSpace(string(output)); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("git exited with status %d", status.Code)
	}
	return output, nil
}
