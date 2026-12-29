// Package application owns the process-local API shared by every product
// surface. It coordinates ApplicationSession and Runtime lifecycles without
// owning a second copy of Agent or Session product state.
package application

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/model/catalog"
	"github.com/cat3399/pi-go/internal/provider"
	agentruntime "github.com/cat3399/pi-go/internal/runtime"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/translation"
)

const defaultSessionIdleTimeout = 10 * time.Minute

type RuntimeOpener func(context.Context, app.ProductionConfig, app.ProductionRuntimeOptions) (*agentruntime.Runtime, error)

type ServiceOptions struct {
	NativeOnly            bool
	Context               context.Context
	Production            app.ProductionConfig
	EnvManager            *env.Manager
	IdleTimeout           time.Duration
	OpenRuntime           RuntimeOpener
	AttachExternalSession func(target SessionControlTarget) (map[string]string, io.Closer, error)
	DisableReaper         bool
	// ReadIndexBytes budgets rebuildable inactive-session index payloads.
	// Zero uses the default; a negative value disables payload retention.
	ReadIndexBytes  int64
	SkillHTTP       HTTPDoer
	ModelHTTP       HTTPDoer
	TranslationHTTP HTTPDoer
	ModelCatalogURL string
	SkillsAPIURL    string
	GitHubAPIURL    string
}

type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type NewSessionOptions struct {
	Backend       string
	EnvironmentID string
	CWD           string
	Provider      string
	ModelID       string
	ToolNames     []string
	HasToolNames  bool
	ThinkingLevel *provider.ThinkingLevel
}

type managedSession struct {
	external         *externalSession
	session          *ApplicationSession
	eventUnsubscribe func()

	identityMu sync.RWMutex
	id         string
	envID      string
	cwd        string
	file       string

	lastAccess atomic.Int64
	closing    atomic.Bool
}

func (s *managedSession) identity() (id, cwd, file string) {
	if s == nil {
		return "", "", ""
	}
	s.identityMu.RLock()
	defer s.identityMu.RUnlock()
	return s.id, s.cwd, s.file
}

func (s *managedSession) environmentID() string {
	if s == nil {
		return env.LocalID
	}
	s.identityMu.RLock()
	id := s.envID
	s.identityMu.RUnlock()
	return env.NormalizeID(id)
}

func (s *managedSession) updateIdentity(identity sessionIdentity) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	s.id, s.envID, s.cwd, s.file = identity.id, env.NormalizeID(identity.envID), identity.cwd, identity.file
}

func (s *managedSession) touch() {
	if s != nil {
		s.lastAccess.Store(time.Now().UnixNano())
	}
}

func (s *managedSession) manager() *session.SessionManager {
	if s == nil || s.session == nil || s.session.Runtime() == nil {
		return nil
	}
	current := s.session.Runtime().Session()
	if current == nil {
		return nil
	}
	return current.SessionManager()
}

func (s *managedSession) busy() bool {
	if s == nil || (s.session == nil && s.external == nil) {
		return false
	}
	busy, err := s.runner().busy()
	return err == nil && busy
}

func (s *managedSession) dispose(ctx context.Context) error {
	if s == nil || (s.session == nil && s.external == nil) {
		return nil
	}
	err := s.runner().Dispose(ctx)
	if s.eventUnsubscribe != nil {
		s.eventUnsubscribe()
		s.eventUnsubscribe = nil
	}
	return err
}

type openCall struct {
	done    chan struct{}
	session *managedSession
	err     error
}

