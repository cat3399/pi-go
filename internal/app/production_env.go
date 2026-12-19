package app

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
	"github.com/cat3399/pi-go/internal/session"
)

type controlToolBundle struct {
	executor     agent.ToolExecutor
	definition   provider.ToolDefinition
	resourceTool resource.Tool
}

type compositeToolExecutor struct {
	primary agent.ToolExecutor
	extra   agent.ToolExecutor
}

func (c *compositeToolExecutor) Name() string { return "production" }

func (c *compositeToolExecutor) Supports(name string) bool {
	if c == nil {
		return false
	}
	if executorSupportsTool(c.extra, name) {
		return true
	}
	return executorSupportsTool(c.primary, name)
}

func (c *compositeToolExecutor) PrepareArguments(name string, arguments any) (any, error) {
	if c == nil {
		return arguments, nil
	}
	if executorSupportsTool(c.extra, name) {
		if preparer, ok := c.extra.(agent.NamedToolArgumentPreparer); ok {
			return preparer.PrepareArguments(name, arguments)
		}
		return arguments, nil
	}
	if c.primary != nil {
		if preparer, ok := c.primary.(agent.NamedToolArgumentPreparer); ok {
			return preparer.PrepareArguments(name, arguments)
		}
	}
	return arguments, nil
}

func (c *compositeToolExecutor) ToolExecutionMode(name string) (agent.ToolExecutionMode, bool) {
	if c == nil {
		return 0, false
	}
	if executorSupportsTool(c.extra, name) {
		if override, ok := c.extra.(agent.ToolExecutionOverride); ok {
			return override.ToolExecutionMode(name)
		}
		return agent.ToolExecutionParallel, true
	}
	if c.primary != nil {
		if override, ok := c.primary.(agent.ToolExecutionOverride); ok {
			return override.ToolExecutionMode(name)
		}
	}
	return 0, false
}

func (c *compositeToolExecutor) Execute(_ context.Context, _ string, _ []byte, _ func(agent.ToolUpdate)) (agent.ToolOutput, error) {
	return agent.ToolOutput{Text: "Composite tool executor requires a tool name"}, errors.New("composite tool executor requires a tool name")
}

func (c *compositeToolExecutor) ExecuteNamed(
	ctx context.Context,
	id, name string,
	arguments []byte,
	report func(agent.ToolUpdate),
) (agent.ToolOutput, error) {
	if c == nil {
		return agent.ToolOutput{Text: "Tool executor is not configured"}, errors.New("tool executor is not configured")
	}
	if executorSupportsTool(c.extra, name) {
		if named, ok := c.extra.(agent.NamedToolExecutor); ok {
			return named.ExecuteNamed(ctx, id, name, arguments, report)
		}
		return c.extra.Execute(ctx, id, arguments, report)
	}
	if c.primary != nil {
		if named, ok := c.primary.(agent.NamedToolExecutor); ok {
			return named.ExecuteNamed(ctx, id, name, arguments, report)
		}
		return c.primary.Execute(ctx, id, arguments, report)
	}
	return agent.ToolOutput{Text: fmt.Sprintf("Tool %s not found", name)}, fmt.Errorf("%w: %s", agent.ErrToolNotFound, name)
}

func executorSupportsTool(executor agent.ToolExecutor, name string) bool {
	if isNilInterface(executor) {
		return false
	}
	if named, ok := executor.(agent.NamedToolExecutor); ok {
		return named.Supports(name)
	}
	return executor.Name() == name
}

type productionCoreAssets struct {
	agentDir    string
	docsDir     string
	readmePath  string
	artifactDir string
}

func (a productionCoreAssets) AgentDir() string    { return a.agentDir }
func (a productionCoreAssets) DocsDir() string     { return a.docsDir }
func (a productionCoreAssets) ReadmePath() string  { return a.readmePath }
func (a productionCoreAssets) ArtifactDir() string { return a.artifactDir }

