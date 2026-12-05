package application

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/app"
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
			reply(m.ID, obj{"protocolVersion": 1, "agentCapabilities": obj{"loadSession": true, "sessionCapabilities": obj{"close": obj{}}}, "agentInfo": obj{"name": "OpenCode", "version": "test"}})
		case "session/new":
			reply(m.ID, config())
		case "session/load":
			if m.Params.SessionID != "opaque:id" {
				os.Exit(3)
			}
			if data, err := os.ReadFile("remote"); err == nil {
				chunk("user_message", string(data))
				chunk("agent_thought", "think")
				tool("completed", false)
				chunk("agent_message", "hello")
			}
			reply(m.ID, config())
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
			case "disconnected":
				os.Exit(5)
			default:
				if os.WriteFile("remote", []byte(value), 0600) != nil {
					os.Exit(6)
				}
				chunk("user_message", value)
				chunk("agent_thought", "thi")
				chunk("agent_thought", "nk")
				tool("in_progress", true)
				tool("completed", true)
				chunk("agent_message", "he")
				chunk("agent_message", "llo")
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