// Service owns the process-local set of independent ApplicationSession/Runtime handles.
// It coordinates lifecycle only: every conversation remains authoritative in
// Runtime -> AgentSession -> Agent and its SessionManager.
type Service struct {
	backendStatus       sync.Map // backend ID -> last observed login state, process-local
	nativeOnly          bool
	ctx                 context.Context
	cancel              context.CancelFunc
	production          app.ProductionConfig
	paths               app.ProductionPaths
	envs                *env.Manager
	ownsEnvs            bool
	envUnsubscribe      func()
	idle                time.Duration
	openRuntime         RuntimeOpener
	attachExternal      func(target SessionControlTarget) (map[string]string, io.Closer, error)
	mutationMu          sync.Mutex
	envConfigMu         sync.Mutex
	resourceWrites      sync.Map // normalized environment ID -> completion channel
	modelHTTP           HTTPDoer
	modelCatalogURL     string
	modelCatalogMu      sync.Mutex
	modelCatalogEntries []ModelCatalogEntry
	modelCatalogExpires time.Time
	allowedRootMu       sync.RWMutex
	allowedRoots        map[env.ProjectKey]struct{}
	fileIndexMu         sync.Mutex
	fileIndexCache      map[string]*fileIndexCacheEntry
	fileIndexLoads      map[string]*fileIndexLoad
	sessionCatalog      *session.Catalog
	readCache           readIndexCache
	directoryCache      directoryCache
	skillHTTP           HTTPDoer
	skillsAPI           string
	githubAPI           string
	translationMu       sync.Mutex
	translationHTTP     HTTPDoer
	translationCache    *translation.Cache

	mu         sync.Mutex
	sessions   map[string]*managedSession
	opening    map[string]*openCall
	events     *eventStream
	closed     bool
	reaperDone chan struct{}
}

func NewService(options ServiceOptions) (*Service, error) {
	ctx := options.Context
	if ctx == nil {
		ctx = context.Background()
	}
	paths, err := app.PrepareProduction(ctx, options.Production)
	if err != nil {
		return nil, fmt.Errorf("resolve application production paths: %w", err)
	}
	idle := options.IdleTimeout
	if idle <= 0 {
		idle = defaultSessionIdleTimeout
	}
	opener := options.OpenRuntime
	if opener == nil {
		opener = app.OpenProductionRuntime
	}
	skillHTTP := options.SkillHTTP
	if skillHTTP == nil {
		skillHTTP = &http.Client{Timeout: 60 * time.Second}
	}
	modelHTTP := options.ModelHTTP
	if modelHTTP == nil {
		modelHTTP = &http.Client{Timeout: 30 * time.Second}
	}
	translationHTTP := options.TranslationHTTP
	if translationHTTP == nil {
		translationHTTP = &http.Client{Timeout: 60 * time.Second}
	}
	modelCatalogURL := strings.TrimRight(strings.TrimSpace(options.ModelCatalogURL), "/")
	if modelCatalogURL == "" {
		modelCatalogURL = catalog.ModelsDevURL
	}
	skillsAPI := strings.TrimRight(strings.TrimSpace(options.SkillsAPIURL), "/")
	if skillsAPI == "" {
		skillsAPI = strings.TrimRight(environmentValue(options.Production.Environment, "SKILLS_API_URL"), "/")
	}
	if skillsAPI == "" {
		skillsAPI = "https://skills.sh"
	}
	githubAPI := strings.TrimRight(strings.TrimSpace(options.GitHubAPIURL), "/")
	if githubAPI == "" {
		githubAPI = "https://api.github.com"
	}
	envManager := options.EnvManager
	if envManager == nil {
		envManager = options.Production.EnvManager
	}
	ownsEnvs := false
	if envManager == nil {
		var envErr error
		envManager, envErr = env.NewManager(env.ManagerOptions{
			AgentDir: paths.AgentDir,
			LocalCWD: paths.WorkingDir,
		})
		if envErr != nil {
			return nil, fmt.Errorf("initialize environment manager: %w", envErr)
		}
		ownsEnvs = true
	}
	sessionCatalog, err := session.NewCatalog(paths.AgentDir)
	if err != nil {
		if ownsEnvs {
			_ = envManager.Close()
		}
		return nil, fmt.Errorf("open session catalog: %w", err)
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	readBudget := options.ReadIndexBytes
	if readBudget == 0 {
		readBudget = defaultReadIndexBytes
	}
	s := &Service{
		nativeOnly: options.NativeOnly, ctx: serviceCtx, cancel: cancel, production: cloneProductionConfig(options.Production),
		paths: paths, envs: envManager, ownsEnvs: ownsEnvs, idle: idle, openRuntime: opener, attachExternal: options.AttachExternalSession,
		modelHTTP: modelHTTP, modelCatalogURL: modelCatalogURL,
		skillHTTP: skillHTTP, skillsAPI: skillsAPI, githubAPI: githubAPI,
		translationHTTP: translationHTTP, translationCache: translation.NewCache(filepath.Join(paths.AgentDir, translation.CacheFilename), 0, 0),
		allowedRoots:   make(map[env.ProjectKey]struct{}),
		fileIndexCache: make(map[string]*fileIndexCacheEntry),
		fileIndexLoads: make(map[string]*fileIndexLoad),
		sessionCatalog: sessionCatalog,
		readCache:      readIndexCache{budget: readBudget},
		sessions:       make(map[string]*managedSession), opening: make(map[string]*openCall),
		events: newEventStream(defaultEventHistoryCapacity), reaperDone: make(chan struct{}),
	}
	s.production.EnvManager = s.envs
	s.envUnsubscribe = s.envs.Subscribe(func(ev env.Event) {
		s.events.publish(Event{Value: EnvironmentChangedEvent{
			Change: ev.Type,
			EnvID:  ev.EnvID,
			Info:   ev.Info,
		}})
	})
	if options.DisableReaper {
		close(s.reaperDone)
	} else {
		go s.reapIdleSessions()
	}
	return s, nil
}

func cloneProductionConfig(config app.ProductionConfig) app.ProductionConfig {
	if config.SourceBundles != nil {
		config.SourceBundles = append(config.SourceBundles[:0:0], config.SourceBundles...)
	}
	if config.Environment != nil {
		config.Environment = append([]string{}, config.Environment...)
	}
	return config
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (s *Service) AgentDir() string {
	if s == nil {
		return ""
	}
	return s.paths.AgentDir
}

func (s *Service) DefaultCWD() string {
	if s == nil {
		return ""
	}
	return s.paths.WorkingDir
}

func ValidateCWD(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("cwd is required")
	}
	resolved, err := filepath.Abs(value)
	if err != nil {
		return "", fmt.Errorf("resolve cwd: %w", err)
	}
	resolved = filepath.Clean(resolved)
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("directory does not exist: %s", value)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("path is not a directory: %s", value)
	}
	return resolved, nil
}

