package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
	"github.com/cat3399/pi-go/internal/session"
)

type activeEnvState struct {
	mu         sync.RWMutex
	driver     env.Driver
	envID      string
	cwd        string
	offlineErr error
}

func newActiveEnvState(driver env.Driver, envID, cwd string) *activeEnvState {
	return &activeEnvState{
		driver: driver,
		envID:  env.NormalizeID(envID),
		cwd:    cwd,
	}
}

func (a *activeEnvState) get() (env.Driver, string, string, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.driver, a.envID, a.cwd, a.offlineErr
}

func (a *activeEnvState) set(driver env.Driver, envID, cwd string) {
	a.mu.Lock()
	a.driver = driver
	a.envID = env.NormalizeID(envID)
	a.cwd = cwd
	a.offlineErr = nil
	a.mu.Unlock()
}

func (a *activeEnvState) setOffline(envID, cwd string, err error) {
	if err == nil {
		err = env.ErrOffline
	}
	a.mu.Lock()
	a.driver = nil
	a.envID = env.NormalizeID(envID)
	a.cwd = cwd
	a.offlineErr = err
	a.mu.Unlock()
}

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

type productionControlSession struct {
	manager *session.SessionManager
	session atomic.Pointer[agent.AgentSession]
}

func newProductionControlSession(manager *session.SessionManager) *productionControlSession {
	return &productionControlSession{manager: manager}
}

func (s *productionControlSession) bind(current *agent.AgentSession) {
	s.session.Store(current)
}

func (s *productionControlSession) SessionID() string {
	if current := s.session.Load(); current != nil {
		return current.SessionManager().SessionID()
	}
	if s.manager != nil {
		return s.manager.SessionID()
	}
	return ""
}

func (s *productionControlSession) EnvironmentID() string {
	if current := s.session.Load(); current != nil {
		return current.EnvironmentID()
	}
	if s.manager != nil {
		return s.manager.EnvironmentID()
	}
	return env.LocalID
}

func (s *productionControlSession) ActiveEnvironment() (string, string) {
	if current := s.session.Load(); current != nil {
		return current.ActiveEnvironment()
	}
	if s.manager != nil {
		envID, cwd, _ := s.manager.ActiveEnvironment()
		return envID, cwd
	}
	return env.LocalID, ""
}

func (s *productionControlSession) SwitchEnvironment(ctx context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error) {
	current := s.session.Load()
	if current == nil {
		return agent.EnvironmentChangeResult{}, errors.New("session is not initialized")
	}
	return current.SwitchEnvironment(ctx, envID, cwd)
}

func (s *productionControlSession) ContextStatus() (agent.ContextStatus, error) {
	current := s.session.Load()
	if current == nil {
		return agent.ContextStatus{}, errors.New("session is not initialized")
	}
	return current.ContextStatus()
}

func (s *productionControlSession) RequestContextChange(ctx context.Context, req agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
	current := s.session.Load()
	if current == nil {
		return agent.ContextChangeResult{}, errors.New("session is not initialized")
	}
	return current.RequestContextChange(ctx, req)
}

func (s *productionControlSession) ReadHistoryView(query session.HistoryViewQuery) (session.HistoryView, error) {
	if current := s.session.Load(); current != nil {
		return current.SessionManager().ReadHistoryView(query)
	}
	if s.manager != nil {
		return s.manager.ReadHistoryView(query)
	}
	return session.HistoryView{}, errors.New("session manager is not initialized")
}

func (s *productionControlSession) LiveInfo() control.SessionLiveInfo {
	current := s.session.Load()
	if current == nil {
		envID, cwd, _ := s.manager.ActiveEnvironment()
		name, _ := s.manager.SessionName()
		return control.SessionLiveInfo{
			SessionID:           s.manager.SessionID(),
			EnvironmentID:       s.manager.EnvironmentID(),
			ActiveEnvironmentID: envID,
			ActiveCWD:           cwd,
			SessionName:         name,
		}
	}
	state := current.State()
	activeEnvID, activeCWD := current.ActiveEnvironment()
	name, _ := current.SessionManager().SessionName()
	info := control.SessionLiveInfo{
		SessionID:           current.SessionManager().SessionID(),
		EnvironmentID:       current.EnvironmentID(),
		ActiveEnvironmentID: activeEnvID,
		ActiveCWD:           activeCWD,
		ThinkingLevel:       string(state.ThinkingLevel),
		SessionName:         name,
		Phase:               string(current.Activity().Phase),
		MessageCount:        len(state.Active.Messages()),
	}
	if state.HasModel {
		info.Provider = state.Model.Provider()
		info.Model = state.Model.ID()
	}
	if usage, ok, err := current.GetContextUsage(); err == nil && ok {
		copyUsage := usage
		info.ContextUsage = &copyUsage
	}
	return info
}

func newProductionControlTool(
	envManager *env.Manager,
	controlSession *productionControlSession,
	assets productionCoreAssets,
	agentDir string,
) *controlToolBundle {
	listSessions := func() ([]session.SessionInfo, error) {
		items, err := session.ListAllSessionsInAgentDir(agentDir, nil)
		if err != nil {
			return nil, err
		}
		if controlSession != nil && controlSession.manager != nil {
			liveID := controlSession.SessionID()
			found := false
			for _, item := range items {
				if item.ID == liveID {
					found = true
					break
				}
			}
			if !found && liveID != "" {
				filePath, _ := controlSession.manager.SessionFile()
				name, hasName := controlSession.manager.SessionName()
				live := controlSession.LiveInfo()
				items = append(items, session.SessionInfo{
					Path:          filePath,
					ID:            liveID,
					Cwd:           controlSession.manager.Cwd(),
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
		if controlSession != nil && id == controlSession.SessionID() {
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

func envMapToSlice(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+values[k])
	}
	return out
}

func overlayLocalEnv(base []string, overlay map[string]string) []string {
	result := append([]string(nil), base...)
	if len(overlay) == 0 {
		return result
	}
	keys := make([]string, 0, len(overlay))
	for k := range overlay {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		filtered := result[:0]
		for _, entry := range result {
			existing, _, ok := strings.Cut(entry, "=")
			if ok && existing == key {
				continue
			}
			filtered = append(filtered, entry)
		}
		result = append(filtered, key+"="+overlay[key])
	}
	return result
}
