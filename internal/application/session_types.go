// Package application exposes the process-local command, query, snapshot, and
// event API above agentruntime.Runtime. Transport adapters encode this API but
// never own Agent or durable Session state.
package application

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
	"github.com/cat3399/pi-go/internal/session"
)

var (
	ErrClosed             = errors.New("application session is closed")
	ErrSessionUnavailable = errors.New("application session is unavailable")
	ErrSessionChanged     = errors.New("application session changed while taking a snapshot")
	ErrInvalidCommand     = errors.New("invalid application command")
)

type CommandType string

const (
	CommandPrompt               CommandType = "prompt"
	CommandEditAndResend        CommandType = "edit_and_resend"
	CommandAbort                CommandType = "abort"
	CommandGetState             CommandType = "get_state"
	CommandClearQueue           CommandType = "clear_queue"
	CommandReload               CommandType = "reload"
	CommandSteer                CommandType = "steer"
	CommandFollowUp             CommandType = "follow_up"
	CommandSetModel             CommandType = "set_model"
	CommandCycleModel           CommandType = "cycle_model"
	CommandGetAvailableModels   CommandType = "get_available_models"
	CommandFork                 CommandType = "fork"
	CommandNavigateTree         CommandType = "navigate_tree"
	CommandSetThinkingLevel     CommandType = "set_thinking_level"
	CommandCycleThinkingLevel   CommandType = "cycle_thinking_level"
	CommandGetThinkingLevels    CommandType = "get_available_thinking_levels"
	CommandSetSteeringMode      CommandType = "set_steering_mode"
	CommandSetFollowUpMode      CommandType = "set_follow_up_mode"
	CommandCompact              CommandType = "compact"
	CommandAbortCompaction      CommandType = "abort_compaction"
	CommandAbortBranchSummary   CommandType = "abort_branch_summary"
	CommandSetSessionName       CommandType = "set_session_name"
	CommandGetSessionStats      CommandType = "get_session_stats"
	CommandGetLastAssistantText CommandType = "get_last_assistant_text"
	CommandSetAutoCompaction    CommandType = "set_auto_compaction"
	CommandSetAutoRetry         CommandType = "set_auto_retry"
	CommandAbortRetry           CommandType = "abort_retry"
	CommandGetTools             CommandType = "get_tools"
	CommandSetTools             CommandType = "set_tools"
	CommandBash                 CommandType = "bash"
	CommandAbortBash            CommandType = "abort_bash"
	CommandGetCommands          CommandType = "get_commands"
	CommandSwitchEnvironment    CommandType = "switch_environment"
)

type Command interface {
	Type() CommandType
	applicationCommand()
}

type PromptCommand struct {
	Message           string
	Images            []llm.ImageBlock
	StreamingBehavior agent.StreamingBehavior
	Source            agent.InputSource
}
type EditAndResendCommand struct {
	EntryID string
	Message string
	Source  agent.InputSource
}
type AbortCommand struct{}
type GetStateCommand struct{}
type ClearQueueCommand struct{}
type ReloadCommand struct{}
type SteerCommand struct {
	Message string
	Images  []llm.ImageBlock
}
type FollowUpCommand struct {
	Message string
	Images  []llm.ImageBlock
}
type SetModelCommand struct{ Provider, ModelID string }
type CycleModelCommand struct{ Direction agent.ModelCycleDirection }
type GetAvailableModelsCommand struct{}
type ForkCommand struct {
	EntryID  string
	Position agent.ForkPosition
}
type NavigateTreeCommand struct {
	TargetID string
	Options  agent.NavigateTreeOptions
}
type SetThinkingLevelCommand struct{ Level provider.ThinkingLevel }
type CycleThinkingLevelCommand struct{}
type GetAvailableThinkingLevelsCommand struct{}
type SetSteeringModeCommand struct{ Mode agent.QueueMode }
type SetFollowUpModeCommand struct{ Mode agent.QueueMode }
type CompactCommand struct {
	CustomInstructions string
	Async              bool
}
type AbortCompactionCommand struct{}
type AbortBranchSummaryCommand struct{}
type SetSessionNameCommand struct{ Name string }
type GetSessionStatsCommand struct{}
type GetLastAssistantTextCommand struct{}
type SetAutoCompactionCommand struct{ Enabled bool }
type SetAutoRetryCommand struct{ Enabled bool }
type AbortRetryCommand struct{}
type GetToolsCommand struct{}
type SetToolsCommand struct{ ToolNames []string }
type BashCommand struct {
	Command            string
	ExcludeFromContext bool
	ExecutionID        *string
	Async              bool
}
type AbortBashCommand struct{}
type GetCommandsCommand struct{}
type SwitchEnvironmentCommand struct {
	EnvironmentID string
	CWD           string
}