func (s *Service) NewSession(ctx context.Context, options NewSessionOptions) (State, error) {
	if s == nil {
		return State{}, errors.New("application service is unavailable")
	}
	ctx = normalizeContext(ctx)
	envID := env.NormalizeID(options.EnvironmentID)
	if strings.TrimSpace(options.EnvironmentID) != "" {
		if err := env.ValidateID(strings.TrimSpace(options.EnvironmentID)); err != nil {
			return State{}, err
		}
	}
	cwd, pathStyle, err := s.validateCWDInEnv(ctx, envID, options.CWD)
	if err != nil {
		return State{}, err
	}
	if options.Backend != "" {
		return s.newExternalSession(ctx, options, envID, pathStyle, cwd)
	}
	if (options.Provider == "") != (options.ModelID == "") {
		return State{}, errors.New("provider and modelId must be provided together")
	}
	config := cloneProductionConfig(s.production)
	config.WorkingDir = cwd
	config.AgentDir = s.paths.AgentDir
	config.EnvironmentID = envID
	config.EnvManager = s.envs
	// A long-lived surface may create many sessions. A process-level explicit ID
	// cannot safely name all of them; production generates a fresh pi ID per open.
	config.SessionID = ""
	runtime, err := s.openRuntime(ctx, config, app.ProductionRuntimeOptions{
		ProviderID:    options.Provider,
		ModelID:       options.ModelID,
		EnvManager:    s.envs,
		EnvironmentID: envID,
	})
	if err != nil {
		return State{}, err
	}
	managed, err := s.adoptRuntime(runtime)
	if err != nil {
		return State{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = managed.dispose(context.Background())
		}
	}()
	if options.HasToolNames {
		if _, err := managed.session.Dispatch(ctx, SetToolsCommand{ToolNames: append([]string(nil), options.ToolNames...)}); err != nil {
			return State{}, fmt.Errorf("set initial tools: %w", err)
		}
	}
	if options.ThinkingLevel != nil {
		if _, err := managed.session.Dispatch(ctx, SetThinkingLevelCommand{Level: *options.ThinkingLevel}); err != nil {
			return State{}, fmt.Errorf("set initial thinking level: %w", err)
		}
	}
	if err := s.activateProjectInEnv(ctx, envID, pathStyle, cwd); err != nil {
		return State{}, fmt.Errorf("activate project: %w", err)
	}
	state, err := managed.session.State()
	if err != nil {
		return State{}, err
	}
	if err := s.register(managed); err != nil {
		return State{}, err
	}
	s.events.publish(Event{SessionID: state.SessionID, Value: SessionCatalogEvent{Change: SessionCreated}})
	managed.touch()
	cleanup = false
	return state, nil
}

