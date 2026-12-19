package application

import (
	"context"
	"fmt"
	"strings"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/resource"
	agentruntime "github.com/cat3399/pi-go/internal/runtime"
	"github.com/cat3399/pi-go/internal/session"
)

func promptContent(text string, images []llm.ImageBlock) ([]llm.UserContentBlock, error) {
	block, err := llm.NewTextBlock(text)
	if err != nil {
		return nil, err
	}
	content := make([]llm.UserContentBlock, 0, 1+len(images))
	content = append(content, block)
	for _, image := range images {
		content = append(content, image)
	}
	return content, nil
}

func (s *ApplicationSession) dispatchSteer(command SteerCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if len(command.Images) == 0 {
		err = session.Steer(command.Message)
	} else {
		var content []llm.UserContentBlock
		content, err = promptContent(command.Message, command.Images)
		if err == nil {
			err = session.SteerContent(content)
		}
	}
	if err != nil {
		return nil, err
	}
	return SteerResult{}, nil
}

func (s *ApplicationSession) dispatchFollowUp(command FollowUpCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if len(command.Images) == 0 {
		err = session.FollowUp(command.Message)
	} else {
		var content []llm.UserContentBlock
		content, err = promptContent(command.Message, command.Images)
		if err == nil {
			err = session.FollowUpContent(content)
		}
	}
	if err != nil {
		return nil, err
	}
	return FollowUpResult{}, nil
}

func (s *ApplicationSession) dispatchSetModel(ctx context.Context, command SetModelCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	models, err := session.AvailableModels(ctx)
	if err != nil {
		return nil, err
	}
	for _, candidate := range models {
		if candidate.Provider() != command.Provider || candidate.ID() != command.ModelID {
			continue
		}
		if err := session.SetModelContext(ctx, candidate); err != nil {
			return nil, err
		}
		return SetModelResult{Model: candidate}, nil
	}
	return nil, fmt.Errorf("Model not found: %s/%s", command.Provider, command.ModelID)
}

func (s *ApplicationSession) dispatchCycleModel(ctx context.Context, command CycleModelCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	result, err := session.CycleModel(ctx, command.Direction)
	if err != nil {
		return nil, err
	}
	return CycleModelResult{Result: result}, nil
}

func (s *ApplicationSession) dispatchGetAvailableModels(ctx context.Context) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	models, err := session.AvailableModels(ctx)
	if err != nil {
		return nil, err
	}
	return GetAvailableModelsResult{Models: models}, nil
}

func (s *ApplicationSession) dispatchFork(ctx context.Context, command ForkCommand) (CommandResult, error) {
	if _, _, err := s.currentSession(); err != nil {
		return nil, err
	}
	result, err := s.runtime.Fork(ctx, command.EntryID, agentruntime.ForkOptions{Position: command.Position})
	if err != nil {
		return nil, err
	}
	applicationResult := ForkResult{Cancelled: result.Cancelled, SelectedText: cloneOptionalString(result.SelectedText)}
	if !result.Cancelled {
		if current, _, currentErr := s.currentSession(); currentErr == nil {
			sessionID := current.SessionManager().SessionID()
			applicationResult.SessionID = &sessionID
		} else {
			return nil, currentErr
		}
	}
	return applicationResult, nil
}

func (s *ApplicationSession) dispatchNavigateTree(ctx context.Context, command NavigateTreeCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	result, err := session.NavigateTree(ctx, command.TargetID, command.Options)
	if err != nil {
		return nil, err
	}
	return NavigateTreeResult{
		EditorText: cloneOptionalString(result.EditorText), Cancelled: result.Cancelled,
		Aborted: result.Aborted, SummaryEntry: cloneEntryPointer(result.SummaryEntry),
	}, nil
}

func (s *ApplicationSession) dispatchSetThinkingLevel(command SetThinkingLevelCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if err := session.SetThinkingLevel(command.Level); err != nil {
		return nil, err
	}
	return SetThinkingLevelResult{}, nil
}

func (s *ApplicationSession) dispatchCycleThinkingLevel() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	level, err := session.CycleThinkingLevel()
	if err != nil {
		return nil, err
	}
	return CycleThinkingLevelResult{Level: level}, nil
}

func (s *ApplicationSession) dispatchGetAvailableThinkingLevels() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	return GetAvailableThinkingLevelsResult{Levels: session.AvailableThinkingLevels()}, nil
}

func (s *ApplicationSession) dispatchSetSteeringMode(command SetSteeringModeCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if err := session.SetSteeringMode(command.Mode); err != nil {
		return nil, err
	}
	return SetSteeringModeResult{}, nil
}

func (s *ApplicationSession) dispatchSetFollowUpMode(command SetFollowUpModeCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if err := session.SetFollowUpMode(command.Mode); err != nil {
		return nil, err
	}
	return SetFollowUpModeResult{}, nil
}

