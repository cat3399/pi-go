package agent_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/tool"
)

type taggedNamedTool struct {
	tag   string
	calls *[]string
	mu    *sync.Mutex
	fn    func(ctx context.Context, id, name string, args []byte) (agent.ToolOutput, error)
}

func (t *taggedNamedTool) Name() string         { return "tagged-" + t.tag }
func (t *taggedNamedTool) Supports(string) bool { return true }
func (t *taggedNamedTool) Execute(ctx context.Context, id string, args []byte, _ func(agent.ToolUpdate)) (agent.ToolOutput, error) {
	return t.ExecuteNamed(ctx, id, t.Name(), args, nil)
}
func (t *taggedNamedTool) ExecuteNamed(ctx context.Context, id, name string, args []byte, _ func(agent.ToolUpdate)) (agent.ToolOutput, error) {
	if t.mu != nil && t.calls != nil {
		t.mu.Lock()
		*t.calls = append(*t.calls, t.tag+":"+name+":"+id)
		t.mu.Unlock()
	}
	if t.fn != nil {
		return t.fn(ctx, id, name, args)
	}
	return agent.ToolOutput{Text: t.tag + ":" + name}, nil
}

type captureEnvRunner struct {
	mu       sync.Mutex
	requests []tool.RunRequest
}

func (r *captureEnvRunner) Run(_ context.Context, req tool.RunRequest, _ tool.OutputSink) (tool.ExitStatus, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	return tool.NewExitStatus(0)
}

func (r *captureEnvRunner) lastEnvMap() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.requests) == 0 {
		return nil
	}
	out := make(map[string]string)
	for _, entry := range r.requests[len(r.requests)-1].Environment() {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}

func TestAgentSessionSwitchEnvironmentIdle(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model, err := newAgentModel(provider.ModelSpec{Provider: "scripted", API: "scripted", ID: "scripted-1", ContextWindow: 128000, MaxTokens: 4000})
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t)
	workDef, err := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []string
	localExec := &taggedNamedTool{tag: "local", calls: &calls, mu: &mu}
	remoteExec := &taggedNamedTool{tag: "remote", calls: &calls, mu: &mu}

	const staticPrompt = "static primary system prompt"
	s, err := agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		SystemPrompt:   staticPrompt,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{workDef},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			if envID != "worker-1" {
				return agent.EnvironmentSwitchTarget{}, errors.New("unexpected env")
			}
			if cwd == "" {
				cwd = "/remote/default"
			}
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: "worker-1",
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      remoteExec,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	if s.EnvironmentID() != env.LocalID {
		t.Fatalf("primary EnvironmentID = %q, want %q", s.EnvironmentID(), env.LocalID)
	}
	initEnv, initCWD := s.ActiveEnvironment()
	if initEnv != env.LocalID || initCWD != manager.Cwd() {
		t.Fatalf("initial ActiveEnvironment = (%q, %q)", initEnv, initCWD)
	}

	_, cfgCh, unsubCfg := s.SubscribeConfigurationChanges()
	defer unsubCfg()
	_, readCh, unsubRead := s.SubscribeReadChanges()
	defer unsubRead()
	var appended atomic.Int32
	unsubObs := s.Subscribe(func(_ context.Context, ev agent.SessionEvent) {
		if entryEv, ok := ev.(agent.EntryAppendedEvent); ok {
			if _, isEnv := entryEv.Entry.EnvironmentChange(); isEnv {
				appended.Add(1)
			}
		}
	})
	defer unsubObs()

	res, err := s.SwitchEnvironment(ctx, "worker-1", "/remote/app")
	if err != nil {
		t.Fatalf("SwitchEnvironment idle: %v", err)
	}
	if res.State != "completed" || res.EnvironmentID != "worker-1" || res.CWD != "/remote/app" {
		t.Fatalf("SwitchEnvironment result = %+v", res)
	}
	gotEnv, gotCWD := s.ActiveEnvironment()
	if gotEnv != "worker-1" || gotCWD != "/remote/app" {
		t.Fatalf("ActiveEnvironment after switch = (%q, %q)", gotEnv, gotCWD)
	}
	// Primary session header remains local; active branch reflects worker-1.
	if s.EnvironmentID() != env.LocalID {
		t.Fatalf("primary EnvironmentID changed to %q", s.EnvironmentID())
	}
	mgrEnv, mgrCWD, mgrStyle := manager.ActiveEnvironment()
	if mgrEnv != "worker-1" || mgrCWD != "/remote/app" || mgrStyle != env.PathStylePOSIX {
		t.Fatalf("SessionManager.ActiveEnvironment = (%q, %q, %q)", mgrEnv, mgrCWD, mgrStyle)
	}
	// Static SystemPrompt and active tools must remain unchanged!
	if s.SystemPrompt() != staticPrompt {
		t.Fatalf("SystemPrompt changed to %q, want %q", s.SystemPrompt(), staticPrompt)
	}
	if gotTools := s.ActiveToolNames(); len(gotTools) != 1 || gotTools[0] != "work" {
		t.Fatalf("ActiveToolNames = %v, want [work]", gotTools)
	}
	if appended.Load() != 1 {
		t.Fatalf("EntryAppendedEvent count for env change = %d, want 1", appended.Load())
	}
	select {
	case <-cfgCh:
	case <-time.After(time.Second):
		t.Fatal("expected configuration change notification")
	}
	select {
	case <-readCh:
	case <-time.After(time.Second):
		t.Fatal("expected read change notification")
	}
}

