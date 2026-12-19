package application

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/filelock"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/product"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
	"github.com/cat3399/pi-go/internal/session"
)

// A backend runner provides application commands and state without requiring
// a native Runtime. Native-only operations stay on ApplicationSession.
type sessionRunner interface {
	Dispatch(context.Context, Command) (CommandResult, error)
	State() (State, error)
	Dispose(context.Context) error
	busy() (bool, error)
}

func (m *managedSession) runner() sessionRunner {
	if m.external != nil {
		return m.external
	}
	return m.session
}

// gate serializes admission, reconnect, configuration and disposal. mu guards
// the read projection against the ACP reader and task completion. Never hold
// mu while waiting for a protocol response.
type queuedExternalPrompt struct {
	operationID uint64
	message     string
	images      []llm.ImageBlock
	emitEvent   bool
}

type preparedExternalPrompt struct {
	message     string
	images      []llm.ImageBlock
	blocks      []llm.UserContentBlock
	userMessage llm.ConversationMessage
	body        []any
	started     time.Time
	model       string
}

type externalPromptCall struct {
	operationID        uint64
	message            string
	images             []llm.ImageBlock
	blocks             []llm.UserContentBlock
	userMessage        llm.ConversationMessage
	started            time.Time
	ended              time.Time
	model              string
	isSteer            bool
	isCompact          bool
	tokensBefore       uint64
	recordedCompaction bool
	injectedByMethod   bool
	consumed           bool
	committed          bool
	emitEvent          bool
	settled            bool
	stopReason         string
	usage              llm.UsageSpec
	reported           bool
	err                error
	firstErr           error
}

type externalPromptReply struct {
	call *externalPromptCall
	resp acp.Response
}

type externalRun struct {
	view       *externalView
	unlock     func()
	done       chan struct{}
	turnDone   chan struct{}
	turn       uint64
	replies    chan externalPromptReply
	inFlight   int
	prompts    []*externalPromptCall
	cancelling bool
	settling   bool
}

func (r *externalRun) pendingSteeringMessages() []string {
	if r == nil {
		return nil
	}
	var pending []string
	for _, call := range r.prompts {
		if call.isSteer && !call.committed && call.err == nil && call.stopReason != "cancelled" {
			pending = append(pending, call.message)
		}
	}
	return pending
}

func (r *externalRun) hasPendingSteers() bool {
	if r == nil {
		return false
	}
	for _, call := range r.prompts {
		if call.isSteer && !call.committed && call.err == nil && call.stopReason != "cancelled" {
			return true
		}
	}
	return false
}

func (r *externalRun) removePrompt(target *externalPromptCall) {
	for i, call := range r.prompts {
		if call == target {
			r.prompts = append(r.prompts[:i], r.prompts[i+1:]...)
			return
		}
	}
}

type externalSession struct {
	service   *Service
	id        string
	gate      sync.Mutex
	mu        sync.Mutex
	view      *externalView
	queue     []queuedExternalPrompt
	active    *externalRun
	operation uint64
	closed    bool
}

type externalView struct {
	binding               backendBinding
	history               *backendHistory
	client                *acp.Connection
	control               io.Closer
	promptFile            string
	hello                 acp.Hello
	capabilities          acp.Capabilities
	steerMode             acp.SteerMode
	config                acp.Config
	commands              []SlashCommandInfo
	usage                 *agent.ContextUsage
	reportedUsage         *agent.ContextUsage
	contextBudgets        map[string]uint64
	budgetFetching        string
	cost                  *SessionCost
	measurement           *turnMeasurement
	version               uint64
	stopReason, errorText string
	compacting            bool
	compactingID          string
	compactingManual      bool
	compactingTokens      uint64
	compactingSummary     strings.Builder
}

func (v *externalView) resetCompaction() {
	v.compacting = false
	v.compactingID = ""
	v.compactingManual = false
	v.compactingTokens = 0
	v.compactingSummary.Reset()
}

func currentContextTokens(u *agent.ContextUsage) uint64 {
	if u == nil || u.Tokens == nil {
		return 0
	}
	return *u.Tokens
}

func newContextUsage(used, size uint64) *agent.ContextUsage {
	if size == 0 {
		return nil
	}
	tokens := used
	percent := float64(used) / float64(size) * 100
	return &agent.ContextUsage{Tokens: &tokens, ContextWindow: size, Percent: &percent}
}

func cloneContextUsage(u *agent.ContextUsage) *agent.ContextUsage {
	if u == nil {
		return nil
	}
	cp := *u
	if u.Tokens != nil {
		t := *u.Tokens
		cp.Tokens = &t
	}
	if u.Percent != nil {
		p := *u.Percent
		cp.Percent = &p
	}
	return &cp
}

func applyContextBudget(raw *agent.ContextUsage, budget uint64) *agent.ContextUsage {
	if raw == nil {
		return nil
	}
	out := cloneContextUsage(raw)
	if budget > 0 && (out.ContextWindow == 0 || budget < out.ContextWindow) {
		out.ContextWindow = budget
		if out.Tokens != nil {
			p := float64(*out.Tokens) / float64(budget) * 100
			out.Percent = &p
		} else {
			out.Percent = nil
		}
	}
	return out
}

func sameContextUsage(a, b *agent.ContextUsage) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.ContextWindow != b.ContextWindow {
		return false
	}
	if (a.Tokens == nil) != (b.Tokens == nil) {
		return false
	}
	if a.Tokens != nil && *a.Tokens != *b.Tokens {
		return false
	}
	if (a.Percent == nil) != (b.Percent == nil) {
		return false
	}
	if a.Percent != nil && *a.Percent != *b.Percent {
		return false
	}
	return true
}

func (v *externalView) contextBudgetLocked(model string) uint64 {
	if v == nil || model == "" || v.contextBudgets == nil {
		return 0
	}
	return v.contextBudgets[model]
}

func (v *externalView) setContextBudgetLocked(model string, budget uint64) bool {
	if v == nil || model == "" || budget == 0 {
		return false
	}
	if v.contextBudgets == nil {
		v.contextBudgets = map[string]uint64{}
	}
	v.contextBudgets[model] = budget
	if v.config.Option("model").Current() != model {
		return false
	}
	base := v.reportedUsage
	if base == nil {
		base = v.usage
	}
	if base == nil {
		return false
	}
	updated := applyContextBudget(base, budget)
	if sameContextUsage(v.usage, updated) {
		return false
	}
	v.usage = updated
	return true
}

func (x *externalSession) scheduleContextBudgetLookupLocked(v *externalView, model string) {
	if x.closed || x.view != v || model == "" || v.history == nil || v.history.local.ContextWindow == nil {
		return
	}
	if v.contextBudgetLocked(model) > 0 || v.budgetFetching == model {
		return
	}
	readBudget := v.history.local.ContextWindow
	v.budgetFetching = model
	baseCtx := x.service.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	go func() {
		lookupCtx, cancel := context.WithTimeout(baseCtx, 3*time.Second)
		budget := readBudget(lookupCtx, model)
		cancel()
		x.mu.Lock()
		defer x.mu.Unlock()
		if v.budgetFetching == model {
			v.budgetFetching = ""
		}
		if x.closed || x.view != v || budget == 0 {
			return
		}
		if v.setContextBudgetLocked(model, budget) {
			x.changedLocked()
		}
	}()
}

func isCompactCommandText(message string) bool {
	fields := strings.Fields(message)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/compact")
}

func supportsCompactCommand(v *externalView) bool {
	if v == nil {
		return false
	}
	if v.binding.Info.Backend == "antigravity" || v.binding.Info.Backend == "opencode" {
		return true
	}
	for _, cmd := range v.commands {
		if strings.EqualFold(cmd.Name, "compact") {
			return true
		}
	}
	return false
}

func markRunCompactionRecorded(run *externalRun) {
	if run == nil {
		return
	}
	for _, call := range run.prompts {
		call.recordedCompaction = true
	}
}

type externalControlAccess struct{ session *externalSession }

func (x *externalSession) controlTarget() SessionControlTarget {
	return externalControlAccess{session: x}
}

func (a externalControlAccess) SessionID() string { return a.session.id }

func (a externalControlAccess) Info() SessionInfo {
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	if a.session.view == nil {
		return SessionInfo{ID: a.session.id, EnvironmentID: env.LocalID}
	}
	info := a.session.view.binding.Info
	info.EnvironmentID = env.NormalizeID(info.EnvironmentID)
	summary := a.session.view.history.manager.Summary()
	info.MessageCount = summary.MessageCount
	info.LastAssistantMessageID = summary.LastAssistantMessageID
	return info
}

func (a externalControlAccess) LiveState() (State, error) {
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	if a.session.view == nil {
		return State{}, ErrSessionUnavailable
	}
	return a.session.stateLocked(), nil
}

func (a externalControlAccess) ReadHistoryView(query session.HistoryViewQuery) (session.HistoryView, error) {
	a.session.mu.Lock()
	v := a.session.view
	a.session.mu.Unlock()
	if v == nil {
		return session.HistoryView{}, ErrSessionUnavailable
	}
	return v.history.manager.ReadHistoryView(query)
}

func (a externalControlAccess) Dispatch(context.Context, Command) (CommandResult, error) {
	return nil, errors.New("外部 Agent 会话不支持 pi-go 原生上下文换窗或状态命令")
}

func (a externalControlAccess) ExecuteControl(ctx context.Context, args []string, stdin string, report func(string)) (string, error) {
	if a.session == nil || a.session.service == nil {
		return "", ErrSessionUnavailable
	}
	return a.session.service.ExecuteControl(ctx, a.session.id, args, stdin, report)
}

