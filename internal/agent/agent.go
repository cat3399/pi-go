package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"time"

	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
)

type activeRun struct {
	id               uint64
	ctx              context.Context
	cancel           context.CancelCauseFunc
	done             chan struct{}
	turn             uint32
	phase            Phase
	pendingToolCalls []string
	toolProgress     map[string]ReadToolProgress
	// messagePrecommitted is set only while the stateful MessageEnd hook is
	// running. The original Agent has already appended the finalized message
	// when AgentSession's message_end listener executes; this marker lets the Go
	// wrapper expose that same state without appending it a second time when the
	// resulting MessageEndEvent is reduced.
	messagePrecommitted bool
	queueDelivery       []queuedDelivery
}

type queuedDelivery struct {
	message  agentmsg.Message
	steering bool
}

type agentRunMode uint8

const (
	agentRunPrompt agentRunMode = iota + 1
	agentRunContinuation
)

type agentListener func(context.Context, Observation) error

type observerEntry struct {
	id       uint64
	listener agentListener
}

type controlObserverEntry struct {
	id       uint64
	observer ControlObserver
}

func validateAgentMessageBatch(messages []agentmsg.Message, label string) error {
	for _, message := range messages {
		if isNilInterface(message) {
			return fmt.Errorf("%w: nil %s message", ErrInvalidRun, label)
		}
		if isAssistantPartialMessage(message) {
			return fmt.Errorf("%w: partial %s message", ErrInvalidRun, label)
		}
	}
	return nil
}

// Agent is the long-lived, in-memory stateful wrapper around AgentLoop. It
// owns mutable AgentState, queues, listeners and one active run. Persistence,
// retry, compaction and session policy belong to AgentSession or another host.
type Agent struct {
	mu      sync.Mutex
	clockMu sync.Mutex

	config runtimeConfig
	active *activeRun
	nextID uint64

	model         provider.Model
	hasModel      bool
	thinkingLevel provider.ThinkingLevel
	systemPrompt  string
	tool          ToolExecutor
	tools         []provider.ToolDefinition
	messages      []agentmsg.Message
	isStreaming   bool
	streaming     agentmsg.Message
	errorMessage  string
	read          agentReadState

	observers        []observerEntry
	controlObservers []controlObserverEntry
	nextObserverID   uint64

	steeringQueue []agentmsg.Message
	followUpQueue []agentmsg.Message
	steeringMode  QueueMode
	followUpMode  QueueMode
}

func New(config Config) (*Agent, error) {
	validated, err := validateConfig(config)
	if err != nil {
		return nil, err
	}
	if err := validateAgentMessageBatch(config.InitialMessages, "initial"); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	// Match createMutableAgentState: isolate the array while retaining each
	// immutable AgentMessage element as supplied.
	messages := append([]agentmsg.Message(nil), config.InitialMessages...)
	if len(validated.tools) == 0 && !isNilInterface(validated.tool) {
		definition, err := provider.NewToolDefinition(validated.toolName, validated.toolName, false, []byte(`{"type":"object"}`))
		if err != nil {
			return nil, fmt.Errorf("%w: default tool definition: %w", ErrInvalidConfig, err)
		}
		validated.tools = []provider.ToolDefinition{definition}
	}
	return &Agent{
		config: validated.policy, model: validated.model, hasModel: validated.hasModel, thinkingLevel: validated.thinkingLevel,
		systemPrompt: validated.systemPrompt, tool: validated.tool,
		tools:    append([]provider.ToolDefinition(nil), validated.tools...),
		messages: messages, steeringMode: validated.policy.steeringMode, followUpMode: validated.policy.followUpMode,
	}, nil
}

// Subscribe accepts both the legacy fire-and-forget Observer and an
// error-returning listener. Error-returning listeners model an awaited JS
// listener: the first error stops the remaining listeners for that event.
func (a *Agent) Subscribe(observer any) func() {
	if a == nil || observer == nil {
		return func() {}
	}
	var listener agentListener
	switch value := observer.(type) {
	case Observer:
		listener = func(ctx context.Context, observed Observation) error { value(ctx, observed.Event); return nil }
	case func(context.Context, AgentEvent):
		listener = func(ctx context.Context, observed Observation) error { value(ctx, observed.Event); return nil }
	case func(context.Context, AgentEvent) error:
		listener = func(ctx context.Context, observed Observation) error { return value(ctx, observed.Event) }
	default:
		return func() {}
	}
	return a.subscribeObserved(listener)
}

func (a *Agent) subscribeObserved(listener agentListener) func() {
	if a == nil || listener == nil {
		return func() {}
	}
	a.mu.Lock()
	a.nextObserverID++
	id := a.nextObserverID
	a.observers = append(a.observers, observerEntry{id: id, listener: listener})
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			for index := range a.observers {
				if a.observers[index].id == id {
					copy(a.observers[index:], a.observers[index+1:])
					a.observers[len(a.observers)-1] = observerEntry{}
					a.observers = a.observers[:len(a.observers)-1]
					break
				}
			}
			a.mu.Unlock()
		})
	}
}

// SubscribeControl remains as a compatibility boundary for AgentSession
// control events. Stateful Agent itself emits only the canonical AgentEvent
// lifecycle; retry and compaction live above it.
func (a *Agent) SubscribeControl(observer ControlObserver) func() {
	if a == nil || observer == nil {
		return func() {}
	}
	a.mu.Lock()
	a.nextObserverID++
	id := a.nextObserverID
	a.controlObservers = append(a.controlObservers, controlObserverEntry{id: id, observer: observer})
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			for index := range a.controlObservers {
				if a.controlObservers[index].id == id {
					copy(a.controlObservers[index:], a.controlObservers[index+1:])
					a.controlObservers[len(a.controlObservers)-1] = controlObserverEntry{}
					a.controlObservers = a.controlObservers[:len(a.controlObservers)-1]
					break
				}
			}
			a.mu.Unlock()
		})
	}
}

