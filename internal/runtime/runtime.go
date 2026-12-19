// Package agentruntime owns the transport-neutral AgentSession replacement
// lifecycle. It mirrors coding-agent's agent-session-runtime.ts boundary: the
// host factory assembles cwd-bound services and the runtime coordinates session
// managers, lifecycle hooks, replacement ordering, and resource ownership.
package agentruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/auth"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/model"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/terminal"
)

type DiagnosticKind string

const (
	DiagnosticInfo    DiagnosticKind = "info"
	DiagnosticWarning DiagnosticKind = "warning"
	DiagnosticError   DiagnosticKind = "error"
)

type Diagnostic struct {
	Kind    DiagnosticKind
	Message string
}

// EnvironmentAcquirer resolves a live execution environment driver by ID.
// *env.Manager satisfies this interface directly.
type EnvironmentAcquirer interface {
	Acquire(ctx context.Context, id string) (env.Driver, error)
}

// Services is the cwd-bound service set replaced together with AgentSession.
// The concrete fields correspond to the Go product services that currently
// exist; hosts may leave a service nil when their assembly does not use it.
type Services struct {
	CWD             string
	EnvironmentID   string
	AgentDir        string
	Envs            EnvironmentAcquirer
	ModelRuntime    *model.Runtime
	ResourceService *resource.Service
	// ResolveResourcePaths samples the current effective settings arrays during
	// AgentSession reload. ResourceService publishes those paths atomically with
	// its newly discovered snapshot.
	ResolveResourcePaths func() (skillPaths, promptPaths []string)
	AuthRuntime          *auth.Runtime
	Provider             provider.Provider
	Tool                 agent.ToolExecutor
	Tools                []provider.ToolDefinition
	StandaloneBash       agent.StandaloneBashExecutor
	Terminals            *terminal.Service
	EnvironmentSwitcher  agent.EnvironmentSwitcher
	ReloadTools          func(context.Context) (agent.ToolRuntime, error)
}

type CreateOptions struct {
	CWD               string
	AgentDir          string
	SessionManager    *session.SessionManager
	SessionStartEvent *agent.SessionStartHookEvent
}

type CreateResult struct {
	Session              *agent.AgentSession
	Services             *Services
	Diagnostics          []Diagnostic
	ModelFallbackMessage *string
}

type Factory func(context.Context, CreateOptions) (CreateResult, error)

type InitialOptions struct {
	CWD               string
	AgentDir          string
	Envs              EnvironmentAcquirer
	SessionManager    *session.SessionManager
	SessionStartEvent *agent.SessionStartHookEvent
}

type ReplacementResult struct {
	Cancelled bool
}

type WithSession func(context.Context, *agent.AgentSession) error

type SwitchOptions struct {
	CWDOverride string
	WithSession WithSession
}

type NewOptions struct {
	ParentSession string
	EnvironmentID string
	CWD           string
	PathStyle     env.PathStyle
	Setup         func(context.Context, *session.SessionManager) error
	WithSession   WithSession
}

type ForkOptions struct {
	Position    agent.ForkPosition
	WithSession WithSession
}

type ForkResult struct {
	Cancelled    bool
	SelectedText *string
}

type SessionCwdIssue struct {
	SessionFile   string
	SessionCWD    string
	FallbackCWD   string
	EnvironmentID string
}

type MissingSessionCwdError struct{ Issue SessionCwdIssue }

func (e *MissingSessionCwdError) Error() string {
	sessionFile := ""
	if e.Issue.SessionFile != "" {
		sessionFile = "\nSession file: " + e.Issue.SessionFile
	}
	envLine := ""
	if e.Issue.EnvironmentID != "" && env.NormalizeID(e.Issue.EnvironmentID) != env.LocalID {
		envLine = "\nEnvironment: " + env.NormalizeID(e.Issue.EnvironmentID)
	}
	return fmt.Sprintf("Stored session working directory does not exist: %s%s%s\nCurrent working directory: %s", e.Issue.SessionCWD, envLine, sessionFile, e.Issue.FallbackCWD)
}

type SessionImportFileNotFoundError struct{ FilePath string }

func (e *SessionImportFileNotFoundError) Error() string { return "File not found: " + e.FilePath }