func TestAgentSessionSwitchEnvironmentQueuedCommitsAtTurnBoundary(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model, err := newAgentModel(provider.ModelSpec{Provider: "scripted", API: "scripted", ID: "scripted-1", ContextWindow: 128000, MaxTokens: 4000})
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1: two tool calls in same batch: "switch" + "bash_same_batch"
	// Turn 2: one tool call: "bash_next_turn"
	// Turn 3: final answer
	switchCall, _ := llm.NewToolCallBlock("call-switch", "pi-go", []byte(`{}`))
	sameBatchBash, _ := llm.NewToolCallBlock("call-same-batch", "bash", []byte(`{"command":"echo same"}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{switchCall, sameBatchBash}, mustUsage(t, 100, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	nextTurnBash, _ := llm.NewToolCallBlock("call-next-turn", "bash", []byte(`{"command":"echo next"}`))
	turn2, err := newAssistantToolUseMessage([]llm.AssistantBlock{nextTurnBash}, mustUsage(t, 150, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, turn2, mustTextTerminal(t, "all done"))

	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go control", false, []byte(`{"type":"object"}`))
	bashDef, _ := provider.NewToolDefinition("bash", "bash", false, []byte(`{"type":"object"}`))

	var mu sync.Mutex
	var calls []string
	switchedCh := make(chan struct{})

	localRunner := &captureEnvRunner{}
	localBash, err := tool.NewBash(tool.BashOptions{
		WorkingDir:  manager.Cwd(),
		Runner:      localRunner,
		Environment: []string{"KEEP=local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	localBashExec, err := agent.NewBashExecutor(localBash)
	if err != nil {
		t.Fatal(err)
	}

	remoteRunner := &captureEnvRunner{}
	remoteBash, err := tool.NewBash(tool.BashOptions{
		WorkingDir:  manager.Cwd(),
		Runner:      remoteRunner,
		Environment: []string{"REMOTE_VAR=1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteBashExec, err := agent.NewBashExecutor(remoteBash)
	if err != nil {
		t.Fatal(err)
	}

	var s *agent.AgentSession
	localComposite := &taggedNamedTool{
		tag: "local", calls: &calls, mu: &mu,
		fn: func(callCtx context.Context, id, name string, args []byte) (agent.ToolOutput, error) {
			if name == "pi-go" {
				res, switchErr := s.SwitchEnvironment(callCtx, "remote-1", "/remote/ws")
				if switchErr != nil || res.State != "accepted" {
					t.Errorf("in-run SwitchEnvironment = %+v, %v", res, switchErr)
				}
				close(switchedCh)
				return agent.ToolOutput{Text: "accepted"}, nil
			}
			// Wait until pi tool has queued the switch to prove same-batch tool STILL
			// stays on the old executor and does not observe premature switch!
			<-switchedCh
			if activeEnv, _ := s.ActiveEnvironment(); activeEnv != env.LocalID {
				t.Errorf("active environment changed prematurely during same batch: %q", activeEnv)
			}
			return localBashExec.Execute(callCtx, id, args, nil)
		},
	}
	remoteComposite := &taggedNamedTool{
		tag: "remote", calls: &calls, mu: &mu,
		fn: func(callCtx context.Context, id, name string, args []byte) (agent.ToolOutput, error) {
			return remoteBashExec.Execute(callCtx, id, args, nil)
		},
	}

	const staticPrompt = "unchanged static system prompt"
	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		ThinkingLevel:  provider.ThinkingLow,
		SystemPrompt:   staticPrompt,
		Tool:           localComposite,
		Tools:          []provider.ToolDefinition{piDef, bashDef},
		ToolExecution:  agent.ToolExecutionParallel,
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      remoteComposite,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// Install loopback context access vars; they must NEVER leak into remote bash!
	if err := s.ConfigureContextAccess(agent.ContextAccessInstructions{}, map[string]string{
		"PI_SESSION_ENDPOINT":  "http://127.0.0.1:9999/session",
		"PI_SESSION_TOKEN":     "secret-loopback-token",
		"PI_SESSION_AGENT_DIR": "/core/agent",
	}, nil); err != nil {
		t.Fatal(err)
	}

	result, err := s.Run(ctx, "switch env and run")
	if err != nil || !result.Succeeded() {
		t.Fatalf("Run = %#v, %v", result, err)
	}

	// Verify execution sequence: same-batch bash ran on local, next-turn bash ran on remote!
	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotCalls) != 3 {
		t.Fatalf("calls = %v, want 3", gotCalls)
	}
	seenSameBatchLocal := false
	for _, c := range gotCalls[:2] {
		if c == "local:bash:call-same-batch" {
			seenSameBatchLocal = true
		}
	}
	if !seenSameBatchLocal {
		t.Fatalf("same-batch bash did not run on local executor: %v", gotCalls)
	}
	if gotCalls[2] != "remote:bash:call-next-turn" {
		t.Fatalf("next-turn bash = %q, want remote:bash:call-next-turn", gotCalls[2])
	}

	// Verify SystemPrompt remained byte-for-byte identical across all 3 requests!
	for i, req := range scripted.Requests() {
		if req.SystemPrompt() != staticPrompt {
			t.Fatalf("request %d SystemPrompt = %q, want %q", i, req.SystemPrompt(), staticPrompt)
		}
	}

	// Verify remote bash received PI_ENVIRONMENT_ID and safe metadata, and ZERO host-local vars!
	remoteEnv := remoteRunner.lastEnvMap()
	if remoteEnv["PI_ENVIRONMENT_ID"] != "remote-1" || remoteEnv["PI_SESSION_ID"] != manager.SessionID() || remoteEnv["PI_MODEL"] != "scripted-1" {
		t.Fatalf("remote bash env missing safe metadata: %v", remoteEnv)
	}
	for _, forbidden := range []string{"PI_EXECUTABLE", "PI_SESSION_FILE", "PI_SESSION_ENDPOINT", "PI_SESSION_TOKEN", "PI_SESSION_AGENT_DIR"} {
		if val, exists := remoteEnv[forbidden]; exists {
			t.Fatalf("SECURITY VIOLATION: remote bash received %s=%q", forbidden, val)
		}
	}

	// Verify EnvironmentChange entry was persisted strictly AFTER Turn 1's two toolResults
	// and BEFORE Turn 2's toolResult!
	envChangeIdx := -1
	toolResultIndices := []int{}
	for idx, entry := range manager.Entries() {
		if _, ok := entry.EnvironmentChange(); ok {
			envChangeIdx = idx
		}
		if role, _ := entry.MessageRole(); role == "toolResult" {
			toolResultIndices = append(toolResultIndices, idx)
		}
	}
	if envChangeIdx < 0 || len(toolResultIndices) != 3 {
		t.Fatalf("envChangeIdx=%d toolResultIndices=%v", envChangeIdx, toolResultIndices)
	}
	if !(toolResultIndices[0] < envChangeIdx && toolResultIndices[1] < envChangeIdx && envChangeIdx < toolResultIndices[2]) {
		t.Fatalf("ordering broken: toolResults=%v envChange=%d", toolResultIndices, envChangeIdx)
	}
}

func TestAgentSessionNavigateTreeSyncsBranchEnvironmentOnlineAndOffline(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model, err := newAgentModel(provider.ModelSpec{Provider: "scripted", API: "scripted", ID: "scripted-1", ContextWindow: 128000, MaxTokens: 4000})
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t)
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	localExec := &taggedNamedTool{tag: "local"}
	remoteExec := &taggedNamedTool{tag: "remote"}
	var remoteOffline atomic.Bool
	var switchHistory []string

	s, err := agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{workDef},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			switchHistory = append(switchHistory, envID+":"+cwd)
			if envID == "offline-box" && remoteOffline.Load() {
				return agent.EnvironmentSwitchTarget{}, env.ErrOffline
			}
			exec := localExec
			if envID != env.LocalID {
				exec = remoteExec
			}
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      exec,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// Root user+assistant message on local
	u1, _ := llm.NewUserTextMessage("root", time.Now())
	if _, err := manager.AppendLLMMessage(ctx, u1); err != nil {
		t.Fatal(err)
	}
	a1 := mustTextTerminal(t, "root reply")
	rootAssistant, err := manager.AppendLLMMessage(ctx, a1)
	if err != nil {
		t.Fatal(err)
	}

	// Switch to offline-box (currently online) and append assistant reply on that branch
	if _, err := s.SwitchEnvironment(ctx, "offline-box", "/remote/branch"); err != nil {
		t.Fatalf("SwitchEnvironment to offline-box: %v", err)
	}
	u2, _ := llm.NewUserTextMessage("remote msg", time.Now())
	if _, err := manager.AppendLLMMessage(ctx, u2); err != nil {
		t.Fatal(err)
	}
	remoteLeaf, err := manager.AppendLLMMessage(ctx, mustTextTerminal(t, "remote reply"))
	if err != nil {
		t.Fatal(err)
	}

	// Navigate back to rootAssistant (on local) -> should switch runtime back to local!
	if _, err := s.NavigateTree(ctx, rootAssistant.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatalf("NavigateTree to local root: %v", err)
	}
	if envID, cwd := s.ActiveEnvironment(); envID != env.LocalID || cwd != manager.Cwd() {
		t.Fatalf("ActiveEnvironment after navigating to local = (%q, %q)", envID, cwd)
	}

	// Now mark offline-box OFFLINE, and navigate back to remoteLeaf!
	// NavigateTree MUST succeed and update tracked ActiveEnvironment cleanly.
	remoteOffline.Store(true)
	if _, err := s.NavigateTree(ctx, remoteLeaf.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatalf("NavigateTree to offline env branch must not fail: %v", err)
	}
	if envID, cwd := s.ActiveEnvironment(); envID != "offline-box" || cwd != "/remote/branch" {
		t.Fatalf("ActiveEnvironment after navigating to offline branch = (%q, %q)", envID, cwd)
	}
}

func TestAgentSessionDefaultControlToolContextInstructions(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model, err := newAgentModel(provider.ModelSpec{Provider: "scripted", API: "scripted", ID: "scripted-1", ContextWindow: 1000, MaxTokens: 200})
	if err != nil {
		t.Fatal(err)
	}
	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go control", false, []byte(`{"type":"object"}`))

	var s *agent.AgentSession
	piCall, _ := llm.NewToolCallBlock("c1", "pi-go", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{piCall}, mustUsage(t, 100, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, mustTextTerminal(t, "handoff submitted"))

	piExec := &taggedNamedTool{
		tag: "pi-go",
		fn: func(callCtx context.Context, _ string, _ string, _ []byte) (agent.ToolOutput, error) {
			res, reqErr := s.RequestContextChange(callCtx, agent.ContextChangeRequest{
				Mode:    "handoff",
				Handoff: "short handoff via pi tool",
			})
			if reqErr != nil {
				return agent.ToolOutput{}, reqErr
			}
			return agent.ToolOutput{Text: res.State}, nil
		},
	}

	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           piExec,
		Tools:          []provider.ToolDefinition{piDef},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// Seed an initial message so Compact has something to compact.
	u1, _ := llm.NewUserTextMessage("initial task", time.Now())
	if _, err := manager.AppendLLMMessage(ctx, u1); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadMessagesFromSession(); err != nil {
		t.Fatal(err)
	}

	// WITHOUT calling ConfigureContextAccess, Compact must succeed because the "pi" tool is active!
	compacted, err := s.Compact(ctx, "focus on state")
	if err != nil {
		t.Fatalf("Compact with active pi tool (no ConfigureContextAccess) = %v", err)
	}
	if !compacted.Committed {
		t.Fatalf("expected committed handoff compaction, got %+v", compacted)
	}
	reqs := scripted.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least one provider request during compaction")
	}
	reqText := contextRequestText(t, reqs[0])
	if !strings.Contains(reqText, `["session", "context", "new", "--handoff-stdin"]`) {
		t.Fatalf("compaction prompt missing default pi tool handoff hint:\n%s", reqText)
	}
	// Verify committed handoff carries the default pi history hint!
	handoff, ok := compacted.Entry.ContextHandoff()
	if !ok || !strings.Contains(handoff.RecoveryPrompt, `["session", "history", "read", "--view", "dialogue"]`) {
		t.Fatalf("committed handoff missing default pi history hint: %+v", handoff)
	}
}

type fakeStandaloneBash struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeStandaloneBash) ExecuteBash(_ context.Context, command string, _ func(string)) (agent.BashResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, command)
	f.mu.Unlock()
	code := 0
	return agent.BashResult{Output: "ran:" + command, ExitCode: &code}, nil
}

func TestAgentSessionNavigateTreeOfflineFailClosedAndRecovery(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model, err := newAgentModel(provider.ModelSpec{Provider: "scripted", API: "scripted", ID: "scripted-1", ContextWindow: 128000, MaxTokens: 4000})
	if err != nil {
		t.Fatal(err)
	}

	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))
	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go control", false, []byte(`{"type":"object"}`))

	// Turn 1 (while offline): calls work (must fail with ErrOffline, never touching local!) AND pi (must still work and switch back to local).
	// Turn 2 (after recovery to local): calls work (must run on localExec!).
	workOfflineCall, _ := llm.NewToolCallBlock("call-work-offline", "work", []byte(`{}`))
	piRecoverCall, _ := llm.NewToolCallBlock("call-pi-recover", "pi-go", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{workOfflineCall, piRecoverCall}, mustUsage(t, 100, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	workRecoveredCall, _ := llm.NewToolCallBlock("call-work-recovered", "work", []byte(`{}`))
	turn2, err := newAssistantToolUseMessage([]llm.AssistantBlock{workRecoveredCall}, mustUsage(t, 120, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, turn2, mustTextTerminal(t, "recovered"))

	var mu sync.Mutex
	var calls []string
	var s *agent.AgentSession
	localBash := &fakeStandaloneBash{}
	remoteBash := &fakeStandaloneBash{}

	localExec := &taggedNamedTool{
		tag: "local", calls: &calls, mu: &mu,
		fn: func(callCtx context.Context, _, name string, _ []byte) (agent.ToolOutput, error) {
			if name == "pi-go" {
				res, switchErr := s.SwitchEnvironment(callCtx, env.LocalID, manager.Cwd())
				if switchErr != nil {
					return agent.ToolOutput{}, switchErr
				}
				return agent.ToolOutput{Text: "switched:" + res.State}, nil
			}
			return agent.ToolOutput{Text: "local-work-ok"}, nil
		},
	}
	remoteExec := &taggedNamedTool{tag: "remote", calls: &calls, mu: &mu}

	var remoteOffline atomic.Bool
	var offlineNotifyMu sync.Mutex
	var offlineNotifiedEnv, offlineNotifiedCWD string
	var offlineNotifiedErr error

	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{workDef, piDef},
		StandaloneBash: localBash,
		OnEnvironmentOffline: func(envID, cwd string, err error) {
			offlineNotifyMu.Lock()
			offlineNotifiedEnv = envID
			offlineNotifiedCWD = cwd
			offlineNotifiedErr = err
			offlineNotifyMu.Unlock()
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			if envID == "offline-box" && remoteOffline.Load() {
				return agent.EnvironmentSwitchTarget{}, env.ErrOffline
			}
			if envID == env.LocalID {
				return agent.EnvironmentSwitchTarget{
					EnvironmentID:  env.LocalID,
					CWD:            cwd,
					PathStyle:      env.LocalPathStyle(),
					Executor:       localExec,
					StandaloneBash: localBash,
				}, nil
			}
			return agent.EnvironmentSwitchTarget{
				EnvironmentID:  envID,
				CWD:            cwd,
				PathStyle:      env.PathStylePOSIX,
				Executor:       remoteExec,
				StandaloneBash: remoteBash,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// Build two branches: local root vs remote branch.
	u1, _ := llm.NewUserTextMessage("root", time.Now())
	if _, err := manager.AppendLLMMessage(ctx, u1); err != nil {
		t.Fatal(err)
	}
	rootLeaf, err := manager.AppendLLMMessage(ctx, mustTextTerminal(t, "root reply"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SwitchEnvironment(ctx, "offline-box", "/remote/branch"); err != nil {
		t.Fatalf("SwitchEnvironment to offline-box: %v", err)
	}
	u2, _ := llm.NewUserTextMessage("remote task", time.Now())
	if _, err := manager.AppendLLMMessage(ctx, u2); err != nil {
		t.Fatal(err)
	}
	remoteLeaf, err := manager.AppendLLMMessage(ctx, mustTextTerminal(t, "remote reply"))
	if err != nil {
		t.Fatal(err)
	}

	// Navigate back to local, mark offline-box OFFLINE, then navigate to remoteLeaf.
	if _, err := s.NavigateTree(ctx, rootLeaf.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatalf("NavigateTree to local: %v", err)
	}
	remoteOffline.Store(true)
	if _, err := s.NavigateTree(ctx, remoteLeaf.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatalf("NavigateTree to offline branch: %v", err)
	}

	// P0-3: OnEnvironmentOffline callback must have fired.
	offlineNotifyMu.Lock()
	gotEnv, gotCWD, gotErr := offlineNotifiedEnv, offlineNotifiedCWD, offlineNotifiedErr
	offlineNotifyMu.Unlock()
	if gotEnv != "offline-box" || gotCWD != "/remote/branch" || !errors.Is(gotErr, env.ErrOffline) {
		t.Fatalf("OnEnvironmentOffline = (%q, %q, %v), want (offline-box, /remote/branch, ErrOffline)", gotEnv, gotCWD, gotErr)
	}

	// P0-3: Standalone bash MUST fail closed with ErrOffline and NEVER hit localBash!
	if _, err := s.ExecuteBash(ctx, "rm -rf /should-never-run", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("ExecuteBash while offline = %v, want ErrOffline", err)
	}
	localBash.mu.Lock()
	localBashCalls := len(localBash.calls)
	localBash.mu.Unlock()
	if localBashCalls != 0 {
		t.Fatalf("SECURITY VIOLATION: local standalone bash ran %d times while active branch was offline!", localBashCalls)
	}

	// P0-3: Workspace tool fails closed (NEVER hits localExec!) while pi control tool still works
	// to switch back to local, and the next turn executes on localExec!
	res, err := s.Run(ctx, "try work and switch back")
	if err != nil || !res.Succeeded() {
		t.Fatalf("Run after offline nav = %#v, %v", res, err)
	}

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	for _, c := range gotCalls {
		if c == "local:work:call-work-offline" || c == "remote:work:call-work-offline" {
			t.Fatalf("SPLIT-BRAIN VIOLATION: workspace tool executed during offline branch: %v", gotCalls)
		}
	}
	foundPi := false
	foundRecovered := false
	for _, c := range gotCalls {
		if c == "local:pi-go:call-pi-recover" {
			foundPi = true
		}
		if c == "local:work:call-work-recovered" {
			foundRecovered = true
		}
	}
	if !foundPi || !foundRecovered {
		t.Fatalf("expected pi recovery + recovered local work call, got calls = %v", gotCalls)
	}

	// Verify tool result for call-work-offline recorded an offline error.
	sawOfflineToolErr := false
	for _, entry := range manager.Entries() {
		if msg, ok := entry.Message(); ok {
			if tr, ok := msg.(llm.ToolResultMessage); ok && tr.ToolCallID() == "call-work-offline" && tr.IsError() {
				for _, blk := range tr.Content() {
					if strings.Contains(strings.ToLower(blk.Text()), "offline") {
						sawOfflineToolErr = true
					}
				}
			}
		}
	}
	if !sawOfflineToolErr {
		t.Fatal("expected call-work-offline tool result to report offline error")
	}
}

func TestAgentSessionSwitchEnvironmentOnCommitDeferredAndPreflightFailInTool(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model, err := newAgentModel(provider.ModelSpec{Provider: "scripted", API: "scripted", ID: "scripted-1", ContextWindow: 128000, MaxTokens: 4000})
	if err != nil {
		t.Fatal(err)
	}

	// Part A (P1-9): OnCommit is NOT called if commit fails (e.g., canceled context before append),
	// and IS called once commit succeeds.
	var commitCount atomic.Int32
	switchCtx, cancelSwitch := context.WithCancel(ctx)
	localExec := &taggedNamedTool{tag: "local"}
	remoteExec := &taggedNamedTool{tag: "remote"}
	var cancelInsideSwitcher atomic.Bool
	cancelInsideSwitcher.Store(true)

	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))
	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go", false, []byte(`{"type":"object"}`))

	// Part B (P2-13g): Mid-turn SwitchEnvironment runs EnvironmentPreflight; when preflight fails,
	// it returns the error cleanly inside the pi tool call WITHOUT aborting AgentLoop!
	piBadCall, _ := llm.NewToolCallBlock("call-pi-bad", "pi-go", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{piBadCall}, mustUsage(t, 100, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	workAfterCall, _ := llm.NewToolCallBlock("call-work-after", "work", []byte(`{}`))
	turn2, err := newAssistantToolUseMessage([]llm.AssistantBlock{workAfterCall}, mustUsage(t, 120, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, turn2, mustTextTerminal(t, "continued after preflight error"))

	var s *agent.AgentSession
	var preflightErrInTool error
	toolExec := &taggedNamedTool{
		tag: "local",
		fn: func(callCtx context.Context, _, name string, _ []byte) (agent.ToolOutput, error) {
			if name == "pi-go" {
				_, preflightErrInTool = s.SwitchEnvironment(callCtx, "offline-target", "/missing")
				if preflightErrInTool != nil {
					return agent.ToolOutput{}, preflightErrInTool
				}
				return agent.ToolOutput{Text: "unexpectedly accepted"}, nil
			}
			return agent.ToolOutput{Text: "work-still-healthy"}, nil
		},
	}

	var preflightCalls atomic.Int32
	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           toolExec,
		Tools:          []provider.ToolDefinition{piDef, workDef},
		EnvironmentPreflight: func(_ context.Context, envID, cwd string) (string, error) {
			preflightCalls.Add(1)
			if envID == "offline-target" {
				return "", env.ErrOffline
			}
			if cwd == "" {
				return "/resolved/default", nil
			}
			return cwd, nil
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			if cancelInsideSwitcher.Load() {
				// Simulate cancellation right before AppendEnvironmentChangeContext commits.
				cancelSwitch()
			}
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      remoteExec,
				OnCommit: func() {
					commitCount.Add(1)
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// P1-9: commit fails because switchCtx was canceled -> OnCommit MUST NOT run!
	if _, err := s.SwitchEnvironment(switchCtx, "worker-1", "/remote/a"); err == nil {
		t.Fatal("expected SwitchEnvironment to fail on canceled context before commit")
	}
	if commitCount.Load() != 0 {
		t.Fatalf("OnCommit ran %d times despite failed commit!", commitCount.Load())
	}
	if activeEnv, _ := s.ActiveEnvironment(); activeEnv != env.LocalID {
		t.Fatalf("ActiveEnvironment mutated to %q despite failed commit", activeEnv)
	}

	// P2-13g: Mid-turn preflight rejects offline-target cleanly inside pi tool without aborting AgentLoop.
	res, err := s.Run(ctx, "attempt switch to offline target")
	if err != nil || !res.Succeeded() {
		t.Fatalf("Run should NOT abort when preflight fails in tool call: res=%#v err=%v", res, err)
	}
	if preflightCalls.Load() != 1 || !errors.Is(preflightErrInTool, env.ErrOffline) {
		t.Fatalf("preflight calls=%d err=%v, want 1 and ErrOffline", preflightCalls.Load(), preflightErrInTool)
	}
	if commitCount.Load() != 0 {
		t.Fatalf("OnCommit ran %d times on rejected preflight", commitCount.Load())
	}

	// P1-9: When commit succeeds, OnCommit runs exactly once!
	cancelInsideSwitcher.Store(false)
	if _, err := s.SwitchEnvironment(ctx, "worker-1", "/remote/b"); err != nil {
		t.Fatalf("SwitchEnvironment success: %v", err)
	}
	if commitCount.Load() != 1 {
		t.Fatalf("OnCommit count = %d, want 1", commitCount.Load())
	}
	_ = localExec
}

func TestAgentSessionMidTurnSwitchPropagatesPreflightResolvedCWD(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model, err := newAgentModel(provider.ModelSpec{Provider: "scripted", API: "scripted", ID: "scripted-1", ContextWindow: 128000, MaxTokens: 4000})
	if err != nil {
		t.Fatal(err)
	}
	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go", false, []byte(`{"type":"object"}`))
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	piCall, _ := llm.NewToolCallBlock("call-pi-use", "pi-go", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{piCall}, mustUsage(t, 100, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	workCall, _ := llm.NewToolCallBlock("call-work-remote", "work", []byte(`{}`))
	turn2, err := newAssistantToolUseMessage([]llm.AssistantBlock{workCall}, mustUsage(t, 120, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, turn2, mustTextTerminal(t, "done on remote"))

	var s *agent.AgentSession
	var midTurnResult agent.EnvironmentChangeResult
	var switcherCWD string
	remoteExec := &taggedNamedTool{tag: "remote"}
	toolExec := &taggedNamedTool{
		tag: "local",
		fn: func(callCtx context.Context, _, name string, _ []byte) (agent.ToolOutput, error) {
			if name == "pi-go" {
				var switchErr error
				midTurnResult, switchErr = s.SwitchEnvironment(callCtx, "oci", "")
				if switchErr != nil {
					return agent.ToolOutput{}, switchErr
				}
				return agent.ToolOutput{Text: "switched:" + midTurnResult.CWD}, nil
			}
			return agent.ToolOutput{Text: "unexpected local"}, nil
		},
	}

	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           toolExec,
		Tools:          []provider.ToolDefinition{piDef, workDef},
		EnvironmentPreflight: func(_ context.Context, envID, cwd string) (string, error) {
			if envID == "oci" && cwd == "" {
				return "/root/workspace", nil
			}
			return cwd, nil
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			switcherCWD = cwd
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      remoteExec,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	res, err := s.Run(ctx, "switch to oci without explicit cwd")
	if err != nil || !res.Succeeded() {
		t.Fatalf("Run failed: res=%#v err=%v", res, err)
	}
	if midTurnResult.State != "accepted" || midTurnResult.EnvironmentID != "oci" || midTurnResult.CWD != "/root/workspace" {
		t.Fatalf("midTurnResult = %+v, want accepted oci /root/workspace", midTurnResult)
	}
	if switcherCWD != "/root/workspace" {
		t.Fatalf("EnvironmentSwitcher received cwd=%q, want /root/workspace", switcherCWD)
	}
	activeEnv, activeCWD := s.ActiveEnvironment()
	if activeEnv != "oci" || activeCWD != "/root/workspace" {
		t.Fatalf("ActiveEnvironment = (%q, %q), want (oci, /root/workspace)", activeEnv, activeCWD)
	}
}