// ForkSessionTo forks sourceID (at leafID, or its active leaf when empty) from
// Core's disk directly onto (targetEnvID, targetCwd) without ever opening a
// Runtime on the source environment, enabling seamless recovery from offline or
// deleted environments.
func (s *Service) ForkSessionTo(ctx context.Context, sourceID, leafID, targetEnvID, targetCwd string) (State, error) {
	if s == nil {
		return State{}, errors.New("application service is unavailable")
	}
	ctx = normalizeContext(ctx)
	sourceID = strings.TrimSpace(sourceID)
	leafID = strings.TrimSpace(leafID)
	if sourceID == "" {
		return State{}, errors.New("source session id is required")
	}
	if !s.nativeOnly && backendID(sourceID) {
		return State{}, errors.New("offline cross-environment fork is only supported for native sessions")
	}
	normTargetEnv := env.NormalizeID(targetEnvID)
	if strings.TrimSpace(targetEnvID) != "" {
		if err := env.ValidateID(strings.TrimSpace(targetEnvID)); err != nil {
			return State{}, err
		}
	}
	resolvedTargetCwd, targetPathStyle, err := s.validateCWDInEnv(ctx, normTargetEnv, targetCwd)
	if err != nil {
		return State{}, err
	}

	sourceFile := ""
	if managed, ok := s.active(sourceID); ok {
		if mgr := managed.manager(); mgr != nil {
			if filePath, persisted := mgr.SessionFile(); persisted && filePath != "" {
				sourceFile = filePath
			}
		}
	}
	if sourceFile == "" {
		info, found, err := s.findSession(sourceID)
		if err != nil {
			return State{}, err
		}
		if !found {
			return State{}, os.ErrNotExist
		}
		sourceFile = info.Path
	}

	targetSessionDir, err := session.SessionDirForEnvAgentDir(normTargetEnv, targetPathStyle, resolvedTargetCwd, s.paths.AgentDir)
	if err != nil {
		return State{}, err
	}
	forkedMgr, err := session.ForkFileTo(
		sourceFile,
		leafID,
		normTargetEnv,
		resolvedTargetCwd,
		targetPathStyle,
		targetSessionDir,
		session.ManagerOptions{
			Now:        s.production.SessionNow,
			NewEntryID: s.production.NewSessionEntryID,
		},
	)
	if err != nil {
		return State{}, err
	}
	forkedFile, persisted := forkedMgr.SessionFile()
	if closeErr := forkedMgr.Close(); closeErr != nil {
		return State{}, closeErr
	}
	if !persisted || forkedFile == "" {
		return State{}, errors.New("forked session file was not created")
	}

	config := cloneProductionConfig(s.production)
	config.WorkingDir = resolvedTargetCwd
	config.AgentDir = s.paths.AgentDir
	config.EnvironmentID = normTargetEnv
	config.EnvManager = s.envs
	config.SessionID = ""
	runtime, err := s.openRuntime(ctx, config, app.ProductionRuntimeOptions{
		SessionPath:   forkedFile,
		EnvManager:    s.envs,
		EnvironmentID: normTargetEnv,
	})
	if err != nil {
		_ = os.Remove(forkedFile)
		return State{}, err
	}
	managed, err := s.adoptRuntime(runtime)
	if err != nil {
		_ = os.Remove(forkedFile)
		return State{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = managed.dispose(context.Background())
		}
	}()
	if err := s.activateProjectInEnv(ctx, normTargetEnv, targetPathStyle, resolvedTargetCwd); err != nil {
		return State{}, fmt.Errorf("activate project: %w", err)
	}
	state, err := managed.session.State()
	if err != nil {
		return State{}, err
	}
	if err := s.register(managed); err != nil {
		return State{}, err
	}
	s.events.publish(Event{SessionID: state.SessionID, Value: SessionCatalogEvent{Change: SessionCreated}})
	managed.touch()
	cleanup = false
	return state, nil
}