type Runtime struct {
	opMu sync.Mutex
	mu   sync.RWMutex

	session              *agent.AgentSession
	services             *Services
	factory              Factory
	diagnostics          []Diagnostic
	modelFallbackMessage *string
	rebindSession        func(context.Context, *agent.AgentSession) error
	beforeInvalidate     func()
	disposed             bool
}

func Create(ctx context.Context, factory Factory, options InitialOptions) (*Runtime, error) {
	if factory == nil {
		return nil, errors.New("agent runtime factory is required")
	}
	if options.SessionManager == nil {
		return nil, errors.New("session manager is required")
	}
	if err := AssertSessionWorkspaceExists(normalizeContext(ctx), options.SessionManager, options.Envs, options.CWD); err != nil {
		return nil, err
	}
	result, err := factory(normalizeContext(ctx), CreateOptions{
		CWD: options.CWD, AgentDir: options.AgentDir, SessionManager: options.SessionManager,
		SessionStartEvent: cloneStartEvent(options.SessionStartEvent),
	})
	if err != nil {
		cleanupInitialCreateResult(result)
		return nil, err
	}
	if err := validateCreateResult(result, options.SessionManager); err != nil {
		cleanupInitialCreateResult(result)
		return nil, err
	}
	return &Runtime{
		session: result.Session, services: result.Services, factory: factory,
		diagnostics: cloneDiagnostics(result.Diagnostics), modelFallbackMessage: cloneString(result.ModelFallbackMessage),
	}, nil
}

func (r *Runtime) Session() *agent.AgentSession {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.session
}

func (r *Runtime) Services() *Services {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.services
}

func (r *Runtime) CWD() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.services == nil {
		return ""
	}
	return r.services.CWD
}

func (r *Runtime) Diagnostics() []Diagnostic {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneDiagnostics(r.diagnostics)
}

func (r *Runtime) ModelFallbackMessage() *string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneString(r.modelFallbackMessage)
}

func (r *Runtime) SetRebindSession(callback func(context.Context, *agent.AgentSession) error) {
	r.mu.Lock()
	r.rebindSession = callback
	r.mu.Unlock()
}

func (r *Runtime) SetBeforeSessionInvalidate(callback func()) {
	r.mu.Lock()
	r.beforeInvalidate = callback
	r.mu.Unlock()
}

// Reload refreshes the current AgentSession in place. The runtime operation
// gate serializes it with new/resume/fork/import/dispose, while rebind runs at
// AgentSession's original before-session-start boundary.
func (r *Runtime) Reload(ctx context.Context) error {
	if r == nil {
		return errors.New("agent runtime is disposed")
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	ctx = normalizeContext(ctx)
	current, _, err := r.current()
	if err != nil {
		return err
	}
	r.mu.RLock()
	rebind := r.rebindSession
	r.mu.RUnlock()
	return current.Reload(ctx, agent.ReloadOptions{BeforeSessionStart: func(reloadCtx context.Context) error {
		if rebind == nil {
			return nil
		}
		return rebind(reloadCtx, current)
	}})
}

func (r *Runtime) SwitchSession(ctx context.Context, sessionPath string, options SwitchOptions) (ReplacementResult, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	ctx = normalizeContext(ctx)
	current, services, err := r.current()
	if err != nil {
		return ReplacementResult{}, err
	}
	before, err := current.PrepareSessionSwitch(ctx, agent.SessionBeforeSwitchEvent{Reason: agent.SessionSwitchResume, TargetSessionFile: stringPointer(sessionPath)})
	if err != nil {
		return ReplacementResult{}, err
	}
	if before.Cancel.Cancelled() {
		return ReplacementResult{Cancelled: true}, nil
	}
	previous := managerFile(current.SessionManager())
	nextManager, err := session.OpenSessionManager(sessionPath, "", options.CWDOverride)
	if err != nil {
		return ReplacementResult{}, err
	}
	owned := true
	defer func() {
		if owned {
			_ = nextManager.Close()
		}
	}()
	if err := AssertSessionWorkspaceExists(ctx, nextManager, services.Envs, services.CWD); err != nil {
		return ReplacementResult{}, err
	}
	if err := r.teardownCurrent(ctx, agent.ShutdownResume, managerFile(nextManager)); err != nil {
		return ReplacementResult{}, err
	}
	result, err := r.factory(ctx, CreateOptions{
		CWD: nextManager.Cwd(), AgentDir: services.AgentDir, SessionManager: nextManager,
		SessionStartEvent: startEvent(agent.SessionResume, previous),
	})
	if err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ReplacementResult{}, err
	}
	if err := validateCreateResult(result, nextManager); err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ReplacementResult{}, err
	}
	owned = false
	r.apply(result)
	if err := r.finishReplacement(ctx, options.WithSession); err != nil {
		return ReplacementResult{}, err
	}
	return ReplacementResult{}, nil
}