func newProductionControlTool(
	envManager *env.Manager,
	loadSession func() *agent.AgentSession,
	fallbackManager *session.SessionManager,
	assets productionCoreAssets,
	agentDir string,
) *controlToolBundle {
	controlSession := control.NewAgentSessionAccess(loadSession, fallbackManager)
	currentManager := func() *session.SessionManager {
		if loadSession != nil {
			if current := loadSession(); current != nil && current.SessionManager() != nil {
				return current.SessionManager()
			}
		}
		return fallbackManager
	}
	listSessions := func() ([]session.SessionInfo, error) {
		items, err := session.ListAllSessionsInAgentDir(agentDir, nil)
		if err != nil {
			return nil, err
		}
		if mgr := currentManager(); mgr != nil {
			liveID := controlSession.SessionID()
			found := false
			for _, item := range items {
				if item.ID == liveID {
					found = true
					break
				}
			}
			if !found && liveID != "" {
				filePath, _ := mgr.SessionFile()
				name, hasName := mgr.SessionName()
				live := controlSession.LiveInfo()
				items = append(items, session.SessionInfo{
					Path:          filePath,
					ID:            liveID,
					Cwd:           mgr.Cwd(),
					EnvironmentID: controlSession.EnvironmentID(),
					Name:          name,
					HasName:       hasName,
					MessageCount:  live.MessageCount,
				})
			}
		}
		return items, nil
	}
	readHistoryByID := func(id string, query session.HistoryViewQuery) (session.HistoryView, error) {
		if id == controlSession.SessionID() {
			return controlSession.ReadHistoryView(query)
		}
		items, err := session.ListAllSessionsInAgentDir(agentDir, nil)
		if err != nil {
			return session.HistoryView{}, err
		}
		for _, item := range items {
			if item.ID == id {
				index, openErr := session.OpenReadIndex(item.Path)
				if openErr != nil {
					return session.HistoryView{}, openErr
				}
				return index.ReadHistoryView(query)
			}
		}
		return session.HistoryView{}, fmt.Errorf("session %q not found", id)
	}
	exec, def, resTool := control.NewTool(control.Deps{
		Envs:            envManager,
		Session:         controlSession,
		Assets:          assets,
		ListSessions:    listSessions,
		ReadHistoryByID: readHistoryByID,
	})
	return &controlToolBundle{
		executor:     exec,
		definition:   def,
		resourceTool: resTool,
	}
}

// handoffEnvManager transfers single-owner custody of a runtime-owned
// *env.Manager created during production assembly to the first created
// AgentSession, closing it if assembly aborts before session creation.
type handoffEnvManager struct {
	mu  sync.Mutex
	mgr *env.Manager
}

func newHandoffEnvManager(mgr *env.Manager) *handoffEnvManager {
	if mgr == nil {
		return nil
	}
	return &handoffEnvManager{mgr: mgr}
}

func (h *handoffEnvManager) take() *env.Manager {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	mgr := h.mgr
	h.mgr = nil
	return mgr
}

func (h *handoffEnvManager) closeIfUnused() error {
	if mgr := h.take(); mgr != nil {
		return mgr.Close()
	}
	return nil
}

// offlineResourceDriver is a stateless remote metadata stub returned to
// resource.Service (and supplied as a remote-kind hint to model.Runtime) when a
// session's non-local primary environment is offline. Its FileIO() is nil so
// resource discovery degrades cleanly to Core-only assets while preserving
// non-local semantics and fail-closed trust checks.
type offlineResourceDriver struct {
	id        string
	kind      env.DriverKind
	pathStyle env.PathStyle
	cause     error
}

func newOfflineResourceDriver(envID string, kind env.DriverKind, style env.PathStyle, cause error) *offlineResourceDriver {
	if kind == "" || kind == env.DriverLocal {
		kind = env.DriverWorker
	}
	if style == "" {
		style = env.PathStylePOSIX
	}
	if cause == nil {
		cause = env.ErrOffline
	}
	return &offlineResourceDriver{
		id:        env.NormalizeID(envID),
		kind:      kind,
		pathStyle: style,
		cause:     cause,
	}
}

func (d *offlineResourceDriver) ID() string               { return d.id }
func (d *offlineResourceDriver) Kind() env.DriverKind     { return d.kind }
func (d *offlineResourceDriver) PathStyle() env.PathStyle { return d.pathStyle }
func (d *offlineResourceDriver) SnapshotInfo() env.Info {
	return env.Info{
		ID:        d.id,
		Driver:    d.kind,
		PathStyle: d.pathStyle,
		Status:    env.StatusOffline,
		LastError: d.cause.Error(),
	}
}
func (d *offlineResourceDriver) Exec(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error) {
	return env.ExitStatus{}, d.offlineError()
}
func (d *offlineResourceDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, d.offlineError()
}
func (d *offlineResourceDriver) FileIO() env.FileIO { return nil }
func (d *offlineResourceDriver) Ping(context.Context) (env.Info, error) {
	return d.SnapshotInfo(), d.offlineError()
}
func (d *offlineResourceDriver) Close() error { return nil }
func (d *offlineResourceDriver) offlineError() error {
	if errors.Is(d.cause, env.ErrOffline) {
		return d.cause
	}
	return fmt.Errorf("%w: %v", env.ErrOffline, d.cause)
}

func isCallerCancelled(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled)
}