func (s *Service) adoptRuntime(runtime *agentruntime.Runtime) (*managedSession, error) {
	if runtime == nil {
		return nil, errors.New("production runtime is unavailable")
	}
	for _, diagnostic := range runtime.Diagnostics() {
		if diagnostic.Kind == agentruntime.DiagnosticError {
			_ = runtime.Dispose(context.Background())
			return nil, errors.New(diagnostic.Message)
		}
	}
	// The application session outlives the request that caused it to open. Bind it to the
	// surface lifetime so returning a POST response cannot cancel a live agent.
	applicationSession, err := NewApplicationSession(s.ctx, runtime)
	if err != nil {
		_ = runtime.Dispose(context.Background())
		return nil, err
	}
	identity, err := applicationSession.identity()
	if err != nil {
		_ = applicationSession.Dispose(context.Background())
		return nil, err
	}
	managed := &managedSession{session: applicationSession, id: identity.id, envID: env.NormalizeID(identity.envID), cwd: identity.cwd, file: identity.file}
	managed.eventUnsubscribe = applicationSession.Subscribe(func(_ context.Context, event Event) {
		s.events.publish(event)
	})
	managed.touch()
	return managed, nil
}

// All new and reopened sessions transfer ownership here under s.mu. The
// caller owns a rejected or duplicate candidate and must dispose it.
func (s *Service) registerLocked(id string, candidate *managedSession) (*managedSession, error) {
	if s.closed {
		return nil, ErrClosed
	}
	if existing := s.sessions[id]; existing != nil {
		return existing, nil
	}
	s.sessions[id] = candidate
	return candidate, nil
}

func (s *Service) register(managed *managedSession) error {
	id, _, _ := managed.identity()
	s.mu.Lock()
	current, err := s.registerLocked(id, managed)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if current != managed {
		return fmt.Errorf("session %s is already active", id)
	}
	s.publishAvailability(managed, true)
	return nil
}

func (s *Service) publishAvailability(managed *managedSession, active bool) {
	id, _, _ := managed.identity()
	var version session.ReadVersion
	if manager := managed.manager(); manager != nil {
		if snapshot, err := manager.ReadSnapshot(session.SnapshotOptions{}); err == nil {
			version = snapshot.Version
		}
	}
	s.events.publish(Event{SessionID: id, Value: SessionAvailabilityEvent{Active: active, Version: version}})
}

func (s *Service) active(id string) (*managedSession, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked(id)
}

func (s *Service) activeLocked(id string) (*managedSession, bool) {
	managed := s.sessions[id]
	if managed == nil || managed.closing.Load() {
		return nil, false
	}
	managed.touch()
	return managed, true
}

func (s *Service) open(ctx context.Context, id string) (*managedSession, error) {
	if s == nil {
		return nil, errors.New("application service is unavailable")
	}
	ctx = normalizeContext(ctx)
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("session id is required")
	}
	// Lookup and reservation must be one operation: another opener can
	// finish and release its reservation at any time.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if managed, ok := s.activeLocked(id); ok {
		s.mu.Unlock()
		if managed.external != nil {
			if err := managed.external.syncRead(ctx); err != nil {
				return nil, err
			}
		}
		return managed, nil
	}

	if call := s.opening[id]; call != nil {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.session, call.err
		case <-s.ctx.Done():
			return nil, ErrClosed
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	call := &openCall{done: make(chan struct{})}
	s.opening[id] = call
	s.mu.Unlock()

	openCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	candidate, err := s.openExisting(openCtx, id)
	stop()
	cancel()
	s.mu.Lock()
	delete(s.opening, id)
	if err == nil {
		call.session, err = s.registerLocked(id, candidate)
	} else if s.closed {
		err = ErrClosed
	}
	call.err = err
	close(call.done)
	s.mu.Unlock()
	if candidate != nil && candidate != call.session {
		_ = candidate.dispose(context.Background())
	} else if err == nil {
		s.publishAvailability(candidate, true)
	}
	return call.session, err
}

func (s *Service) openExisting(ctx context.Context, id string) (*managedSession, error) {
	if !s.nativeOnly && backendID(id) {
		b, err := s.binding(id)
		if err != nil {
			return nil, err
		}
		return s.openExternal(ctx, b)
	}
	info, found, err := s.findSession(id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, os.ErrNotExist
	}
	config := cloneProductionConfig(s.production)
	config.WorkingDir = s.paths.WorkingDir
	config.AgentDir = s.paths.AgentDir
	config.EnvironmentID = ""
	config.EnvManager = s.envs
	config.SessionID = ""
	runtime, err := s.openRuntime(ctx, config, app.ProductionRuntimeOptions{
		SessionPath: info.Path,
		EnvManager:  s.envs,
	})
	if err != nil {
		return nil, err
	}
	managed, err := s.adoptRuntime(runtime)
	if err != nil {
		return nil, err
	}
	managedID, _, _ := managed.identity()
	if managedID != id {
		_ = managed.dispose(context.Background())
		return nil, fmt.Errorf("opened session id %q does not match %q", managedID, id)
	}
	return managed, nil
}