var externalUnsetEnv = []string{
	"PI_SESSION_FILE",
	"PI_SESSION_ENDPOINT",
	"PI_SESSION_TOKEN",
	"PI_PROVIDER",
	"PI_MODEL",
	"PI_REASONING_LEVEL",
}

// SetBackendEffort accepts the external Agent's opaque option values.
type SetBackendEffort struct{ Level string }

func (SetBackendEffort) Type() CommandType   { return "set_backend_effort" }
func (SetBackendEffort) applicationCommand() {}

type BackendState struct {
	StatsRevision         uint64
	ID, Model, StopReason string
	Models                []BackendModel
	Image                 bool
	Capabilities          acp.Capabilities
}

func (s *Service) newExternalSession(ctx context.Context, o NewSessionOptions, envID string, pathStyle env.PathStyle, cwd string) (State, error) {
	if s.nativeOnly {
		return State{}, errors.New("external Agents unavailable")
	}
	settings, err := s.backendSettings(o.Backend)
	if err != nil {
		return State{}, err
	}
	if !settings.Enabled {
		return State{}, fmt.Errorf("请先在设置中启用 %s", o.Backend)
	}
	if o.HasToolNames || o.Provider != "" && o.Provider != o.Backend {
		return State{}, errors.New("外部 Agent 不能使用原生工具或其他后端的模型")
	}
	model := o.ModelID
	if model == "" {
		model = settings.DefaultModel
	}
	var level string
	if o.ThinkingLevel != nil {
		level = string(*o.ThinkingLevel)
	}
	normEnv := env.NormalizeID(envID)
	now := time.Now()
	info := SessionInfo{Backend: o.Backend, EnvironmentID: normEnv, ID: "acp-" + rand.Text(), CWD: cwd, Created: now, Modified: now}
	b := backendBinding{Info: info, Model: model, Level: level}
	m, err := s.openExternal(ctx, b)
	if err != nil {
		return State{}, err
	}
	x := m.external
	x.mu.Lock()
	err = x.saveLocked()
	x.mu.Unlock()
	if err == nil {
		err = s.activateProjectInEnv(normEnv, pathStyle, cwd)
	}
	if err == nil {
		err = s.register(m)
	}
	if err != nil {
		_ = m.dispose(context.Background())
		return State{}, err
	}
	s.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionCreated}})
	return x.State()
}

func (s *Service) openExternal(ctx context.Context, b backendBinding) (*managedSession, error) {
	b.Info.EnvironmentID = env.NormalizeID(b.Info.EnvironmentID)
	x := &externalSession{service: s, id: b.Info.ID}
	if err := x.load(ctx, b); err != nil {
		return nil, err
	}
	m := &managedSession{external: x, id: x.id, envID: b.Info.EnvironmentID, cwd: b.Info.CWD}
	m.touch()
	return m, nil
}

func (x *externalSession) load(ctx context.Context, b backendBinding) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	stop := context.AfterFunc(x.service.ctx, cancel)
	defer stop()
	a, err := adapterFor(b.Info.Backend)
	if err != nil {
		return err
	}
	settings, err := x.service.backendSettings(a.ID)
	if err != nil {
		return err
	}
	program, err := a.Resolve(settings.Executable, settings.Arguments)
	if err != nil {
		return err
	}
	b.Info.EnvironmentID = env.NormalizeID(b.Info.EnvironmentID)
	isRemote := b.Info.EnvironmentID != env.LocalID
	processCWD := b.Info.CWD
	if isRemote {
		processCWD = x.service.acpScratchDir(b.Info.EnvironmentID, "", b.Info.CWD)
		if err := os.MkdirAll(processCWD, 0o700); err != nil {
			return fmt.Errorf("create ACP scratch directory: %w", err)
		}
	}
	history, err := newBackendHistory(b)
	if err != nil {
		return err
	}
	history.receipts, err = x.receipts()
	if err != nil {
		return err
	}
	history.local = a.LocalSession(program, processCWD, b.RemoteID)
	v := &externalView{binding: b, history: history}
	docs, err := app.ProductionDocumentation(ctx, x.service.production, x.service.paths)
	if err != nil && x.service.production.DocsDir != "" {
		_ = history.manager.Close()
		return err
	}
	appendExtra, err := x.service.loadExternalAppendSystemPrompt(ctx, b.Info.EnvironmentID, b.Info.CWD, processCWD)
	if err != nil {
		_ = history.manager.Close()
		return err
	}
	var control io.Closer
	var controlEnv map[string]string
	if x.service.attachExternal != nil {
		controlEnv, control, err = x.service.attachExternal(x.controlTarget())
		if err != nil {
			_ = history.manager.Close()
			return err
		}
	}
	executable, _ := os.Executable()
	appendPrompt := resource.BuildExternalSystemPrompt(resource.BuildExternalSystemPromptOptions{
		Backend:            a.ID,
		Version:            product.Version,
		Executable:         executable,
		SessionID:          b.Info.ID,
		AgentDir:           x.service.paths.AgentDir,
		ReadmePath:         docs.ReadmePath,
		DocsPath:           docs.DocsPath,
		AppendSystemPrompt: appendExtra,
		HasLiveEndpoint:    control != nil,
		IsRemoteWorkspace:  isRemote,
	})
	if isRemote {
		appendPrompt = appendACPRemoteWorkspacePrompt(appendPrompt, b.Info.EnvironmentID, b.Info.CWD, processCWD, x.service.envs)
	}
	envVars := []string{
		"PI_BACKEND=" + a.ID,
		"PI_SESSION_ID=" + b.Info.ID,
		"PI_SESSION_AGENT_DIR=" + x.service.paths.AgentDir,
	}
	if isRemote {
		envVars = append(envVars,
			"PI_ENVIRONMENT_ID="+b.Info.EnvironmentID,
			"PI_REMOTE_CWD="+b.Info.CWD,
		)
	}
	if executable != "" {
		envVars = append(envVars, "PI_EXECUTABLE="+executable)
	}
	if docs.DocsPath != "" {
		envVars = append(envVars, "PI_DOCS_DIR="+docs.DocsPath)
	}
	for key, value := range controlEnv {
		envVars = append(envVars, key+"="+value)
	}
	var promptFile string
	if a.ID == "opencode" && strings.TrimSpace(appendPrompt) != "" {
		promptFile = x.service.runtimePromptPath(b.Info.ID)
		if err = os.MkdirAll(filepath.Dir(promptFile), 0700); err != nil {
			if control != nil {
				_ = control.Close()
			}
			_ = history.manager.Close()
			return err
		}
		if err = writeFileAtomic(promptFile, []byte(appendPrompt), 0600); err != nil {
			if control != nil {
				_ = control.Close()
			}
			_ = history.manager.Close()
			return err
		}
		merged, mergeErr := acp.MergeOpenCodeInstructions(os.Environ(), promptFile)
		if mergeErr != nil {
			_ = os.Remove(promptFile)
			if control != nil {
				_ = control.Close()
			}
			_ = history.manager.Close()
			return mergeErr
		}
		envVars = append(envVars, merged)
	}
	c, h, err := acp.ConnectWithOptions(ctx, program, processCWD, acp.ConnectOptions{
		ClientVersion: product.Version,
		Env:           envVars,
		UnsetEnv:      externalUnsetEnv,
	}, func(id string, u acp.Update) error { return x.update(v, id, u) })
	if err != nil {
		if promptFile != "" {
			_ = os.Remove(promptFile)
		}
		if control != nil {
			_ = control.Close()
		}
		_ = history.manager.Close()
		return err
	}
	success := false
	defer func() {
		if !success {
			c.Close()
			if control != nil {
				_ = control.Close()
			}
			if promptFile != "" {
				_ = os.Remove(promptFile)
			}
			_ = history.manager.Close()
		}
	}()
	if !h.AgentCapabilities.LoadSession {
		return errors.New("外部 Agent 不支持加载历史，请检查 CLI 版本")
	}
	v.client, v.control, v.promptFile, v.hello = c, control, promptFile, h
	v.capabilities = a.Capabilities(h)
	v.steerMode = a.SteerMode(h)
	params := map[string]any{"cwd": processCWD, "mcpServers": []any{}}
	_ = a.ApplySystemPrompt(h, params, appendPrompt)
	method := "session/new"
	if b.RemoteID != "" {
		method = "session/load"
		params["sessionId"] = b.RemoteID
		if history.local.Compactions != nil {
			readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
			history.setReplayCompactions(history.local.Compactions(readCtx))
			readCancel()
		}
	}
	var cfg acp.Config
	if err = c.Call(ctx, method, params, &cfg); err != nil {
		x.service.observeLogin(a.ID, err)
		return err
	}
	if b.RemoteID == "" && cfg.SessionID == "" {
		return errors.New("missing ACP session id")
	}
	if b.RemoteID != "" && cfg.SessionID != "" && cfg.SessionID != b.RemoteID {
		return ErrSessionChanged
	}
	x.mu.Lock()
	if b.RemoteID == "" {
		v.binding.RemoteID = cfg.SessionID
		history.local = a.LocalSession(program, processCWD, cfg.SessionID)
	}
	v.config = cfg
	err = history.finish(llm.Usage{})
	if err == nil {
		err = history.finishReplayCompactions()
	}
	// After a partial replay, an identical prompt may refer to another
	// occurrence. Only an exact tool call ID can identify its result.
	if history.matchedReceipts != len(history.receipts) || uint64(history.matchedReceipts) != history.counts.UserMessages {
		for key, ref := range history.outputs {
			ref.Ambiguous = true
			history.outputs[key] = ref
		}
	}
	// The last operation can have ended before the Agent committed a
	// user message (e.g. immediate cancellation). Its outcome belongs
	// to the local operation, independently of the replayed transcript.
	if n := len(history.receipts); n > 0 {
		v.stopReason = history.receipts[n-1].StopReason
	}
	x.mu.Unlock()
	if err != nil {
		return err
	}
	if b.Model != "" {
		if err = x.selectOption(ctx, v, "model", b.Model); err != nil {
			return err
		}
	}
	if b.Level != "" {
		if err = x.selectOption(ctx, v, "thought_level", b.Level); err != nil {
			return err
		}
	}
	x.mu.Lock()
	currentModel := v.config.Option("model").Current()
	readBudget := history.local.ContextWindow
	x.mu.Unlock()
	var initialBudget uint64
	if b.RemoteID != "" && currentModel != "" && readBudget != nil && ctx.Err() == nil {
		readCtx, readCancel := context.WithTimeout(ctx, 3*time.Second)
		initialBudget = readBudget(readCtx, currentModel)
		readCancel()
	}
	x.mu.Lock()
	if initialBudget > 0 {
		if v.contextBudgets == nil {
			v.contextBudgets = map[string]uint64{}
		}
		v.contextBudgets[currentModel] = initialBudget
	}
	if n := len(history.receipts); n > 0 {
		last := history.receipts[n-1]
		if v.reportedUsage == nil && last.Model == v.config.Option("model").Current() && last.Context != nil {
			v.reportedUsage = cloneContextUsage(last.Context)
		}
		if v.cost == nil {
			v.cost = last.SessionCost
		}
	}
	if v.reportedUsage != nil {
		v.usage = applyContextBudget(v.reportedUsage, v.contextBudgetLocked(v.config.Option("model").Current()))
	}
	old := x.view
	x.view = v
	x.mu.Unlock()
	success = true
	if old != nil {
		old.client.Close()
		if old.control != nil {
			_ = old.control.Close()
		}
		if old.promptFile != "" && old.promptFile != v.promptFile {
			_ = os.Remove(old.promptFile)
		}
		_ = old.history.manager.Close()
	}
	return nil
}