func (r *Runtime) NewSession(ctx context.Context, options NewOptions) (ReplacementResult, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	ctx = normalizeContext(ctx)
	current, services, err := r.current()
	if err != nil {
		return ReplacementResult{}, err
	}
	before, err := current.PrepareSessionSwitch(ctx, agent.SessionBeforeSwitchEvent{Reason: agent.SessionSwitchNew})
	if err != nil {
		return ReplacementResult{}, err
	}
	if before.Cancel.Cancelled() {
		return ReplacementResult{Cancelled: true}, nil
	}
	previous := managerFile(current.SessionManager())
	manager := current.SessionManager()
	currentEnvID := env.NormalizeID(services.EnvironmentID)
	if strings.TrimSpace(services.EnvironmentID) == "" {
		currentEnvID = env.NormalizeID(manager.EnvironmentID())
	}
	envID := env.NormalizeID(manager.EnvironmentID())
	if strings.TrimSpace(options.EnvironmentID) != "" {
		envID = env.NormalizeID(options.EnvironmentID)
		if err := env.ValidateID(envID); err != nil {
			return ReplacementResult{}, err
		}
	}
	explicitCWD := strings.TrimSpace(options.CWD)
	crossEnv := envID != currentEnvID

	targetCWD := explicitCWD
	pathStyle := options.PathStyle
	targetSessionDir := manager.SessionDir()
	if !crossEnv && explicitCWD == "" {
		targetCWD = services.CWD
		if targetCWD == "" {
			targetCWD = manager.Cwd()
		}
		if pathStyle == "" {
			pathStyle = primarySessionPathStyle(manager, envID)
		}
	} else {
		if crossEnv {
			if services.Envs != nil {
				drv, acqErr := services.Envs.Acquire(ctx, envID)
				if acqErr != nil {
					return ReplacementResult{}, acqErr
				}
				if pathStyle == "" {
					pathStyle = drv.PathStyle()
				}
				resolved, resErr := env.ResolveEnvPath(ctx, drv, "", targetCWD)
				if resErr != nil {
					return ReplacementResult{}, resErr
				}
				targetCWD = resolved
			} else if envID == env.LocalID {
				if pathStyle == "" {
					pathStyle = env.LocalPathStyle()
				}
				if targetCWD == "" {
					wd, wdErr := os.Getwd()
					if wdErr != nil {
						return ReplacementResult{}, wdErr
					}
					targetCWD = wd
				}
			} else {
				if targetCWD == "" {
					return ReplacementResult{}, fmt.Errorf("cannot resolve working directory for environment %q without an environment acquirer", envID)
				}
				if pathStyle == "" {
					pathStyle = inferPathStyle(envID, targetCWD)
				}
			}
		} else {
			if pathStyle == "" {
				pathStyle = primarySessionPathStyle(manager, envID)
			}
			if services.Envs != nil {
				if drv, acqErr := services.Envs.Acquire(ctx, envID); acqErr == nil && drv != nil {
					if pathStyle == "" {
						pathStyle = drv.PathStyle()
					}
					if resolved, resErr := env.ResolveEnvPath(ctx, drv, "", targetCWD); resErr == nil && resolved != "" {
						targetCWD = resolved
					}
				}
			}
			if pathStyle == "" {
				pathStyle = inferPathStyle(envID, targetCWD)
			}
		}
		if manager.IsPersisted() {
			targetSessionDir, err = resolveBucketSessionDir(envID, pathStyle, targetCWD, services, manager)
			if err != nil {
				return ReplacementResult{}, err
			}
		}
	}
	newSessionOpts := session.NewSessionOptions{
		ParentSession: options.ParentSession,
		EnvironmentID: envID,
		PathStyle:     pathStyle,
	}
	var nextManager *session.SessionManager
	if manager.IsPersisted() {
		nextManager, err = session.CreateSessionManager(targetCWD, targetSessionDir, newSessionOpts)
	} else {
		nextManager, err = session.InMemorySessionManager(targetCWD, newSessionOpts)
	}
	if err != nil {
		return ReplacementResult{}, err
	}
	owned := true
	defer func() {
		if owned {
			_ = nextManager.Close()
		}
	}()
	if err := r.teardownCurrent(ctx, agent.ShutdownNew, managerFile(nextManager)); err != nil {
		return ReplacementResult{}, err
	}
	result, err := r.factory(ctx, CreateOptions{
		CWD: nextManager.Cwd(), AgentDir: services.AgentDir, SessionManager: nextManager,
		SessionStartEvent: startEvent(agent.SessionNew, previous),
	})
	if err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ReplacementResult{}, err
	}
	if err := validateCreateResult(result, nextManager); err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ReplacementResult{}, err
	}
	owned = false
	r.apply(result)
	if options.Setup != nil {
		if err := options.Setup(ctx, result.Session.SessionManager()); err != nil {
			return ReplacementResult{}, err
		}
		if err := result.Session.ReloadMessagesFromSession(); err != nil {
			return ReplacementResult{}, err
		}
	}
	if err := r.finishReplacement(ctx, options.WithSession); err != nil {
		return ReplacementResult{}, err
	}
	return ReplacementResult{}, nil
}

