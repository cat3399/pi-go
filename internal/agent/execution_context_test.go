package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/session"
)

func executionEnvNoticeCount(t *testing.T, req provider.Request) int {
	t.Helper()
	return strings.Count(contextRequestText(t, req), "[Execution environment]")
}

func TestExecutionEnvironmentNoticeNoOpWhenResolverNil(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)
	scripted := newScriptedProvider(t, mustTextTerminal(t, "ok"))

	s, err := agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		SystemPrompt:   "static system prompt",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	if _, err := s.Run(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	reqs := scripted.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	if got := executionEnvNoticeCount(t, reqs[0]); got != 0 {
		t.Fatalf("unexpected execution environment notice when ResolveExecutionEnvironment is nil:\n%s", contextRequestText(t, reqs[0]))
	}
	if reqs[0].SystemPrompt() != "static system prompt" {
		t.Fatalf("SystemPrompt = %q", reqs[0].SystemPrompt())
	}
}

func TestExecutionEnvironmentNoticeTurn1ManualSwitchAndKVCacheStability(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)

	toolCall1, _ := llm.NewToolCallBlock("c1", "work", []byte(`{}`))
	turn1Tool, err := newAssistantToolUseMessage([]llm.AssistantBlock{toolCall1}, mustUsage(t, 100, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t,
		turn1Tool,
		mustTextTerminal(t, "done on local 1"),
		mustTextTerminal(t, "done on local 2"),
		mustTextTerminal(t, "done on oci 1"),
		mustTextTerminal(t, "done on oci 2"),
	)
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))
	localExec := &taggedNamedTool{tag: "local"}
	ociExec := &taggedNamedTool{tag: "oci"}

	metaByEnv := map[string]agent.ExecutionEnvironmentInfo{
		env.LocalID: {
			ID:        env.LocalID,
			Driver:    env.DriverLocal,
			OS:        "darwin",
			Arch:      "arm64",
			PathStyle: env.PathStylePOSIX,
		},
		"oci": {
			ID:        "oci",
			Driver:    env.DriverSSH,
			OS:        "linux",
			Arch:      "arm64",
			PathStyle: env.PathStylePOSIX,
		},
	}

	var s *agent.AgentSession
	const staticPrompt = "stable static prompt"
	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		SystemPrompt:   staticPrompt,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{workDef},
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s.ActiveEnvironment()
			info := metaByEnv[id]
			info.ID = id
			info.CWD = cwd
			return info
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      ociExec,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// Run 1: Turn 1 (emits local notice) + Turn 2 after tool call (must NOT duplicate).
	if _, err := s.Run(ctx, "first prompt"); err != nil {
		t.Fatal(err)
	}
	// Run 2 on same env: must NOT duplicate local notice (KV-cache prefix stability).
	if _, err := s.Run(ctx, "second prompt on local"); err != nil {
		t.Fatal(err)
	}

	// Verify SwitchEnvironmentWithSource records source="user" on the persisted entry.
	res, err := s.SwitchEnvironmentWithSource(ctx, "oci", "/srv/app", "user")
	if err != nil || res.State != "completed" {
		t.Fatalf("SwitchEnvironmentWithSource = (%+v, %v)", res, err)
	}
	foundUserSource := false
	for _, entry := range manager.Entries() {
		if ch, ok := entry.EnvironmentChange(); ok && ch.EnvironmentID == "oci" && ch.CWD == "/srv/app" && ch.Source == "user" {
			foundUserSource = true
		}
		if payload, ok := entry.Payload().(session.CustomMessagePayload); ok && payload.Message.CustomType() == "pi-go.execution-context" {
			t.Fatal("pi-go.execution-context must not be persisted to session transcript")
		}
	}
	if !foundUserSource {
		t.Fatal("expected EnvironmentChange entry with source=user")
	}

	// Run 3 after manual switch to oci: emits ONE oci notice.
	if _, err := s.Run(ctx, "third prompt on oci"); err != nil {
		t.Fatal(err)
	}
	// Run 4 still on oci: zero additional notices.
	if _, err := s.Run(ctx, "fourth prompt on oci"); err != nil {
		t.Fatal(err)
	}

	reqs := scripted.Requests()
	if len(reqs) != 5 {
		t.Fatalf("requests = %d, want 5", len(reqs))
	}
	for i, req := range reqs {
		if req.SystemPrompt() != staticPrompt {
			t.Fatalf("req[%d].SystemPrompt() = %q, want %q", i, req.SystemPrompt(), staticPrompt)
		}
	}

	// req[0], req[1], req[2]: plain untouched local session stays zero-noise (0 extra notices).
	for i := 0; i < 3; i++ {
		txt := contextRequestText(t, reqs[i])
		if got := executionEnvNoticeCount(t, reqs[i]); got != 0 {
			t.Fatalf("req[%d] notice count = %d, want 0 for plain untouched local\n%s", i, got, txt)
		}
	}

	// req[3], req[4]: after manual switch to oci, exactly 1 explicit user-switch oci notice BEFORE "third prompt on oci" (and no duplicate on req[4]).
	wantOCI := "[Execution environment]\nUser switched execution environment: local (" + manager.Cwd() + ") -> oci (/srv/app) [ssh, linux/arm64, posix]"
	for i := 3; i < 5; i++ {
		txt := contextRequestText(t, reqs[i])
		if got := executionEnvNoticeCount(t, reqs[i]); got != 1 {
			t.Fatalf("req[%d] notice count = %d, want 1\n%s", i, got, txt)
		}
		if strings.Count(txt, wantOCI) != 1 {
			t.Fatalf("req[%d] expected exactly 1 user-switch oci notice %q:\n%s", i, wantOCI, txt)
		}
		if strings.Index(txt, wantOCI) > strings.Index(txt, "[User]: third prompt on oci") {
			t.Fatalf("req[%d] expected execution environment notice BEFORE user prompt:\n%s", i, txt)
		}
	}

	// Verify hidden Display:false and compact JSON fingerprint details on in-memory Agent messages.
	noticeCount := 0
	for _, msg := range s.State().Active.Messages() {
		custom, ok := msg.(agentmsg.Custom)
		if !ok || custom.CustomType() != "pi-go.execution-context" {
			continue
		}
		noticeCount++
		if custom.Display() {
			t.Fatal("pi-go.execution-context must have Display=false")
		}
		var fp map[string]any
		if err := json.Unmarshal(custom.Details(), &fp); err != nil {
			t.Fatalf("invalid execution-context details JSON: %v", err)
		}
		if _, hasID := fp["id"]; !hasID {
			t.Fatalf("details missing id: %s", string(custom.Details()))
		}
	}
	if noticeCount != 1 {
		t.Fatalf("in-memory execution-context custom messages = %d, want 1", noticeCount)
	}
}