func (s *ApplicationSession) dispatchCompact(ctx context.Context, command CompactCommand) (CommandResult, error) {
	operationID, current, err := s.beginPrompt()
	if err != nil {
		return nil, err
	}
	type compactOutcome struct {
		result session.CompactResult
		err    error
	}
	preflight := make(chan bool, 1)
	outcome := make(chan compactOutcome, 1)
	sessionID := current.SessionManager().SessionID()
	go func() {
		defer s.operations.Done()
		accepted := false
		result, compactErr := current.CompactWithOptions(s.ctx, command.CustomInstructions, agent.CompactOptions{
			PreflightResult: func(success bool) {
				accepted = success
				preflight <- success
			},
		})
		s.finishPromptState()
		if command.Async && accepted {
			operation := OperationEvent{
				OperationID: operationID,
				Command:     CommandCompact,
				Status:      OperationCompleted,
			}
			if compactErr != nil {
				operation.Status = OperationFailed
				operation.Error = compactErr.Error()
			}
			s.enqueue(context.Background(), sessionID, operation)
		}
		outcome <- compactOutcome{result: result, err: compactErr}
	}()

	if !command.Async {
		select {
		case res := <-outcome:
			if res.err != nil {
				return nil, res.err
			}
			return CompactResult{Result: res.result}, nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}

	select {
	case accepted := <-preflight:
		if accepted {
			return CompactStartedResult{OperationID: operationID}, nil
		}
		select {
		case res := <-outcome:
			if res.err == nil {
				return nil, fmt.Errorf("%w: %s preflight failed without an error", ErrInvalidCommand, CommandCompact)
			}
			return nil, res.err
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	case res := <-outcome:
		select {
		case accepted := <-preflight:
			if accepted {
				return CompactStartedResult{OperationID: operationID}, nil
			}
		default:
		}
		if res.err == nil {
			return nil, fmt.Errorf("%w: %s completed without preflight acknowledgement", ErrInvalidCommand, CommandCompact)
		}
		return nil, res.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (s *ApplicationSession) dispatchAbortCompaction() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	session.AbortCompaction()
	return AbortCompactionResult{}, nil
}

func (s *ApplicationSession) dispatchAbortBranchSummary() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	session.AbortBranchSummary()
	return AbortBranchSummaryResult{}, nil
}

func (s *ApplicationSession) dispatchSetSessionName(ctx context.Context, command SetSessionNameCommand) (CommandResult, error) {
	name := strings.TrimSpace(command.Name)
	if name == "" {
		return nil, fmt.Errorf("Session name cannot be empty")
	}
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if err := session.SetSessionName(ctx, name); err != nil {
		return nil, err
	}
	return SetSessionNameResult{}, nil
}

func (s *ApplicationSession) dispatchGetSessionStats() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	stats, err := session.GetSessionStats()
	if err != nil {
		return nil, err
	}
	result := GetSessionStatsResult{Stats: stats}
	if latest := session.LatestUsage(); latest != nil {
		result.LatestRequest = latestRequestFromUsage(latest.Usage)
	}
	if name, ok := session.SessionName(); ok {
		result.SessionName = stringPointer(name)
	}
	return result, nil
}

func (s *ApplicationSession) dispatchGetLastAssistantText() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	text, ok := session.GetLastAssistantText()
	if !ok {
		return GetLastAssistantTextResult{}, nil
	}
	return GetLastAssistantTextResult{Text: stringPointer(text)}, nil
}

func (s *ApplicationSession) dispatchSetAutoCompaction(command SetAutoCompactionCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if err := session.SetAutoCompactionEnabled(command.Enabled); err != nil {
		return nil, err
	}
	return SetAutoCompactionResult{}, nil
}

func (s *ApplicationSession) dispatchSetAutoRetry(command SetAutoRetryCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if err := session.SetAutoRetryEnabled(command.Enabled); err != nil {
		return nil, err
	}
	return SetAutoRetryResult{}, nil
}

func (s *ApplicationSession) dispatchAbortRetry() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	session.AbortRetry()
	return AbortRetryResult{}, nil
}

func (s *ApplicationSession) dispatchGetTools() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	active := make(map[string]struct{}, len(session.ActiveToolNames()))
	for _, name := range session.ActiveToolNames() {
		active[name] = struct{}{}
	}
	definitions := session.AllToolInfo()
	tools := make([]ToolInfo, len(definitions))
	for index, info := range definitions {
		definition := info.Definition
		_, enabled := active[definition.Name()]
		tools[index] = ToolInfo{
			Name: definition.Name(), Description: definition.Description(),
			Parameters: definition.ParametersJSON(), PromptGuidelines: append([]string(nil), info.PromptGuidelines...),
			SourceInfo: info.SourceInfo, Active: enabled,
		}
	}
	return GetToolsResult{Tools: tools}, nil
}

func (s *ApplicationSession) dispatchSetTools(command SetToolsCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	if err := session.SetActiveToolsByName(command.ToolNames); err != nil {
		return nil, err
	}
	return SetToolsResult{}, nil
}