func (r *Runtime) Fork(ctx context.Context, entryID string, options ForkOptions) (ForkResult, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	ctx = normalizeContext(ctx)
	prepared, err := r.prepareFork(ctx, entryID, options.Position)
	if err != nil || prepared.result.Cancelled {
		return prepared.result, err
	}
	nextManager, services, previous := prepared.manager, prepared.services, prepared.previous
	owned := true
	defer func() {
		if owned {
			_ = nextManager.Close()
		}
	}()
	if err := r.teardownCurrent(ctx, agent.ShutdownFork, managerFile(nextManager)); err != nil {
		return ForkResult{}, err
	}
	result, err := r.factory(ctx, CreateOptions{
		CWD: nextManager.Cwd(), AgentDir: services.AgentDir, SessionManager: nextManager,
		SessionStartEvent: startEvent(agent.SessionFork, previous),
	})
	if err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ForkResult{}, err
	}
	if err := validateCreateResult(result, nextManager); err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ForkResult{}, err
	}
	owned = false
	r.apply(result)
	if err := r.finishReplacement(ctx, options.WithSession); err != nil {
		return ForkResult{}, err
	}
	return prepared.result, nil
}

// CreateFork assembles an independently owned Runtime at the selected history
// position. The source keeps its current AgentSession, queues, and running work.
// Application owns registration and the lifetime of the returned Runtime.
func (r *Runtime) CreateFork(ctx context.Context, entryID string, options ForkOptions) (*Runtime, ForkResult, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	ctx = normalizeContext(ctx)
	prepared, err := r.prepareFork(ctx, entryID, options.Position)
	if err != nil || prepared.result.Cancelled {
		return nil, prepared.result, err
	}
	next, err := Create(ctx, r.factory, InitialOptions{
		CWD: prepared.manager.Cwd(), AgentDir: prepared.services.AgentDir, Envs: prepared.services.Envs, SessionManager: prepared.manager,
		SessionStartEvent: startEvent(agent.SessionFork, prepared.previous),
	})
	if err != nil {
		_ = prepared.manager.Close()
		return nil, ForkResult{}, err
	}
	if options.WithSession != nil {
		if err := options.WithSession(ctx, next.Session()); err != nil {
			_ = next.Dispose(context.Background())
			return nil, ForkResult{}, err
		}
	}
	return next, prepared.result, nil
}

type preparedFork struct {
	manager  *session.SessionManager
	services *Services
	previous *string
	result   ForkResult
}