func (a *Agent) State() State {
	if a == nil {
		return State{phase: PhaseIdle}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateLocked()
}

// runtimeSnapshot returns the complete Agent-owned turn selection under one
// lock. AgentSession uses it only to add product-level stream/auth overrides;
// it does not retain a second copy of model, thinking, prompt, tools, or the
// executor.
func (a *Agent) runtimeSnapshot() (State, ToolExecutor) {
	if a == nil {
		return State{phase: PhaseIdle}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateLocked(), a.tool
}

func (a *Agent) stateLocked() State {
	state := State{
		phase: a.phaseLocked(), model: a.model, hasModel: a.hasModel, thinkingLevel: a.thinkingLevel,
		systemPrompt: a.systemPrompt, tools: append([]provider.ToolDefinition(nil), a.tools...),
		messages: append([]agentmsg.Message(nil), a.messages...), isStreaming: a.isStreaming,
		streamingMessage: agentmsg.CloneOne(a.streaming), errorMessage: a.errorMessage,
	}
	if a.active != nil {
		state.runID = a.active.id
		state.turn = a.active.turn
		state.pendingToolCalls = append([]string(nil), a.active.pendingToolCalls...)
	}
	return state
}

func (a *Agent) phaseLocked() Phase {
	if a.active == nil {
		return PhaseIdle
	}
	return a.active.phase
}

func (a *Agent) SetSystemPrompt(prompt string) error {
	if a == nil {
		return fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	a.mu.Lock()
	a.systemPrompt = prompt
	a.touchReadLocked(true, false)
	a.mu.Unlock()
	return nil
}

func (a *Agent) SetModel(model provider.Model) error {
	if a == nil {
		return fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	if _, err := provider.NewRequest(model, "", nil); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	a.mu.Lock()
	a.model = model
	a.hasModel = true
	a.touchReadLocked(true, false)
	a.mu.Unlock()
	return nil
}

// SetModelAndThinking publishes the coupled turn-selection snapshot under one
// lock after validating both values. AgentSession uses this after its durable
// control records have committed.
func (a *Agent) SetModelAndThinking(model provider.Model, level provider.ThinkingLevel) error {
	if a == nil {
		return fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	if _, err := provider.NewRequest(model, "", nil); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if !level.Valid() {
		return fmt.Errorf("%w: invalid thinking level %q", ErrInvalidConfig, level)
	}
	a.mu.Lock()
	a.model = model
	a.hasModel = true
	a.thinkingLevel = level
	a.touchReadLocked(true, false)
	a.mu.Unlock()
	return nil
}

func (a *Agent) SetThinkingLevel(level provider.ThinkingLevel) error {
	if a == nil || !level.Valid() {
		return fmt.Errorf("%w: invalid thinking level %q", ErrInvalidConfig, level)
	}
	a.mu.Lock()
	a.thinkingLevel = level
	a.touchReadLocked(true, false)
	a.mu.Unlock()
	return nil
}

func (a *Agent) SetTools(executor ToolExecutor, tools []provider.ToolDefinition) error {
	if a == nil {
		return fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	if len(tools) != 0 && isNilInterface(executor) {
		return fmt.Errorf("%w: advertised tools require an executor", ErrInvalidConfig)
	}
	a.mu.Lock()
	a.tool = executor
	a.tools = append([]provider.ToolDefinition(nil), tools...)
	a.touchReadLocked(true, false)
	a.mu.Unlock()
	return nil
}

func (a *Agent) notifyConfigurationChange() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.touchReadLocked(true, false)
	a.mu.Unlock()
}

// setPromptAndTools publishes the coupled prompt/tool turn snapshot under one
// lock. AgentSession validates and renders both values before calling it, so a
// provider turn can never observe a new tool set with the previous prompt (or
// the reverse).
func (a *Agent) setPromptAndTools(prompt string, executor ToolExecutor, tools []provider.ToolDefinition) error {
	if a == nil {
		return fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	if len(tools) != 0 && isNilInterface(executor) {
		return fmt.Errorf("%w: advertised tools require an executor", ErrInvalidConfig)
	}
	a.mu.Lock()
	a.systemPrompt = prompt
	a.tool = executor
	a.tools = append([]provider.ToolDefinition(nil), tools...)
	a.touchReadLocked(true, false)
	a.mu.Unlock()
	return nil
}

func (a *Agent) SetMessages(messages []agentmsg.Message) error {
	if a == nil {
		return fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	for _, message := range messages {
		if isNilInterface(message) {
			return fmt.Errorf("%w: nil state message", ErrInvalidRun)
		}
		if isAssistantPartialMessage(message) {
			return fmt.Errorf("%w: partial state message", ErrInvalidRun)
		}
	}
	a.mu.Lock()
	a.messages = append([]agentmsg.Message(nil), messages...)
	a.read.pending = nil
	a.touchReadLocked(false, false)
	a.mu.Unlock()
	return nil
}

// appendSettledMessage publishes a finalized non-streaming message directly
// into Agent state. AgentSession uses this for extension custom messages that
// participate in context without triggering a turn, matching pi.sendMessage's
// idle path. The session lifecycle reservation guarantees no low run is active.
func (a *Agent) appendSettledMessage(message agentmsg.Message) (Observation, error) {
	if a == nil || isNilInterface(message) {
		return Observation{}, fmt.Errorf("%w: invalid settled message", ErrInvalidRun)
	}
	if isAssistantPartialMessage(message) {
		return Observation{}, fmt.Errorf("%w: partial settled message", ErrInvalidRun)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active != nil {
		return Observation{}, ErrBusy
	}
	a.messages = append(a.messages, agentmsg.CloneOne(message))
	a.touchReadLocked(false, false)
	return Observation{Version: a.readVersionLocked(), MessageID: a.newReadMessageLocked()}, nil
}

// Reset mirrors the original mutable wrapper: it neither aborts nor rejects
// an active run and leaves model/system/thinking/tools/options unchanged.
func (a *Agent) Reset() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.messages = nil
	a.read.pending = nil
	a.read.messageID = ""
	a.touchReadLocked(false, true)
	a.isStreaming = false
	a.streaming = nil
	a.errorMessage = ""
	a.steeringQueue = nil
	a.followUpQueue = nil
	if a.active != nil {
		a.active.pendingToolCalls = nil
		a.active.toolProgress = nil
	}
	a.mu.Unlock()
}

func (a *Agent) SetSteeringMode(mode QueueMode) error { return a.setQueueMode(mode, true) }
func (a *Agent) SetFollowUpMode(mode QueueMode) error { return a.setQueueMode(mode, false) }
func (a *Agent) setQueueModes(steering, followUp QueueMode) error {
	if a == nil || !validQueueMode(steering) || !validQueueMode(followUp) {
		return fmt.Errorf("%w: invalid queue mode", ErrInvalidConfig)
	}
	a.mu.Lock()
	a.steeringMode = steering
	a.followUpMode = followUp
	a.touchReadLocked(true, true)
	a.mu.Unlock()
	return nil
}
func (a *Agent) SteeringMode() QueueMode {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.steeringMode
}
func (a *Agent) FollowUpMode() QueueMode {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.followUpMode
}
func (a *Agent) setQueueMode(mode QueueMode, steering bool) error {
	if a == nil || !validQueueMode(mode) {
		return fmt.Errorf("%w: invalid queue mode", ErrInvalidConfig)
	}
	a.mu.Lock()
	if steering {
		a.steeringMode = mode
	} else {
		a.followUpMode = mode
	}
	a.touchReadLocked(true, true)
	a.mu.Unlock()
	return nil
}

func (a *Agent) Abort(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	active := a.active
	if active != nil {
		active.cancel(ErrAgentAborted)
	}
	a.mu.Unlock()
	return nil
}

// Signal returns the active run's cancellation context. The returned context
// remains observable after Abort even though Abort itself is non-blocking.
func (a *Agent) Signal() (context.Context, bool) {
	if a == nil {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active == nil {
		return nil, false
	}
	return a.active.ctx, true
}

func (a *Agent) WaitForIdle(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	active := a.active
	a.mu.Unlock()
	if active == nil {
		return nil
	}
	select {
	case <-active.done:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (a *Agent) Run(ctx context.Context, prompt string) (Result, error) {
	active, err := a.beginRun(ctx)
	if err != nil {
		return Result{}, err
	}
	return a.runTextPrompt(active, prompt)
}

func (a *Agent) runTextPrompt(active *activeRun, prompt string) (result Result, err error) {
	timestamp, err := a.now()
	if err != nil {
		a.finishRun(active)
		return Result{}, fmt.Errorf("%w: %w", ErrInvalidRun, err)
	}
	text, err := llm.NewTextBlock(prompt)
	if err != nil {
		a.finishRun(active)
		return Result{}, fmt.Errorf("%w: prompt: %w", ErrInvalidRun, err)
	}
	message, err := llm.NewUserContentMessage([]llm.UserContentBlock{text}, timestamp)
	if err != nil {
		a.finishRun(active)
		return Result{}, fmt.Errorf("%w: prompt: %w", ErrInvalidRun, err)
	}
	wrapped, err := agentmsg.NewLLM(message)
	if err != nil {
		a.finishRun(active)
		return Result{}, err
	}
	return a.runLifecycle(active, []agentmsg.Message{wrapped}, false, agentRunPrompt)
}

func (a *Agent) RunContent(ctx context.Context, content []llm.UserContentBlock) (Result, error) {
	active, err := a.beginRun(ctx)
	if err != nil {
		return Result{}, err
	}
	timestamp, err := a.now()
	if err != nil {
		a.finishRun(active)
		return Result{}, fmt.Errorf("%w: %w", ErrInvalidRun, err)
	}
	message, err := llm.NewUserContentMessage(content, timestamp)
	if err != nil {
		a.finishRun(active)
		return Result{}, fmt.Errorf("%w: prompt content: %w", ErrInvalidRun, err)
	}
	wrapped, err := agentmsg.NewLLM(message)
	if err != nil {
		a.finishRun(active)
		return Result{}, err
	}
	return a.runLifecycle(active, []agentmsg.Message{wrapped}, false, agentRunPrompt)
}

func (a *Agent) RunAgentMessages(ctx context.Context, messages []agentmsg.Message) (Result, error) {
	active, err := a.beginRun(ctx)
	if err != nil {
		return Result{}, err
	}
	if err := validateAgentMessageBatch(messages, "prompt"); err != nil {
		a.finishRun(active)
		return Result{}, err
	}
	initial := agentmsg.Clone(messages)
	return a.runLifecycle(active, initial, false, agentRunPrompt)
}

func (a *Agent) Continue(ctx context.Context) (Result, error) {
	return a.continueRun(ctx, false)
}

// continueQueued starts the next queued input after a settled session attempt.
// In particular, cancelling a retry must not replay the failed prompt before
// delivering a follow-up merely because its failed assistant was removed.
func (a *Agent) continueQueued(ctx context.Context) (Result, error) {
	return a.continueRun(ctx, true)
}

func (a *Agent) continueRun(ctx context.Context, queuedOnly bool) (Result, error) {
	if a == nil {
		return Result{}, fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	if ctx == nil {
		return Result{}, fmt.Errorf("%w: invalid continuation context", ErrInvalidRun)
	}
	a.mu.Lock()
	if !a.hasModel {
		a.mu.Unlock()
		return Result{}, ErrNoModelSelected
	}
	if a.active != nil {
		a.mu.Unlock()
		return Result{}, ErrBusy
	}
	if len(a.messages) == 0 {
		a.mu.Unlock()
		return Result{}, fmt.Errorf("%w: empty transcript", ErrCannotContinue)
	}
	lastRole := a.messages[len(a.messages)-1].Role()
	var prompts []agentmsg.Message
	queuedSteering := false
	skipInitialSteering := false
	mode := agentRunContinuation
	if lastRole == agentmsg.RoleAssistant || queuedOnly {
		mode = agentRunPrompt
		prompts = a.drainQueueLocked(true)
		if len(prompts) != 0 {
			queuedSteering = true
			skipInitialSteering = true
		} else {
			prompts = a.drainQueueLocked(false)
		}
		if len(prompts) == 0 {
			a.mu.Unlock()
			return Result{}, fmt.Errorf("%w: assistant tail", ErrCannotContinue)
		}
	}
	active, err := a.beginRunLocked(ctx)
	if err == nil && len(prompts) != 0 {
		a.stageQueueDeliveryLocked(active, prompts, queuedSteering)
	}
	a.mu.Unlock()
	if err != nil {
		return Result{}, err
	}
	return a.runLifecycle(active, prompts, skipInitialSteering, mode)
}

func (a *Agent) beginRun(ctx context.Context) (*activeRun, error) {
	if a == nil || ctx == nil {
		return nil, fmt.Errorf("%w: invalid run", ErrInvalidRun)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.beginRunLocked(ctx)
}

func (a *Agent) beginRunLocked(ctx context.Context) (*activeRun, error) {
	if !a.hasModel {
		return nil, ErrNoModelSelected
	}
	if a.active != nil {
		return nil, ErrBusy
	}
	if a.nextID == math.MaxUint64 {
		return nil, ErrRunIDExhausted
	}
	a.nextID++
	runCtx, cancel := context.WithCancelCause(ctx)
	active := &activeRun{id: a.nextID, ctx: runCtx, cancel: cancel, done: make(chan struct{}), turn: 1, phase: PhaseProvider}
	a.active = active
	a.isStreaming = true
	a.streaming = nil
	a.errorMessage = ""
	a.read.messageID = ""
	a.touchReadLocked(false, false)
	return active, nil
}

func (a *Agent) runLifecycle(active *activeRun, prompts []agentmsg.Message, skipInitialSteering bool, mode agentRunMode) (result Result, runErr error) {
	defer a.finishRun(active)
	result.runID = active.id
	low, err := a.executeLowLoop(active, prompts, skipInitialSteering, mode)
	result = resultFromLoop(active.id, low)
	if err == nil {
		return result, nil
	}
	failure, failureErr := a.handleRunFailure(active, err)
	if failureErr != nil {
		return result, failureErr
	}
	result.terminal = failure
	return result, nil
}

func (a *Agent) executeLowLoop(active *activeRun, prompts []agentmsg.Message, skipInitialSteering bool, mode agentRunMode) (result AgentLoopResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("agent loop panicked: %s", safeValueText(recovered))
		}
	}()
	loop, contextSnapshot, err := a.newLoop(active, skipInitialSteering)
	if err != nil {
		return AgentLoopResult{}, err
	}
	if mode == agentRunContinuation {
		return loop.Continue(active.ctx, contextSnapshot)
	}
	return loop.Run(active.ctx, append([]agentmsg.Message(nil), prompts...), contextSnapshot)
}

func resultFromLoop(runID uint64, low AgentLoopResult) Result {
	return Result{runID: runID, terminal: low.Terminal, providerTurns: low.ProviderTurns, toolExecutions: low.ToolExecutions}
}

func (a *Agent) newLoop(active *activeRun, skipInitialSteering bool) (*AgentLoop, AgentLoopContext, error) {
	a.mu.Lock()
	model := a.model
	thinking := a.thinkingLevel
	systemPrompt := a.systemPrompt
	executor := a.tool
	definitions := append([]provider.ToolDefinition(nil), a.tools...)
	messages := append([]agentmsg.Message(nil), a.messages...)
	stream := provider.CloneStreamOptions(a.config.stream)
	a.mu.Unlock()

	tools, err := adaptAgentLoopTools(definitions, executor)
	if err != nil {
		return nil, AgentLoopContext{}, err
	}
	contextSnapshot := AgentLoopContext{SystemPrompt: systemPrompt, Messages: messages, Tools: tools}
	config := AgentLoopConfig{
		RunID: active.id, Provider: a.config.provider, Model: model, ThinkingLevel: thinking,
		Stream:        stream,
		ToolExecution: a.config.toolExecution, BeforeToolCall: bridgeAgentLoopBeforeHook(a.config.beforeToolCall),
		AfterToolCall: bridgeAgentLoopAfterHook(a.config.afterToolCall), Now: a.config.now,
		ConvertToLLM: a.agentLoopConvertToLLM(), TransformContext: a.agentLoopTransformContext(), GetAPIKey: a.config.getAPIKey,
		ShouldStopAfterTurn: a.config.shouldStopAfterTurn,
		Emit:                func(ctx context.Context, event AgentEvent) error { return a.processEvent(active, ctx, event) },
	}
	if a.config.messageEnd != nil {
		config.ProcessMessage = func(ctx context.Context, message agentmsg.Message) (agentmsg.Message, error) {
			return a.processFinalMessage(active, ctx, message)
		}
	}
	var pendingNextTurnOverride *AgentLoopTurnUpdate
	if a.config.prepareNextTurn != nil {
		config.PrepareNextTurn = func(ctx context.Context, input AgentLoopTurnContext) (*AgentLoopTurnUpdate, error) {
			fullInput := cloneAgentLoopTurnContext(input.Message, input.ToolResults, input.Context, input.NewMessages)
			full, err := a.config.prepareNextTurn(ctx, fullInput)
			if err != nil {
				return nil, err
			}
			owned := cloneAgentLoopTurnUpdate(full)
			if a.config.prepareTurn != nil {
				// The public after-turn update is applied immediately by AgentLoop
				// so ShouldStopAfterTurn observes it. Retain an owned copy only to
				// reapply its explicitly selected fields after the legacy dynamic
				// provider snapshot is refreshed for an actual following request.
				pendingNextTurnOverride = cloneAgentLoopTurnUpdate(owned)
			}
			return owned, nil
		}
	}
	if a.config.prepareTurn != nil {
		config.prepareProviderTurn = func(ctx context.Context, input agentLoopProviderTurnContext) (*AgentLoopTurnUpdate, error) {
			snapshot, err := a.config.prepareTurn(ctx, TurnContext{
				RunID: active.id, Turn: input.Turn, Messages: agentmsg.Clone(input.Context.Messages),
			})
			if err != nil {
				return nil, err
			}
			adapted, err := adaptAgentLoopTools(snapshot.Tools, snapshot.Tool)
			if err != nil {
				return nil, err
			}
			next := cloneAgentLoopContext(input.Context)
			next.SystemPrompt = snapshot.SystemPrompt
			next.Tools = adapted
			if snapshot.Messages != nil {
				next.Messages = agentmsg.Clone(snapshot.Messages)
			}
			model := snapshot.Model
			thinking := snapshot.ThinkingLevel
			stream := provider.CloneStreamOptions(snapshot.Stream)
			update := &AgentLoopTurnUpdate{
				Context: &next, Model: &model, ThinkingLevel: &thinking, Stream: &stream,
			}
			if override := pendingNextTurnOverride; override != nil {
				if override.Context != nil {
					// AgentLoop applied the replacement before draining queues, so
					// next already contains its messages and subsequently delivered
					// users, or their replacement from request preparation. Reapply
					// only configuration so a committed compaction stays in effect.
					context := cloneAgentLoopContext(next)
					context.SystemPrompt = override.Context.SystemPrompt
					context.Tools = append([]AgentLoopTool(nil), override.Context.Tools...)
					update.Context = &context
				}
				if override.Model != nil {
					value := *override.Model
					update.Model = &value
				}
				if override.ThinkingLevel != nil {
					value := *override.ThinkingLevel
					update.ThinkingLevel = &value
				}
				if override.Stream != nil {
					value := provider.CloneStreamOptions(*override.Stream)
					update.Stream = &value
				}
			}
			pendingNextTurnOverride = nil
			return update, nil
		}
	}
	firstSteeringPoll := true
	config.GetSteeringMessages = func(ctx context.Context) ([]agentmsg.Message, error) {
		if context.Cause(ctx) != nil {
			return nil, nil
		}
		a.mu.Lock()
		if skipInitialSteering && firstSteeringPoll {
			firstSteeringPoll = false
			a.mu.Unlock()
			return nil, nil
		}
		firstSteeringPoll = false
		drained := a.drainQueueLocked(true)
		if len(drained) != 0 {
			a.stageQueueDeliveryLocked(active, drained, true)
		}
		a.mu.Unlock()
		return drained, nil
	}
	config.GetFollowUpMessages = func(ctx context.Context) ([]agentmsg.Message, error) {
		if context.Cause(ctx) != nil {
			return nil, nil
		}
		a.mu.Lock()
		drained := a.drainQueueLocked(false)
		if len(drained) != 0 {
			a.stageQueueDeliveryLocked(active, drained, false)
		}
		a.mu.Unlock()
		return drained, nil
	}
	loop, err := NewAgentLoop(config)
	return loop, contextSnapshot, err
}

func adaptAgentLoopTools(definitions []provider.ToolDefinition, executor ToolExecutor) ([]AgentLoopTool, error) {
	if len(definitions) == 0 {
		return nil, nil
	}
	if isNilInterface(executor) {
		return nil, fmt.Errorf("%w: advertised tools require an executor", ErrInvalidConfig)
	}
	tools := make([]AgentLoopTool, 0, len(definitions))
	for _, definition := range definitions {
		var prepare func(any) (any, error)
		if preparer, ok := executor.(NamedToolArgumentPreparer); ok {
			name := definition.Name()
			prepare = func(arguments any) (any, error) {
				return preparer.PrepareArguments(name, arguments)
			}
		}
		tool, err := NewAgentLoopToolAdapter(definition, executor, prepare)
		if err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

func (a *Agent) agentLoopConvertToLLM() AgentLoopConvertToLLM {
	return func(ctx context.Context, messages []agentmsg.Message) ([]llm.ConversationMessage, error) {
		if a.config.transformAgentContext != nil {
			transformed, err := a.config.transformAgentContext(ctx, append([]agentmsg.Message(nil), messages...))
			if err != nil {
				return nil, err
			}
			if transformed != nil {
				messages = append([]agentmsg.Message(nil), (*transformed)...)
			}
		}
		if a.config.convertToLLM != nil {
			return a.config.convertToLLM(ctx, agentmsg.Clone(messages))
		}
		return agentmsg.ConvertToLLM(messages)
	}
}

func (a *Agent) agentLoopTransformContext() AgentLoopTransformContext {
	if a.config.transformContext == nil {
		return nil
	}
	return func(ctx context.Context, messages []agentmsg.Message) ([]agentmsg.Message, error) {
		converted, err := agentmsg.ConvertToLLM(messages)
		if err != nil {
			return nil, err
		}
		transformed, err := a.config.transformContext(ctx, converted)
		if err != nil {
			return nil, err
		}
		result := make([]agentmsg.Message, 0, len(transformed))
		for _, message := range transformed {
			wrapped, err := agentmsg.NewLLM(message)
			if err != nil {
				return nil, err
			}
			result = append(result, wrapped)
		}
		return result, nil
	}
}

func bridgeAgentLoopBeforeHook(hook BeforeToolCallHook) AgentLoopBeforeToolCallHook {
	if hook == nil {
		return nil
	}
	return func(ctx context.Context, input AgentLoopBeforeToolCallContext) (AgentLoopBeforeToolCallResult, error) {
		arguments, err := jsonMarshal(input.Arguments)
		if err != nil {
			return AgentLoopBeforeToolCallResult{}, err
		}
		conversation, err := agentmsg.ConvertToLLM(input.Context.Messages)
		if err != nil {
			return AgentLoopBeforeToolCallResult{}, err
		}
		result, err := hook(ctx, BeforeToolCallContext{Assistant: input.Assistant, ToolCall: input.ToolCall, Arguments: arguments, Context: conversation})
		converted := AgentLoopBeforeToolCallResult{Block: result.Block, Reason: result.Reason}
		if result.Arguments != nil {
			var value any
			if decodeErr := json.Unmarshal(*result.Arguments, &value); decodeErr != nil {
				return AgentLoopBeforeToolCallResult{}, decodeErr
			}
			converted.Arguments = &value
		}
		return converted, err
	}
}

func bridgeAgentLoopAfterHook(hook AfterToolCallHook) AgentLoopAfterToolCallHook {
	if hook == nil {
		return nil
	}
	return func(ctx context.Context, input AgentLoopAfterToolCallContext) (AgentLoopAfterToolCallResult, error) {
		arguments, err := jsonMarshal(input.Arguments)
		if err != nil {
			return AgentLoopAfterToolCallResult{}, err
		}
		conversation, err := agentmsg.ConvertToLLM(input.Context.Messages)
		if err != nil {
			return AgentLoopAfterToolCallResult{}, err
		}
		result, err := hook(ctx, AfterToolCallContext{Assistant: input.Assistant, ToolCall: input.ToolCall, Arguments: arguments, Context: conversation, Result: input.Result, IsError: input.IsError})
		if err != nil {
			return AgentLoopAfterToolCallResult{}, err
		}
		return AgentLoopAfterToolCallResult{Content: result.Content, Details: result.Details, IsError: result.IsError, Usage: result.Usage, Terminate: result.Terminate}, nil
	}
}

func jsonMarshal(value any) ([]byte, error) {
	return json.Marshal(value)
}

func (a *Agent) processEvent(active *activeRun, ctx context.Context, event AgentEvent) error {
	if event == nil {
		return nil
	}
	a.mu.Lock()
	if a.active != active {
		a.mu.Unlock()
		return fmt.Errorf("%w: event for inactive run", ErrInvariant)
	}
	a.reduceEventLocked(event)
	a.touchReadLocked(false, false)
	observed := Observation{Version: a.readVersionLocked()}
	switch event.(type) {
	case MessageStartEvent, MessageUpdateEvent, MessageEndEvent:
		observed.MessageID = a.read.messageID
	}
	var queueUpdate *QueueUpdateEvent
	if started, ok := event.(MessageStartEvent); ok && len(active.queueDelivery) != 0 &&
		reflect.DeepEqual(active.queueDelivery[0].message, started.Message) {
		active.queueDelivery = active.queueDelivery[1:]
		a.touchReadLocked(false, true)
		observed.Version = a.readVersionLocked()
		steering, followUp := a.richQueueMessagesLocked()
		value := QueueUpdateEvent{
			RunID: active.id, Turn: active.turn,
			SteeringMessages: agentmsg.Clone(steering), FollowUpMessages: agentmsg.Clone(followUp),
		}
		queueUpdate = &value
	}
	listeners := make([]agentListener, 0, len(a.observers))
	for _, entry := range a.observers {
		if entry.listener != nil {
			listeners = append(listeners, entry.listener)
		}
	}
	a.mu.Unlock()
	if queueUpdate != nil {
		a.notifyControl(ctx, *queueUpdate)
	}
	for _, listener := range listeners {
		observed.Event = cloneAgentEvent(event)
		if err := callAgentListener(listener, ctx, observed); err != nil {
			return err
		}
	}
	return nil
}

func callAgentListener(listener agentListener, ctx context.Context, event Observation) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("agent listener panicked: %s", safeValueText(recovered))
		}
	}()
	return listener(ctx, event)
}

func (a *Agent) notifyControl(ctx context.Context, event AgentControlEvent) {
	a.mu.Lock()
	observers := make([]ControlObserver, 0, len(a.controlObservers))
	for _, entry := range a.controlObservers {
		if entry.observer != nil {
			observers = append(observers, entry.observer)
		}
	}
	a.mu.Unlock()
	for _, observer := range observers {
		observer(ctx, cloneAgentControlEvent(event))
	}
}

func (a *Agent) reduceEventLocked(event AgentEvent) {
	active := a.active
	switch value := event.(type) {
	case TurnStartEvent:
		active.turn, active.phase = value.Turn, PhaseProvider
	case MessageStartEvent:
		a.read.messageID = a.newReadMessageLocked()
		a.streaming = agentmsg.CloneOne(value.Message)
	case MessageUpdateEvent:
		a.ensureReadMessageLocked()
		a.streaming = agentmsg.CloneOne(value.Message)
	case MessageEndEvent:
		a.streaming = nil
		if active.messagePrecommitted {
			active.messagePrecommitted = false
			if len(a.messages) == 0 {
				// processFinalMessage and event reduction are one serialized
				// lifecycle. Losing the staged element means caller code mutated
				// Agent state reentrantly from the hook; retain a safe state while
				// the invariant error is surfaced by processFinalMessage.
				a.messages = append(a.messages, agentmsg.CloneOne(value.Message))
				a.appendPendingReadMessageLocked()
			} else {
				a.messages[len(a.messages)-1] = agentmsg.CloneOne(value.Message)
			}
		} else {
			a.messages = append(a.messages, agentmsg.CloneOne(value.Message))
			a.appendPendingReadMessageLocked()
		}
	case ToolExecutionStartEvent:
		active.phase = PhaseTool
		active.pendingToolCalls = append(active.pendingToolCalls, value.ToolCallID)
		if active.toolProgress == nil {
			active.toolProgress = make(map[string]ReadToolProgress)
		}
		active.toolProgress[value.ToolCallID] = ReadToolProgress{ToolCallID: value.ToolCallID, ToolName: value.ToolName, Arguments: append(json.RawMessage(nil), value.Arguments...)}
	case ToolExecutionUpdateEvent:
		if progress, exists := active.toolProgress[value.ToolCallID]; exists {
			update := cloneToolUpdate(value.PartialResult)
			progress.Update = &update
			active.toolProgress[value.ToolCallID] = progress
		}
	case ToolExecutionEndEvent:
		delete(active.toolProgress, value.ToolCallID)
		for index, id := range active.pendingToolCalls {
			if id == value.ToolCallID {
				active.pendingToolCalls = append(active.pendingToolCalls[:index], active.pendingToolCalls[index+1:]...)
				break
			}
		}
	case TurnEndEvent:
		active.phase = PhaseProvider
		if wrapped, ok := value.Message.(agentmsg.LLM); ok {
			if failure, ok := wrapped.Conversation().(llm.AssistantFailureMessage); ok {
				a.errorMessage = failure.ErrorMessage()
			}
		}
	case AgentEndEvent:
		a.streaming = nil
		active.phase = PhaseSettling
	}
}

// processFinalMessage recreates the mutable-object ordering used by the
// TypeScript Agent/AgentSession boundary while retaining copy-safe Go values:
// message_start has already been reduced, the raw finalized message is visible
// in Agent state while the message_end hook runs, then a same-role replacement
// atomically becomes the retained/event/context value.
func (a *Agent) processFinalMessage(active *activeRun, ctx context.Context, message agentmsg.Message) (agentmsg.Message, error) {
	if a == nil || active == nil || isNilInterface(message) {
		return nil, fmt.Errorf("%w: invalid finalized message", ErrInvariant)
	}
	raw := agentmsg.CloneOne(message)
	a.mu.Lock()
	if a.active != active || active.messagePrecommitted {
		a.mu.Unlock()
		return nil, fmt.Errorf("%w: finalized message outside serialized active run", ErrInvariant)
	}
	a.streaming = nil
	a.messages = append(a.messages, raw)
	a.appendPendingReadMessageLocked()
	messageID := a.read.messageID
	a.touchReadLocked(false, false)
	index := len(a.messages) - 1
	active.messagePrecommitted = true
	a.mu.Unlock()

	rollback := func() {
		a.mu.Lock()
		if a.active == active && active.messagePrecommitted {
			active.messagePrecommitted = false
			if len(a.messages) == index+1 {
				a.messages = a.messages[:index]
				a.forgetPendingReadMessageLocked(messageID)
			}
			a.touchReadLocked(false, false)
		}
		a.mu.Unlock()
	}

	replacement, err := a.config.messageEnd(ctx, agentmsg.CloneOne(raw))
	if err != nil {
		rollback()
		return nil, err
	}
	if replacement == nil {
		replacement = raw
	}
	if isNilInterface(replacement) || replacement.Role() != raw.Role() || isAssistantPartialMessage(replacement) {
		rollback()
		return nil, fmt.Errorf("%w: processed message changed role or finality", ErrInvariant)
	}
	processed := agentmsg.CloneOne(replacement)
	a.mu.Lock()
	if a.active != active || !active.messagePrecommitted || len(a.messages) != index+1 {
		if a.active == active {
			active.messagePrecommitted = false
		}
		a.mu.Unlock()
		return nil, fmt.Errorf("%w: Agent state changed during message_end hook", ErrInvariant)
	}
	a.messages[index] = agentmsg.CloneOne(processed)
	a.touchReadLocked(false, false)
	a.mu.Unlock()
	return processed, nil
}

func (a *Agent) handleRunFailure(active *activeRun, cause error) (llm.AssistantTerminal, error) {
	a.mu.Lock()
	model := a.model
	turn := active.turn
	aborted := context.Cause(active.ctx) != nil
	a.mu.Unlock()
	if activeCause := context.Cause(active.ctx); activeCause != nil && !errors.Is(cause, activeCause) {
		cause = errors.Join(cause, activeCause)
	}
	reason := llm.FinishError
	if aborted {
		reason = llm.FinishAborted
	}
	failure, err := llm.NewFailure(safeErrorText(cause), cause)
	if err != nil {
		return nil, err
	}
	text, err := llm.NewTextBlock("")
	if err != nil {
		return nil, err
	}
	failureTerminal, err := llm.NewAssistantFailureMessageWithBlocksAndMetadata(
		[]llm.AssistantBlock{text}, reason, failure, llm.Usage{}, a.mustNow(),
		llm.AssistantProvenance{Provider: model.Provider(), API: model.API(), Model: model.ID()}, nil, nil,
	)
	if err != nil {
		return nil, err
	}
	var terminal llm.AssistantTerminal = failureTerminal
	wrappedLLM, err := agentmsg.NewLLM(terminal)
	if err != nil {
		return nil, err
	}
	var wrapped agentmsg.Message = wrappedLLM
	if err := a.processEvent(active, active.ctx, MessageStartEvent{RunID: active.id, Turn: turn, Message: wrapped}); err != nil {
		return nil, err
	}
	if a.config.messageEnd != nil {
		replacement, hookErr := a.processFinalMessage(active, active.ctx, wrapped)
		if hookErr != nil {
			return nil, hookErr
		}
		wrapped = replacement
		standard, ok := replacement.(agentmsg.LLM)
		if !ok {
			return nil, fmt.Errorf("%w: processed synthetic failure is %T", ErrInvariant, replacement)
		}
		replacedTerminal, ok := standard.Conversation().(llm.AssistantTerminal)
		if !ok {
			return nil, fmt.Errorf("%w: processed synthetic failure is not terminal", ErrInvariant)
		}
		terminal = replacedTerminal
	}
	for _, event := range []AgentEvent{
		MessageEndEvent{RunID: active.id, Turn: turn, Message: wrapped, Model: model},
		TurnEndEvent{RunID: active.id, Turn: turn, Message: wrapped},
		AgentEndEvent{RunID: active.id, Turn: turn, Messages: []agentmsg.Message{wrapped}, Terminal: terminal},
	} {
		if err := a.processEvent(active, active.ctx, event); err != nil {
			return nil, err
		}
	}
	return terminal, nil
}

func (a *Agent) finishRun(active *activeRun) {
	a.mu.Lock()
	if a.active == active {
		a.isStreaming = false
		a.streaming = nil
		a.read.messageID = ""
		active.pendingToolCalls = nil
		a.active = nil
		a.touchReadLocked(false, false)
		close(active.done)
	}
	a.mu.Unlock()
}

func (a *Agent) Steer(prompt string) error    { return a.enqueueText(prompt, true) }
func (a *Agent) FollowUp(prompt string) error { return a.enqueueText(prompt, false) }
func (a *Agent) SteerContent(content []llm.UserContentBlock) error {
	return a.enqueueContent(content, true)
}
func (a *Agent) FollowUpContent(content []llm.UserContentBlock) error {
	return a.enqueueContent(content, false)
}
func (a *Agent) SteerAgentMessage(message agentmsg.Message) error {
	return a.enqueueAgentMessage(message, true)
}
func (a *Agent) FollowUpAgentMessage(message agentmsg.Message) error {
	return a.enqueueAgentMessage(message, false)
}

func (a *Agent) enqueueText(prompt string, steering bool) error {
	timestamp, err := a.now()
	if err != nil {
		return err
	}
	text, err := llm.NewTextBlock(prompt)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidQueueMessage, err)
	}
	message, err := llm.NewUserContentMessage([]llm.UserContentBlock{text}, timestamp)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidQueueMessage, err)
	}
	wrapped, err := agentmsg.NewLLM(message)
	if err != nil {
		return err
	}
	return a.enqueueAgentMessage(wrapped, steering)
}

func (a *Agent) enqueueContent(content []llm.UserContentBlock, steering bool) error {
	timestamp, err := a.now()
	if err != nil {
		return err
	}
	message, err := llm.NewUserContentMessage(content, timestamp)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidQueueMessage, err)
	}
	wrapped, err := agentmsg.NewLLM(message)
	if err != nil {
		return err
	}
	return a.enqueueAgentMessage(wrapped, steering)
}

func (a *Agent) enqueueAgentMessage(message agentmsg.Message, steering bool) error {
	if a == nil || isNilInterface(message) {
		return fmt.Errorf("%w: invalid queued message", ErrInvalidQueueMessage)
	}
	if isAssistantPartialMessage(message) {
		return fmt.Errorf("%w: partial queued message", ErrInvalidQueueMessage)
	}
	a.mu.Lock()
	if steering {
		a.steeringQueue = append(a.steeringQueue, message)
	} else {
		a.followUpQueue = append(a.followUpQueue, message)
	}
	a.touchReadLocked(false, true)
	a.mu.Unlock()
	return nil
}

func (a *Agent) enqueueMessage(message llm.ConversationMessage, steering bool) error {
	wrapped, err := agentmsg.NewLLM(message)
	if err != nil {
		return err
	}
	return a.enqueueAgentMessage(wrapped, steering)
}

func (a *Agent) drainQueueLocked(steering bool) []agentmsg.Message {
	queue, mode := &a.followUpQueue, a.followUpMode
	if steering {
		queue, mode = &a.steeringQueue, a.steeringMode
	}
	if len(*queue) == 0 {
		return nil
	}
	count := 1
	if mode == QueueAll {
		count = len(*queue)
	}
	result := append([]agentmsg.Message(nil), (*queue)[:count]...)
	copy(*queue, (*queue)[count:])
	*queue = (*queue)[:len(*queue)-count]
	a.touchReadLocked(false, true)
	return result
}

func (a *Agent) stageQueueDeliveryLocked(active *activeRun, messages []agentmsg.Message, steering bool) {
	if active == nil {
		return
	}
	a.touchReadLocked(false, true)
	for _, message := range messages {
		active.queueDelivery = append(active.queueDelivery, queuedDelivery{
			message: agentmsg.CloneOne(message), steering: steering,
		})
	}
}

func (a *Agent) richQueueMessagesLocked() (steering, followUp []agentmsg.Message) {
	if a.active != nil {
		for _, delivery := range a.active.queueDelivery {
			if delivery.steering {
				steering = append(steering, delivery.message)
			} else {
				followUp = append(followUp, delivery.message)
			}
		}
	}
	steering = append(steering, a.steeringQueue...)
	followUp = append(followUp, a.followUpQueue...)
	return steering, followUp
}

func (a *Agent) RichQueues() (steering, followUp []llm.ConversationMessage) {
	if a == nil {
		return nil, nil
	}
	a.mu.Lock()
	steeringMessages, followMessages := a.richQueueMessagesLocked()
	steeringMessages = agentmsg.Clone(steeringMessages)
	followMessages = agentmsg.Clone(followMessages)
	a.mu.Unlock()
	steering, _ = agentmsg.ConvertToLLM(steeringMessages)
	followUp, _ = agentmsg.ConvertToLLM(followMessages)
	return
}

func (a *Agent) Queues() (steering, followUp []llm.UserTextMessage) {
	richSteering, richFollow := a.RichQueues()
	for _, message := range richSteering {
		if text, ok := queuedUserTextSnapshot(message); ok {
			steering = append(steering, text)
		}
	}
	for _, message := range richFollow {
		if text, ok := queuedUserTextSnapshot(message); ok {
			followUp = append(followUp, text)
		}
	}
	return
}

func queuedUserTextSnapshot(message llm.ConversationMessage) (llm.UserTextMessage, bool) {
	if text, ok := message.(llm.UserTextMessage); ok {
		return text, true
	}
	content, ok := message.(llm.UserContentMessage)
	if !ok || len(content.Content()) != 1 {
		return llm.UserTextMessage{}, false
	}
	block, ok := content.Content()[0].(llm.TextBlock)
	if !ok {
		return llm.UserTextMessage{}, false
	}
	text, err := llm.NewUserTextMessage(block.Text(), content.Timestamp())
	return text, err == nil
}

func (a *Agent) HasQueuedMessages() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.steeringQueue) != 0 || len(a.followUpQueue) != 0
}

func (a *Agent) ClearSteeringQueue() { a.clearQueue(true) }
func (a *Agent) ClearFollowUpQueue() { a.clearQueue(false) }
func (a *Agent) ClearAllQueues() {
	_, _ = a.clearAllQueues()
}

// clearAllQueues snapshots and clears both pending queues under one Agent
// lock. queueDelivery is included because those messages have been selected
// for a turn but have not reached message_start yet, so coding-agent still
// exposes them as pending and clearQueue must be able to recall them.
func (a *Agent) clearAllQueues() (steering, followUp []agentmsg.Message) {
	if a == nil {
		return nil, nil
	}
	a.mu.Lock()
	steering, followUp = a.richQueueMessagesLocked()
	steering, followUp = agentmsg.Clone(steering), agentmsg.Clone(followUp)
	a.steeringQueue, a.followUpQueue = nil, nil
	if a.active != nil {
		a.active.queueDelivery = nil
	}
	a.touchReadLocked(false, true)
	a.mu.Unlock()
	return steering, followUp
}

func (a *Agent) clearQueue(steering bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if steering {
		a.steeringQueue = nil
	} else {
		a.followUpQueue = nil
	}
	if a.active != nil && len(a.active.queueDelivery) != 0 {
		kept := a.active.queueDelivery[:0]
		for _, delivery := range a.active.queueDelivery {
			if delivery.steering != steering {
				kept = append(kept, delivery)
			}
		}
		a.active.queueDelivery = kept
	}
	a.touchReadLocked(false, true)
	a.mu.Unlock()
}

func (a *Agent) now() (value time.Time, err error) {
	if a == nil {
		return time.Time{}, fmt.Errorf("%w: nil agent", ErrInvalidRun)
	}
	a.clockMu.Lock()
	defer a.clockMu.Unlock()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: clock panicked: %s", ErrInvariant, safeValueText(recovered))
		}
	}()
	value = a.config.now().UTC().Truncate(time.Millisecond)
	if value.IsZero() {
		return time.Time{}, fmt.Errorf("%w: invalid clock value", ErrInvariant)
	}
	return value, nil
}