func (PromptCommand) Type() CommandType             { return CommandPrompt }
func (EditAndResendCommand) Type() CommandType      { return CommandEditAndResend }
func (AbortCommand) Type() CommandType              { return CommandAbort }
func (GetStateCommand) Type() CommandType           { return CommandGetState }
func (ClearQueueCommand) Type() CommandType         { return CommandClearQueue }
func (ReloadCommand) Type() CommandType             { return CommandReload }
func (SteerCommand) Type() CommandType              { return CommandSteer }
func (FollowUpCommand) Type() CommandType           { return CommandFollowUp }
func (SetModelCommand) Type() CommandType           { return CommandSetModel }
func (CycleModelCommand) Type() CommandType         { return CommandCycleModel }
func (GetAvailableModelsCommand) Type() CommandType { return CommandGetAvailableModels }
func (ForkCommand) Type() CommandType               { return CommandFork }
func (NavigateTreeCommand) Type() CommandType       { return CommandNavigateTree }
func (SetThinkingLevelCommand) Type() CommandType   { return CommandSetThinkingLevel }
func (CycleThinkingLevelCommand) Type() CommandType { return CommandCycleThinkingLevel }
func (GetAvailableThinkingLevelsCommand) Type() CommandType {
	return CommandGetThinkingLevels
}
func (SetSteeringModeCommand) Type() CommandType      { return CommandSetSteeringMode }
func (SetFollowUpModeCommand) Type() CommandType      { return CommandSetFollowUpMode }
func (CompactCommand) Type() CommandType              { return CommandCompact }
func (AbortCompactionCommand) Type() CommandType      { return CommandAbortCompaction }
func (AbortBranchSummaryCommand) Type() CommandType   { return CommandAbortBranchSummary }
func (SetSessionNameCommand) Type() CommandType       { return CommandSetSessionName }
func (GetSessionStatsCommand) Type() CommandType      { return CommandGetSessionStats }
func (GetLastAssistantTextCommand) Type() CommandType { return CommandGetLastAssistantText }
func (SetAutoCompactionCommand) Type() CommandType    { return CommandSetAutoCompaction }
func (SetAutoRetryCommand) Type() CommandType         { return CommandSetAutoRetry }
func (AbortRetryCommand) Type() CommandType           { return CommandAbortRetry }
func (GetToolsCommand) Type() CommandType             { return CommandGetTools }
func (SetToolsCommand) Type() CommandType             { return CommandSetTools }
func (BashCommand) Type() CommandType                 { return CommandBash }
func (AbortBashCommand) Type() CommandType            { return CommandAbortBash }
func (GetCommandsCommand) Type() CommandType          { return CommandGetCommands }
func (SwitchEnvironmentCommand) Type() CommandType    { return CommandSwitchEnvironment }