// Caller holds opMu, keeping lifecycle replacement separate from the history
// copy while allowing AgentSession's active run to continue appending.
func (r *Runtime) prepareFork(ctx context.Context, entryID string, requestedPosition agent.ForkPosition) (preparedFork, error) {
	current, services, err := r.current()
	if err != nil {
		return preparedFork{}, err
	}
	position := requestedPosition
	if position == "" {
		position = agent.ForkBefore
	}
	if position != agent.ForkBefore && position != agent.ForkAt {
		return preparedFork{}, fmt.Errorf("invalid fork position %q", position)
	}
	before, err := current.PrepareSessionFork(ctx, agent.SessionBeforeForkEvent{EntryID: entryID, Position: position})
	if err != nil {
		return preparedFork{}, err
	}
	if before.Cancel.Cancelled() {
		return preparedFork{result: ForkResult{Cancelled: true}}, nil
	}
	manager := current.SessionManager()
	selected, ok := manager.Entry(entryID)
	if !ok {
		return preparedFork{}, errors.New("Invalid entry ID for forking")
	}
	targetLeafID := ""
	var selectedText *string
	if position == agent.ForkAt {
		targetLeafID = selected.ID()
	} else {
		message, ok := selected.Message()
		if !ok || message.Role() != llm.RoleUser {
			return preparedFork{}, errors.New("Invalid entry ID for forking")
		}
		text := extractUserMessageText(message)
		selectedText = &text
		if parent, ok := selected.ParentID(); ok {
			targetLeafID = parent
		}
	}
	previous := managerFile(manager)
	var nextManager *session.SessionManager
	if targetLeafID == "" {
		parent := ""
		if previous != nil {
			parent = *previous
		}
		envID := manager.EnvironmentID()
		forkOpts := session.NewSessionOptions{
			ParentSession: parent,
			EnvironmentID: envID,
			PathStyle:     primarySessionPathStyle(manager, envID),
		}
		if manager.IsPersisted() {
			nextManager, err = session.CreateSessionManager(services.CWD, manager.SessionDir(), forkOpts)
		} else {
			nextManager, err = session.InMemorySessionManager(services.CWD, forkOpts)
		}
	} else {
		if manager.IsPersisted() {
			currentFile, ok := manager.SessionFile()
			if !ok {
				return preparedFork{}, errors.New("Persisted session is missing a session file")
			}
			if _, statErr := os.Stat(currentFile); statErr != nil {
				if errors.Is(statErr, os.ErrNotExist) {
					return preparedFork{}, errors.New("This session has not been saved yet. Wait for the first assistant response before cloning or forking it.")
				}
				return preparedFork{}, statErr
			}
		}
		nextManager, err = manager.CloneBranchedSession(ctx, targetLeafID)
	}
	if err != nil {
		return preparedFork{}, err
	}
	return preparedFork{manager: nextManager, services: services, previous: previous, result: ForkResult{SelectedText: selectedText}}, nil
}

