package application

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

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

// SaveEnvironment creates or updates an environment configuration in
// environments.json and publishes an EnvironmentChangedEvent.
func (s *Service) SaveEnvironment(ctx context.Context, cfg env.Config) (env.Info, error) {
	if s == nil || s.envs == nil {
		return env.Info{}, errors.New("application service is unavailable")
	}
	if err := normalizeContext(ctx).Err(); err != nil {
		return env.Info{}, err
	}
	return s.envs.SaveConfig(cfg)
}

// DeleteEnvironment removes a non-local environment configuration and closes
// its driver.
func (s *Service) DeleteEnvironment(ctx context.Context, id string) error {
	if s == nil || s.envs == nil {
		return errors.New("application service is unavailable")
	}
	if err := normalizeContext(ctx).Err(); err != nil {
		return err
	}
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

// CreateWorkerPairingToken creates or updates a worker environment config with
// a freshly generated pairing token, stores only its SHA-256 hash, and returns
// the plaintext token once alongside the redacted Info snapshot.
func (s *Service) CreateWorkerPairingToken(ctx context.Context, cfg env.Config) (string, env.Info, error) {
	if s == nil || s.envs == nil {
		return "", env.Info{}, errors.New("application service is unavailable")
	}
	if err := normalizeContext(ctx).Err(); err != nil {
		return "", env.Info{}, err
	}
	id := strings.TrimSpace(cfg.ID)
	if err := env.ValidateID(id); err != nil {
		return "", env.Info{}, err
	}
	if id == env.LocalID {
		return "", env.Info{}, fmt.Errorf("%w: cannot create worker pairing token for %q", env.ErrInvalidConfig, env.LocalID)
	}
	if cfg.Driver != "" && cfg.Driver != env.DriverWorker {
		return "", env.Info{}, fmt.Errorf("%w: worker pairing token requires %q driver, got %q", env.ErrInvalidConfig, env.DriverWorker, cfg.Driver)
	}

	token, err := env.GenerateToken()
	if err != nil {
		return "", env.Info{}, err
	}
	tokenHash := env.HashToken(token)

	var next env.Config
	if existing, ok := s.envs.GetInfo(id); ok {
		if existing.Driver != env.DriverWorker {
			return "", env.Info{}, fmt.Errorf("%w: environment %q uses driver %q, not worker", env.ErrInvalidConfig, id, existing.Driver)
		}
		next = existing.Config.Clone()
		if cfg.Name != "" {
			next.Name = cfg.Name
		}
		if cfg.Description != "" {
			next.Description = cfg.Description
		}
		if cfg.DefaultCWD != "" {
			next.DefaultCWD = cfg.DefaultCWD
		}
		if cfg.ShellPath != "" {
			next.ShellPath = cfg.ShellPath
		}
		if cfg.CommandPrefix != "" {
			next.CommandPrefix = cfg.CommandPrefix
		}
		if cfg.Env != nil {
			next.Env = make(map[string]string, len(cfg.Env))
			for k, v := range cfg.Env {
				next.Env[k] = v
			}
		}
		if next.Worker == nil {
			next.Worker = &env.WorkerConfig{}
		}
		if cfg.Worker != nil && cfg.Worker.AllowedRoots != nil {
			next.Worker.AllowedRoots = append([]string(nil), cfg.Worker.AllowedRoots...)
		}
		next.Worker.TokenHash = tokenHash
		next.Worker.HasToken = false
	} else {
		next = cfg.Clone()
		next.ID = id
		if strings.TrimSpace(next.Name) == "" {
			next.Name = id
		}
		next.Driver = env.DriverWorker
		if next.Worker == nil {
			next.Worker = &env.WorkerConfig{}
		}
		next.Worker.TokenHash = tokenHash
		next.Worker.HasToken = false
	}

	info, err := s.envs.SaveConfig(next)
	if err != nil {
		return "", env.Info{}, err
	}
	return token, info, nil
}

// AcceptWorkerWebSocket authenticates and serves a reverse-connecting Worker
// WebSocket against Service's shared env.Manager.
func (s *Service) AcceptWorkerWebSocket(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.envs == nil {
		http.Error(w, "environment manager unavailable", http.StatusServiceUnavailable)
		return
	}
	s.envs.AcceptWorkerWebSocket(w, r)
}

// ExecuteControl runs an in-process internal/control command (env, session,
// docs, skill, artifact) against Service's pooled env.Manager, live sessions,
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
		Envs:   s.envs,
		Assets: s.coreAssets(ctx),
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
		deps.Session = s.controlSessionAccess(trimmedID)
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

func (s *Service) controlSessionAccess(sessionID string) control.SessionAccess {
	if managed, ok := s.active(sessionID); ok {
		if managed.external != nil {
			return &serviceExternalControlSession{ext: managed.external}
		}
		if managed.session != nil && managed.session.Runtime() != nil {
			if current := managed.session.Runtime().Session(); current != nil {
				return &serviceNativeControlSession{current: current}
			}
		}
	}
	if !s.nativeOnly && backendID(sessionID) {
		if b, err := s.binding(sessionID); err == nil {
			return &serviceReadonlyControlSession{service: s, info: b.Info}
		}
	}
	if info, found, err := s.findSession(sessionID); err == nil && found {
		return &serviceReadonlyControlSession{service: s, info: discoveredSessionInfo(info, nil)}
	}
	return nil
}

type serviceNativeControlSession struct {
	current *agent.AgentSession
}

func (a *serviceNativeControlSession) SessionID() string {
	return a.current.SessionManager().SessionID()
}

func (a *serviceNativeControlSession) EnvironmentID() string {
	return env.NormalizeID(a.current.EnvironmentID())
}

func (a *serviceNativeControlSession) ActiveEnvironment() (string, string) {
	envID, cwd := a.current.ActiveEnvironment()
	if cwd == "" {
		cwd = a.current.SessionManager().Cwd()
	}
	return env.NormalizeID(envID), cwd
}

func (a *serviceNativeControlSession) SwitchEnvironment(ctx context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error) {
	return a.current.SwitchEnvironment(ctx, envID, cwd)
}

func (a *serviceNativeControlSession) ContextStatus() (agent.ContextStatus, error) {
	return a.current.ContextStatus()
}

func (a *serviceNativeControlSession) RequestContextChange(ctx context.Context, req agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
	return a.current.RequestContextChange(ctx, req)
}

func (a *serviceNativeControlSession) ReadHistoryView(query session.HistoryViewQuery) (session.HistoryView, error) {
	return a.current.SessionManager().ReadHistoryView(query)
}

func (a *serviceNativeControlSession) LiveInfo() control.SessionLiveInfo {
	state := a.current.State()
	activeEnvID, activeCWD := a.ActiveEnvironment()
	name, _ := a.current.SessionManager().SessionName()
	info := control.SessionLiveInfo{
		SessionID:           a.SessionID(),
		EnvironmentID:       a.EnvironmentID(),
		ActiveEnvironmentID: activeEnvID,
		ActiveCWD:           activeCWD,
		ThinkingLevel:       string(state.ThinkingLevel),
		SessionName:         name,
		Phase:               string(a.current.Activity().Phase),
		MessageCount:        len(state.Active.Messages()),
	}
	if state.HasModel {
		info.Provider = state.Model.Provider()
		info.Model = state.Model.ID()
	}
	if usage, ok, err := a.current.GetContextUsage(); err == nil && ok {
		copyUsage := usage
		info.ContextUsage = &copyUsage
	}
	return info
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

func (a *serviceExternalControlSession) SwitchEnvironment(context.Context, string, string) (agent.EnvironmentChangeResult, error) {
	return agent.EnvironmentChangeResult{}, errors.New("external ACP sessions do not support switching native tool execution environment")
}

func (a *serviceExternalControlSession) ContextStatus() (agent.ContextStatus, error) {
	return agent.ContextStatus{}, errors.New("外部 Agent 会话不支持 pi-go 原生上下文换窗或状态命令")
}

func (a *serviceExternalControlSession) RequestContextChange(context.Context, agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
	return agent.ContextChangeResult{}, errors.New("外部 Agent 会话不支持 pi-go 原生上下文换窗或状态命令")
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
	service *Service
	info    SessionInfo
}

func (a *serviceReadonlyControlSession) SessionID() string { return a.info.ID }
func (a *serviceReadonlyControlSession) EnvironmentID() string {
	return env.NormalizeID(a.info.EnvironmentID)
}
func (a *serviceReadonlyControlSession) ActiveEnvironment() (string, string) {
	return env.NormalizeID(a.info.EnvironmentID), a.info.CWD
}
func (a *serviceReadonlyControlSession) SwitchEnvironment(context.Context, string, string) (agent.EnvironmentChangeResult, error) {
	return agent.EnvironmentChangeResult{}, errors.New("session is not currently active")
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
	return control.SessionLiveInfo{
		SessionID:           a.info.ID,
		EnvironmentID:       envID,
		ActiveEnvironmentID: envID,
		ActiveCWD:           a.info.CWD,
		SessionName:         a.info.Name,
		MessageCount:        a.info.MessageCount,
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
	fio := driver.FileIO()
	if fio == nil {
		return "", "", fmt.Errorf("%w: environment %q does not support file inspection", env.ErrUnsupported, normID)
	}
	style := driver.PathStyle()
	resolved, err := env.ResolveEnvPath(ctx, driver, "", value)
	if err != nil {
		return "", "", err
	}
	if !env.IsAbsPath(style, resolved) {
		return "", "", fmt.Errorf("cwd must be an absolute path on environment %q: %s", normID, value)
	}
	info, err := fio.Stat(ctx, resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("directory does not exist: %s", value)
		}
		return "", "", err
	}
	if !info.IsDir {
		return "", "", fmt.Errorf("path is not a directory: %s", value)
	}
	return resolved, style, nil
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
	if driver == nil || driver.Kind() == env.DriverLocal {
		return runGitRaw(ctx, cwd, maxBytes, args...)
	}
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
