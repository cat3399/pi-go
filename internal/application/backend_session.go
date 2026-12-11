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
}

type externalSession struct {
	service   *Service
	id        string
	gate      sync.Mutex
	mu        sync.Mutex
	view      *externalView
	queue     []queuedExternalPrompt
	done      chan struct{}
	operation uint64
	closed    bool
}

type externalView struct {
	binding               backendBinding
	history               *backendHistory
	client                *acp.Connection
	control               io.Closer
	promptFile            string
	appendApplied         bool
	hello                 acp.Hello
	capabilities          acp.Capabilities
	config                acp.Config
	commands              []SlashCommandInfo
	usage                 *agent.ContextUsage
	cost                  *SessionCost
	measurement           *turnMeasurement
	version               uint64
	stopReason, errorText string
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
		return SessionInfo{ID: a.session.id}
	}
	info := a.session.view.binding.Info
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

func (s *Service) newExternalSession(ctx context.Context, o NewSessionOptions, cwd string, handoff *resolvedHandoff) (State, error) {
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
	now := time.Now()
	info := SessionInfo{Backend: o.Backend, ID: "acp-" + rand.Text(), CWD: cwd, Created: now, Modified: now}
	if handoff != nil {
		info.ParentSessionID = handoff.SourceSessionID
	}
	b := backendBinding{Info: info, Model: model, Level: level, Handoff: handoff}
	m, err := s.openExternal(ctx, b)
	if err != nil {
		return State{}, err
	}
	x := m.external
	x.mu.Lock()
	err = x.saveLocked()
	x.mu.Unlock()
	if err == nil {
		err = s.activateProject(cwd)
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
	x := &externalSession{service: s, id: b.Info.ID}
	if err := x.load(ctx, b); err != nil {
		return nil, err
	}
	m := &managedSession{external: x, id: x.id, cwd: b.Info.CWD}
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
	history, err := newBackendHistory(b)
	if err != nil {
		return err
	}
	history.receipts, err = x.receipts()
	if err != nil {
		return err
	}
	history.local = a.LocalSession(program, b.Info.CWD, b.RemoteID)
	v := &externalView{binding: b, history: history}
	docs, err := app.ProductionDocumentation(ctx, x.service.production, x.service.paths)
	if err != nil && x.service.production.DocsDir != "" {
		_ = history.manager.Close()
		return err
	}
	appendExtra, err := resource.LoadAppendSystemPrompt(ctx, b.Info.CWD, x.service.paths.AgentDir)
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
		Handoff:            b.Handoff.promptData(),
	})
	env := []string{
		"PI_BACKEND=" + a.ID,
		"PI_SESSION_ID=" + b.Info.ID,
		"PI_SESSION_AGENT_DIR=" + x.service.paths.AgentDir,
	}
	if executable != "" {
		env = append(env, "PI_EXECUTABLE="+executable)
	}
	if docs.DocsPath != "" {
		env = append(env, "PI_DOCS_DIR="+docs.DocsPath)
	}
	for key, value := range controlEnv {
		env = append(env, key+"="+value)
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
		env = append(env, merged)
	}
	c, h, err := acp.ConnectWithOptions(ctx, program, b.Info.CWD, acp.ConnectOptions{
		ClientVersion: product.Version,
		Env:           env,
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
	params := map[string]any{"cwd": b.Info.CWD, "mcpServers": []any{}}
	v.appendApplied = a.ApplySystemPrompt(h, params, appendPrompt) || promptFile != ""
	method := "session/new"
	if b.RemoteID != "" {
		method = "session/load"
		params["sessionId"] = b.RemoteID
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
		history.local = a.LocalSession(program, b.Info.CWD, cfg.SessionID)
	}
	v.config = cfg
	err = history.finish(llm.Usage{})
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
	if n := len(history.receipts); n > 0 {
		last := history.receipts[n-1]
		if v.usage == nil && last.Model == v.config.Option("model").Current() {
			v.usage = last.Context
		}
		if v.cost == nil {
			v.cost = last.SessionCost
		}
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
	switch u.SessionUpdate {
	case "config_option_update":
		old := v.config.Option("model").Current()
		v.config.ConfigOptions = u.ConfigOptions
		if old != "" && v.config.Option("model").Current() != old {
			v.usage = nil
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
	case "usage_update":
		if cost := reportedCost(u.Cost); cost != nil {
			v.cost = cost
		}
		if u.Size > 0 {
			percent := float64(u.Used) / float64(u.Size) * 100
			v.usage = &agent.ContextUsage{Tokens: &u.Used, ContextWindow: u.Size, Percent: &percent}
		}
	default:
		if err := v.history.update(u, x.view != v); err != nil {
			return err
		}
	}
	if x.view == v {
		x.changedLocked()
	}
	return nil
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
	followUp := make([]string, 0, len(x.queue))
	for _, item := range x.queue {
		followUp = append(followUp, item.message)
	}
	state := State{SessionID: x.id, CWD: b.Info.CWD, Backend: backend, Phase: agent.PhaseIdle,
		ThinkingLevel: provider.ThinkingLevel(thought.Current()), MessageCount: v.history.manager.Summary().MessageCount,
		PendingMessageCount: len(followUp), QueuedMessages: agent.QueueState{FollowUp: followUp}, ContextUsage: v.usage}
	if b.Info.Name != "" {
		state.SessionName = &b.Info.Name
	}
	if x.done != nil {
		state.Phase = agent.PhaseProvider
		state.IsStreaming = true
		state.IsPromptRunning = true
	}
	return state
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
	return LiveSnapshot{Revision: x.service.CurrentRevision(), SessionID: x.id, PromptRunning: state.IsPromptRunning, Backend: &state, State: agent.SessionReadSnapshot{Agent: read, History: history}}, true, nil
}

func (x *externalSession) busy() (bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.done != nil, nil
}

// CLI and GUI can reopen the same binding. Rebuild on a revision change and
// take a short-lived cross-process writer lock for the duration of each turn.
func (x *externalSession) refresh(ctx context.Context, write bool) error {
	if x.closed {
		return ErrClosed
	}
	x.mu.Lock()
	running := x.done != nil
	rev := x.view.binding.Revision
	alive := x.view.client.Alive()
	x.mu.Unlock()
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

func (x *externalSession) Dispatch(ctx context.Context, command Command) (CommandResult, error) {
	if _, ok := command.(GetSessionStatsCommand); ok {
		return x.stats(ctx)
	}
	x.gate.Lock()
	defer x.gate.Unlock()
	if x.closed || x.service.ctx.Err() != nil {
		return nil, ErrClosed
	}
	switch c := command.(type) {
	case AbortCommand:
		x.mu.Lock()
		done, client, id := x.done, x.view.client, x.view.binding.RemoteID
		x.mu.Unlock()
		if done != nil {
			if err := client.Cancel(id); err != nil {
				return nil, err
			}
			go func() {
				select {
				case <-done:
				case <-time.After(15 * time.Second):
					x.mu.Lock()
					defer x.mu.Unlock()
					if x.done == done {
						client.Kill()
					}
				}
			}()
		}
		return AbortResult{}, nil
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
	case PromptCommand:
		x.mu.Lock()
		if x.done != nil {
			defer x.mu.Unlock()
			switch c.StreamingBehavior {
			case agent.StreamingFollowUp:
			case agent.StreamingSteer:
				return nil, errors.New("外部 Agent 暂不支持运行中直接插入，请改为稍后发送或先停止任务")
			default:
				return nil, errors.New("请等待当前任务结束或先停止任务")
			}
			if strings.TrimSpace(c.Message) == "" && len(c.Images) == 0 {
				return nil, errors.New("消息内容不能为空")
			}
			for _, image := range c.Images {
				if !x.view.capabilities.Image || image.Source() != llm.ImageSourceData {
					return nil, errors.New("Agent 不支持这种图片")
				}
			}
			x.operation++
			opID := x.operation
			x.queue = append(x.queue, queuedExternalPrompt{operationID: opID, message: c.Message, images: append([]llm.ImageBlock(nil), c.Images...)})
			x.changedLocked()
			return PromptStartedResult{OperationID: opID}, nil
		}
		x.mu.Unlock()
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

func (x *externalSession) prompt(cmd PromptCommand, unlock func()) (CommandResult, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.operation++
	opID := x.operation
	ch, firstErr, err := x.dispatchPromptLocked(cmd.Message, cmd.Images)
	if err != nil {
		return nil, err
	}
	x.done = make(chan struct{})
	x.changedLocked()
	x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
	go x.settle(ch, unlock, firstErr)
	return PromptStartedResult{OperationID: opID}, nil
}

func (x *externalSession) dispatchPromptLocked(message string, images []llm.ImageBlock) (<-chan acp.Response, error, error) {
	v := x.view
	if strings.TrimSpace(message) == "" && len(images) == 0 {
		return nil, nil, errors.New("消息内容不能为空")
	}
	if v.binding.Handoff != nil && !v.appendApplied && v.history.counts.UserMessages == 0 {
		ref := resource.FormatHandoffReference(v.binding.Handoff.SourceSessionID, v.binding.Handoff.SourceBackend, v.binding.Handoff.CutoffEntryID, v.binding.Handoff.Note)
		message = "<pi_handoff>\n" + ref + "\n</pi_handoff>\n\n" + message
	}
	blocks, err := promptContent(message, images)
	if err != nil {
		return nil, nil, err
	}
	started := time.Now()
	input, err := llm.NewUserContentMessage(blocks, started)
	if err != nil {
		return nil, nil, err
	}
	body := []any{map[string]string{"type": "text", "text": message}}
	for _, image := range images {
		if !v.capabilities.Image || image.Source() != llm.ImageSourceData {
			return nil, nil, errors.New("Agent 不支持这种图片")
		}
		body = append(body, map[string]any{"type": "image", "mimeType": image.MediaType(), "data": image.Data()})
	}
	// Mark a write boundary before dispatch so another process can detect an
	// interrupted writer even if this host exits before receiving the response.
	if err = x.saveLocked(); err != nil {
		return nil, nil, err
	}
	ch, err := v.client.Request("session/prompt", map[string]any{"sessionId": v.binding.RemoteID, "prompt": body})
	if err != nil {
		return nil, nil, err
	}
	v.cost = nil
	v.history.lastText = ""
	v.errorText = ""
	v.stopReason = ""
	if v.binding.Model != "" {
		v.history.provenance.Model = v.binding.Model
	}
	v.history.receipt = backendReceipt{Started: started, InputHash: inputHash(blocks), Model: v.history.provenance.Model}
	firstErr := v.history.append(input, nil)
	if firstErr == nil {
		firstErr = x.saveLocked()
	}
	return ch, firstErr, nil
}

func (x *externalSession) settle(ch <-chan acp.Response, unlock func(), firstError error) {
	for {
		r := <-ch
		x.mu.Lock()
		v := x.view
		var result struct {
			StopReason string
			Usage      struct {
				InputTokens, OutputTokens           *uint64
				CachedReadTokens, CachedWriteTokens uint64
				ThoughtTokens                       *uint64
			}
		}
		err := r.Err
		if err == nil {
			err = json.Unmarshal(r.Result, &result)
		}
		if err == nil && result.StopReason == "" {
			err = errors.New("missing ACP stopReason")
		}
		v.stopReason = result.StopReason
		x.service.observeLogin(v.binding.Info.Backend, err)
		if err == nil && v.stopReason == "end_turn" {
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
		if err == nil && usageErr == nil {
			receipt := v.history.receipt
			receipt.Ended = time.Now()
			receipt.StopReason = v.stopReason
			receipt.Usage = spec
			receipt.UsageReported = &reported
			receipt.Context = v.usage
			receipt.SessionCost = v.cost
			v.measurement = nil
			v.history.receipt = receipt
			v.history.receipts = append(v.history.receipts, receipt)
			err = saveBackendJSON(x.service.bindingPath(x.id)+".receipts", v.history.receipts)
		}
		err = errors.Join(firstError, err, usageErr, v.history.finish(usage), x.saveLocked())
		event := OperationEvent{OperationID: x.operation, Command: CommandPrompt, Status: OperationCompleted, StopReason: v.stopReason}
		if err != nil {
			event.Status = OperationFailed
			event.Error = err.Error()
			v.errorText = event.Error
		}
		if !x.closed && err == nil && v.stopReason != "cancelled" && len(x.queue) > 0 && x.service.ctx.Err() == nil && v.client.Alive() {
			next := x.queue[0]
			x.queue = x.queue[1:]
			x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
			x.service.events.publish(Event{SessionID: x.id, Value: event})
			x.operation = next.operationID
			nextCh, nextFirstErr, dispatchErr := x.dispatchPromptLocked(next.message, next.images)
			if dispatchErr == nil {
				x.changedLocked()
				x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
				x.mu.Unlock()
				ch, firstError = nextCh, nextFirstErr
				continue
			}
			v.errorText = dispatchErr.Error()
			event = OperationEvent{OperationID: next.operationID, Command: CommandPrompt, Status: OperationFailed, Error: dispatchErr.Error()}
		}
		x.queue = nil
		unlock()
		close(x.done)
		x.done = nil
		x.changedLocked()
		x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
		x.service.events.publish(Event{SessionID: x.id, Value: event})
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
	if x.closed {
		return nil
	}
	x.closed = true
	x.mu.Lock()
	done, v := x.done, x.view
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
	deleteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, h, err := acp.Connect(deleteCtx, program, b.Info.CWD, nil)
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
	if x.closed || s.ctx.Err() != nil {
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
		return nil, errors.New("当前外部 Agent 不支持直接分支，请使用交接派生")
	}
	leafID := ""
	if snap.LeafID != nil {
		leafID = *snap.LeafID
	}
	if leafID == "" || position != agent.ForkAt || command.EntryID != leafID {
		x.gate.Unlock()
		return nil, errors.New("当前外部 Agent 仅支持从对话末尾直接分支，历史消息请使用交接派生")
	}
	forkCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	var cfg acp.Config
	err := v.client.Call(forkCtx, "session/fork", map[string]any{
		"sessionId":  binding.RemoteID,
		"cwd":        binding.Info.CWD,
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
			ID:              newID,
			CWD:             binding.Info.CWD,
			Created:         now,
			Modified:        now,
			ParentSessionID: source.id,
		},
		RemoteID: cfg.SessionID,
		Model:    binding.Model,
		Level:    binding.Level,
		Handoff:  binding.Handoff,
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