func (s *Service) findSession(id string) (session.SessionInfo, bool, error) {
	values, err := s.discoveredSessions()
	if err != nil {
		return session.SessionInfo{}, false, err
	}
	value, found := findDiscoveredSession(values, id)
	return value, found, nil
}

func (s *Service) Dispatch(ctx context.Context, id string, command Command) (CommandResult, error) {
	ctx = normalizeContext(ctx)
	managed, err := s.open(ctx, id)
	if err != nil {
		return nil, err
	}
	managed.touch()
	if fork, ok := command.(ForkCommand); ok {
		return s.forkSession(ctx, managed, fork)
	}
	if managed.external != nil {
		return managed.runner().Dispatch(ctx, command)
	}
	result, dispatchErr := managed.session.Dispatch(ctx, command)
	identityErr := s.reconcileIdentity(managed)
	if dispatchErr != nil {
		return nil, dispatchErr
	}
	if identityErr != nil {
		return nil, identityErr
	}
	s.publishCommandEffect(managed, command, result)
	return result, nil
}

func (s *Service) forkSession(ctx context.Context, source *managedSession, command ForkCommand) (CommandResult, error) {
	if source.external != nil {
		return s.forkExternalSession(ctx, source, command)
	}
	runtime, result, err := source.session.Runtime().CreateFork(ctx, command.EntryID, agentruntime.ForkOptions{Position: command.Position})
	if err != nil {
		return nil, err
	}
	if result.Cancelled {
		return ForkResult{Cancelled: true}, nil
	}
	managed, err := s.adoptRuntime(runtime)
	if err != nil {
		return nil, err
	}
	if err := s.register(managed); err != nil {
		_ = managed.dispose(context.Background())
		return nil, err
	}
	id, _, _ := managed.identity()
	s.events.publish(Event{SessionID: id, Value: SessionCatalogEvent{Change: SessionCreated}})
	return ForkResult{SessionID: &id, SelectedText: cloneOptionalString(result.SelectedText)}, nil
}

func (s *Service) publishCommandEffect(managed *managedSession, command Command, result CommandResult) {
	id, _, _ := managed.identity()
	if command.Type() == CommandReload {
		_, cwd, _ := managed.identity()
		s.publishConfiguration(cwd, true, true)
	}
	switch value := result.(type) {
	case ForkResult:
		if !value.Cancelled && value.SessionID != nil {
			s.events.publish(Event{SessionID: *value.SessionID, Value: SessionCatalogEvent{Change: SessionCreated}})
		}
	case SetSessionNameResult:
		if command.Type() == CommandSetSessionName {
			s.events.publish(Event{SessionID: id, Value: SessionCatalogEvent{Change: SessionUpdated}})
		}
	}
}

func (s *Service) reconcileIdentity(managed *managedSession) error {
	if managed == nil || managed.session == nil {
		return errors.New("managed session is unavailable")
	}
	identity, err := managed.session.identity()
	if err != nil {
		return err
	}
	oldID, _, _ := managed.identity()
	if identity.id == oldID {
		managed.updateIdentity(identity)
		return nil
	}
	s.mu.Lock()
	if s.closed || s.sessions[oldID] != managed {
		s.mu.Unlock()
		return ErrClosed
	}
	if existing := s.sessions[identity.id]; existing != nil && existing != managed {
		s.mu.Unlock()
		return fmt.Errorf("session identity changed to already-active session %s", identity.id)
	}
	delete(s.sessions, oldID)
	managed.updateIdentity(identity)
	s.sessions[identity.id] = managed
	s.mu.Unlock()
	s.events.publish(Event{SessionID: oldID, Value: SessionAvailabilityEvent{Active: false}})
	s.publishAvailability(managed, true)
	return nil
}

func (s *Service) LiveState(id string) (State, bool, error) {
	managed, ok := s.active(id)
	if !ok {
		return State{}, false, nil
	}
	state, err := managed.runner().State()

	return state, true, err
}