func (a *Agent) mustNow() time.Time {
	value, err := a.now()
	if err != nil {
		return time.Now().UTC().Truncate(time.Millisecond)
	}
	return value
}

func toolCalls(message llm.AssistantToolUseMessage) []llm.ToolCallBlock {
	calls := make([]llm.ToolCallBlock, 0, 1)
	for _, block := range message.Blocks() {
		if call, ok := block.(llm.ToolCallBlock); ok {
			calls = append(calls, call)
		}
	}
	return calls
}

func isNilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func isAssistantPartialMessage(message agentmsg.Message) bool {
	switch message.(type) {
	case agentmsg.AssistantPartial, *agentmsg.AssistantPartial:
		return true
	default:
		return false
	}
}

// discardQueuedAgentMessages recalls host control messages without disturbing
// user steering/follow-up messages owned by the same Agent queues.
func (a *Agent) discardQueuedAgentMessages(matches func(agentmsg.Message) bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := false
	filter := func(messages []agentmsg.Message) []agentmsg.Message {
		kept := messages[:0]
		for _, message := range messages {
			if matches(message) {
				changed = true
			} else {
				kept = append(kept, message)
			}
		}
		clear(messages[len(kept):])
		return kept
	}
	a.steeringQueue, a.followUpQueue = filter(a.steeringQueue), filter(a.followUpQueue)
	if a.active != nil {
		kept := a.active.queueDelivery[:0]
		for _, delivery := range a.active.queueDelivery {
			if matches(delivery.message) {
				changed = true
			} else {
				kept = append(kept, delivery)
			}
		}
		clear(a.active.queueDelivery[len(kept):])
		a.active.queueDelivery = kept
	}
	if changed {
		a.touchReadLocked(false, true)
	}
	return changed
}