func (PromptCommand) applicationCommand()                     {}
func (EditAndResendCommand) applicationCommand()              {}
func (AbortCommand) applicationCommand()                      {}
func (GetStateCommand) applicationCommand()                   {}
func (ClearQueueCommand) applicationCommand()                 {}
func (ReloadCommand) applicationCommand()                     {}
func (SteerCommand) applicationCommand()                      {}
func (FollowUpCommand) applicationCommand()                   {}
func (SetModelCommand) applicationCommand()                   {}
func (CycleModelCommand) applicationCommand()                 {}
func (GetAvailableModelsCommand) applicationCommand()         {}
func (ForkCommand) applicationCommand()                       {}
func (NavigateTreeCommand) applicationCommand()               {}
func (SetThinkingLevelCommand) applicationCommand()           {}
func (CycleThinkingLevelCommand) applicationCommand()         {}
func (GetAvailableThinkingLevelsCommand) applicationCommand() {}
func (SetSteeringModeCommand) applicationCommand()            {}
func (SetFollowUpModeCommand) applicationCommand()            {}
func (CompactCommand) applicationCommand()                    {}
func (AbortCompactionCommand) applicationCommand()            {}
func (AbortBranchSummaryCommand) applicationCommand()         {}
func (SetSessionNameCommand) applicationCommand()             {}
func (GetSessionStatsCommand) applicationCommand()            {}
func (GetLastAssistantTextCommand) applicationCommand()       {}
func (SetAutoCompactionCommand) applicationCommand()          {}
func (SetAutoRetryCommand) applicationCommand()               {}
func (AbortRetryCommand) applicationCommand()                 {}
func (GetToolsCommand) applicationCommand()                   {}
func (SetToolsCommand) applicationCommand()                   {}
func (BashCommand) applicationCommand()                       {}
func (AbortBashCommand) applicationCommand()                  {}
func (GetCommandsCommand) applicationCommand()                {}
func (SwitchEnvironmentCommand) applicationCommand()          {}

type CommandResult interface {
	CommandType() CommandType
	applicationCommandResult()
}

// PromptStartedResult is returned at pi's preflightResult(true) boundary. The
// Agent operation continues asynchronously and remains observable through the
// ordered ApplicationSession event stream and State.IsPromptRunning/IsStreaming.
type PromptStartedResult struct{ OperationID uint64 }
type EditAndResendStartedResult struct{ OperationID uint64 }
type AbortResult struct{}
type GetStateResult struct{ State State }
type ClearQueueResult struct{ Queue agent.QueueState }
type ReloadResult struct{}
type SteerResult struct{}
type FollowUpResult struct{}
type SetModelResult struct {
	Model   provider.Model
	Backend *ModelSelection
}
type CycleModelResult struct{ Result *agent.ModelCycleResult }
type GetAvailableModelsResult struct{ Models []provider.Model }
type ForkResult struct {
	Cancelled    bool
	SelectedText *string
	SessionID    *string
}
type NavigateTreeResult struct {
	EditorText   *string
	Cancelled    bool
	Aborted      bool
	SummaryEntry *session.Entry
}
type SetThinkingLevelResult struct{}
type CycleThinkingLevelResult struct{ Level *provider.ThinkingLevel }
type GetAvailableThinkingLevelsResult struct{ Levels []provider.ThinkingLevel }
type SetSteeringModeResult struct{}
type SetFollowUpModeResult struct{}
type CompactResult struct{ Result session.CompactResult }

type CompactStartedResult struct{ OperationID uint64 }
type AbortCompactionResult struct{}
type AbortBranchSummaryResult struct{}
type SetSessionNameResult struct{}