func TestExecutionEnvironmentNoticeMidRunSwitchAndPlatformOmission(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)

	switchCall, _ := llm.NewToolCallBlock("c-switch", "pi-go", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{switchCall}, mustUsage(t, 100, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	workCall, _ := llm.NewToolCallBlock("c-work", "work", []byte(`{}`))
	turn2, err := newAssistantToolUseMessage([]llm.AssistantBlock{workCall}, mustUsage(t, 120, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, turn2, mustTextTerminal(t, "done"))

	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go", false, []byte(`{"type":"object"}`))
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	var s *agent.AgentSession
	localExec := &taggedNamedTool{
		tag: "local",
		fn: func(callCtx context.Context, _, name string, _ []byte) (agent.ToolOutput, error) {
			if name == "pi-go" {
				res, err := s.SwitchEnvironmentWithSource(callCtx, "oci", "/srv/app", "agent")
				if err != nil || res.State != "accepted" {
					return agent.ToolOutput{}, err
				}
				return agent.ToolOutput{Text: "accepted"}, nil
			}
			return agent.ToolOutput{Text: "local"}, nil
		},
	}
	ociExec := &taggedNamedTool{tag: "oci"}

	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{piDef, workDef},
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s.ActiveEnvironment()
			if id == "oci" {
				// Omit OS and Arch to verify clean formatting: "Active: oci (ssh, posix)"
				return agent.ExecutionEnvironmentInfo{
					ID:        id,
					Driver:    env.DriverSSH,
					PathStyle: env.PathStylePOSIX,
					CWD:       cwd,
				}
			}
			return agent.ExecutionEnvironmentInfo{
				ID:        id,
				Driver:    env.DriverLocal,
				OS:        "darwin",
				Arch:      "arm64",
				PathStyle: env.PathStylePOSIX,
				CWD:       cwd,
			}
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      ociExec,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	if _, err := s.Run(ctx, "switch mid-run"); err != nil {
		t.Fatal(err)
	}
	reqs := scripted.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	if executionEnvNoticeCount(t, reqs[0]) != 0 {
		t.Fatalf("turn 1 notice count = %d, want 0 for plain untouched local", executionEnvNoticeCount(t, reqs[0]))
	}
	// Agent self-switch via env use already carries target metadata in its tool result,
	// so Turn 2 and Turn 3 emit ZERO duplicate [Execution environment] user messages.
	if executionEnvNoticeCount(t, reqs[1]) != 0 {
		t.Fatalf("turn 2 after agent env use should not emit duplicate notice, got %d:\n%s", executionEnvNoticeCount(t, reqs[1]), contextRequestText(t, reqs[1]))
	}
	if executionEnvNoticeCount(t, reqs[2]) != 0 {
		t.Fatalf("turn 3 notice count = %d, want 0", executionEnvNoticeCount(t, reqs[2]))
	}
}

func TestExecutionEnvironmentNoticeBounceAgentThenUserBackToLocal(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)

	switchCall1, _ := llm.NewToolCallBlock("c-sw1", "pi-go", []byte(`{}`))
	turnSw1, err := newAssistantToolUseMessage([]llm.AssistantBlock{switchCall1}, mustUsage(t, 100, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	switchCall2, _ := llm.NewToolCallBlock("c-sw2", "pi-go", []byte(`{}`))
	turnSw2, err := newAssistantToolUseMessage([]llm.AssistantBlock{switchCall2}, mustUsage(t, 100, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t,
		turnSw1,
		mustTextTerminal(t, "now on oci 1"),
		mustTextTerminal(t, "back on local 1"),
		turnSw2,
		mustTextTerminal(t, "now on oci 2"),
		mustTextTerminal(t, "back on local 2"),
	)
	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go", false, []byte(`{"type":"object"}`))

	var s *agent.AgentSession
	toolExec := &taggedNamedTool{
		tag: "both",
		fn: func(callCtx context.Context, _, _ string, _ []byte) (agent.ToolOutput, error) {
			res, err := s.SwitchEnvironmentWithSource(callCtx, "oci", "/srv/app", "agent")
			if err != nil || res.State != "accepted" {
				return agent.ToolOutput{}, err
			}
			return agent.ToolOutput{Text: "Switched active environment to oci"}, nil
		},
	}
	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           toolExec,
		Tools:          []provider.ToolDefinition{piDef},
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s.ActiveEnvironment()
			if id == "oci" {
				return agent.ExecutionEnvironmentInfo{ID: id, Driver: env.DriverSSH, OS: "linux", Arch: "arm64", PathStyle: env.PathStylePOSIX, CWD: cwd}
			}
			return agent.ExecutionEnvironmentInfo{ID: id, Driver: env.DriverLocal, OS: "darwin", Arch: "arm64", PathStyle: env.PathStylePOSIX, CWD: cwd}
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			return agent.EnvironmentSwitchTarget{EnvironmentID: envID, CWD: cwd, PathStyle: env.PathStylePOSIX, Executor: toolExec}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// Run 1: Agent switches local -> oci (0 notices).
	if _, err := s.Run(ctx, "agent go oci 1"); err != nil {
		t.Fatal(err)
	}
	// User manually switches oci -> local (must emit explicit user switch BEFORE user prompt).
	if _, err := s.SwitchEnvironmentWithSource(ctx, env.LocalID, manager.Cwd(), "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(ctx, "user back local 1"); err != nil {
		t.Fatal(err)
	}
	// Run 3: Agent switches local -> oci again (still 1 notice total in messages, no duplicate).
	if _, err := s.Run(ctx, "agent go oci 2"); err != nil {
		t.Fatal(err)
	}
	// User manually switches oci -> local AGAIN (must NOT be swallowed even though last notice in messages was local!).
	if _, err := s.SwitchEnvironmentWithSource(ctx, env.LocalID, manager.Cwd(), "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(ctx, "user back local 2"); err != nil {
		t.Fatal(err)
	}

	reqs := scripted.Requests()
	if len(reqs) != 6 {
		t.Fatalf("requests = %d, want 6", len(reqs))
	}
	wantBackLocal := "[Execution environment]\nUser switched execution environment: oci (/srv/app) -> local (" + manager.Cwd() + ") [local, darwin/arm64, posix]"
	if executionEnvNoticeCount(t, reqs[1]) != 0 {
		t.Fatalf("req[1] after agent switch 1 should have 0 notices:\n%s", contextRequestText(t, reqs[1]))
	}
	txt2 := contextRequestText(t, reqs[2])
	if executionEnvNoticeCount(t, reqs[2]) != 1 || !strings.Contains(txt2, wantBackLocal) || strings.Index(txt2, wantBackLocal) > strings.Index(txt2, "[User]: user back local 1") {
		t.Fatalf("req[2] missing pre-user switch back to local:\n%s", txt2)
	}
	if executionEnvNoticeCount(t, reqs[4]) != 1 {
		t.Fatalf("req[4] after agent switch 2 should stay at 1 notice:\n%s", contextRequestText(t, reqs[4]))
	}
	txt5 := contextRequestText(t, reqs[5])
	if executionEnvNoticeCount(t, reqs[5]) != 2 || strings.Count(txt5, wantBackLocal) != 2 || strings.LastIndex(txt5, wantBackLocal) > strings.Index(txt5, "[User]: user back local 2") {
		t.Fatalf("req[5] swallowed second user switch back to local or misplaced it:\n%s", txt5)
	}
}

func TestExecutionEnvironmentNoticePostHandoffAndReopen(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()
	sessionDir := t.TempDir()
	manager, err := session.CreateSessionManager(cwd, sessionDir, session.NewSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sessionFile, ok := manager.SessionFile()
	if !ok {
		t.Fatal("expected persisted session file")
	}
	model := handoffModel(t)

	handoffCall, _ := llm.NewToolCallBlock("c-handoff", "work", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{handoffCall}, mustUsage(t, 1000, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	workCall, _ := llm.NewToolCallBlock("c-work", "work", []byte(`{}`))
	turn2, err := newAssistantToolUseMessage([]llm.AssistantBlock{workCall}, mustUsage(t, 1200, 20), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, turn2, mustTextTerminal(t, "done after handoff"))
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	var s *agent.AgentSession
	exec := &taggedNamedTool{
		tag: "oci",
		fn: func(callCtx context.Context, id, _ string, _ []byte) (agent.ToolOutput, error) {
			if id == "c-handoff" {
				res, err := s.RequestContextChange(callCtx, agent.ContextChangeRequest{
					ID:      "h1",
					Mode:    "handoff",
					Handoff: "active env oci at /srv/app; continue testing",
				})
				if err != nil || res.State != "accepted" {
					return agent.ToolOutput{}, err
				}
				return agent.ToolOutput{Text: "handoff accepted"}, nil
			}
			return agent.ToolOutput{Text: "ok"}, nil
		},
	}

	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           exec,
		Tools:          []provider.ToolDefinition{workDef},
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s.ActiveEnvironment()
			return agent.ExecutionEnvironmentInfo{
				ID:        id,
				Driver:    env.DriverSSH,
				OS:        "linux",
				Arch:      "arm64",
				PathStyle: env.PathStylePOSIX,
				CWD:       cwd,
			}
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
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
	if _, err := s.SwitchEnvironment(ctx, "oci", "/srv/app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(ctx, "do work then handoff"); err != nil {
		t.Fatal(err)
	}
	reqs := scripted.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	// Turn 1: initial window -> 1 notice.
	if executionEnvNoticeCount(t, reqs[0]) != 1 {
		t.Fatalf("turn 1 notice count = %d, want 1", executionEnvNoticeCount(t, reqs[0]))
	}
	// Turn 2: fresh post-handoff window -> exactly 1 fresh notice!
	if executionEnvNoticeCount(t, reqs[1]) != 1 {
		t.Fatalf("post-handoff turn 2 notice count = %d, want 1\n%s", executionEnvNoticeCount(t, reqs[1]), contextRequestText(t, reqs[1]))
	}
	if !strings.Contains(contextRequestText(t, reqs[1]), "Current: oci (ssh, linux/arm64, posix)") {
		t.Fatalf("post-handoff turn 2 missing oci notice:\n%s", contextRequestText(t, reqs[1]))
	}
	// Turn 3: still in post-handoff window -> still 1 notice (cache-stable).
	if executionEnvNoticeCount(t, reqs[2]) != 1 {
		t.Fatalf("post-handoff turn 3 notice count = %d, want 1", executionEnvNoticeCount(t, reqs[2]))
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Reopen from disk in a brand-new SessionManager + AgentSession -> emits notice ONCE on Turn 1, then stays stable.
	reopenedManager, err := session.OpenSessionManager(sessionFile, sessionDir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer reopenedManager.Close()
	scripted2 := newScriptedProvider(t, mustTextTerminal(t, "reopened 1"), mustTextTerminal(t, "reopened 2"))
	var s2 *agent.AgentSession
	s2, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted2,
		SessionManager: reopenedManager,
		Model:          model,
		Tool:           exec,
		Tools:          []provider.ToolDefinition{workDef},
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s2.ActiveEnvironment()
			return agent.ExecutionEnvironmentInfo{
				ID:        id,
				Driver:    env.DriverSSH,
				OS:        "linux",
				Arch:      "arm64",
				PathStyle: env.PathStylePOSIX,
				CWD:       cwd,
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close(ctx)
	if _, err := s2.Run(ctx, "after reopen 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Run(ctx, "after reopen 2"); err != nil {
		t.Fatal(err)
	}
	reqs2 := scripted2.Requests()
	if len(reqs2) != 2 {
		t.Fatalf("reopened requests = %d, want 2", len(reqs2))
	}
	if executionEnvNoticeCount(t, reqs2[0]) != 1 || executionEnvNoticeCount(t, reqs2[1]) != 1 {
		t.Fatalf("reopened notice counts = (%d, %d), want (1, 1)", executionEnvNoticeCount(t, reqs2[0]), executionEnvNoticeCount(t, reqs2[1]))
	}
}

func TestExecutionEnvironmentNoticeOfflineOpenNavigateTreeAndRecovery(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	if _, err := manager.AppendEnvironmentChangeContext(ctx, "oci", "/srv/app", env.PathStylePOSIX); err != nil {
		t.Fatal(err)
	}
	model := sessionTestModel(t)
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))
	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go", false, []byte(`{"type":"object"}`))

	workCall, _ := llm.NewToolCallBlock("c-work-offline", "work", []byte(`{}`))
	piCall, _ := llm.NewToolCallBlock("c-pi-switch", "pi-go", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{workCall, piCall}, mustUsage(t, 100, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t,
		mustTextTerminal(t, "still offline"),
		turn1,
		mustTextTerminal(t, "now online on local"),
	)

	var s *agent.AgentSession
	var localWorkCalls atomic.Int32
	localBash := &fakeStandaloneBash{}
	localExec := &taggedNamedTool{
		tag: "local",
		fn: func(callCtx context.Context, _, name string, _ []byte) (agent.ToolOutput, error) {
			if name == "pi-go" {
				res, err := s.SwitchEnvironmentWithSource(callCtx, env.LocalID, manager.Cwd(), "agent")
				if err != nil {
					return agent.ToolOutput{}, err
				}
				return agent.ToolOutput{Text: "switched:" + res.State}, nil
			}
			localWorkCalls.Add(1)
			return agent.ToolOutput{Text: "local-ok"}, nil
		},
	}

	// Open session directly in InitialActiveEnvOffline mode (matching Wave 3C open path).
	s, err = agent.NewSession(agent.SessionConfig{
		Provider:                      scripted,
		SessionManager:                manager,
		Model:                         model,
		Tool:                          localExec,
		Tools:                         []provider.ToolDefinition{workDef, piDef},
		StandaloneBash:                localBash,
		ResolveStandaloneBash:         func(context.Context) (agent.StandaloneBashExecutor, error) { return localBash, nil },
		InitialActiveEnvOffline:       true,
		InitialActiveEnvOfflineReason: "ssh host unreachable",
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s.ActiveEnvironment()
			if id == env.LocalID {
				return agent.ExecutionEnvironmentInfo{ID: id, Driver: env.DriverLocal, OS: "darwin", Arch: "arm64", PathStyle: env.PathStylePOSIX, CWD: cwd}
			}
			return agent.ExecutionEnvironmentInfo{ID: id, Driver: env.DriverSSH, PathStyle: env.PathStylePOSIX, CWD: cwd}
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			if envID == "oci" {
				return agent.EnvironmentSwitchTarget{}, env.ErrOffline
			}
			return agent.EnvironmentSwitchTarget{
				EnvironmentID:  envID,
				CWD:            cwd,
				PathStyle:      env.LocalPathStyle(),
				Executor:       localExec,
				StandaloneBash: localBash,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	offline, reason := s.ActiveEnvironmentOffline()
	if !offline || reason != "ssh host unreachable" {
		t.Fatalf("ActiveEnvironmentOffline() = (%v, %q), want (true, %q)", offline, reason, "ssh host unreachable")
	}

	// Standalone bash MUST fail closed with env.ErrOffline even when ResolveStandaloneBash is configured!
	if _, err := s.ExecuteBash(ctx, "echo should-not-run", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("ExecuteBash while initially offline = %v, want env.ErrOffline", err)
	}
	if len(localBash.calls) != 0 {
		t.Fatalf("local standalone bash ran while initially offline: %v", localBash.calls)
	}

	// Run 1 while offline: emits ONE offline notice.
	if _, err := s.Run(ctx, "check status"); err != nil {
		t.Fatal(err)
	}
	// Run 2 while still offline: Turn 1 must NOT repeat offline notice; work fails closed, pi-go switches to local; Turn 2 emits online local notice!
	if _, err := s.Run(ctx, "try work and switch"); err != nil {
		t.Fatal(err)
	}
	if localWorkCalls.Load() != 0 {
		t.Fatalf("workspace tool executed %d times while offline", localWorkCalls.Load())
	}
	if offline, reason = s.ActiveEnvironmentOffline(); offline || reason != "" {
		t.Fatalf("ActiveEnvironmentOffline after recovery = (%v, %q), want (false, \"\")", offline, reason)
	}

	reqs := scripted.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	wantOffline := "[Execution environment]\noci is currently offline (ssh host unreachable)\nWorking directory: /srv/app\nWorkspace tools are currently unavailable; use the pi-go tool ([\"env\", \"list\"] / [\"env\", \"use\", ...]) to switch environments."
	req0Text := contextRequestText(t, reqs[0])
	if executionEnvNoticeCount(t, reqs[0]) != 1 || !strings.Contains(req0Text, wantOffline) || strings.Index(req0Text, wantOffline) > strings.Index(req0Text, "[User]: check status") {
		t.Fatalf("req[0] missing pre-user offline notice:\n%s", req0Text)
	}
	// req[1] (still offline before pi-go commits): zero duplicate offline notice!
	if executionEnvNoticeCount(t, reqs[1]) != 1 {
		t.Fatalf("req[1] duplicated offline notice:\n%s", contextRequestText(t, reqs[1]))
	}
	// req[2] (after agent's own pi-go env use local): agent already acknowledged recovery via tool result, no redundant notice!
	if executionEnvNoticeCount(t, reqs[2]) != 1 {
		t.Fatalf("req[2] after agent env use recovery should not duplicate notice:\n%s", contextRequestText(t, reqs[2]))
	}
}

func TestExecutionEnvironmentNoticeAfterNavigateTreeOnlineAndOffline(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	scripted := newScriptedProvider(t,
		mustTextTerminal(t, "answer on online oci branch"),
		mustTextTerminal(t, "answer on offline oci branch"),
	)
	localExec := &taggedNamedTool{tag: "local"}
	ociExec := &taggedNamedTool{tag: "oci"}
	var ociOffline atomic.Bool

	var s *agent.AgentSession
	s, err := agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{workDef},
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s.ActiveEnvironment()
			if id == env.LocalID {
				return agent.ExecutionEnvironmentInfo{ID: id, Driver: env.DriverLocal, OS: "darwin", Arch: "arm64", PathStyle: env.PathStylePOSIX, CWD: cwd}
			}
			return agent.ExecutionEnvironmentInfo{ID: id, Driver: env.DriverSSH, OS: "linux", Arch: "arm64", PathStyle: env.PathStylePOSIX, CWD: cwd}
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			if envID == "oci" && ociOffline.Load() {
				return agent.EnvironmentSwitchTarget{}, errors.New("worker disconnected")
			}
			exec := localExec
			if envID != env.LocalID {
				exec = ociExec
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

	// Build local root -> oci branch.
	u1, _ := llm.NewUserTextMessage("root msg", agentTestEpoch)
	if _, err := manager.AppendLLMMessage(ctx, u1); err != nil {
		t.Fatal(err)
	}
	localLeaf, err := manager.AppendLLMMessage(ctx, mustTextTerminal(t, "local reply"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SwitchEnvironment(ctx, "oci", "/srv/app"); err != nil {
		t.Fatal(err)
	}
	u2, _ := llm.NewUserTextMessage("oci msg", agentTestEpoch)
	if _, err := manager.AppendLLMMessage(ctx, u2); err != nil {
		t.Fatal(err)
	}
	ociLeaf, err := manager.AppendLLMMessage(ctx, mustTextTerminal(t, "oci reply"))
	if err != nil {
		t.Fatal(err)
	}

	// Navigate to local, then navigate to oci (ONLINE), then prompt -> must emit online oci notice.
	if _, err := s.NavigateTree(ctx, localLeaf.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NavigateTree(ctx, ociLeaf.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(ctx, "online oci turn"); err != nil {
		t.Fatal(err)
	}

	// Navigate to local, mark oci OFFLINE, then navigate to ociLeaf -> must enter offline mode and emit offline oci notice!
	if _, err := s.NavigateTree(ctx, localLeaf.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatal(err)
	}
	ociOffline.Store(true)
	if _, err := s.NavigateTree(ctx, ociLeaf.ID(), agent.NavigateTreeOptions{}); err != nil {
		t.Fatal(err)
	}
	if offline, reason := s.ActiveEnvironmentOffline(); !offline || reason != "worker disconnected" {
		t.Fatalf("ActiveEnvironmentOffline after offline NavigateTree = (%v, %q), want (true, %q)", offline, reason, "worker disconnected")
	}
	if _, err := s.Run(ctx, "offline oci turn"); err != nil {
		t.Fatal(err)
	}

	reqs := scripted.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if executionEnvNoticeCount(t, reqs[0]) != 1 || !strings.Contains(contextRequestText(t, reqs[0]), "Current: oci (ssh, linux/arm64, posix)") {
		t.Fatalf("online NavigateTree request missing online oci notice:\n%s", contextRequestText(t, reqs[0]))
	}
	if executionEnvNoticeCount(t, reqs[1]) != 1 || !strings.Contains(contextRequestText(t, reqs[1]), "oci is currently offline (worker disconnected)") {
		t.Fatalf("offline NavigateTree request missing offline oci notice:\n%s", contextRequestText(t, reqs[1]))
	}
}

func TestGenerateSessionTitleDoesNotEmitExecutionNoticeOrMutateParentSession(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)
	scripted := newScriptedProvider(t,
		mustTextTerminal(t, "initial local answer"),
		mustTextTerminal(t, "Deploy service on OCI"),
		mustTextTerminal(t, "oci follow-up answer"),
	)
	localExec := &taggedNamedTool{tag: "local"}
	ociExec := &taggedNamedTool{tag: "oci"}
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	var s *agent.AgentSession
	s, err := agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{workDef},
		ResolveExecutionEnvironment: func() agent.ExecutionEnvironmentInfo {
			id, cwd := s.ActiveEnvironment()
			drv := env.DriverLocal
			if id != env.LocalID {
				drv = env.DriverSSH
			}
			return agent.ExecutionEnvironmentInfo{ID: id, Driver: drv, OS: "linux", Arch: "arm64", PathStyle: env.PathStylePOSIX, CWD: cwd}
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			return agent.EnvironmentSwitchTarget{EnvironmentID: envID, CWD: cwd, PathStyle: env.PathStylePOSIX, Executor: ociExec}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	// Turn 1 on local -> puts local execution-context in parent s.loop.
	if _, err := s.Run(ctx, "inspect deployment"); err != nil {
		t.Fatal(err)
	}
	// Switch idle to oci -> parent s.loop still has local as last execution-context.
	if _, err := s.SwitchEnvironment(ctx, "oci", "/srv/app"); err != nil {
		t.Fatal(err)
	}

	parentMsgsBefore := s.State().Active.Messages()
	entriesBefore := len(manager.Entries())

	// GenerateSessionTitle MUST NOT trigger prepareExecutionEnvironmentNotice or mutate parent s.loop!
	title, err := s.GenerateSessionTitle(ctx)
	if err != nil {
		t.Fatalf("GenerateSessionTitle: %v", err)
	}
	if title.Title != "Deploy service on OCI" {
		t.Fatalf("title = %q", title.Title)
	}
	parentMsgsAfter := s.State().Active.Messages()
	if len(parentMsgsAfter) != len(parentMsgsBefore) {
		t.Fatalf("GenerateSessionTitle mutated parent loop messages: before=%d after=%d", len(parentMsgsBefore), len(parentMsgsAfter))
	}
	if len(manager.Entries()) != entriesBefore {
		t.Fatalf("GenerateSessionTitle persisted transcript entries: before=%d after=%d", entriesBefore, len(manager.Entries()))
	}
	// The title request (req[1]) must NOT have had an oci notice appended!
	reqs := scripted.Requests()
	if strings.Contains(contextRequestText(t, reqs[1]), "Current: oci") {
		t.Fatalf("GenerateSessionTitle unexpectedly triggered oci execution-context notice:\n%s", contextRequestText(t, reqs[1]))
	}

	// Next real turn MUST now emit the oci notice cleanly BEFORE "continue on oci"!
	if _, err := s.Run(ctx, "continue on oci"); err != nil {
		t.Fatal(err)
	}
	reqs = scripted.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	req2Text := contextRequestText(t, reqs[2])
	if !strings.Contains(req2Text, "Current: oci (ssh, linux/arm64, posix)") || strings.Index(req2Text, "Current: oci") > strings.Index(req2Text, "[User]: continue on oci") {
		t.Fatalf("real turn after GenerateSessionTitle missing pre-user oci notice:\n%s", req2Text)
	}
}

func TestReloadDoesNotOverwriteConcurrentSwitchEnvironment(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	workCall, _ := llm.NewToolCallBlock("c-after-reload", "work", []byte(`{}`))
	turn1, err := newAssistantToolUseMessage([]llm.AssistantBlock{workCall}, mustUsage(t, 100, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	scripted := newScriptedProvider(t, turn1, mustTextTerminal(t, "finished"))

	var mu sync.Mutex
	var calls []string
	envAExec := &taggedNamedTool{tag: "env-A", calls: &calls, mu: &mu}
	envBExec := &taggedNamedTool{tag: "env-B", calls: &calls, mu: &mu}
	envBReloadedExec := &taggedNamedTool{tag: "env-B-reloaded", calls: &calls, mu: &mu}

	reloadEntered := make(chan struct{})
	switchDone := make(chan struct{})
	var reloadAttempts atomic.Int32
	var s *agent.AgentSession

	s, err = agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           envAExec,
		Tools:          []provider.ToolDefinition{workDef},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           cwd,
				PathStyle:     env.PathStylePOSIX,
				Executor:      envBExec,
			}, nil
		},
		ReloadTools: func(_ context.Context) (agent.ToolRuntime, error) {
			attempt := reloadAttempts.Add(1)
			activeEnv, _ := s.ActiveEnvironment()
			if attempt == 1 {
				// Signal test that ReloadTools sampled env A, then block until
				// SwitchEnvironment commits env B concurrently!
				close(reloadEntered)
				<-switchDone
				return agent.ToolRuntime{
					Executor: envAExec,
					Tools:    []provider.ToolDefinition{workDef},
				}, nil
			}
			// Retry must see env B and rebuild env B's executor.
			if activeEnv != "env-b" {
				t.Errorf("ReloadTools retry saw activeEnv=%q, want env-b", activeEnv)
			}
			return agent.ToolRuntime{
				Executor: envBReloadedExec,
				Tools:    []provider.ToolDefinition{workDef},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	reloadErrCh := make(chan error, 1)
	go func() {
		reloadErrCh <- s.Reload(ctx, agent.ReloadOptions{})
	}()

	select {
	case <-reloadEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("ReloadTools did not start")
	}

	if res, err := s.SwitchEnvironment(ctx, "env-b", "/srv/b"); err != nil || res.State != "completed" {
		t.Fatalf("concurrent SwitchEnvironment = (%+v, %v)", res, err)
	}
	close(switchDone)

	select {
	case err := <-reloadErrCh:
		if err != nil {
			t.Fatalf("Reload() = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reload() did not complete")
	}

	if got := reloadAttempts.Load(); got != 2 {
		t.Fatalf("ReloadTools attempts = %d, want 2 (retried after concurrent env switch)", got)
	}

	// Verify active executor is env B's reloaded executor, NEVER stale env A!
	if _, err := s.Run(ctx, "run tool after reload"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotCalls) != 1 || gotCalls[0] != "env-B-reloaded:work:c-after-reload" {
		t.Fatalf("tool calls after concurrent Reload+SwitchEnvironment = %v, want [env-B-reloaded:work:c-after-reload]", gotCalls)
	}
}

func TestRestoreSelectedTreeLeafSyncsEnvironmentOnEditAndResendRollback(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := sessionTestModel(t)
	workDef, _ := provider.NewToolDefinition("work", "work", false, []byte(`{"type":"object"}`))

	localExec := &taggedNamedTool{tag: "local"}
	ociExec := &taggedNamedTool{tag: "oci"}
	var rejectBeforeStart atomic.Bool

	s, err := agent.NewSession(agent.SessionConfig{
		Provider:       newScriptedProvider(t),
		SessionManager: manager,
		Model:          model,
		Tool:           localExec,
		Tools:          []provider.ToolDefinition{workDef},
		Hooks: agent.Hooks{
			BeforeAgentStart: func(context.Context, agent.BeforeAgentStartEvent) (agent.BeforeAgentStartResult, error) {
				if rejectBeforeStart.Load() {
					return agent.BeforeAgentStartResult{}, errors.New("abort resend after tree transition")
				}
				return agent.BeforeAgentStartResult{}, nil
			},
		},
		EnvironmentSwitcher: func(_ context.Context, envID, cwd string) (agent.EnvironmentSwitchTarget, error) {
			exec := localExec
			if envID != env.LocalID {
				exec = ociExec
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

	// Build branch: local u1 -> a1 -> switch to oci -> u2 -> a2.
	u1, _ := llm.NewUserTextMessage("original local prompt", agentTestEpoch)
	u1Entry, err := manager.AppendLLMMessage(ctx, u1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AppendLLMMessage(ctx, mustTextTerminal(t, "local reply")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SwitchEnvironment(ctx, "oci", "/srv/app"); err != nil {
		t.Fatal(err)
	}
	u2, _ := llm.NewUserTextMessage("oci prompt", agentTestEpoch)
	if _, err := manager.AppendLLMMessage(ctx, u2); err != nil {
		t.Fatal(err)
	}
	ociLeaf, err := manager.AppendLLMMessage(ctx, mustTextTerminal(t, "oci reply"))
	if err != nil {
		t.Fatal(err)
	}

	// Trigger EditAndResend on u1 (which moves leaf back to local root), then fail in BeforeAgentStart to force rollback!
	rejectBeforeStart.Store(true)
	if _, err := s.EditAndResendWithOptions(ctx, u1Entry.ID(), "edited local prompt", agent.PromptOptions{}); err == nil {
		t.Fatal("expected EditAndResendWithOptions to fail in BeforeAgentStart")
	}

	// Both the tree leaf AND the active execution environment must be restored to oci!
	gotLeaf, ok := manager.LeafID()
	if !ok || gotLeaf != ociLeaf.ID() {
		t.Fatalf("LeafID after rollback = (%q, %v), want %q", gotLeaf, ok, ociLeaf.ID())
	}
	gotEnv, gotCWD := s.ActiveEnvironment()
	if gotEnv != "oci" || gotCWD != "/srv/app" {
		t.Fatalf("ActiveEnvironment after EditAndResend rollback = (%q, %q), want (oci, /srv/app)", gotEnv, gotCWD)
	}
}

func TestContextHandoffAndReminderPromptsAvoidStaleCLIWordingAndIncludeMultiEnvGuidance(t *testing.T) {
	ctx := context.Background()
	manager := newSessionManager(t)
	model := handoffModel(t)
	piDef, _ := provider.NewToolDefinition("pi-go", "pi-go", false, []byte(`{"type":"object"}`))

	// 1. Manual compaction prompt + failure message when agent doesn't submit handoff.
	scripted := newScriptedProvider(t, mustTextTerminal(t, "I forgot to call the handoff tool"))
	s, err := agent.NewSession(agent.SessionConfig{
		Provider:       scripted,
		SessionManager: manager,
		Model:          model,
		Tool:           &taggedNamedTool{tag: "pi-go"},
		Tools:          []provider.ToolDefinition{piDef},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	u1, _ := llm.NewUserTextMessage("seed", agentTestEpoch)
	if _, err := manager.AppendLLMMessage(ctx, u1); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadMessagesFromSession(); err != nil {
		t.Fatal(err)
	}

	_, compactErr := s.Compact(ctx, "")
	if compactErr == nil {
		t.Fatal("expected error when agent ends without submitting handoff")
	}
	if strings.Contains(compactErr.Error(), "through the CLI") {
		t.Fatalf("compaction error still contains stale CLI wording: %v", compactErr)
	}
	if !strings.Contains(compactErr.Error(), "agent ended without submitting a context handoff") {
		t.Fatalf("unexpected compaction error: %v", compactErr)
	}
	promptText := contextRequestText(t, scripted.Requests()[0])
	if strings.Contains(promptText, "through the CLI") {
		t.Fatalf("manual handoff prompt still contains stale CLI wording:\n%s", promptText)
	}
	if !strings.Contains(promptText, "execution environments") {
		t.Fatalf("manual handoff prompt missing multi-environment guidance:\n%s", promptText)
	}

	// 2. Early & urgent auto-reminder prompts include multi-environment guidance and preserve key substrings.
	earlyManager := newSessionManager(t)
	call1, _ := llm.NewToolCallBlock("c1", "pi-go", []byte(`{}`))
	step1, err := newAssistantToolUseMessage([]llm.AssistantBlock{call1}, mustUsage(t, 95000, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	call2, _ := llm.NewToolCallBlock("c2", "pi-go", []byte(`{}`))
	step2, err := newAssistantToolUseMessage([]llm.AssistantBlock{call2}, mustUsage(t, 115000, 10), agentTestEpoch)
	if err != nil {
		t.Fatal(err)
	}
	autoScripted := newScriptedProvider(t, step1, step2, mustTextTerminal(t, "done"))
	autoSession, err := agent.NewSession(agent.SessionConfig{
		Provider:       autoScripted,
		SessionManager: earlyManager,
		Model:          model,
		Tool:           &taggedNamedTool{tag: "pi-go"},
		Tools:          []provider.ToolDefinition{piDef},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer autoSession.Close(ctx)

	if _, err := autoSession.Run(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	autoReqs := autoScripted.Requests()
	if len(autoReqs) != 3 {
		t.Fatalf("auto reminder requests = %d, want 3", len(autoReqs))
	}
	earlyText := contextRequestText(t, autoReqs[1])
	if !strings.Contains(earlyText, "tokens remaining.") || !strings.Contains(earlyText, "execution environments") {
		t.Fatalf("early reminder missing expected content:\n%s", earlyText)
	}
	urgentText := contextRequestText(t, autoReqs[2])
	if !strings.Contains(urgentText, "at or below the handoff threshold") || strings.Count(urgentText, "execution environments") < 2 {
		t.Fatalf("urgent reminder missing expected content:\n%s", urgentText)
	}
}
