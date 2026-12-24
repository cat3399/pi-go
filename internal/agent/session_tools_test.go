package agent

import (
	"context"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/tool"
)

type sessionEnvironmentRunner struct{ requests []tool.RunRequest }

func (r *sessionEnvironmentRunner) Run(_ context.Context, request tool.RunRequest, _ tool.OutputSink) (tool.ExitStatus, error) {
	r.requests = append(r.requests, request)
	return tool.NewExitStatus(0)
}

func TestSessionToolEnvironmentFollowsLiveSelectionAndToolReload(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner := &sessionEnvironmentRunner{}
	newExecutor := func() *BashExecutor {
		bash, err := tool.NewBash(tool.BashOptions{
			WorkingDir: cwd, Runner: runner,
			Environment: []string{"PI_EXECUTABLE=stale", "PI_MODEL=stale", "PI_SESSION_ID=stale", "PI_SESSION_FILE=stale", "PI_ENVIRONMENT_ID=stale", "KEEP=value"},
		})
		if err != nil {
			t.Fatal(err)
		}
		executor, err := NewBashExecutor(bash)
		if err != nil {
			t.Fatal(err)
		}
		return executor
	}
	implementation, err := provider.NewScriptedProvider(provider.ScriptedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := session.InMemorySessionManager(cwd, session.NewSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	definition, err := provider.NewToolDefinition("bash", "Execute a shell command", false, []byte(`{"type":"object"}`))
	if err != nil {
		t.Fatal(err)
	}
	executor := newExecutor()
	coordinator, err := NewSession(SessionConfig{
		Provider: implementation, SessionManager: manager, Model: internalControlModel(t, "first"), ThinkingLevel: provider.ThinkingHigh,
		Tool: executor, Tools: []provider.ToolDefinition{definition}, StandaloneBash: executor,
		ReloadTools: func(context.Context) (ToolRuntime, error) {
			next := newExecutor()
			return ToolRuntime{Executor: next, Tools: []provider.ToolDefinition{definition}, StandaloneBash: next}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close(ctx) })
	readEnvironment := func() map[string]string {
		environment := make(map[string]string)
		for _, entry := range runner.requests[len(runner.requests)-1].Environment() {
			key, value, _ := strings.Cut(entry, "=")
			environment[key] = value
		}
		return environment
	}
	invoke := func(ctx context.Context) {
		t.Helper()
		_, selected := coordinator.loop.runtimeSnapshot()
		if _, err := executeNamedToolSafely(selected, ctx, "call", "bash", []byte(`{"command":"inspect"}`), nil); err != nil {
			t.Fatal(err)
		}
	}
	assertSelection := func(model, thinking string) {
		t.Helper()
		invoke(ctx)
		want := map[string]string{"KEEP": "value", "PI_EXECUTABLE": executable, "PI_SESSION_ID": manager.SessionID(), "PI_PROVIDER": "scripted", "PI_MODEL": model, "PI_REASONING_LEVEL": thinking, "PI_ENVIRONMENT_ID": env.LocalID}
		if got := readEnvironment(); !reflect.DeepEqual(got, want) {
			t.Fatalf("environment = %v, want %v", got, want)
		}
	}
	assertSelection("first", "high")
	if err := coordinator.SetModel(internalControlModel(t, "second")); err != nil {
		t.Fatal(err)
	}
	if err := coordinator.SetThinkingLevel(provider.ThinkingLow); err != nil {
		t.Fatal(err)
	}
	assertSelection("second", "low")
	if err := coordinator.SetActiveToolsByName([]string{}); err != nil {
		t.Fatal(err)
	}
	if err := coordinator.SetActiveToolsByName([]string{"bash"}); err != nil {
		t.Fatal(err)
	}
	assertSelection("second", "low")
	if err := coordinator.Reload(ctx, ReloadOptions{}); err != nil {
		t.Fatal(err)
	}
	assertSelection("second", "low")

	// Per-call overrides retain the same precedence as the upstream spawn hook.
	overrideDir := t.TempDir()
	invoke(tool.WithBashExecutionContext(ctx, tool.BashExecutionContext{WorkingDir: overrideDir, Environment: map[string]string{"EXTRA": "present"}}))
	if readEnvironment()["EXTRA"] != "present" || runner.requests[len(runner.requests)-1].WorkingDir() != overrideDir {
		t.Fatal("session metadata replaced caller execution options")
	}
	if _, err := coordinator.ExecuteBash(ctx, "standalone", nil, ExecuteBashOptions{ExcludeFromContext: true}); err != nil {
		t.Fatal(err)
	}
	for key := range readEnvironment() {
		if strings.HasPrefix(key, "PI_") {
			t.Fatalf("standalone command inherited session metadata: %s", key)
		}
	}
}

type namedTagExec struct {
	name string
}

func (e namedTagExec) Name() string         { return e.name }
func (e namedTagExec) Supports(string) bool { return true }
func (e namedTagExec) Execute(context.Context, string, []byte, func(ToolUpdate)) (ToolOutput, error) {
	return ToolOutput{Text: e.name}, nil
}
func (e namedTagExec) ExecuteNamed(context.Context, string, string, []byte, func(ToolUpdate)) (ToolOutput, error) {
	return ToolOutput{Text: e.name}, nil
}

func TestSuspendedEnvironmentReloadGuardsConcurrentSwitch(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()
	manager, err := session.InMemorySessionManager(cwd, session.NewSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AppendEnvironmentChangeContext(ctx, "worker-1", "/work", env.PathStylePOSIX); err != nil {
		t.Fatal(err)
	}
	implementation, err := provider.NewScriptedProvider(provider.ScriptedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	workDef, err := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))
	if err != nil {
		t.Fatal(err)
	}

	reloadStarted := make(chan struct{})
	switchDone := make(chan struct{})
	var reloadCalls atomic.Int32
	staleWorkerExec := namedTagExec{name: "stale-worker-1"}
	switchedLocalExec := namedTagExec{name: "switched-local"}

	var coordinator *AgentSession
	coordinator, err = NewSession(SessionConfig{
		Provider:                      implementation,
		SessionManager:                manager,
		Model:                         internalControlModel(t, "model-1"),
		Tool:                          namedTagExec{name: "initial-control"},
		Tools:                         []provider.ToolDefinition{workDef},
		InitialActiveEnvOffline:       true,
		InitialActiveEnvOfflineReason: "worker offline",
		ResolveExecutionEnvironment: func() ExecutionEnvironmentInfo {
			id, curCWD := coordinator.ActiveEnvironment()
			return ExecutionEnvironmentInfo{
				ID:        id,
				Driver:    env.DriverWorker,
				PathStyle: env.PathStylePOSIX,
				CWD:       curCWD,
				Status:    env.StatusOnline,
			}
		},
		EnvironmentSwitcher: func(_ context.Context, envID, targetCWD string) (EnvironmentSwitchTarget, error) {
			return EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           targetCWD,
				PathStyle:     env.LocalPathStyle(),
				Executor:      switchedLocalExec,
			}, nil
		},
		ReloadTools: func(context.Context) (ToolRuntime, error) {
			if reloadCalls.Add(1) != 1 {
				return ToolRuntime{Executor: switchedLocalExec, Tools: []provider.ToolDefinition{workDef}}, nil
			} else {
				close(reloadStarted)
				<-switchDone
			}
			return ToolRuntime{
				Executor:           staleWorkerExec,
				Tools:              []provider.ToolDefinition{workDef},
				HasEnvAvailability: true,
				ActiveEnvOffline:   false,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close(ctx)

	type turnRes struct {
		snapshot TurnSnapshot
		err      error
	}
	done := make(chan turnRes, 1)
	go func() {
		prepErr := coordinator.Reload(ctx, ReloadOptions{})
		snap, snapErr := coordinator.prepareTurn(ctx, TurnContext{})
		if prepErr == nil {
			prepErr = snapErr
		}
		done <- turnRes{snapshot: snap, err: prepErr}
	}()

	select {
	case <-reloadStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("ReloadTools did not start during reload")
	}

	// Switch to local while a registry refresh for worker-1 is still in flight!
	if _, err := coordinator.SwitchEnvironment(ctx, env.LocalID, cwd); err != nil {
		t.Fatalf("concurrent SwitchEnvironment: %v", err)
	}
	close(switchDone)

	res := <-done
	if res.err != nil {
		t.Fatalf("prepareTurn error: %v", res.err)
	}
	if activeEnv, _ := coordinator.ActiveEnvironment(); activeEnv != env.LocalID {
		t.Fatalf("ActiveEnvironment = %q, want %q", activeEnv, env.LocalID)
	}
	if offline, _ := coordinator.ActiveEnvironmentOffline(); offline {
		t.Fatal("expected ActiveEnvironmentOffline == false after concurrent switch to local")
	}
	// Stale worker-1 reloaded executor MUST NOT have overwritten switchedLocalExec!
	out, err := executeNamedToolSafely(res.snapshot.Tool, ctx, "c1", "work", []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("execute recovered snapshot tool: %v", err)
	}
	if out.Text != "switched-local" {
		t.Fatalf("snapshot tool executed %q, want %q (stale recovery overwrote SwitchEnvironment!)", out.Text, "switched-local")
	}
	_, liveExec := coordinator.loop.runtimeSnapshot()
	out2, err := executeNamedToolSafely(liveExec, ctx, "c2", "work", []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("execute live loop tool: %v", err)
	}
	if out2.Text != "switched-local" {
		t.Fatalf("live loop tool executed %q, want %q", out2.Text, "switched-local")
	}
}
