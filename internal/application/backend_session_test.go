package application

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/session"
)

// The test executable plays the remote process. Only that process owns the
// remote history file. The host runs its normal stdio + application paths.
func init() {
	if os.Getenv("PI_ACP_FIXTURE") != "yes" || len(os.Args) < 2 {
		return
	}
	switch os.Args[1] {
	case "models":
		fmt.Println("test/a\ntest/b")
	case "acp":
		serveFixture()
	default:
		return
	}
	os.Exit(0)
}

func serveFixture() {
	type obj = map[string]any
	enc := json.NewEncoder(os.Stdout)
	send := func(m obj) {
		m["jsonrpc"] = "2.0"
		if err := enc.Encode(m); err != nil {
			os.Exit(2)
		}
	}
	reply := func(id int, data any) { send(obj{"id": id, "result": data}) }
	update := func(u obj) {
		send(obj{"method": "session/update", "params": obj{"sessionId": "opaque:id", "update": u}})
	}
	chunk := func(kind, text string) {
		update(obj{"sessionUpdate": kind + "_chunk", "content": obj{"type": "text", "text": text}})
	}
	model := "test/a"
	config := func() obj {
		return obj{"sessionId": "opaque:id", "configOptions": []any{obj{"category": "model", "id": "m", "currentValue": model, "options": []any{obj{"value": "test/a"}, obj{"value": "test/b"}}}}}
	}
	tool := func(status string, live bool) {
		kind := "tool_call"
		if live && status == "completed" {
			kind = "tool_call_update"
		}
		update(obj{"sessionUpdate": kind, "kind": "edit", "status": status, "toolCallId": "c1", "title": "change file", "rawInput": obj{"path": "sample"}, "content": []any{obj{"type": "diff", "path": "sample", "newText": "hello"}}})
	}
	var waiting int
	sessionID := "opaque:id"
	sessionCaps := obj{"close": obj{}}
	if os.Getenv("PI_ACP_FIXTURE_DELETE") == "yes" {
		sessionCaps["delete"] = obj{}
	}
	if os.Getenv("PI_ACP_FIXTURE_FORK") == "yes" {
		sessionCaps["fork"] = obj{}
	}
	if capture := os.Getenv("PI_ACP_FIXTURE_CAPTURE"); capture != "" {
		payload := obj{
			"PI_BACKEND":           os.Getenv("PI_BACKEND"),
			"PI_SESSION_ID":        os.Getenv("PI_SESSION_ID"),
			"PI_SESSION_AGENT_DIR": os.Getenv("PI_SESSION_AGENT_DIR"),
			"PI_EXECUTABLE":        os.Getenv("PI_EXECUTABLE"),
			"PI_SESSION_FILE":      os.Getenv("PI_SESSION_FILE"),
			"PI_MODEL":             os.Getenv("PI_MODEL"),
			"PI_REASONING_LEVEL":   os.Getenv("PI_REASONING_LEVEL"),
			"OPENCODE_CONFIG":      os.Getenv("OPENCODE_CONFIG_CONTENT"),
		}
		if data, err := json.Marshal(payload); err == nil {
			_ = os.WriteFile(capture, data, 0600)
		}
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var m struct {
			ID     int
			Method string
			Params struct {
				ConfigID, SessionID, Value string
				Prompt                     []struct{ Text string }
			}
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			os.Exit(2)
		}
		switch m.Method {
		case "initialize":
			reply(m.ID, obj{"protocolVersion": 1, "agentCapabilities": obj{"loadSession": true, "sessionCapabilities": sessionCaps}, "agentInfo": obj{"name": "OpenCode", "version": "test"}})
		case "session/new":
			reply(m.ID, config())
		case "session/load":
			if m.Params.SessionID != sessionID && m.Params.SessionID != "opaque:forked" {
				os.Exit(3)
			}
			sessionID = m.Params.SessionID
			if data, err := os.ReadFile("remote"); err == nil {
				chunk("user_message", string(data))
				chunk("agent_thought", "think")
				tool("completed", false)
				chunk("agent_message", "hello")
			}
			reply(m.ID, obj{"sessionId": sessionID, "configOptions": config()["configOptions"]})
		case "session/fork":
			reply(m.ID, obj{"sessionId": "opaque:forked", "configOptions": config()["configOptions"]})
		case "session/delete":
			if marker := os.Getenv("PI_ACP_FIXTURE_DELETED"); marker != "" {
				_ = os.WriteFile(marker, []byte(m.Params.SessionID), 0600)
			}
			reply(m.ID, obj{})
		case "session/set_config_option":
			if m.Params.ConfigID != "m" {
				os.Exit(4)
			}
			model = m.Params.Value
			reply(m.ID, config())
		case "session/prompt":
			value := m.Params.Prompt[0].Text
			switch value {
			case "wait":
				waiting = m.ID
				chunk("agent_thought", "waiting")
			case "finish-wait-now":
				reply(m.ID, obj{"stopReason": "end_turn"})
			case "disconnected":
				os.Exit(5)
			default:
				if logPath := os.Getenv("PI_ACP_FIXTURE_PROMPTS"); logPath != "" {
					if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
						_, _ = fmt.Fprintln(f, value)
						_ = f.Close()
					}
				}
				if os.WriteFile("remote", []byte(value), 0600) != nil {
					os.Exit(6)
				}
				update(obj{"sessionUpdate": "user_message_chunk", "messageId": "remote-u1", "content": obj{"type": "text", "text": value}})
				chunk("agent_thought", "thi")
				chunk("agent_thought", "nk")
				tool("in_progress", true)
				tool("completed", true)
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "remote-a1", "content": obj{"type": "text", "text": "he"}})
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "remote-a1", "content": obj{"type": "text", "text": "llo"}})
				if value == "slow" {
					time.Sleep(150 * time.Millisecond)
				}
				update(obj{"sessionUpdate": "usage_update", "used": 26, "size": 1000, "cost": obj{"amount": 0, "currency": "credits"}})
				reply(m.ID, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 21, "outputTokens": 5}})
			}
		case "session/cancel":
			reply(waiting, obj{"stopReason": "cancelled"})
		case "session/close":
			reply(m.ID, obj{})
		}
	}
}