// Optional accounting for sessions with per-prompt receipts. Cost is a
// session snapshot in the reported unit. Nil indicates an unreported value.
type SessionCost struct {
	Amount   float64
	Currency string
}
type RequestTiming struct {
	Output          uint64
	Generation      time.Duration
	TokensPerSecond *float64
	Usage           *llm.Usage
}
type SessionAccounting struct {
	Requests               []RequestTiming
	Turns, Reported        int
	Cost                   *SessionCost
	Latest                 *agent.SessionTokenTotals
	GenerationTPS, TurnTPS *float64
}
type LatestRequestStats struct {
	Usage           *agent.SessionTokenTotals
	Generation      *time.Duration
	TokensPerSecond *float64
}
type GetSessionStatsResult struct {
	Accounting    *SessionAccounting
	LatestRequest *LatestRequestStats
	Stats         agent.SessionStats
	SessionName   *string
}
type GetLastAssistantTextResult struct{ Text *string }
type SetAutoCompactionResult struct{}
type SetAutoRetryResult struct{}
type AbortRetryResult struct{}
type ToolInfo struct {
	Name             string
	Description      string
	Parameters       json.RawMessage
	PromptGuidelines []string
	SourceInfo       agent.SystemPromptSourceInfo
	Active           bool
}
type GetToolsResult struct{ Tools []ToolInfo }
type SetToolsResult struct{}
type BashResult struct{ Result agent.BashResult }
type BashStartedResult struct{ OperationID uint64 }
type AbortBashResult struct{}
type CommandSource string

const (
	CommandSourceExtension CommandSource = "extension"
	CommandSourcePrompt    CommandSource = "prompt"
	CommandSourceSkill     CommandSource = "skill"
)

type SlashCommandInfo struct {
	Name         string
	Description  string
	ArgumentHint string
	Source       CommandSource
	SourceInfo   resource.Source
}
type GetCommandsResult struct{ Commands []SlashCommandInfo }
type SwitchEnvironmentResult struct {
	Result agent.EnvironmentChangeResult
}

func (PromptStartedResult) CommandType() CommandType { return CommandPrompt }
func (EditAndResendStartedResult) CommandType() CommandType {
	return CommandEditAndResend
}
func (AbortResult) CommandType() CommandType              { return CommandAbort }
func (GetStateResult) CommandType() CommandType           { return CommandGetState }
func (ClearQueueResult) CommandType() CommandType         { return CommandClearQueue }
func (ReloadResult) CommandType() CommandType             { return CommandReload }
func (SteerResult) CommandType() CommandType              { return CommandSteer }
func (FollowUpResult) CommandType() CommandType           { return CommandFollowUp }
func (SetModelResult) CommandType() CommandType           { return CommandSetModel }
func (CycleModelResult) CommandType() CommandType         { return CommandCycleModel }
func (GetAvailableModelsResult) CommandType() CommandType { return CommandGetAvailableModels }
func (ForkResult) CommandType() CommandType               { return CommandFork }
func (NavigateTreeResult) CommandType() CommandType       { return CommandNavigateTree }
func (SetThinkingLevelResult) CommandType() CommandType   { return CommandSetThinkingLevel }
func (CycleThinkingLevelResult) CommandType() CommandType { return CommandCycleThinkingLevel }
func (GetAvailableThinkingLevelsResult) CommandType() CommandType {
	return CommandGetThinkingLevels
}
func (SetSteeringModeResult) CommandType() CommandType      { return CommandSetSteeringMode }
func (SetFollowUpModeResult) CommandType() CommandType      { return CommandSetFollowUpMode }
func (CompactResult) CommandType() CommandType              { return CommandCompact }
func (CompactStartedResult) CommandType() CommandType       { return CommandCompact }
func (AbortCompactionResult) CommandType() CommandType      { return CommandAbortCompaction }
func (AbortBranchSummaryResult) CommandType() CommandType   { return CommandAbortBranchSummary }
func (SetSessionNameResult) CommandType() CommandType       { return CommandSetSessionName }
func (GetSessionStatsResult) CommandType() CommandType      { return CommandGetSessionStats }
func (GetLastAssistantTextResult) CommandType() CommandType { return CommandGetLastAssistantText }
func (SetAutoCompactionResult) CommandType() CommandType    { return CommandSetAutoCompaction }
func (SetAutoRetryResult) CommandType() CommandType         { return CommandSetAutoRetry }
func (AbortRetryResult) CommandType() CommandType           { return CommandAbortRetry }
func (GetToolsResult) CommandType() CommandType             { return CommandGetTools }
func (SetToolsResult) CommandType() CommandType             { return CommandSetTools }
func (BashResult) CommandType() CommandType                 { return CommandBash }
func (BashStartedResult) CommandType() CommandType          { return CommandBash }
func (AbortBashResult) CommandType() CommandType            { return CommandAbortBash }
func (GetCommandsResult) CommandType() CommandType          { return CommandGetCommands }
func (SwitchEnvironmentResult) CommandType() CommandType    { return CommandSwitchEnvironment }