func (x *externalSession) selectOption(ctx context.Context, v *externalView, category, value string) error {
	x.mu.Lock()
	opt := v.config.Option(category)
	id := v.binding.RemoteID
	x.mu.Unlock()
	if opt.Current() == value && value != "" {
		return nil
	}
	found := false
	for _, choice := range opt.Choices() {
		if choice.Value == value {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("该 Agent 当前不提供 %s 选项 %q", category, value)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var cfg acp.Config
	err := v.client.Call(ctx, "session/set_config_option", map[string]string{"sessionId": id, "configId": opt.ID, "value": value}, &cfg)
	if err != nil {
		return err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if category == "model" && opt.Current() != value && v.config.Option("model").Current() != value {
		v.usage = nil
		v.reportedUsage = nil
	}
	v.config.ConfigOptions = cfg.ConfigOptions
	if v.config.Option(category).Current() != value {
		return fmt.Errorf("Agent 未应用 %s 选项 %q", category, value)
	}
	return nil
}

func (x *externalSession) saveLocked() error {
	v := x.view
	b := v.binding
	summary := v.history.manager.Summary()
	b.Model = v.config.Option("model").Current()
	b.Level = v.config.Option("thought_level").Current()
	b.Info.Modified = time.Now()
	b.Info.MessageCount = summary.MessageCount
	b.Info.LastAssistantMessageID = summary.LastAssistantMessageID
	// Retain only a preview for the directory, never the full prompt.
	preview := []rune(summary.FirstMessage)
	b.Info.FirstMessage = string(preview[:min(160, len(preview))])
	b.Revision++
	if err := saveBackendJSON(x.service.bindingPath(x.id), b); err != nil {
		return err
	}
	v.binding = b
	return nil
}

func (x *externalSession) update(v *externalView, id string, u acp.Update) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if v.binding.RemoteID != "" && id != v.binding.RemoteID {
		return nil
	}
	replay := x.view != v
	switch u.SessionUpdate {
	case "config_option_update":
		old := v.config.Option("model").Current()
		v.config.ConfigOptions = u.ConfigOptions
		if old != "" && v.config.Option("model").Current() != old {
			v.usage = nil
			v.reportedUsage = nil
		}
	case "available_commands_update":
		v.commands = nil
		for _, c := range u.AvailableCommands {
			v.commands = append(v.commands, SlashCommandInfo{Name: c.Name, Description: c.Description, Source: CommandSourceExtension})
		}
	case "session_info_update":
		if u.Title != "" && !v.binding.Renamed {
			v.binding.Info.Name = u.Title
		}
		if meta, ok := u.OpenCodeCompaction(); ok {
			if err := x.applyCompactionUpdateLocked(v, replay, "opencode", meta.MessageID, meta.Status, meta.Reason, acp.DecodeTextContent(meta.Summary), meta.TokensBefore); err != nil {
				return err
			}
		}
	case "compaction_update":
		if err := x.applyCompactionUpdateLocked(v, replay, "acp", u.CompactionID, u.Status, u.Reason, acp.DecodeTextContent(u.Summary), u.TokensBefore); err != nil {
			return err
		}
	case "compaction_summary_chunk":
		if text := acp.DecodeTextContent(u.Content); text != "" {
			v.compactingSummary.WriteString(text)
		} else if text := acp.DecodeTextContent(u.Summary); text != "" {
			v.compactingSummary.WriteString(text)
		}
	case "usage_update":
		if cost := reportedCost(u.Cost); cost != nil {
			v.cost = cost
		}
		if u.Size > 0 {
			raw := newContextUsage(u.Used, u.Size)
			v.reportedUsage = raw
			model := v.config.Option("model").Current()
			budget := v.contextBudgetLocked(model)
			v.usage = applyContextBudget(raw, budget)
			if !replay && budget == 0 {
				x.scheduleContextBudgetLookupLocked(v, model)
			}
		}
	default:
		if !replay {
			x.advanceToolLifecycleLocked(v, u)
			if x.shouldCommitPendingSteersLocked(v, u) {
				if err := x.commitPendingSteersLocked(v, llm.Usage{}); err != nil {
					return err
				}
			}
		}
		if err := v.history.update(u, replay); err != nil {
			return err
		}
	}
	if x.view == v {
		x.changedLocked()
	}
	return nil
}

func (x *externalSession) advanceToolLifecycleLocked(v *externalView, u acp.Update) {
	switch u.SessionUpdate {
	case "agent_thought_chunk", "agent_message_chunk":
		if text, err := decodeChunkText(u.Content); err == nil && text != "" {
			v.history.detachRunningTools()
		}
	case "tool_call":
		if u.ToolCallID != "" {
			if _, exists := v.history.tools[u.ToolCallID]; !exists && v.history.toolBatchCompleted {
				v.history.detachRunningTools()
			}
		}
	}
}

func (x *externalSession) shouldCommitPendingSteersLocked(v *externalView, u acp.Update) bool {
	if x.active == nil || x.active.view != v || !x.active.hasPendingSteers() {
		return false
	}
	if v.history.hasBlockingTools() {
		return false
	}
	switch u.SessionUpdate {
	case "user_message_chunk":
		return true
	case "tool_call":
		_, exists := v.history.tools[u.ToolCallID]
		return !exists
	case "agent_thought_chunk":
		if len(v.history.parts) == 0 {
			return true
		}
		if !v.history.parts[len(v.history.parts)-1].thought {
			return true
		}
		return u.MessageID != "" && v.history.messageID != "" && u.MessageID != v.history.messageID
	case "agent_message_chunk":
		if len(v.history.parts) == 0 {
			return true
		}
		return u.MessageID != "" && v.history.messageID != "" && u.MessageID != v.history.messageID
	default:
		return false
	}
}

func (x *externalSession) commitPendingSteersLocked(v *externalView, flushUsage llm.Usage) error {
	run := x.active
	if run == nil || run.view != v || !run.hasPendingSteers() {
		return nil
	}
	if err := v.history.flushAssistant(nil, flushUsage); err != nil {
		return err
	}
	var commitErr error
	for _, call := range run.prompts {
		if !call.isSteer || call.committed || call.err != nil || call.stopReason == "cancelled" {
			continue
		}
		call.consumed = true
		call.committed = true
		if call.model != "" {
			v.history.provenance.Model = call.model
		}
		v.history.receipt = backendReceipt{Started: call.started, InputHash: inputHash(call.blocks), Model: call.model}
		err := v.history.append(call.userMessage, nil)
		if err == nil {
			err = x.saveLocked()
		}
		call.firstErr = errors.Join(call.firstErr, err)
		commitErr = errors.Join(commitErr, err)
	}
	return commitErr
}

// Invalidate a versioned read projection, without manufacturing native Agent
// lifecycle events or publishing an entire partial answer for each token.
func (x *externalSession) changedLocked() {
	x.view.version++
	x.service.events.publish(Event{SessionID: x.id, Value: LiveResourceEvent{SnapshotChanged: true}})
}

func (x *externalSession) stateLocked() State {
	v := x.view
	b := v.binding
	selected := v.config.Option("model")
	thought := v.config.Option("thought_level")
	backend := &BackendState{StatsRevision: b.Revision, ID: b.Info.Backend, Model: selected.Current(), StopReason: v.stopReason, Image: v.capabilities.Image, Capabilities: v.capabilities}
	for _, choice := range selected.Choices() {
		m := BackendModel{ID: choice.Value, Name: acp.ModelName(backend.ID, choice.Name)}
		if m.ID == backend.Model {
			for _, l := range thought.Choices() {
				m.Levels = append(m.Levels, l.Value)
			}
		}
		backend.Models = append(backend.Models, m)
	}
	steering := x.active.pendingSteeringMessages()
	followUp := make([]string, 0, len(x.queue))
	for _, item := range x.queue {
		followUp = append(followUp, item.message)
	}
	envID := env.NormalizeID(b.Info.EnvironmentID)
	var envs *env.Manager
	if x.service != nil {
		envs = x.service.envs
	}
	state := State{
		SessionID: x.id, EnvironmentID: envID, CWD: b.Info.CWD,
		ActiveEnvironmentID: envID, ActiveCWD: b.Info.CWD,
		ActiveEnvOffline: isActiveEnvOffline(envs, envID, false),
		Backend:          backend, Phase: agent.PhaseIdle,
		ThinkingLevel: provider.ThinkingLevel(thought.Current()), MessageCount: v.history.manager.Summary().MessageCount,
		PendingMessageCount: len(steering) + len(followUp), QueuedMessages: agent.QueueState{Steering: steering, FollowUp: followUp}, ContextUsage: v.usage,
	}
	if b.Info.Name != "" {
		state.SessionName = &b.Info.Name
	}
	if x.active != nil {
		state.Phase = agent.PhaseProvider
		state.IsStreaming = true
		state.IsPromptRunning = true
	}
	if v.compacting {
		state.IsCompacting = true
		state.Phase = agent.PhaseCompacting
	}
	return state
}

func (x *externalSession) applyCompactionUpdateLocked(v *externalView, replay bool, source, id, status, reason, summary string, tokensBefore uint64) error {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "started", "in_progress", "running":
		if !replay {
			v.compacting = true
			v.compactingID = id
			v.compactingManual = strings.EqualFold(strings.TrimSpace(reason), "manual") || v.compactingManual
			if tokensBefore > 0 {
				v.compactingTokens = tokensBefore
			} else if v.compactingTokens == 0 {
				v.compactingTokens = currentContextTokens(v.usage)
			}
			v.compactingSummary.Reset()
		}
	case "completed":
		tokens := tokensBefore
		if tokens == 0 && !replay {
			tokens = v.compactingTokens
			if tokens == 0 {
				tokens = currentContextTokens(v.usage)
			}
		}
		manual := strings.EqualFold(strings.TrimSpace(reason), "manual") || (!replay && v.compactingManual)
		text := strings.TrimSpace(summary)
		if text == "" && v.compactingSummary.Len() > 0 {
			text = strings.TrimSpace(v.compactingSummary.String())
		}
		v.resetCompaction()
		if err := v.history.flushUser(); err != nil {
			return err
		}
		if !v.history.hasBlockingTools() {
			if err := v.history.flushAssistant(nil, llm.Usage{}); err != nil {
				return err
			}
		}
		key := ""
		if id != "" {
			key = source + ":" + id
		}
		if _, err := v.history.appendCompaction(key, text, tokens, manual, time.Time{}); err != nil {
			return err
		}
		if !replay && x.active != nil && x.active.view == v {
			markRunCompactionRecorded(x.active)
		}
	case "failed", "cancelled", "canceled":
		v.resetCompaction()
	}
	return nil
}

func (x *externalSession) State() (State, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.stateLocked(), nil
}

func (x *externalSession) manager() *session.SessionManager {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.view.history.manager
}

func (x *externalSession) live() (LiveSnapshot, bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	v := x.view
	history, err := v.history.manager.ReadSnapshot(session.SnapshotOptions{})
	if err != nil {
		return LiveSnapshot{}, false, err
	}
	state := x.stateLocked()
	read := agent.ReadSnapshot{Version: agent.ReadVersion{Generation: history.Version.Generation, State: v.version},
		Phase: state.Phase, IsStreaming: state.IsStreaming, RunID: x.operation, ErrorMessage: v.errorText, MessageCount: state.MessageCount}
	if err := v.history.live(&read); err != nil {
		return LiveSnapshot{}, false, err
	}
	return LiveSnapshot{
		Revision:            x.service.CurrentRevision(),
		SessionID:           x.id,
		EnvironmentID:       state.EnvironmentID,
		ActiveEnvironmentID: state.ActiveEnvironmentID,
		ActiveCWD:           state.ActiveCWD,
		PromptRunning:       state.IsPromptRunning,
		Backend:             &state,
		State:               agent.SessionReadSnapshot{Agent: read, History: history},
	}, true, nil
}

func (x *externalSession) busy() (bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.active != nil, nil
}

// CLI and GUI can reopen the same binding. Rebuild on a revision change and
// take a short-lived cross-process writer lock for the duration of each turn.
func (x *externalSession) refresh(ctx context.Context, write bool) error {
	x.mu.Lock()
	closed := x.closed
	running := x.active != nil
	rev := x.view.binding.Revision
	alive := x.view.client.Alive()
	x.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if running {
		return nil
	}
	b, err := x.service.binding(x.id)
	if err != nil {
		return err
	}
	if rev == b.Revision && (!write || alive) {
		return nil
	}
	return x.load(ctx, b)
}

func (x *externalSession) syncRead(ctx context.Context) error {
	x.gate.Lock()
	defer x.gate.Unlock()
	return x.refresh(ctx, false)
}

func (x *externalSession) abort() (CommandResult, error) {
	x.mu.Lock()
	if x.closed || x.service.ctx.Err() != nil {
		x.mu.Unlock()
		return nil, ErrClosed
	}
	run := x.active
	var turnDone chan struct{}
	var turn uint64
	var client *acp.Connection
	var id string
	if run != nil {
		run.cancelling = true
		turnDone = run.turnDone
		turn = run.turn
		client = run.view.client
		id = run.view.binding.RemoteID
	}
	x.mu.Unlock()
	if turnDone != nil {
		if err := client.Cancel(id); err != nil {
			return nil, err
		}
		go func() {
			select {
			case <-turnDone:
			case <-time.After(15 * time.Second):
				x.mu.Lock()
				defer x.mu.Unlock()
				if x.active == run && run.turn == turn {
					client.Kill()
				}
			}
		}()
	}
	return AbortResult{}, nil
}

func (x *externalSession) Dispatch(ctx context.Context, command Command) (CommandResult, error) {
	if _, ok := command.(GetSessionStatsCommand); ok {
		return x.stats(ctx)
	}
	if _, ok := command.(AbortCommand); ok {
		return x.abort()
	}
	if _, ok := command.(AbortCompactionCommand); ok {
		return x.abort()
	}
	x.gate.Lock()
	defer x.gate.Unlock()
	x.mu.Lock()
	closed := x.closed
	x.mu.Unlock()
	if closed || x.service.ctx.Err() != nil {
		return nil, ErrClosed
	}
	switch c := command.(type) {
	case GetStateCommand:
		state, err := x.State()
		return GetStateResult{State: state}, err
	case GetLastAssistantTextCommand:
		x.mu.Lock()
		defer x.mu.Unlock()
		text := x.view.history.lastText
		return GetLastAssistantTextResult{Text: &text}, nil
	case GetCommandsCommand:
		x.mu.Lock()
		defer x.mu.Unlock()
		return GetCommandsResult{Commands: append([]SlashCommandInfo(nil), x.view.commands...)}, nil
	case GetToolsCommand:
		return GetToolsResult{}, nil
	case ClearQueueCommand:
		x.mu.Lock()
		followUp := make([]string, 0, len(x.queue))
		for _, item := range x.queue {
			followUp = append(followUp, item.message)
		}
		x.queue = nil
		x.changedLocked()
		x.mu.Unlock()
		return ClearQueueResult{Queue: agent.QueueState{FollowUp: followUp}}, nil
	case FollowUpCommand:
		x.mu.Lock()
		defer x.mu.Unlock()
		if _, err := prepareExternalPrompt(x.view, c.Message, c.Images); err != nil {
			return nil, err
		}
		x.queue = append(x.queue, queuedExternalPrompt{
			message:   c.Message,
			images:    append([]llm.ImageBlock(nil), c.Images...),
			emitEvent: false,
		})
		x.changedLocked()
		return FollowUpResult{}, nil
	case SteerCommand:
		x.mu.Lock()
		res, handled, err := x.dispatchSteerLocked(ctx, c.Message, c.Images, false)
		if err != nil {
			return nil, err
		}
		if !handled {
			return nil, errors.New("当前没有运行中的任务，请直接发送消息")
		}
		return res, nil
	case PromptCommand:
		res, handled, err := x.dispatchPromptWhileBusy(ctx, c)
		if err != nil {
			return nil, err
		}
		if handled {
			return res, nil
		}
	case SetModelCommand:
		state, _ := x.State()
		if c.Provider != state.Backend.ID {
			return nil, errors.New("对话后端已固定，请选择当前 Agent 提供的模型")
		}
	case SetBackendEffort, SetThinkingLevelCommand, SetSessionNameCommand:
	default:
		return nil, fmt.Errorf("外部 Agent 不支持操作 %s", command.Type())
	}
	if running, _ := x.busy(); running {
		return nil, errors.New("请等待当前任务结束或先停止任务")
	}
	lockCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	unlock, err := filelock.Acquire(lockCtx, x.service.bindingPath(x.id)+".lock")
	if err != nil {
		return nil, fmt.Errorf("外部对话正在其他客户端使用: %w", err)
	}
	transfer := false
	defer func() {
		if !transfer {
			unlock()
		}
	}()
	if err = x.refresh(ctx, true); err != nil {
		return nil, err
	}
	var result CommandResult
	switch c := command.(type) {
	case PromptCommand:
		result, err = x.prompt(c, unlock)
		transfer = err == nil
		return result, err
	case SetModelCommand:
		err = x.selectOption(ctx, x.view, "model", c.ModelID)
		result = SetModelResult{Backend: &ModelSelection{Provider: c.Provider, ModelID: c.ModelID}}
	case SetBackendEffort:
		err = x.selectOption(ctx, x.view, "thought_level", c.Level)
		result = SetThinkingLevelResult{}
	case SetThinkingLevelCommand:
		err = x.selectOption(ctx, x.view, "thought_level", string(c.Level))
		result = SetThinkingLevelResult{}
	case SetSessionNameCommand:
		x.mu.Lock()
		x.view.binding.Info.Name = c.Name
		x.view.binding.Renamed = true
		x.mu.Unlock()
		result = SetSessionNameResult{}
	}
	if err != nil {
		return nil, err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	err = x.saveLocked()
	x.changedLocked()
	if _, rename := command.(SetSessionNameCommand); rename && err == nil {
		x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
	}
	return result, err
}

func prepareExternalPrompt(v *externalView, message string, images []llm.ImageBlock) (preparedExternalPrompt, error) {
	if strings.TrimSpace(message) == "" && len(images) == 0 {
		return preparedExternalPrompt{}, errors.New("消息内容不能为空")
	}
	blocks, err := promptContent(message, images)
	if err != nil {
		return preparedExternalPrompt{}, err
	}
	started := time.Now()
	input, err := llm.NewUserContentMessage(blocks, started)
	if err != nil {
		return preparedExternalPrompt{}, err
	}
	body := []any{map[string]string{"type": "text", "text": message}}
	for _, image := range images {
		if !v.capabilities.Image || image.Source() != llm.ImageSourceData {
			return preparedExternalPrompt{}, errors.New("Agent 不支持这种图片")
		}
		body = append(body, map[string]any{"type": "image", "mimeType": image.MediaType(), "data": image.Data()})
	}
	model := v.history.provenance.Model
	if v.binding.Model != "" {
		model = v.binding.Model
	}
	return preparedExternalPrompt{
		message:     message,
		images:      append([]llm.ImageBlock(nil), images...),
		blocks:      blocks,
		userMessage: input,
		body:        body,
		started:     started,
		model:       model,
	}, nil
}

func (x *externalSession) dispatchPromptWhileBusy(ctx context.Context, c PromptCommand) (CommandResult, bool, error) {
	x.mu.Lock()
	if x.active == nil {
		x.mu.Unlock()
		return nil, false, nil
	}
	switch c.StreamingBehavior {
	case agent.StreamingFollowUp:
		defer x.mu.Unlock()
		if _, err := prepareExternalPrompt(x.view, c.Message, c.Images); err != nil {
			return nil, true, err
		}
		x.operation++
		opID := x.operation
		x.queue = append(x.queue, queuedExternalPrompt{
			operationID: opID,
			message:     c.Message,
			images:      append([]llm.ImageBlock(nil), c.Images...),
			emitEvent:   true,
		})
		x.changedLocked()
		return PromptStartedResult{OperationID: opID}, true, nil
	case agent.StreamingSteer:
		return x.dispatchSteerLocked(ctx, c.Message, c.Images, true)
	default:
		x.mu.Unlock()
		return nil, true, errors.New("请等待当前任务结束或先停止任务")
	}
}

// dispatchSteerLocked expects x.mu to be locked on entry and always unlocks x.mu
// before returning.
func (x *externalSession) dispatchSteerLocked(ctx context.Context, message string, images []llm.ImageBlock, isPromptCmd bool) (CommandResult, bool, error) {
	run := x.active
	v := x.view
	if run == nil {
		x.mu.Unlock()
		return nil, false, nil
	}
	if run.cancelling {
		x.mu.Unlock()
		return nil, true, errors.New("当前任务正在停止，请稍后再发送")
	}
	if run.settling {
		if _, err := prepareExternalPrompt(v, message, images); err != nil {
			x.mu.Unlock()
			return nil, true, err
		}
		var opID uint64
		if isPromptCmd {
			x.operation++
			opID = x.operation
		}
		item := queuedExternalPrompt{
			operationID: opID,
			message:     message,
			images:      append([]llm.ImageBlock(nil), images...),
			emitEvent:   isPromptCmd,
		}
		x.queue = append([]queuedExternalPrompt{item}, x.queue...)
		x.changedLocked()
		x.mu.Unlock()
		if isPromptCmd {
			return PromptStartedResult{OperationID: opID}, true, nil
		}
		return SteerResult{}, true, nil
	}
	if v.steerMode == acp.SteerNone {
		x.mu.Unlock()
		return nil, true, errors.New("当前外部 Agent 不支持运行中直接插入，请改为排到下一轮或先停止任务")
	}
	prep, err := prepareExternalPrompt(v, message, images)
	if err != nil {
		x.mu.Unlock()
		return nil, true, err
	}
	if !v.client.Alive() {
		x.mu.Unlock()
		return nil, true, errors.New("外部 Agent 连接已断开")
	}

	if v.steerMode == acp.SteerPrompt {
		if err := x.saveLocked(); err != nil {
			x.mu.Unlock()
			return nil, true, err
		}
		ch, err := v.client.Request("session/prompt", map[string]any{"sessionId": v.binding.RemoteID, "prompt": prep.body})
		if err != nil {
			x.mu.Unlock()
			return nil, true, err
		}
		var opID uint64
		if isPromptCmd {
			x.operation++
			opID = x.operation
		}
		call := &externalPromptCall{
			operationID: opID,
			message:     prep.message,
			images:      prep.images,
			blocks:      prep.blocks,
			userMessage: prep.userMessage,
			started:     prep.started,
			model:       prep.model,
			isSteer:     true,
			committed:   false,
			emitEvent:   isPromptCmd,
		}
		run.prompts = append(run.prompts, call)
		run.inFlight++
		go func() { run.replies <- externalPromptReply{call: call, resp: <-ch} }()
		x.changedLocked()
		x.mu.Unlock()
		if isPromptCmd {
			return PromptStartedResult{OperationID: opID}, true, nil
		}
		return SteerResult{}, true, nil
	}

	client := v.client
	remoteID := v.binding.RemoteID
	backend := v.binding.Info.Backend
	x.mu.Unlock()

	type steerOutcome struct {
		result  CommandResult
		handled bool
		err     error
	}
	outcomeCh := make(chan steerOutcome, 1)

	// Apply the steering decision synchronously on the ACP reader loop before
	// subsequent post-steer updates or the primary turn's completion arrive.
	onSteerResponse := func(res acp.SteerResult, err error) {
		if err != nil {
			x.service.observeLogin(backend, err)
			var rpcErr *acp.RPCError
			if errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
				x.mu.Lock()
				if x.view == v {
					v.steerMode = acp.SteerNone
					v.capabilities.Steer = false
					x.changedLocked()
				}
				x.mu.Unlock()
				outcomeCh <- steerOutcome{handled: true, err: errors.New("当前外部 Agent 不支持运行中直接插入，请改为排到下一轮或先停止任务")}
				return
			}
			outcomeCh <- steerOutcome{handled: true, err: err}
			return
		}

		switch res.Outcome {
		case "injected", "startedNewTurn":
			x.mu.Lock()
			var opID uint64
			if isPromptCmd {
				x.operation++
				opID = x.operation
			}
			if x.view == v {
				deferCommit := x.active == run && v.history.hasBlockingTools()
				var appendErr error
				if !deferCommit {
					flushErr := v.history.flushAssistant(nil, llm.Usage{})
					if prep.model != "" {
						v.history.provenance.Model = prep.model
					}
					v.history.receipt = backendReceipt{Started: prep.started, InputHash: inputHash(prep.blocks), Model: prep.model}
					appendErr = errors.Join(flushErr, v.history.append(prep.userMessage, nil))
					if appendErr == nil {
						appendErr = x.saveLocked()
					}
				}
				call := &externalPromptCall{
					operationID:      opID,
					message:          prep.message,
					images:           prep.images,
					blocks:           prep.blocks,
					userMessage:      prep.userMessage,
					started:          prep.started,
					ended:            time.Now(),
					model:            prep.model,
					isSteer:          true,
					injectedByMethod: true,
					consumed:         !deferCommit,
					committed:        !deferCommit,
					settled:          true,
					firstErr:         appendErr,
				}
				if x.active == run {
					run.prompts = append(run.prompts, call)
				} else {
					rep := false
					rec := backendReceipt{
						Started:       prep.started,
						Ended:         call.ended,
						InputHash:     inputHash(prep.blocks),
						Model:         prep.model,
						StopReason:    v.stopReason,
						UsageReported: &rep,
					}
					v.history.receipts = append(v.history.receipts, rec)
					_ = saveBackendJSON(x.service.bindingPath(x.id)+".receipts", v.history.receipts)
				}
				x.changedLocked()
				x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
				if isPromptCmd {
					ev := OperationEvent{OperationID: opID, Command: CommandPrompt, Status: OperationCompleted}
					if appendErr != nil {
						ev.Status = OperationFailed
						ev.Error = appendErr.Error()
					}
					x.service.events.publish(Event{SessionID: x.id, Value: ev})
				}
			}
			x.mu.Unlock()
			if isPromptCmd {
				outcomeCh <- steerOutcome{result: PromptStartedResult{OperationID: opID}, handled: true}
			} else {
				outcomeCh <- steerOutcome{result: SteerResult{}, handled: true}
			}
		case "promptRequired":
			x.mu.Lock()
			if x.active != nil {
				var opID uint64
				if isPromptCmd {
					x.operation++
					opID = x.operation
				}
				item := queuedExternalPrompt{
					operationID: opID,
					message:     prep.message,
					images:      prep.images,
					emitEvent:   isPromptCmd,
				}
				x.queue = append([]queuedExternalPrompt{item}, x.queue...)
				x.changedLocked()
				x.mu.Unlock()
				if isPromptCmd {
					outcomeCh <- steerOutcome{result: PromptStartedResult{OperationID: opID}, handled: true}
				} else {
					outcomeCh <- steerOutcome{result: SteerResult{}, handled: true}
				}
				return
			}
			x.mu.Unlock()
			outcomeCh <- steerOutcome{handled: false}
		default:
			reason := strings.TrimSpace(res.Reason)
			if reason == "" {
				reason = "外部 Agent 未能插入当前运行"
			}
			outcomeCh <- steerOutcome{handled: true, err: errors.New(reason)}
		}
	}

	steerCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, err = client.Steer(steerCtx, remoteID, prep.body, onSteerResponse)
	select {
	case outcome := <-outcomeCh:
		return outcome.result, outcome.handled, outcome.err
	default:
		return nil, true, err
	}
}

func isSteerBusyRPCError(err error) bool {
	var rpc *acp.RPCError
	return errors.As(err, &rpc) && rpc.Code == -32603
}

func (x *externalSession) prompt(cmd PromptCommand, unlock func()) (CommandResult, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.operation++
	opID := x.operation
	call, ch, err := x.dispatchPromptLocked(cmd.Message, cmd.Images, opID, true)
	if err != nil {
		return nil, err
	}
	run := &externalRun{
		view:     x.view,
		unlock:   unlock,
		done:     make(chan struct{}),
		turnDone: make(chan struct{}),
		turn:     1,
		replies:  make(chan externalPromptReply, 8),
		inFlight: 1,
		prompts:  []*externalPromptCall{call},
	}
	x.active = run
	go func() { run.replies <- externalPromptReply{call: call, resp: <-ch} }()
	x.changedLocked()
	x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
	go x.settleRun(run)
	return PromptStartedResult{OperationID: opID}, nil
}

func (x *externalSession) dispatchPromptLocked(message string, images []llm.ImageBlock, opID uint64, emitEvent bool) (*externalPromptCall, <-chan acp.Response, error) {
	v := x.view
	prep, err := prepareExternalPrompt(v, message, images)
	if err != nil {
		return nil, nil, err
	}
	// Mark a write boundary before dispatch so another process can detect an
	// interrupted writer even if this host exits before receiving the response.
	if err = x.saveLocked(); err != nil {
		return nil, nil, err
	}
	ch, err := v.client.Request("session/prompt", map[string]any{"sessionId": v.binding.RemoteID, "prompt": prep.body})
	if err != nil {
		return nil, nil, err
	}
	v.cost = nil
	v.history.lastText = ""
	v.errorText = ""
	v.stopReason = ""
	isCompact := len(images) == 0 && isCompactCommandText(message) && supportsCompactCommand(v)
	var tokensBefore uint64
	if isCompact {
		tokensBefore = currentContextTokens(v.usage)
		v.compacting = true
		v.compactingID = ""
		v.compactingManual = true
		v.compactingTokens = tokensBefore
		v.compactingSummary.Reset()
	} else {
		v.resetCompaction()
	}
	if prep.model != "" {
		v.history.provenance.Model = prep.model
	}
	v.history.receipt = backendReceipt{Started: prep.started, InputHash: inputHash(prep.blocks), Model: prep.model}
	firstErr := v.history.append(prep.userMessage, nil)
	if firstErr == nil {
		firstErr = x.saveLocked()
	}
	call := &externalPromptCall{
		operationID:  opID,
		message:      prep.message,
		images:       prep.images,
		blocks:       prep.blocks,
		userMessage:  prep.userMessage,
		started:      prep.started,
		model:        prep.model,
		isCompact:    isCompact,
		tokensBefore: tokensBefore,
		committed:    true,
		emitEvent:    emitEvent,
		firstErr:     firstErr,
	}
	return call, ch, nil
}

func (x *externalSession) settleRun(run *externalRun) {
	for {
		reply := <-run.replies
		x.mu.Lock()
		v := run.view
		call := reply.call
		run.inFlight--
		call.settled = true
		call.ended = time.Now()

		var result struct {
			StopReason string
			Usage      struct {
				InputTokens, OutputTokens           *uint64
				CachedReadTokens, CachedWriteTokens uint64
				ThoughtTokens                       *uint64
			}
		}
		err := reply.resp.Err
		if err == nil {
			err = json.Unmarshal(reply.resp.Result, &result)
		}
		if err == nil && result.StopReason == "" {
			err = errors.New("missing ACP stopReason")
		}
		x.service.observeLogin(v.binding.Info.Backend, err)
		if err == nil && result.StopReason == "end_turn" {
			x.service.backendStatus.Store(v.binding.Info.Backend, "used")
		}
		u := result.Usage
		reported := u.InputTokens != nil && u.OutputTokens != nil
		spec := llm.UsageSpec{CacheRead: u.CachedReadTokens, CacheWrite: u.CachedWriteTokens, Reasoning: u.ThoughtTokens}
		if u.InputTokens != nil {
			spec.Input = *u.InputTokens
		}
		if u.OutputTokens != nil {
			spec.Output = *u.OutputTokens
		}
		usage, usageErr := llm.NewUsage(spec)
		call.stopReason = result.StopReason
		call.usage = spec
		call.reported = reported
		call.err = errors.Join(err, usageErr)

		// Non-fatal steer failure while another prompt is still in flight:
		// never disturb the active primary turn.
		if call.isSteer && call.err != nil && run.inFlight > 0 && v.client.Alive() {
			run.removePrompt(call)
			if !call.committed && isSteerBusyRPCError(reply.resp.Err) {
				item := queuedExternalPrompt{
					operationID: call.operationID,
					message:     call.message,
					images:      call.images,
					emitEvent:   call.emitEvent,
				}
				x.queue = append([]queuedExternalPrompt{item}, x.queue...)
				x.changedLocked()
				x.mu.Unlock()
				continue
			}
			x.changedLocked()
			if call.emitEvent {
				x.service.events.publish(Event{
					SessionID: x.id,
					Value: OperationEvent{
						OperationID: call.operationID,
						Command:     CommandPrompt,
						Status:      OperationFailed,
						Error:       call.err.Error(),
					},
				})
			}
			x.mu.Unlock()
			continue
		}

		if run.inFlight > 0 {
			// Another overlapping prompt is still streaming. When an earlier
			// prompt finishes cleanly, treat it as an explicit turn boundary:
			// any still-open tools from that prompt have detached into the
			// background, and pending steers have been accepted by the remote
			// session.
			if call.err == nil && call.stopReason != "cancelled" {
				v.history.detachRunningTools()
				for _, p := range run.prompts {
					if p.isSteer && p.err == nil && p.stopReason != "cancelled" {
						p.consumed = true
					}
				}
				flushUsage := llm.Usage{}
				if call.reported {
					flushUsage = usage
				}
				if commitErr := x.commitPendingSteersLocked(v, flushUsage); commitErr != nil {
					call.err = errors.Join(call.err, commitErr)
				}
			}
			x.changedLocked()
			// An uncommitted steer cancelled before taking effect may be rescued
			// onto x.queue when the turn settles; defer its OperationEvent until then.
			deferRescuableEvent := call.isSteer && !call.committed && !call.consumed && call.err == nil && call.stopReason == "cancelled"
			if call.emitEvent && !deferRescuableEvent {
				ev := OperationEvent{
					OperationID: call.operationID,
					Command:     CommandPrompt,
					Status:      OperationCompleted,
					StopReason:  call.stopReason,
				}
				if callErr := errors.Join(call.firstErr, call.err); callErr != nil {
					ev.Status = OperationFailed
					ev.Error = callErr.Error()
				}
				x.service.events.publish(Event{SessionID: x.id, Value: ev})
				call.emitEvent = false
			}
			x.mu.Unlock()
			continue
		}

		// All overlapping prompts for this turn have settled.
		finalStopReason := call.stopReason
		if finalStopReason == "" {
			for i := len(run.prompts) - 1; i >= 0; i-- {
				if run.prompts[i].stopReason != "" {
					finalStopReason = run.prompts[i].stopReason
					break
				}
			}
		}
		v.stopReason = finalStopReason

		var commitErr error
		if call.err == nil && finalStopReason != "cancelled" {
			commitErr = x.commitPendingSteersLocked(v, llm.Usage{})
		}

		runErr := errors.Join(call.firstErr, call.err, commitErr)
		for _, p := range run.prompts {
			if p != call && p.firstErr != nil {
				runErr = errors.Join(runErr, p.firstErr)
			}
		}

		finalUsage := usage
		if runErr == nil {
			committed := make([]*externalPromptCall, 0, len(run.prompts))
			for _, p := range run.prompts {
				if p.committed && p.err == nil {
					committed = append(committed, p)
				}
			}
			if len(committed) > 0 {
				last := committed[len(committed)-1]
				if !last.reported {
					for i := len(committed) - 2; i >= 0; i-- {
						if committed[i].reported {
							last.usage = committed[i].usage
							last.reported = true
							committed[i].usage = llm.UsageSpec{}
							committed[i].reported = false
							break
						}
					}
				}
				var receiptErr error
				if u, uErr := llm.NewUsage(last.usage); uErr == nil {
					finalUsage = u
				} else {
					receiptErr = uErr
				}
				for i, p := range committed {
					ended := p.ended
					if ended.IsZero() {
						ended = time.Now()
					}
					stop := p.stopReason
					if stop == "" {
						stop = finalStopReason
					}
					rep := p.reported
					rec := backendReceipt{
						Started:       p.started,
						Ended:         ended,
						InputHash:     inputHash(p.blocks),
						Model:         p.model,
						StopReason:    stop,
						Usage:         p.usage,
						UsageReported: &rep,
					}
					if i == len(committed)-1 {
						if call.ended.After(ended) {
							ended = call.ended
						}
						rec.Ended = ended
						rec.Context = v.usage
						rec.SessionCost = v.cost
						v.history.receipt = rec
					}
					v.history.receipts = append(v.history.receipts, rec)
				}
				v.measurement = nil
				receiptErr = errors.Join(receiptErr, saveBackendJSON(x.service.bindingPath(x.id)+".receipts", v.history.receipts))
				runErr = errors.Join(runErr, receiptErr)
			}
		}

		var compactCall *externalPromptCall
		for _, p := range run.prompts {
			if p.isCompact {
				compactCall = p
			}
		}
		currentModel := v.config.Option("model").Current()
		needCompactions := runErr == nil && finalStopReason != "cancelled" && v.history.local.Compactions != nil
		needBudget := runErr == nil && v.reportedUsage != nil && currentModel != "" && v.contextBudgetLocked(currentModel) == 0 && v.history.local.ContextWindow != nil
		if (needCompactions || needBudget) && !x.closed && x.service.ctx.Err() == nil {
			var readCompactions func(context.Context) []acp.CompactionRecord
			var readBudget func(context.Context, string) uint64
			if needCompactions {
				readCompactions = v.history.local.Compactions
			}
			if needBudget {
				readBudget = v.history.local.ContextWindow
			}
			run.settling = true
			x.mu.Unlock()
			syncCtx, syncCancel := context.WithTimeout(x.service.ctx, 3*time.Second)
			var records []acp.CompactionRecord
			if readCompactions != nil {
				records = readCompactions(syncCtx)
			}
			var budget uint64
			if readBudget != nil {
				budget = readBudget(syncCtx, currentModel)
			}
			syncCancel()
			x.mu.Lock()
			run.settling = false
			if x.view == v {
				if budget > 0 {
					v.setContextBudgetLocked(currentModel, budget)
				}
				if len(v.history.receipts) > 0 && v.usage != nil {
					lastIdx := len(v.history.receipts) - 1
					if v.history.receipts[lastIdx].Model == currentModel && !sameContextUsage(v.history.receipts[lastIdx].Context, v.usage) {
						v.history.receipts[lastIdx].Context = v.usage
						v.history.receipt.Context = v.usage
						runErr = errors.Join(runErr, saveBackendJSON(x.service.bindingPath(x.id)+".receipts", v.history.receipts))
					}
				}
				for _, cp := range records {
					if _, seen := v.history.seenCompactions[cp.ID]; seen {
						continue
					}
					tokens := cp.TokensBefore
					if tokens == 0 && compactCall != nil {
						tokens = compactCall.tokensBefore
					}
					manual := cp.Manual || (compactCall != nil && len(v.history.parts) == 0 && v.history.lastText == "")
					at := cp.CompletedAt
					if at.IsZero() {
						at = cp.CreatedAt
					}
					added, addErr := v.history.appendCompaction(cp.ID, cp.Summary, tokens, manual, at)
					runErr = errors.Join(runErr, addErr)
					if added {
						markRunCompactionRecorded(run)
					}
				}
			}
		}
		v.resetCompaction()
		if runErr == nil && finalStopReason != "cancelled" && compactCall != nil && !compactCall.recordedCompaction && len(v.history.parts) == 0 && v.history.lastText == "" {
			_, addErr := v.history.appendCompaction("", "", compactCall.tokensBefore, true, call.ended)
			runErr = errors.Join(runErr, addErr)
		}

		detachedStatus := "interrupted"
		if runErr == nil && finalStopReason != "cancelled" {
			detachedStatus = "background"
		}
		runErr = errors.Join(runErr, v.history.finishWithDetachedStatus(finalUsage, detachedStatus), x.saveLocked())
		// Match native AgentSession.Abort: cancelling the active turn must not
		// drop unconsumed steering or queued follow-up messages. Rescue only
		// steers that have neither been committed nor consumed by the remote
		// agent so an already-processed steer is never re-sent on cancel.
		canContinue := !x.closed && runErr == nil && x.service.ctx.Err() == nil && v.client.Alive()
		if canContinue && v.stopReason == "cancelled" {
			var rescued []queuedExternalPrompt
			for _, p := range run.prompts {
				if !p.isSteer || p.committed || p.consumed || p.err != nil {
					continue
				}
				emitRescued := p.emitEvent && !p.injectedByMethod
				opID := p.operationID
				if p.injectedByMethod {
					opID = 0
				}
				rescued = append(rescued, queuedExternalPrompt{
					operationID: opID,
					message:     p.message,
					images:      p.images,
					emitEvent:   emitRescued,
				})
				p.emitEvent = false
			}
			if len(rescued) > 0 {
				x.queue = append(rescued, x.queue...)
			}
		}

		event := OperationEvent{OperationID: call.operationID, Command: CommandPrompt, Status: OperationCompleted, StopReason: v.stopReason}
		if runErr != nil {
			event.Status = OperationFailed
			event.Error = runErr.Error()
			v.errorText = event.Error
		}
		if canContinue && len(x.queue) > 0 {
			next := x.queue[0]
			x.queue = x.queue[1:]
			close(run.turnDone)
			run.turnDone = make(chan struct{})
			run.turn++
			x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
			if call.emitEvent {
				x.service.events.publish(Event{SessionID: x.id, Value: event})
			}
			nextCall, nextCh, dispatchErr := x.dispatchPromptLocked(next.message, next.images, next.operationID, next.emitEvent)
			if dispatchErr == nil {
				run.prompts = []*externalPromptCall{nextCall}
				run.inFlight = 1
				run.cancelling = false
				go func() { run.replies <- externalPromptReply{call: nextCall, resp: <-nextCh} }()
				x.changedLocked()
				x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
				x.mu.Unlock()
				continue
			}
			v.errorText = dispatchErr.Error()
			event = OperationEvent{OperationID: next.operationID, Command: CommandPrompt, Status: OperationFailed, Error: dispatchErr.Error()}
			call = &externalPromptCall{operationID: next.operationID, emitEvent: next.emitEvent}
		}
		x.queue = nil
		run.unlock()
		close(run.turnDone)
		close(run.done)
		x.active = nil
		x.changedLocked()
		x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
		for _, p := range run.prompts {
			if p != call && p.emitEvent {
				ev := OperationEvent{OperationID: p.operationID, Command: CommandPrompt, Status: OperationCompleted, StopReason: p.stopReason}
				if pErr := errors.Join(p.firstErr, p.err); pErr != nil {
					ev.Status = OperationFailed
					ev.Error = pErr.Error()
				}
				x.service.events.publish(Event{SessionID: x.id, Value: ev})
			}
		}
		if call.emitEvent {
			x.service.events.publish(Event{SessionID: x.id, Value: event})
		}
		x.mu.Unlock()
		return
	}
}

func (x *externalSession) Dispose(ctx context.Context) error {
	return x.closeSession(ctx, false)
}

func (x *externalSession) closeSession(ctx context.Context, deleteRemote bool) error {
	x.gate.Lock()
	defer x.gate.Unlock()
	x.mu.Lock()
	if x.closed {
		x.mu.Unlock()
		return nil
	}
	x.closed = true
	run, v := x.active, x.view
	var done chan struct{}
	if run != nil {
		run.cancelling = true
		done = run.done
	}
	x.queue = nil
	id := v.binding.RemoteID
	x.mu.Unlock()
	if done != nil {
		_ = v.client.Cancel(id)
		select {
		case <-done:
		case <-ctx.Done():
			v.client.Kill()
			<-done
		case <-time.After(3 * time.Second):
			v.client.Kill()
			<-done
		}
	}
	var remoteErr error
	if deleteRemote && v.capabilities.Delete && v.client.Alive() {
		deleteCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		remoteErr = v.client.Call(deleteCtx, "session/delete", map[string]string{"sessionId": id}, nil)
		cancel()
	} else if v.capabilities.Close && v.client.Alive() {
		closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = v.client.Call(closeCtx, "session/close", map[string]string{"sessionId": id}, nil)
		cancel()
	}
	v.client.Close()
	if v.control != nil {
		_ = v.control.Close()
	}
	if v.promptFile != "" {
		_ = os.Remove(v.promptFile)
	}
	return errors.Join(remoteErr, v.history.manager.Close())
}

func (s *Service) deleteExternalSession(ctx context.Context, id string) error {
	b, err := s.binding(id)
	if err != nil {
		return err
	}
	adapter, err := adapterFor(b.Info.Backend)
	if err != nil {
		return err
	}
	managed := s.detachSessions(map[string]struct{}{id: {}})
	if len(managed) > 0 && managed[0].external != nil {
		if err := managed[0].external.closeSession(ctx, true); err != nil {
			return fmt.Errorf("delete external session: %w", err)
		}
	} else {
		lockCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		unlock, lockErr := filelock.Acquire(lockCtx, s.bindingPath(id)+".lock")
		cancel()
		if lockErr != nil {
			return fmt.Errorf("外部对话正在其他客户端使用: %w", lockErr)
		}
		if adapter.RemoteDelete {
			err = s.deleteRemoteBinding(ctx, adapter, b)
		}
		unlock()
		if err != nil {
			return err
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	for _, path := range []string{
		s.bindingPath(id),
		s.bindingPath(id) + ".receipts",
		s.bindingPath(id) + ".lock",
		s.runtimePromptPath(id),
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove external session metadata: %w", err)
		}
	}
	s.events.publish(Event{SessionID: id, Value: SessionCatalogEvent{Change: SessionDeleted}})
	return nil
}

func (s *Service) deleteRemoteBinding(ctx context.Context, adapter acp.Adapter, b backendBinding) error {
	settings, err := s.backendSettings(adapter.ID)
	if err != nil {
		return err
	}
	program, err := adapter.Resolve(settings.Executable, settings.Arguments)
	if err != nil {
		return err
	}
	processCWD := b.Info.CWD
	if env.NormalizeID(b.Info.EnvironmentID) != env.LocalID {
		processCWD = s.acpScratchDir(b.Info.EnvironmentID, "", b.Info.CWD)
		if mkErr := os.MkdirAll(processCWD, 0o700); mkErr != nil {
			processCWD = s.DefaultCWD()
		}
	}
	deleteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, h, err := acp.Connect(deleteCtx, program, processCWD, nil)
	if err != nil {
		return err
	}
	defer c.Close()
	if !adapter.Capabilities(h).Delete {
		return nil
	}
	return c.Call(deleteCtx, "session/delete", map[string]string{"sessionId": b.RemoteID}, nil)
}

func (s *Service) forkExternalSession(ctx context.Context, source *managedSession, command ForkCommand) (CommandResult, error) {
	x := source.external
	position := command.Position
	if position == "" {
		position = agent.ForkAt
	}
	x.gate.Lock()
	x.mu.Lock()
	closed := x.closed
	x.mu.Unlock()
	if closed || s.ctx.Err() != nil {
		x.gate.Unlock()
		return nil, ErrClosed
	}
	if running, _ := x.busy(); running {
		x.gate.Unlock()
		return nil, errors.New("请等待当前任务结束或先停止任务")
	}
	if err := x.refresh(ctx, true); err != nil {
		x.gate.Unlock()
		return nil, err
	}
	x.mu.Lock()
	v := x.view
	canFork := v.capabilities.Fork
	canClose := v.capabilities.Close
	binding := v.binding
	snap, snapErr := v.history.manager.ReadSnapshot(session.SnapshotOptions{})
	x.mu.Unlock()
	if snapErr != nil {
		x.gate.Unlock()
		return nil, snapErr
	}
	if !canFork {
		x.gate.Unlock()
		return nil, errors.New("当前外部 Agent 不支持分支会话")
	}
	leafID := ""
	if snap.LeafID != nil {
		leafID = *snap.LeafID
	}
	if leafID == "" || position != agent.ForkAt || command.EntryID != leafID {
		x.gate.Unlock()
		return nil, errors.New("当前外部 Agent 仅支持从对话末尾分支")
	}
	forkCWD := binding.Info.CWD
	if env.NormalizeID(binding.Info.EnvironmentID) != env.LocalID {
		forkCWD = s.acpScratchDir(binding.Info.EnvironmentID, "", binding.Info.CWD)
		if err := os.MkdirAll(forkCWD, 0o700); err != nil {
			x.gate.Unlock()
			return nil, fmt.Errorf("create ACP scratch directory: %w", err)
		}
	}
	forkCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	var cfg acp.Config
	err := v.client.Call(forkCtx, "session/fork", map[string]any{
		"sessionId":  binding.RemoteID,
		"cwd":        forkCWD,
		"mcpServers": []any{},
	}, &cfg)
	cancel()
	if err != nil {
		s.observeLogin(binding.Info.Backend, err)
		x.gate.Unlock()
		return nil, err
	}
	if cfg.SessionID == "" {
		x.gate.Unlock()
		return nil, errors.New("missing forked ACP session id")
	}
	if canClose && v.client.Alive() {
		closeCtx, closeCancel := context.WithTimeout(ctx, 2*time.Second)
		_ = v.client.Call(closeCtx, "session/close", map[string]string{"sessionId": cfg.SessionID}, nil)
		closeCancel()
	}
	x.gate.Unlock()

	now := time.Now()
	newID := "acp-" + rand.Text()
	forked := backendBinding{
		Info: SessionInfo{
			Backend:         binding.Info.Backend,
			EnvironmentID:   env.NormalizeID(binding.Info.EnvironmentID),
			ID:              newID,
			CWD:             binding.Info.CWD,
			Created:         now,
			Modified:        now,
			ParentSessionID: source.id,
		},
		RemoteID: cfg.SessionID,
		Model:    binding.Model,
		Level:    binding.Level,
		Revision: 1,
	}
	if err := saveBackendJSON(s.bindingPath(newID), forked); err != nil {
		return nil, err
	}
	opened, err := s.open(ctx, newID)
	if err != nil {
		_ = os.Remove(s.bindingPath(newID))
		return nil, err
	}
	if opened.external != nil {
		opened.external.mu.Lock()
		_ = opened.external.saveLocked()
		opened.external.mu.Unlock()
	}
	s.events.publish(Event{SessionID: newID, Value: SessionCatalogEvent{Change: SessionCreated}})
	return ForkResult{SessionID: &newID}, nil
}

func appendACPRemoteWorkspacePrompt(base, envID, remoteCWD, scratchDir string, envs *env.Manager) string {
	var out strings.Builder
	if trimmed := strings.TrimSpace(base); trimmed != "" {
		out.WriteString(trimmed)
		out.WriteString("\n\n")
	}
	envLabel := envID
	if envs != nil {
		if info, ok := envs.GetInfo(envID); ok {
			var details []string
			if info.Driver != "" {
				details = append(details, string(info.Driver))
			}
			if info.OS != "" {
				details = append(details, info.OS)
			}
			if len(details) > 0 {
				envLabel = fmt.Sprintf("%s (%s)", envID, strings.Join(details, "/"))
			}
		}
	}
	fmt.Fprintf(&out, "Remote Target Workspace (IMPORTANT):\n")
	fmt.Fprintf(&out, "- The user's project lives on execution environment %q at %q — NOT in your current local working directory (%q), which is an empty Core host scratch directory.\n", envLabel, remoteCWD, scratchDir)
	fmt.Fprintf(&out, "- Your native local file and shell tools operate on the Core host, NOT on environment %q. Do not treat files in %q as the target project.\n", envID, scratchDir)
	fmt.Fprintf(&out, "- To inspect and modify files or run commands on %q (or any other configured environment), use `\"$PI_EXECUTABLE\" env ...` in your shell:\n", envID)
	fmt.Fprintf(&out, "  - `\"$PI_EXECUTABLE\" env list` — list configured execution environments and status\n")
	fmt.Fprintf(&out, "  - `\"$PI_EXECUTABLE\" env info %s` — inspect environment metadata and capabilities\n", envID)
	fmt.Fprintf(&out, "  - `\"$PI_EXECUTABLE\" env test %s` — test connectivity and refresh platform metadata\n", envID)
	fmt.Fprintf(&out, "  - `\"$PI_EXECUTABLE\" env exec %s --cwd %s -- <command>` — execute commands in the remote workspace\n", envID, shellSingleQuote(remoteCWD))
	fmt.Fprintf(&out, "  - `\"$PI_EXECUTABLE\" env read|write|edit|ls|grep|find %s ...` — inspect, search, and edit remote files\n", envID)
	fmt.Fprintf(&out, "  - `\"$PI_EXECUTABLE\" env cp <srcEnv>:<srcPath> <dstEnv>:<dstPath>` — copy files or directories across environments (use `local:...` for the Core host)\n")
	fmt.Fprintf(&out, "  - `\"$PI_EXECUTABLE\" env --help` (and `\"$PI_EXECUTABLE\" env <subcommand> --help`) — view full options before invoking unfamiliar subcommands.")
	return out.String()
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func (s *Service) loadExternalAppendSystemPrompt(ctx context.Context, envID, remoteCWD, processCWD string) (string, error) {
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		return resource.LoadAppendSystemPrompt(ctx, processCWD, s.paths.AgentDir)
	}
	trustStore, trustErr := resource.NewTrustStore(s.paths.AgentDir)
	if trustErr != nil {
		trustStore = nil
	}
	if driver, err := s.acquireEnvDriver(ctx, normID); err == nil && driver != nil {
		extra, loadErr := resource.LoadAppendSystemPromptForEnv(ctx, driver, normID, remoteCWD, s.paths.AgentDir, trustStore)
		if loadErr == nil {
			return extra, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	} else if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// Remote environment is temporarily unreachable: degrade gracefully by
	// reading only Core-global AgentDir/APPEND_SYSTEM.md (never the empty
	// Core scratch directory).
	fallbackDriver := offlineAppendSystemDriver{
		id:    normID,
		style: s.envPathStyleNoIO(normID, remoteCWD),
	}
	extra, err := resource.LoadAppendSystemPromptForEnv(ctx, fallbackDriver, normID, remoteCWD, s.paths.AgentDir, trustStore)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", nil
	}
	return extra, nil
}

type offlineAppendSystemDriver struct {
	id    string
	style env.PathStyle
}

func (d offlineAppendSystemDriver) ID() string               { return d.id }
func (d offlineAppendSystemDriver) Kind() env.DriverKind     { return env.DriverWorker }
func (d offlineAppendSystemDriver) PathStyle() env.PathStyle { return d.style }
func (d offlineAppendSystemDriver) SnapshotInfo() env.Info {
	return env.Info{ID: d.id, Driver: env.DriverWorker, PathStyle: d.style, Status: env.StatusOffline}
}
func (d offlineAppendSystemDriver) Exec(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error) {
	return env.ExitStatus{}, env.ErrOffline
}
func (d offlineAppendSystemDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, env.ErrOffline
}
func (d offlineAppendSystemDriver) FileIO() env.FileIO { return nil }
func (d offlineAppendSystemDriver) Ping(context.Context) (env.Info, error) {
	return d.SnapshotInfo(), env.ErrOffline
}
func (d offlineAppendSystemDriver) Close() error { return nil }
