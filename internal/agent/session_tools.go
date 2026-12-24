package agent

import (
	"context"
	"os"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/tool"
)

// sessionToolExecutor is the AgentSession-to-tool boundary. Like pi's tool
// definition wrapper, it supplies the current session context at execution
// time while retaining the executor's dispatch, preparation and scheduling.
// Agent and AgentLoop continue to operate on ordinary ToolExecutors.
type sessionToolExecutor struct {
	session  *AgentSession
	executor ToolExecutor
}

// ToolExecutor binds direct Runtime service calls to the same admission,
// target selection and tool context used inside the loop.
func (s *AgentSession) ToolExecutor() ToolExecutor {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.toolsWithSessionContext(s.toolExecutor)
}

func (s *AgentSession) toolsWithSessionContext(executor ToolExecutor) ToolExecutor {
	if isNilInterface(executor) {
		return executor
	}
	return &sessionToolExecutor{session: s, executor: executor}
}

func (t *sessionToolExecutor) Name() string { return t.executor.Name() }
func (t *sessionToolExecutor) Supports(name string) bool {
	supported, err := supportsToolCall(t.executor, name)
	return err == nil && supported
}
func (t *sessionToolExecutor) PrepareArguments(name string, arguments any) (any, error) {
	if preparer, ok := t.executor.(NamedToolArgumentPreparer); ok {
		return preparer.PrepareArguments(name, arguments)
	}
	return arguments, nil
}
func (t *sessionToolExecutor) ToolExecutionMode(name string) (ToolExecutionMode, bool) {
	if executor, ok := t.executor.(ToolExecutionOverride); ok {
		return executor.ToolExecutionMode(name)
	}
	return 0, false
}
func (t *sessionToolExecutor) Execute(ctx context.Context, id string, arguments []byte, report func(ToolUpdate)) (ToolOutput, error) {
	return t.ExecuteNamed(ctx, id, t.Name(), arguments, report)
}

// ControlToolSet identifies control tools with command-specific admission. Ordinary
// workspace tools share one gate, including user-provided executors.
type ControlToolSet interface{ IsControlTool(string) bool }

func (t *sessionToolExecutor) ExecuteNamed(ctx context.Context, id, name string, arguments []byte, report func(ToolUpdate)) (ToolOutput, error) {
	s := t.session
	s.checkEnvironment()
	v := s.ExecutionState()
	controls, ok := t.executor.(ControlToolSet)
	if ok && controls.IsControlTool(name) {
		return executeNamedToolSafely(t.executor, ctx, id, name, arguments, report)
	}
	ctx, err := v.Admit(ctx)
	if err != nil {
		return ToolOutput{Text: err.Error()}, err
	}
	result, err := executeNamedToolSafely(t.executor, t.executionContext(ctx, v.EnvironmentID), id, name, arguments, report)
	if !v.binding.Valid() {
		s.checkEnvironment()
		_, failure := v.Admit(ctx)
		result.Text += "\nExecution result may be incomplete. " + failure.Error()
		return result, failure
	}
	return result, err
}
func (t *sessionToolExecutor) executionContext(ctx context.Context, activeEnvID string) context.Context {
	s := t.session
	isRemote := activeEnvID != env.LocalID
	s.selectionMu.RLock()
	state := s.loop.State()
	metadata := tool.BashSessionEnvironment{SessionID: s.sessionManager.SessionID(), ReasoningLevel: string(state.ThinkingLevel())}
	if !isRemote {
		metadata.SessionFile, _ = s.sessionManager.SessionFile()
	}
	if state.HasModel() {
		metadata.Provider = state.Model().Provider()
		metadata.Model = state.Model().ID()
	}
	s.selectionMu.RUnlock()
	if !isRemote {
		metadata.Executable, _ = os.Executable()
		_, snapshotEnv := s.contextAccessSnapshot()
		additional := make(map[string]string, len(snapshotEnv)+1)
		for key, value := range snapshotEnv {
			additional[key] = value
		}
		additional["PI_ENVIRONMENT_ID"] = activeEnvID
		ctx = tool.WithBashSessionEnvironment(ctx, metadata)
		return tool.WithAdditionalBashEnvironment(ctx, additional)
	}
	ctx = tool.WithBashSessionEnvironment(ctx, metadata)
	return tool.WithAdditionalBashEnvironment(ctx, map[string]string{
		"PI_ENVIRONMENT_ID": activeEnvID,
	})
}