func (PromptStartedResult) applicationCommandResult()              {}
func (EditAndResendStartedResult) applicationCommandResult()       {}
func (AbortResult) applicationCommandResult()                      {}
func (GetStateResult) applicationCommandResult()                   {}
func (ClearQueueResult) applicationCommandResult()                 {}
func (ReloadResult) applicationCommandResult()                     {}
func (SteerResult) applicationCommandResult()                      {}
func (FollowUpResult) applicationCommandResult()                   {}
func (SetModelResult) applicationCommandResult()                   {}
func (CycleModelResult) applicationCommandResult()                 {}
func (GetAvailableModelsResult) applicationCommandResult()         {}
func (ForkResult) applicationCommandResult()                       {}
func (NavigateTreeResult) applicationCommandResult()               {}
func (SetThinkingLevelResult) applicationCommandResult()           {}
func (CycleThinkingLevelResult) applicationCommandResult()         {}
func (GetAvailableThinkingLevelsResult) applicationCommandResult() {}
func (SetSteeringModeResult) applicationCommandResult()            {}
func (SetFollowUpModeResult) applicationCommandResult()            {}
func (CompactResult) applicationCommandResult()                    {}
func (CompactStartedResult) applicationCommandResult()             {}
func (AbortCompactionResult) applicationCommandResult()            {}
func (AbortBranchSummaryResult) applicationCommandResult()         {}
func (SetSessionNameResult) applicationCommandResult()             {}
func (GetSessionStatsResult) applicationCommandResult()            {}
func (GetLastAssistantTextResult) applicationCommandResult()       {}
func (SetAutoCompactionResult) applicationCommandResult()          {}
func (SetAutoRetryResult) applicationCommandResult()               {}
func (AbortRetryResult) applicationCommandResult()                 {}
func (GetToolsResult) applicationCommandResult()                   {}
func (SetToolsResult) applicationCommandResult()                   {}
func (BashResult) applicationCommandResult()                       {}
func (BashStartedResult) applicationCommandResult()                {}
func (AbortBashResult) applicationCommandResult()                  {}
func (GetCommandsResult) applicationCommandResult()                {}
func (SwitchEnvironmentResult) applicationCommandResult()          {}

// State is assembled from the current AgentSession owners on demand. It never
// advances by replaying events, so reconnecting transports observe the same
// authoritative product state as in-process callers.
type State struct {
	Backend                *BackendState
	SessionID              string
	SessionFile            *string
	SessionName            *string
	EnvironmentID          string
	CWD                    string
	ActiveEnvironmentID    string
	ActiveCWD              string
	ActiveEnvOfflineReason string `json:"activeEnvOfflineReason,omitempty"`
	ActiveEnvOffline       bool   `json:"activeEnvOffline,omitempty"`

	Model         provider.Model
	HasModel      bool
	ThinkingLevel provider.ThinkingLevel
	SystemPrompt  string
	Phase         agent.Phase

	IsStreaming     bool
	IsPromptRunning bool
	IsBashRunning   bool
	IsCompacting    bool
	RetryAttempt    uint32
	RetryWaiting    bool

	SteeringMode          agent.QueueMode
	FollowUpMode          agent.QueueMode
	AutoCompactionEnabled bool
	AutoRetryEnabled      bool

	MessageCount        int
	PendingMessageCount int
	QueuedMessages      agent.QueueState
	ContextUsage        *agent.ContextUsage
}

type EventType string