func (r *Runtime) ImportFromJSONL(ctx context.Context, inputPath, cwdOverride string) (ReplacementResult, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	ctx = normalizeContext(ctx)
	current, services, err := r.current()
	if err != nil {
		return ReplacementResult{}, err
	}
	resolvedPath, err := resolveInputPath(inputPath)
	if err != nil {
		return ReplacementResult{}, err
	}
	info, err := os.Stat(resolvedPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReplacementResult{}, &SessionImportFileNotFoundError{FilePath: resolvedPath}
		}
		return ReplacementResult{}, err
	}
	if !info.Mode().IsRegular() {
		return ReplacementResult{}, fmt.Errorf("import path is not a regular file: %s", resolvedPath)
	}
	currentManager := current.SessionManager()
	sessionDir := currentManager.SessionDir()
	if importedEnvID, importedCWD, hasHeader := peekImportedSessionHeader(resolvedPath); hasHeader {
		if err := env.ValidateID(importedEnvID); err != nil {
			return ReplacementResult{}, err
		}
		effectiveCWD := importedCWD
		if strings.TrimSpace(cwdOverride) != "" {
			effectiveCWD = strings.TrimSpace(cwdOverride)
		}
		pathStyle := inferPathStyle(importedEnvID, effectiveCWD)
		currentEnvID := env.NormalizeID(currentManager.EnvironmentID())
		currentCWD := currentManager.Cwd()
		sameWorkspace := importedEnvID == currentEnvID && sameWorkspacePath(importedEnvID, pathStyle, effectiveCWD, currentCWD)
		if effectiveCWD != "" && (!sameWorkspace || sessionDir == "") {
			bucketDir, bucketErr := resolveBucketSessionDir(importedEnvID, pathStyle, effectiveCWD, services, currentManager)
			if bucketErr != nil {
				return ReplacementResult{}, bucketErr
			}
			if bucketDir != "" {
				sessionDir = bucketDir
			} else if sessionDir != "" && filepath.Base(filepath.Clean(sessionDir)) == "sessions" {
				sessionDir = filepath.Join(filepath.Clean(sessionDir), env.EncodePathBucket(importedEnvID, pathStyle, effectiveCWD))
			}
		}
	}
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return ReplacementResult{}, err
	}
	destinationPath := filepath.Join(sessionDir, filepath.Base(resolvedPath))
	before, err := current.PrepareSessionSwitch(ctx, agent.SessionBeforeSwitchEvent{Reason: agent.SessionSwitchResume, TargetSessionFile: stringPointer(destinationPath)})
	if err != nil {
		return ReplacementResult{}, err
	}
	if before.Cancel.Cancelled() {
		return ReplacementResult{Cancelled: true}, nil
	}
	previous := managerFile(current.SessionManager())
	if filepath.Clean(destinationPath) != filepath.Clean(resolvedPath) {
		if err := copyFile(resolvedPath, destinationPath); err != nil {
			return ReplacementResult{}, err
		}
	}
	nextManager, err := session.OpenSessionManager(destinationPath, sessionDir, cwdOverride)
	if err != nil {
		return ReplacementResult{}, err
	}
	owned := true
	defer func() {
		if owned {
			_ = nextManager.Close()
		}
	}()
	if err := AssertSessionWorkspaceExists(ctx, nextManager, services.Envs, services.CWD); err != nil {
		return ReplacementResult{}, err
	}
	if err := r.teardownCurrent(ctx, agent.ShutdownResume, managerFile(nextManager)); err != nil {
		return ReplacementResult{}, err
	}
	result, err := r.factory(ctx, CreateOptions{
		CWD: nextManager.Cwd(), AgentDir: services.AgentDir, SessionManager: nextManager,
		SessionStartEvent: startEvent(agent.SessionResume, previous),
	})
	if err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ReplacementResult{}, err
	}
	if err := validateCreateResult(result, nextManager); err != nil {
		cleanupInvalidCreateResult(result, nextManager)
		return ReplacementResult{}, err
	}
	owned = false
	r.apply(result)
	if err := r.finishReplacement(ctx, nil); err != nil {
		return ReplacementResult{}, err
	}
	return ReplacementResult{}, nil
}

func (r *Runtime) Dispose(ctx context.Context) error {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	current, _, err := r.current()
	if err != nil {
		if r.isDisposed() {
			return nil
		}
		return err
	}
	callback := r.beforeInvalidateCallback()
	if err := current.Shutdown(normalizeContext(ctx), agent.SessionShutdownOptions{
		Event: agent.SessionShutdownHookEvent{Reason: agent.ShutdownQuit}, BeforeInvalidate: callback,
	}); err != nil {
		return err
	}
	r.mu.Lock()
	r.disposed = true
	r.mu.Unlock()
	return nil
}

func (r *Runtime) teardownCurrent(ctx context.Context, reason agent.SessionShutdownReason, target *string) error {
	current := r.Session()
	return current.Shutdown(ctx, agent.SessionShutdownOptions{
		Event:            agent.SessionShutdownHookEvent{Reason: reason, TargetSessionFile: cloneString(target)},
		BeforeInvalidate: r.beforeInvalidateCallback(),
	})
}

func (r *Runtime) apply(result CreateResult) {
	r.mu.Lock()
	r.session = result.Session
	r.services = result.Services
	r.diagnostics = cloneDiagnostics(result.Diagnostics)
	r.modelFallbackMessage = cloneString(result.ModelFallbackMessage)
	r.mu.Unlock()
}

func (r *Runtime) finishReplacement(ctx context.Context, withSession WithSession) error {
	r.mu.RLock()
	current, rebind := r.session, r.rebindSession
	r.mu.RUnlock()
	if rebind != nil {
		if err := rebind(ctx, current); err != nil {
			return err
		}
	}
	if withSession != nil {
		return withSession(ctx, current)
	}
	return nil
}