// CurrentRevision returns the last sequence assigned in the process-wide event
// stream shared by every application surface.
func (s *Service) CurrentRevision() uint64 {
	if s == nil {
		return 0
	}
	return s.events.currentRevision()
}

// SubscribeEvents returns every application event after the supplied revision,
// then continues with live events in the same total order.
func (s *Service) SubscribeEvents(after uint64) (*EventSubscription, error) {
	if s == nil {
		return nil, errors.New("application service is unavailable")
	}
	return s.events.subscribe(after)
}

func (s *Service) CurrentCursor() EventCursor {
	if s == nil {
		return EventCursor{}
	}
	return s.events.currentCursor()
}

func (s *Service) SubscribeReadEvents(options ReadEventOptions) (*EventSubscription, error) {
	if s == nil {
		return nil, ErrClosed
	}
	return s.events.subscribeRead(options, false)
}

func (s *Service) RunningIDs() []string {
	if s == nil {
		return []string{}
	}
	s.mu.Lock()
	values := make([]*managedSession, 0, len(s.sessions))
	for _, managed := range s.sessions {
		values = append(values, managed)
	}
	s.mu.Unlock()
	result := make([]string, 0, len(values))
	for _, managed := range values {
		if managed.busy() {
			id, _, _ := managed.identity()
			result = append(result, id)
		}
	}
	sort.Strings(result)
	return result
}

func (s *Service) activeSessions() []*managedSession {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	values := make([]*managedSession, 0, len(s.sessions))
	for _, managed := range s.sessions {
		if !managed.closing.Load() {
			values = append(values, managed)
		}
	}
	s.mu.Unlock()
	return values
}

func (s *Service) reapIdleSessions() {
	defer close(s.reaperDone)
	interval := s.idle / 2
	if interval > time.Minute {
		interval = time.Minute
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.reapOnce(time.Now())
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Service) reapOnce(now time.Time) {
	type candidate struct {
		id      string
		managed *managedSession
	}
	candidates := make([]candidate, 0)
	s.mu.Lock()
	for id, managed := range s.sessions {
		last := time.Unix(0, managed.lastAccess.Load())
		if now.Sub(last) < s.idle || managed.closing.Load() {
			continue
		}
		candidates = append(candidates, candidate{id: id, managed: managed})
	}
	s.mu.Unlock()

	var expired []*managedSession
	for _, candidate := range candidates {
		hasTerminals := false
		if candidate.managed.session != nil {
			if runtime := candidate.managed.session.Runtime(); runtime != nil {
				if current := runtime.Session(); current != nil {
					hasTerminals = current.HasLiveTerminals()
				}
			}
		}
		if candidate.managed.busy() || hasTerminals {
			candidate.managed.touch()
			continue
		}
		s.mu.Lock()
		last := time.Unix(0, candidate.managed.lastAccess.Load())
		if s.sessions[candidate.id] == candidate.managed &&
			now.Sub(last) >= s.idle &&
			candidate.managed.closing.CompareAndSwap(false, true) {
			delete(s.sessions, candidate.id)
			expired = append(expired, candidate.managed)
		}
		s.mu.Unlock()
	}
	for _, managed := range expired {
		s.publishAvailability(managed, false)
		_ = managed.dispose(context.Background())
	}
}

func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.cancel()
	values := make([]*managedSession, 0, len(s.sessions))
	for id, managed := range s.sessions {
		delete(s.sessions, id)
		managed.closing.Store(true)
		values = append(values, managed)
	}
	s.mu.Unlock()
	var closeErr error
	select {
	case <-s.reaperDone:
	case <-ctx.Done():
		closeErr = errors.Join(closeErr, context.Cause(ctx))
	}
	for _, managed := range values {
		if err := managed.dispose(ctx); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if s.envUnsubscribe != nil {
		s.envUnsubscribe()
		s.envUnsubscribe = nil
	}
	if s.ownsEnvs && s.envs != nil {
		if err := s.envs.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if err := s.sessionCatalog.Close(); err != nil {
		closeErr = errors.Join(closeErr, err)
	}
	s.events.close()
	s.readCache.mu.Lock()
	s.readCache.entries = nil
	s.readCache.bytes = 0
	s.readCache.mu.Unlock()
	s.directoryCache.mu.Lock()
	s.directoryCache.entries = nil
	s.directoryCache.bytes = 0
	s.directoryCache.mu.Unlock()
	return closeErr
}