const (
	EventAgentSession          EventType = "agent_session"
	EventOperation             EventType = "operation"
	EventSessionCatalog        EventType = "session_catalog"
	EventProjectCatalog        EventType = "project_catalog"
	EventSessionResource       EventType = "session_resource"
	EventMessageReceipt        EventType = "message_receipt"
	EventLiveResource          EventType = "live_resource"
	EventSessionAvailability   EventType = "session_availability"
	EventConfigurationResource EventType = "configuration_resource"
	EventEnvironmentChanged    EventType = "environment_changed"
)

type OperationStatus string

const (
	OperationCompleted OperationStatus = "completed"
	OperationFailed    OperationStatus = "failed"
)

type EventValue interface {
	Type() EventType
	applicationEvent()
}

// AgentSessionEvent retains the complete concrete AgentSessionEvent union.
// Wire adapters are responsible only for encoding the contained event.
type AgentSessionEvent struct {
	Event     agent.SessionEvent
	Version   agent.ReadVersion
	MessageID string
	Activity  *agent.ActivityReadSnapshot
}

type LiveResourceEvent struct {
	SnapshotChanged bool
	Agent           *agent.ReadVersion
	Session         *agent.SessionReadVersion
	Activity        *agent.ActivityReadSnapshot
	Bash            *agent.BashReadSnapshot
}

type SessionAvailabilityEvent struct {
	Active  bool
	Version session.ReadVersion
}

type MessageReceiptEvent struct {
	Receipt agent.MessageReceipt
	Version agent.ReadVersion
}

// SessionResourceEvent forwards the owning manager's coalescible read
// invalidation. It is separate from the canonical AgentSession event union.
type SessionResourceEvent struct{ Change session.ReadChange }
type SessionCatalogChange string

const (
	SessionCreated SessionCatalogChange = "created"
	SessionUpdated SessionCatalogChange = "updated"
	SessionDeleted SessionCatalogChange = "deleted"
)

type SessionCatalogEvent struct{ Change SessionCatalogChange }

type ProjectCatalogChange string

const (
	ProjectAdded   ProjectCatalogChange = "added"
	ProjectRemoved ProjectCatalogChange = "removed"
)

type ProjectCatalogEvent struct {
	Change        ProjectCatalogChange
	EnvironmentID string
	Path          string
}
type EnvironmentChangedEvent struct {
	Change env.EventType
	EnvID  string
	Info   env.Info
}
type OperationEvent struct {
	StopReason  string
	OperationID uint64
	Command     CommandType
	Status      OperationStatus
	Error       string
}

func (AgentSessionEvent) Type() EventType        { return EventAgentSession }
func (SessionResourceEvent) Type() EventType     { return EventSessionResource }
func (MessageReceiptEvent) Type() EventType      { return EventMessageReceipt }
func (LiveResourceEvent) Type() EventType        { return EventLiveResource }
func (SessionAvailabilityEvent) Type() EventType { return EventSessionAvailability }
func (SessionCatalogEvent) Type() EventType      { return EventSessionCatalog }
func (ProjectCatalogEvent) Type() EventType      { return EventProjectCatalog }
func (EnvironmentChangedEvent) Type() EventType  { return EventEnvironmentChanged }
func (OperationEvent) Type() EventType           { return EventOperation }

func (AgentSessionEvent) applicationEvent()        {}
func (SessionResourceEvent) applicationEvent()     {}
func (MessageReceiptEvent) applicationEvent()      {}
func (LiveResourceEvent) applicationEvent()        {}
func (SessionAvailabilityEvent) applicationEvent() {}
func (SessionCatalogEvent) applicationEvent()      {}
func (ProjectCatalogEvent) applicationEvent()      {}
func (EnvironmentChangedEvent) applicationEvent()  {}
func (OperationEvent) applicationEvent()           {}

// Event is an immutable application event envelope. ApplicationSession assigns
// a session-local Sequence across replacement and reload; Service republishes
// the same payload with a process-wide Sequence for surface subscriptions.
type Event struct {
	Epoch     string
	Sequence  uint64
	SessionID string
	Value     EventValue
}

type SessionObserver func(context.Context, Event)