func (r *Runtime) current() (*agent.AgentSession, *Services, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.disposed || r.session == nil || r.services == nil {
		return nil, nil, errors.New("agent runtime is disposed")
	}
	return r.session, r.services, nil
}

func (r *Runtime) isDisposed() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.disposed
}

func (r *Runtime) beforeInvalidateCallback() func() {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.beforeInvalidate
}

// AssertSessionCwdExists verifies that a local persisted session's working
// directory exists on Core host disk. Non-local sessions never call host
// os.Stat; use AssertSessionWorkspaceExists when an EnvironmentAcquirer is
// available to verify remote workspaces.
func AssertSessionCwdExists(manager *session.SessionManager, fallbackCWD string) error {
	return AssertSessionWorkspaceExists(context.Background(), manager, nil, fallbackCWD)
}

// AssertSessionWorkspaceExists verifies that a persisted session's primary
// workspace exists on its owning execution environment without ever calling
// host os.Stat on non-local paths.
func AssertSessionWorkspaceExists(ctx context.Context, manager *session.SessionManager, envs EnvironmentAcquirer, fallbackCWD string) error {
	if manager == nil {
		return errors.New("session manager is required")
	}
	sessionFile, ok := manager.SessionFile()
	if !ok {
		return nil
	}
	sessionCWD := manager.Cwd()
	if sessionCWD == "" {
		return nil
	}
	envID := env.NormalizeID(manager.EnvironmentID())
	if envID == env.LocalID {
		if _, err := os.Stat(sessionCWD); err == nil {
			return nil
		}
		return &MissingSessionCwdError{Issue: SessionCwdIssue{
			SessionFile: sessionFile, SessionCWD: sessionCWD, FallbackCWD: fallbackCWD, EnvironmentID: envID,
		}}
	}
	if envs == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	driver, err := envs.Acquire(ctx, envID)
	if err != nil {
		if isCallerCancelled(ctx, err) {
			return err
		}
		// Non-local target is offline or unreachable: allow fail-closed opening
		// so the runtime can mount offlineEnvironmentToolExecutor instead of
		// blocking history viewing and environment switching.
		return nil
	}
	if driver != nil {
		if fio := driver.FileIO(); fio != nil {
			info, statErr := fio.Stat(ctx, sessionCWD)
			if statErr != nil {
				if isCallerCancelled(ctx, statErr) {
					return statErr
				}
				if errors.Is(statErr, env.ErrOffline) {
					return nil
				}
				if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, env.ErrNotFound) || errors.Is(statErr, env.ErrNotRegularFile) {
					return &MissingSessionCwdError{Issue: SessionCwdIssue{
						SessionFile: sessionFile, SessionCWD: sessionCWD, FallbackCWD: fallbackCWD, EnvironmentID: envID,
					}}
				}
				// Treat other non-existence remote stat/transport errors as
				// offline/unreachable rather than claiming the directory was deleted.
				return nil
			}
			if !info.IsDir {
				return &MissingSessionCwdError{Issue: SessionCwdIssue{
					SessionFile: sessionFile, SessionCWD: sessionCWD, FallbackCWD: fallbackCWD, EnvironmentID: envID,
				}}
			}
		}
	}
	return nil
}

func isCallerCancelled(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled)
}

func inferPathStyle(envID, cwd string) env.PathStyle {
	if env.NormalizeID(envID) == env.LocalID {
		return env.LocalPathStyle()
	}
	if env.IsAbsPath(env.PathStyleWindows, cwd) {
		return env.PathStyleWindows
	}
	if env.IsAbsPath(env.PathStylePOSIX, cwd) {
		return env.PathStylePOSIX
	}
	return ""
}

func sameWorkspacePath(envID string, style env.PathStyle, left, right string) bool {
	if left == right {
		return true
	}
	if env.NormalizeID(envID) == env.LocalID {
		absLeft, errL := filepath.Abs(left)
		absRight, errR := filepath.Abs(right)
		if errL == nil && errR == nil {
			return filepath.Clean(absLeft) == filepath.Clean(absRight)
		}
		return filepath.Clean(left) == filepath.Clean(right)
	}
	if style == "" {
		style = inferPathStyle(envID, left)
	}
	return env.CleanPath(style, left) == env.CleanPath(style, right)
}