func (s *ApplicationSession) dispatchContextCompact(ctx context.Context, command ContextChangeCommand) (CommandResult, error) {
	_, current, err := s.beginPrompt()
	if err != nil {
		return nil, err
	}
	type changeOutcome struct {
		result CommandResult
		err    error
	}
	outcome := make(chan changeOutcome, 1)
	go func() {
		defer s.operations.Done()
		result, changeErr := BorrowSessionContext(current).Dispatch(s.ctx, command)
		s.finishPromptState()
		outcome <- changeOutcome{result: result, err: changeErr}
	}()
	select {
	case res := <-outcome:
		return res.result, res.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (s *ApplicationSession) dispatchBash(ctx context.Context, command BashCommand) (CommandResult, error) {
	operationID, current, err := s.beginOperation(false)
	if err != nil {
		return nil, err
	}
	type bashOutcome struct {
		result agent.BashResult
		err    error
	}
	preflight := make(chan bool, 1)
	outcome := make(chan bashOutcome, 1)
	sessionID := current.SessionManager().SessionID()
	go func() {
		defer s.operations.Done()
		accepted := false
		result, bashErr := current.ExecuteBash(s.ctx, command.Command, nil, agent.ExecuteBashOptions{
			ExcludeFromContext: command.ExcludeFromContext,
			ID:                 cloneOptionalString(command.ExecutionID),
			PreflightResult: func(success bool) {
				accepted = success
				preflight <- success
			},
		})
		if command.Async && accepted {
			operation := OperationEvent{
				OperationID: operationID,
				Command:     CommandBash,
				Status:      OperationCompleted,
			}
			if bashErr != nil {
				operation.Status = OperationFailed
				operation.Error = bashErr.Error()
			}
			s.enqueue(context.Background(), sessionID, operation)
		}
		outcome <- bashOutcome{result: result, err: bashErr}
	}()

	if !command.Async {
		select {
		case res := <-outcome:
			if res.err != nil {
				return nil, res.err
			}
			return BashResult{Result: res.result}, nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}

	select {
	case accepted := <-preflight:
		if accepted {
			return BashStartedResult{OperationID: operationID}, nil
		}
		select {
		case res := <-outcome:
			if res.err == nil {
				return nil, fmt.Errorf("%w: %s preflight failed without an error", ErrInvalidCommand, CommandBash)
			}
			return nil, res.err
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	case res := <-outcome:
		select {
		case accepted := <-preflight:
			if accepted {
				return BashStartedResult{OperationID: operationID}, nil
			}
		default:
		}
		if res.err == nil {
			return nil, fmt.Errorf("%w: %s completed without preflight acknowledgement", ErrInvalidCommand, CommandBash)
		}
		return nil, res.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (s *ApplicationSession) dispatchAbortBash() (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	session.AbortBash()
	return AbortBashResult{}, nil
}

func (s *ApplicationSession) dispatchSwitchEnvironment(ctx context.Context, command SwitchEnvironmentCommand) (CommandResult, error) {
	session, _, err := s.currentSession()
	if err != nil {
		return nil, err
	}
	result, err := session.SwitchEnvironmentWithSource(ctx, command.EnvironmentID, command.CWD, "user")
	if err != nil {
		return nil, err
	}
	return SwitchEnvironmentResult{Result: result}, nil
}

func (s *ApplicationSession) dispatchGetCommands() (CommandResult, error) {
	for attempt := 0; attempt < 2; attempt++ {
		session, generation, err := s.currentSession()
		if err != nil {
			return nil, err
		}
		services := s.runtime.Services()
		if services == nil || services.ResourceService == nil {
			if s.sameBinding(session, generation) && s.runtime.Session() == session {
				return GetCommandsResult{}, nil
			}
			continue
		}
		snapshot, err := services.ResourceService.Snapshot()
		if err != nil {
			if s.sameBinding(session, generation) && s.runtime.Session() == session {
				return nil, err
			}
			continue
		}
		commands := resourceCommands(snapshot)
		if s.sameBinding(session, generation) && s.runtime.Session() == session {
			return GetCommandsResult{Commands: commands}, nil
		}
	}
	return nil, ErrSessionChanged
}

func resourceCommands(snapshot resource.Snapshot) []SlashCommandInfo {
	commands := make([]SlashCommandInfo, 0, len(snapshot.Templates)+len(snapshot.Skills))
	for _, template := range snapshot.Templates {
		commands = append(commands, SlashCommandInfo{
			Name: template.Name, Description: template.Description, ArgumentHint: template.ArgumentHint,
			Source: CommandSourcePrompt, SourceInfo: template.Source,
		})
	}
	for _, skill := range snapshot.Skills {
		commands = append(commands, SlashCommandInfo{
			Name: "skill:" + skill.Name, Description: skill.Description, Source: CommandSourceSkill, SourceInfo: skill.Source,
		})
	}
	return commands
}

func cloneOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneEntryPointer(value *session.Entry) *session.Entry {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