func fixtureBackend(t *testing.T) (*Service, BackendSettings) {
	t.Helper()
	t.Setenv("PI_ACP_FIXTURE", "yes")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "opencode")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	if err = os.Link(exe, path); err != nil {
		data, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	settings := BackendSettings{Enabled: true, Executable: path, DefaultModel: "test/b"}
	s := backendService(t, app.ProductionConfig{AgentDir: t.TempDir(), WorkingDir: t.TempDir()}, false)
	if err = s.SaveBackend("opencode", settings); err != nil {
		t.Fatal(err)
	}
	return s, settings
}

func backendService(t *testing.T, p app.ProductionConfig, native bool) *Service {
	t.Helper()
	s, err := NewService(ServiceOptions{Production: p, DisableReaper: true, NativeOnly: native})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestExternalSessionReplayAndConfiguration(t *testing.T) {
	ctx := t.Context()
	s, settings := fixtureBackend(t)
	probe, err := s.ProbeBackend(ctx, "opencode", "")
	if err != nil || !probe.LoadSession || len(probe.Models) != 2 {
		t.Fatalf("probe=%+v %v", probe, err)
	}
	options := NewSessionOptions{Backend: "opencode", CWD: s.DefaultCWD(), ModelID: "unavailable"}
	if _, err := s.NewSession(ctx, options); err == nil {
		t.Fatal("silently changed model")
	}
	options.ModelID = ""
	state, err := s.NewSession(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	id := state.SessionID
	if state.Backend.Model != "test/b" || !backendID(id) {
		t.Fatalf("new %+v", state)
	}
	if _, err = s.Dispatch(ctx, id, SetModelCommand{Provider: "antigravity", ModelID: "test/a"}); err == nil {
		t.Fatal("changed backend")
	}
	events, err := s.SubscribeReadEvents(ReadEventOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	if _, err = s.Dispatch(ctx, id, PromptCommand{Message: "first"}); err != nil {
		t.Fatal(err)
	}
	end := awaitExternal(t, events)
	if end.Status != OperationCompleted || end.StopReason != "end_turn" {
		t.Fatalf("settlement %+v", end)
	}
	check := func(host *Service) {
		t.Helper()
		view, err := host.SnapshotSession(id, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Entries) != 4 || view.FilePath != "" || view.Info.Backend != "opencode" || view.LatestUsage == nil || view.LatestUsage.Usage.Input() != 21 {
			t.Fatalf("history=%+v", view)
		}
		result, err := host.Dispatch(ctx, id, GetSessionStatsCommand{})
		if err != nil {
			t.Fatal(err)
		}
		r := result.(GetSessionStatsResult)
		if r.Stats.Tokens.Total != 26 || r.Stats.UserMessages != 1 || r.Stats.ToolCalls != 1 || r.Stats.TotalMessages != 4 ||
			r.Stats.ContextUsage == nil || r.Stats.ContextUsage.ContextWindow != 1000 || r.Accounting.Cost == nil || r.Accounting.Cost.Currency != "credits" || r.Accounting.Cost.Amount != 0 ||
			r.Accounting.GenerationTPS != nil || r.Accounting.TurnTPS == nil || r.Accounting.Latest.Output != 5 {
			t.Fatalf("stats %v accounting %v", r.Stats, r.Accounting)
		}
		for i, want := range []string{"first", "think", "patch", "hello"} {
			if !strings.Contains(string(view.Entries[i].RawJSON()), want) || view.Entries[i].ID() != fmt.Sprintf("m%d", i+1) {
				t.Fatalf("entry %d: %s", i, view.Entries[i].RawJSON())
			}
		}
		if hist, err := host.ReadRuns(id, session.RunsQuery{}); err != nil || len(hist.Page.Items) != 1 {
			t.Fatalf("runs: %v", err)
		}
	}
	check(s)
	settings.Enabled = false
	if err = s.SaveBackend("opencode", settings); err != nil {
		t.Fatal(err)
	}
	if _, err = s.NewSession(ctx, options); err == nil {
		t.Fatal("disabled backend created new session")
	}
	other := backendService(t, s.production, false)
	check(other)
	if _, err = other.Dispatch(ctx, id, SetModelCommand{Provider: "opencode", ModelID: "test/a"}); err != nil {
		t.Fatal(err)
	}
	live, active, err := s.ReadLiveSession(id)
	if err != nil || !active || live.Backend.Backend.Model != "test/a" || live.Backend.ContextUsage != nil {
		t.Fatalf("other writer: %v", err)
	}
	if list, err := backendService(t, s.production, true).ListSessions(); err != nil || len(list) != 0 {
		t.Fatal("TUI listed external session", err)
	}
	if err = s.SaveBackend("kimi", settings); err == nil {
		t.Fatal("accepted unsupported backend")
	}
}

func awaitExternal(t *testing.T, events *EventSubscription) OperationEvent {
	t.Helper()
	timeout := time.After(8 * time.Second)
	for {
		select {
		case event, ok := <-events.Events:
			if !ok {
				t.Fatal("event stream closed")
			}
			if op, ok := event.Value.(OperationEvent); ok {
				return op
			}
		case <-timeout:
			t.Fatal("operation did not settle")
		}
	}
}

func TestExternalLiveCancelAndDisconnect(t *testing.T) {
	s, _ := fixtureBackend(t)
	ctx := t.Context()
	state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "opencode"})
	if err != nil {
		t.Fatal(err)
	}
	id := state.SessionID
	events, err := s.SubscribeReadEvents(ReadEventOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	promptCtx, cancel := context.WithCancel(ctx)
	_, err = s.Dispatch(promptCtx, id, PromptCommand{Message: "wait"})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		live, active, err := s.ReadLiveSession(id)
		if !active || err != nil || !live.PromptRunning {
			t.Fatal(err)
		}
		if live.State.Agent.Streaming != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing live thought")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err = s.Dispatch(ctx, id, PromptCommand{Message: "second"}); err == nil {
		t.Fatal("concurrent prompt admitted")
	}
	s.reapOnce(time.Now().Add(time.Hour))
	if len(s.RunningIDs()) != 1 {
		t.Fatal("active session reaped")
	}
	if _, err = s.Dispatch(ctx, id, AbortCommand{}); err != nil {
		t.Fatal(err)
	}
	if event := awaitExternal(t, events); event.StopReason != "cancelled" {
		t.Fatal(event)
	}
	// This agent never committed the cancelled prompt. Do not invent a
	// historical input on reopen, but retain the last task's stop reason.
	reader := backendService(t, s.production, false)
	live, active, err := reader.ReadLiveSession(id)
	if err != nil || !active || live.Backend.Backend.StopReason != "cancelled" || live.Backend.MessageCount != 0 {
		t.Fatalf("cancelled replay: %+v %v", live.Backend, err)
	}
	if _, err = s.Dispatch(ctx, id, PromptCommand{Message: "disconnected"}); err != nil {
		t.Fatal(err)
	}
	if event := awaitExternal(t, events); event.Status != OperationFailed || event.Error == "" {
		t.Fatal(event)
	}
	if len(s.RunningIDs()) != 0 {
		t.Fatal("disconnected task remained active")
	}
}

func TestExternalAwarenessQueueForkHandoffAndDelete(t *testing.T) {
	ctx := t.Context()
	capture := filepath.Join(t.TempDir(), "env.json")
	deleted := filepath.Join(t.TempDir(), "deleted.txt")
	prompts := filepath.Join(t.TempDir(), "prompts.txt")
	t.Setenv("PI_ACP_FIXTURE_DELETE", "yes")
	t.Setenv("PI_ACP_FIXTURE_FORK", "yes")
	t.Setenv("PI_ACP_FIXTURE_CAPTURE", capture)
	t.Setenv("PI_ACP_FIXTURE_DELETED", deleted)
	t.Setenv("PI_ACP_FIXTURE_PROMPTS", prompts)
	t.Setenv("PI_MODEL", "stale/model")
	t.Setenv("PI_SESSION_FILE", "/stale/session.jsonl")
	t.Setenv("PI_REASONING_LEVEL", "high")

	s, _ := fixtureBackend(t)
	var attachedTarget SessionControlTarget
	s.attachExternal = func(target SessionControlTarget) (map[string]string, io.Closer, error) {
		attachedTarget = target
		return map[string]string{"PI_SESSION_ENDPOINT": "http://127.0.0.1:9/session", "PI_SESSION_TOKEN": "tok"}, io.NopCloser(strings.NewReader("")), nil
	}
	if err := os.WriteFile(filepath.Join(s.paths.AgentDir, "APPEND_SYSTEM.md"), []byte("USER_APPEND_RULE"), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "opencode"})
	if err != nil {
		t.Fatal(err)
	}
	if !state.Backend.Capabilities.Delete || !state.Backend.Capabilities.Fork || !state.Backend.Capabilities.SystemPrompt {
		t.Fatalf("unexpected capabilities: %+v", state.Backend.Capabilities)
	}
	rawEnv, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var envMap map[string]string
	if err := json.Unmarshal(rawEnv, &envMap); err != nil {
		t.Fatal(err)
	}
	if envMap["PI_BACKEND"] != "opencode" || envMap["PI_SESSION_ID"] != state.SessionID || envMap["PI_SESSION_AGENT_DIR"] != s.paths.AgentDir || envMap["PI_EXECUTABLE"] == "" {
		t.Fatalf("missing host env: %+v", envMap)
	}
	if envMap["PI_MODEL"] != "" || envMap["PI_SESSION_FILE"] != "" || envMap["PI_REASONING_LEVEL"] != "" {
		t.Fatalf("stale env leaked: %+v", envMap)
	}
	var ocCfg struct{ Instructions []string }
	if err := json.Unmarshal([]byte(envMap["OPENCODE_CONFIG"]), &ocCfg); err != nil || len(ocCfg.Instructions) != 1 {
		t.Fatalf("unexpected opencode config: %q %v", envMap["OPENCODE_CONFIG"], err)
	}
	promptDoc, err := os.ReadFile(ocCfg.Instructions[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"external ACP agent (opencode)", "session info", "USER_APPEND_RULE"} {
		if !strings.Contains(string(promptDoc), want) {
			t.Fatalf("append prompt missing %q: %s", want, promptDoc)
		}
	}
	if attachedTarget == nil || attachedTarget.SessionID() != state.SessionID {
		t.Fatalf("external control target not attached: %v", attachedTarget)
	}
	if _, err := attachedTarget.Dispatch(ctx, ContextStatusCommand{}); err == nil {
		t.Fatal("expected native context command to be rejected on external session")
	}

	// Follow-up queue drains after completion; steer is rejected honestly.
	events, err := s.SubscribeReadEvents(ReadEventOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	if _, err := s.Dispatch(ctx, state.SessionID, PromptCommand{Message: "slow"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Dispatch(ctx, state.SessionID, PromptCommand{Message: "nope", StreamingBehavior: agent.StreamingSteer}); err == nil {
		t.Fatal("expected steer to be rejected on external session")
	}
	if _, err := s.Dispatch(ctx, state.SessionID, PromptCommand{Message: "queued-one", StreamingBehavior: agent.StreamingFollowUp}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Dispatch(ctx, state.SessionID, PromptCommand{Message: "queued-two", StreamingBehavior: agent.StreamingFollowUp}); err != nil {
		t.Fatal(err)
	}
	busyState, err := attachedTarget.LiveState()
	if err != nil || busyState.PendingMessageCount != 2 {
		t.Fatalf("unexpected queued state: %+v %v", busyState, err)
	}
	cleared, err := s.Dispatch(ctx, state.SessionID, ClearQueueCommand{})
	if err != nil || len(cleared.(ClearQueueResult).Queue.FollowUp) != 2 {
		t.Fatalf("unexpected clear queue result: %+v %v", cleared, err)
	}
	if _, err := s.Dispatch(ctx, state.SessionID, PromptCommand{Message: "follow-after", StreamingBehavior: agent.StreamingFollowUp}); err != nil {
		t.Fatal(err)
	}
	if ev := awaitExternal(t, events); ev.Status != OperationCompleted {
		t.Fatalf("first turn failed: %+v", ev)
	}
	if ev := awaitExternal(t, events); ev.Status != OperationCompleted {
		t.Fatalf("queued turn failed: %+v", ev)
	}
	gotPrompts, err := os.ReadFile(prompts)
	if err != nil || strings.TrimSpace(string(gotPrompts)) != "slow\nfollow-after" {
		t.Fatalf("unexpected prompt order: %q %v", gotPrompts, err)
	}

	// Remote messageId anchor retained on projected assistant entry.
	managed, ok := s.active(state.SessionID)
	if !ok {
		t.Fatal("expected active external session")
	}
	snap, err := s.SnapshotSession(state.SessionID, "")
	if err != nil || snap.LeafID == nil || len(snap.Entries) < 2 {
		t.Fatalf("unexpected snapshot: %+v %v", snap, err)
	}
	managed.external.mu.Lock()
	remoteAnchor := managed.external.view.history.remoteIDs[*snap.LeafID]
	managed.external.mu.Unlock()
	if remoteAnchor != "remote-a1" {
		t.Fatalf("expected remote assistant anchor remote-a1, got %q", remoteAnchor)
	}

	// Midpoint branch fork rejected; leaf branch fork succeeds.
	if _, err := s.Dispatch(ctx, state.SessionID, ForkCommand{EntryID: snap.Entries[0].ID(), Position: agent.ForkAt}); err == nil || !strings.Contains(err.Error(), "对话末尾") {
		t.Fatalf("expected midpoint external fork error mentioning leaf, got: %v", err)
	}
	forkRes, err := s.Dispatch(ctx, state.SessionID, ForkCommand{EntryID: *snap.LeafID, Position: agent.ForkAt})
	if err != nil {
		t.Fatalf("leaf external fork failed: %v", err)
	}
	forkID := *forkRes.(ForkResult).SessionID
	if forkID == "" || forkID == state.SessionID {
		t.Fatalf("invalid forked id %q", forkID)
	}

	// Cross-backend handoff: external -> external (injects reference into append prompt, not user text).
	handoffExt, err := s.NewSession(ctx, NewSessionOptions{
		CWD:     s.DefaultCWD(),
		Backend: "opencode",
		Handoff: &SessionHandoff{SourceSessionID: state.SessionID, SourceEntryID: snap.Entries[0].ID(), Note: "focus tests"},
	})
	if err != nil {
		t.Fatalf("external handoff failed: %v", err)
	}
	handoffPromptBytes, err := os.ReadFile(s.runtimePromptPath(handoffExt.SessionID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(handoffPromptBytes), state.SessionID) || !strings.Contains(string(handoffPromptBytes), "--to "+snap.Entries[0].ID()) || !strings.Contains(string(handoffPromptBytes), "focus tests") {
		t.Fatalf("handoff prompt missing reference: %s", handoffPromptBytes)
	}

	// Native source -> verify resolveHandoff with position=before resolves parent ID cleanly.
	nativeMgr, err := session.CreateSessionManager(s.DefaultCWD(), filepath.Join(s.paths.AgentDir, "sessions", "native-test"), session.NewSessionOptions{ID: "native-src"})
	if err != nil {
		t.Fatal(err)
	}
	u1, err := nativeMgr.AppendLLMMessage(ctx, mustUserMessage(t, "first"))
	if err != nil {
		t.Fatal(err)
	}
	a1Block, err := llm.NewTextBlock("reply")
	if err != nil {
		t.Fatal(err)
	}
	a1Msg, err := llm.NewAssistantRichMessage([]llm.AssistantBlock{a1Block}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	a1, err := nativeMgr.AppendLLMMessage(ctx, a1Msg)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := nativeMgr.AppendLLMMessage(ctx, mustUserMessage(t, "second"))
	if err != nil {
		t.Fatal(err)
	}
	if err := nativeMgr.Close(); err != nil {
		t.Fatal(err)
	}
	resolved, err := s.resolveHandoff(ctx, &SessionHandoff{SourceSessionID: "native-src", SourceEntryID: u2.ID(), Position: "before"})
	if err != nil || resolved.CutoffEntryID != a1.ID() {
		t.Fatalf("unexpected resolved before-handoff: %+v %v", resolved, err)
	}
	if _, err := s.resolveHandoff(ctx, &SessionHandoff{SourceSessionID: "native-src", SourceEntryID: u1.ID(), Position: "before"}); err == nil {
		t.Fatal("expected before-first-entry handoff to error")
	}

	// Cross-backend handoff: external -> native commits a pi-go.context-handoff.v1 entry referencing the external source.
	nativeTarget, err := s.NewSession(ctx, NewSessionOptions{
		CWD:     s.DefaultCWD(),
		Handoff: &SessionHandoff{SourceSessionID: state.SessionID, SourceEntryID: snap.Entries[0].ID(), Note: "continue natively"},
	})
	if err != nil {
		t.Fatalf("external -> native handoff failed: %v", err)
	}
	nativeSnap, err := s.SnapshotSession(nativeTarget.SessionID, "")
	if err != nil || len(nativeSnap.Entries) == 0 {
		t.Fatalf("unexpected native handoff snapshot: %+v %v", nativeSnap, err)
	}
	handoffEntry, ok := nativeSnap.Entries[len(nativeSnap.Entries)-1].ContextHandoff()
	if !ok || !strings.Contains(handoffEntry.Text, state.SessionID) || !strings.Contains(handoffEntry.Text, "--to "+snap.Entries[0].ID()) || !strings.Contains(handoffEntry.Text, "continue natively") {
		t.Fatalf("unexpected native handoff entry: ok=%v %+v", ok, handoffEntry)
	}

	// Deleting external session triggers remote session/delete and cleans metadata + prompt file.
	if err := s.DeleteSession(ctx, state.SessionID); err != nil {
		t.Fatalf("delete external session: %v", err)
	}
	if got, err := os.ReadFile(deleted); err != nil || string(got) != "opaque:id" {
		t.Fatalf("remote session/delete not called: %q %v", got, err)
	}
	for _, gone := range []string{s.bindingPath(state.SessionID), s.bindingPath(state.SessionID) + ".receipts", s.runtimePromptPath(state.SessionID)} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, err=%v", gone, err)
		}
	}
}

func mustUserMessage(t *testing.T, text string) llm.ConversationMessage {
	t.Helper()
	block, err := llm.NewTextBlock(text)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := llm.NewUserContentMessage([]llm.UserContentBlock{block}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return msg
}