func resolveBucketSessionDir(
	envID string,
	style env.PathStyle,
	cwd string,
	services *Services,
	currentManager *session.SessionManager,
) (string, error) {
	agentDir := ""
	if services != nil {
		agentDir = strings.TrimSpace(services.AgentDir)
	}
	if agentDir == "" && currentManager != nil {
		curDir := filepath.Clean(currentManager.SessionDir())
		if curDir != "" && curDir != "." && filepath.Base(filepath.Dir(curDir)) == "sessions" {
			agentDir = filepath.Dir(filepath.Dir(curDir))
		}
	}
	if agentDir != "" {
		return session.SessionDirForEnvAgentDir(envID, style, cwd, agentDir)
	}
	return "", nil
}

func peekImportedSessionHeader(path string) (envID string, cwd string, ok bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && json.Valid(trimmed) {
			var header struct {
				Type          string `json:"type"`
				CWD           string `json:"cwd"`
				EnvironmentID string `json:"environmentId"`
			}
			if json.Unmarshal(trimmed, &header) == nil && header.Type == "session" {
				return env.NormalizeID(header.EnvironmentID), header.CWD, true
			}
			return "", "", false
		}
		if readErr != nil {
			return "", "", false
		}
	}
}

func primarySessionPathStyle(manager *session.SessionManager, envID string) env.PathStyle {
	if manager != nil {
		activeEnvID, _, activeStyle := manager.ActiveEnvironment()
		if env.NormalizeID(activeEnvID) == env.NormalizeID(envID) && activeStyle != "" {
			return activeStyle
		}
	}
	if env.NormalizeID(envID) == env.LocalID {
		return env.LocalPathStyle()
	}
	return ""
}

func validateCreateResult(result CreateResult, manager *session.SessionManager) error {
	if result.Session == nil {
		return errors.New("agent runtime factory returned a nil session")
	}
	if result.Services == nil {
		return errors.New("agent runtime factory returned nil services")
	}
	if result.Session.SessionManager() != manager {
		return errors.New("agent runtime factory returned a session for a different session manager")
	}
	return nil
}

func cleanupInvalidCreateResult(result CreateResult, manager *session.SessionManager) {
	if result.Session != nil {
		_ = result.Session.Close(context.Background())
	}
	_ = manager.Close()
}

func cleanupInitialCreateResult(result CreateResult) {
	if result.Session != nil {
		_ = result.Session.Close(context.Background())
		if manager := result.Session.SessionManager(); manager != nil {
			_ = manager.Close()
		}
	}
}

func extractUserMessageText(message llm.ConversationMessage) string {
	var builder strings.Builder
	switch value := message.(type) {
	case llm.UserTextMessage:
		for _, block := range value.Content() {
			builder.WriteString(block.Text())
		}
	case llm.UserContentMessage:
		for _, block := range value.Content() {
			if text, ok := block.(llm.TextBlock); ok {
				builder.WriteString(text.Text())
			}
		}
	}
	return builder.String()
}

func resolveInputPath(input string) (string, error) {
	if !utf8.ValidString(input) || input == "" {
		return "", errors.New("invalid import path")
	}
	if input == "~" || strings.HasPrefix(input, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if input == "~" {
			input = home
		} else {
			input = filepath.Join(home, input[2:])
		}
	}
	resolved, err := filepath.Abs(input)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func copyFile(source, destination string) (resultErr error) {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, input.Close()) }()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, output.Close()) }()
	_, err = io.Copy(output, input)
	return err
}

func managerFile(manager *session.SessionManager) *string {
	if manager == nil {
		return nil
	}
	value, ok := manager.SessionFile()
	if !ok {
		return nil
	}
	return &value
}

func startEvent(reason agent.SessionStartReason, previous *string) *agent.SessionStartHookEvent {
	return &agent.SessionStartHookEvent{Reason: reason, PreviousSessionFile: cloneString(previous)}
}

func cloneStartEvent(event *agent.SessionStartHookEvent) *agent.SessionStartHookEvent {
	if event == nil {
		return nil
	}
	copy := *event
	copy.PreviousSessionFile = cloneString(event.PreviousSessionFile)
	return &copy
}

func stringPointer(value string) *string { return &value }

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneDiagnostics(values []Diagnostic) []Diagnostic {
	return append([]Diagnostic(nil), values...)
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
