package application

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/filelock"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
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
type externalSession struct {
	service   *Service
	id        string
	gate      sync.Mutex
	mu        sync.Mutex
	view      *externalView
	done      chan struct{}
	operation uint64
	closed    bool
}

type externalView struct {
	binding               backendBinding
	history               *backendHistory
	client                *acp.Connection
	hello                 acp.Hello
	config                acp.Config
	commands              []SlashCommandInfo
	usage                 *agent.ContextUsage
	cost                  *SessionCost
	measurement           *turnMeasurement
	version               uint64
	stopReason, errorText string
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
}

func (s *Service) newExternalSession(ctx context.Context, o NewSessionOptions, cwd string) (State, error) {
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
	b := backendBinding{Info: SessionInfo{Backend: o.Backend, ID: "acp-" + rand.Text(), CWD: cwd, Created: now, Modified: now}, Model: model, Level: level}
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
	c, h, err := acp.Connect(ctx, program, b.Info.CWD, func(id string, u acp.Update) error { return x.update(v, id, u) })
	if err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			c.Close()
			_ = history.manager.Close()
		}
	}()
	if !h.AgentCapabilities.LoadSession {
		return errors.New("外部 Agent 不支持加载历史，请检查 CLI 版本")
	}
	v.client, v.hello = c, h
	params := map[string]any{"cwd": b.Info.CWD, "mcpServers": []any{}}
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
	backend := &BackendState{StatsRevision: b.Revision, ID: b.Info.Backend, Model: selected.Current(), StopReason: v.stopReason, Image: v.hello.AgentCapabilities.PromptCapabilities.Image}
	for _, choice := range selected.Choices() {
		m := BackendModel{ID: choice.Value, Name: acp.ModelName(backend.ID, choice.Name)}
		if m.ID == backend.Model {
			for _, l := range thought.Choices() {
				m.Levels = append(m.Levels, l.Value)
			}
		}
		backend.Models = append(backend.Models, m)
	}
	state := State{SessionID: x.id, CWD: b.Info.CWD, Backend: backend, Phase: agent.PhaseIdle,
		ThinkingLevel: provider.ThinkingLevel(thought.Current()), MessageCount: v.history.manager.Summary().MessageCount, ContextUsage: v.usage}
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
	case SetModelCommand:
		state, _ := x.State()
		if c.Provider != state.Backend.ID {
			return nil, errors.New("对话后端已固定，请选择当前 Agent 提供的模型")
		}
	case PromptCommand, SetBackendEffort, SetThinkingLevelCommand, SetSessionNameCommand:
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
	v := x.view
	if strings.TrimSpace(cmd.Message) == "" && len(cmd.Images) == 0 {
		return nil, errors.New("消息内容不能为空")
	}
	blocks, err := promptContent(cmd.Message, cmd.Images)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	input, err := llm.NewUserContentMessage(blocks, started)
	if err != nil {
		return nil, err
	}
	body := []any{map[string]string{"type": "text", "text": cmd.Message}}
	for _, image := range cmd.Images {
		if !v.hello.AgentCapabilities.PromptCapabilities.Image || image.Source() != llm.ImageSourceData {
			return nil, errors.New("Agent 不支持这种图片")
		}
		body = append(body, map[string]any{"type": "image", "mimeType": image.MediaType(), "data": image.Data()})
	}
	// Mark a write boundary before dispatch so another process can detect an
	// interrupted writer even if this host exits before receiving the response.
	if err = x.saveLocked(); err != nil {
		return nil, err
	}
	ch, err := v.client.Request("session/prompt", map[string]any{"sessionId": v.binding.RemoteID, "prompt": body})
	if err != nil {
		return nil, err
	}
	v.cost = nil
	v.history.lastText = ""
	v.errorText = ""
	v.stopReason = ""
	if v.binding.Model != "" {
		v.history.provenance.Model = v.binding.Model
	}
	v.history.receipt = backendReceipt{Started: started, InputHash: inputHash(blocks), Model: v.history.provenance.Model}
	x.operation++
	x.done = make(chan struct{})
	err = v.history.append(input, nil)
	if err == nil {
		err = x.saveLocked()
	}
	x.changedLocked()
	x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
	go x.settle(ch, unlock, err)
	return PromptStartedResult{OperationID: x.operation}, nil
}

func (x *externalSession) settle(ch <-chan acp.Response, unlock func(), firstError error) {
	r := <-ch
	x.mu.Lock()
	defer x.mu.Unlock()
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
	unlock()
	close(x.done)
	x.done = nil
	x.changedLocked()
	x.service.events.publish(Event{SessionID: x.id, Value: SessionCatalogEvent{Change: SessionUpdated}})
	x.service.events.publish(Event{SessionID: x.id, Value: event})
}

func (x *externalSession) Dispose(ctx context.Context) error {
	x.gate.Lock()
	defer x.gate.Unlock()
	if x.closed {
		return nil
	}
	x.closed = true
	x.mu.Lock()
	done, v := x.done, x.view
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
	if v.hello.AgentCapabilities.SessionCapabilities.Close != nil && v.client.Alive() {
		closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = v.client.Call(closeCtx, "session/close", map[string]string{"sessionId": id}, nil)
		cancel()
	}
	v.client.Close()
	return v.history.manager.Close()
}
