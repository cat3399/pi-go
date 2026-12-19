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

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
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
		if os.Getenv("PI_ACP_FIXTURE_BACKEND") == "antigravity" {
			fmt.Println("test-model\tTest Model")
		} else {
			fmt.Println("test/a\ntest/b")
		}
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
	sessionID := "opaque:id"
	if sid := os.Getenv("PI_ACP_FIXTURE_SESSION_ID"); sid != "" {
		sessionID = sid
	}
	reply := func(id int, data any) { send(obj{"id": id, "result": data}) }
	update := func(u obj) {
		send(obj{"method": "session/update", "params": obj{"sessionId": sessionID, "update": u}})
	}
	chunk := func(kind, text string) {
		update(obj{"sessionUpdate": kind + "_chunk", "content": obj{"type": "text", "text": text}})
	}
	model := "test/a"
	config := func() obj {
		return obj{"sessionId": sessionID, "configOptions": []any{obj{"category": "model", "id": "m", "currentValue": model, "options": []any{obj{"value": "test/a"}, obj{"value": "test/b"}}}}}
	}
	tool := func(status string, live bool) {
		kind := "tool_call"
		if live && status == "completed" {
			kind = "tool_call_update"
		}
		update(obj{"sessionUpdate": kind, "kind": "edit", "status": status, "toolCallId": "c1", "title": "change file", "rawInput": obj{"path": "sample"}, "content": []any{obj{"type": "diff", "path": "sample", "newText": "hello"}}})
	}
	bgTool := func(id, status, cmd, output string) {
		kind := "tool_call"
		if status != "in_progress" {
			kind = "tool_call_update"
		}
		u := obj{"sessionUpdate": kind, "kind": "execute", "status": status, "toolCallId": id, "title": "run " + cmd, "rawInput": obj{"command": cmd}}
		if output != "" {
			u["rawOutput"] = output
		}
		update(u)
	}
	var waiting int
	var waitingSteer int
	var agSteerWait int
	var agSteerID int
	sessionCaps := obj{"close": obj{}}
	if os.Getenv("PI_ACP_FIXTURE_DELETE") == "yes" {
		sessionCaps["delete"] = obj{}
	}
	if os.Getenv("PI_ACP_FIXTURE_FORK") == "yes" {
		sessionCaps["fork"] = obj{}
	}
	agentName := "OpenCode"
	agentVersion := "test"
	if os.Getenv("PI_ACP_FIXTURE_BACKEND") == "antigravity" {
		agentName = "antigravity"
		agentVersion = "1.5.29"
		model = "test-model"
	}
	if v := os.Getenv("PI_ACP_FIXTURE_VERSION"); v != "" {
		agentVersion = v
	}
	initResult := obj{
		"protocolVersion":   1,
		"agentCapabilities": obj{"loadSession": true, "sessionCapabilities": sessionCaps},
		"agentInfo":         obj{"name": agentName, "version": agentVersion},
	}
	if os.Getenv("PI_ACP_FIXTURE_STEER_METHOD") == "yes" {
		initResult["_meta"] = obj{"steering": obj{"supported": true}}
	}
	if agentName == "antigravity" {
		config = func() obj {
			return obj{"sessionId": sessionID, "configOptions": []any{obj{"category": "model", "id": "m", "currentValue": model, "options": []any{obj{"value": "test-model"}}}}}
		}
	}
	logPrompt := func(entry string) {
		if logPath := os.Getenv("PI_ACP_FIXTURE_PROMPTS"); logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
				_, _ = fmt.Fprintln(f, entry)
				_ = f.Close()
			}
		}
	}
	if capture := os.Getenv("PI_ACP_FIXTURE_CAPTURE"); capture != "" {
		wd, _ := os.Getwd()
		payload := obj{
			"PI_BACKEND":           os.Getenv("PI_BACKEND"),
			"PI_SESSION_ID":        os.Getenv("PI_SESSION_ID"),
			"PI_SESSION_AGENT_DIR": os.Getenv("PI_SESSION_AGENT_DIR"),
			"PI_EXECUTABLE":        os.Getenv("PI_EXECUTABLE"),
			"PI_SESSION_FILE":      os.Getenv("PI_SESSION_FILE"),
			"PI_MODEL":             os.Getenv("PI_MODEL"),
			"PI_REASONING_LEVEL":   os.Getenv("PI_REASONING_LEVEL"),
			"PI_ENVIRONMENT_ID":    os.Getenv("PI_ENVIRONMENT_ID"),
			"PI_REMOTE_CWD":        os.Getenv("PI_REMOTE_CWD"),
			"PROCESS_CWD":          wd,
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
				ConfigID, SessionID, Value, CWD string
				Prompt                          []struct{ Text string }
			}
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			os.Exit(2)
		}
		logCWD := func(method, cwd string) {
			if logPath := os.Getenv("PI_ACP_FIXTURE_CWD_LOG"); logPath != "" {
				f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
				if err == nil {
					_, _ = fmt.Fprintf(f, "%s\t%s\n", method, cwd)
					_ = f.Close()
				}
			}
		}
		switch m.Method {
		case "initialize":
			reply(m.ID, initResult)
		case "session/new":
			logCWD(m.Method, m.Params.CWD)
			if capture := os.Getenv("PI_ACP_FIXTURE_SESSION_NEW_CWD"); capture != "" {
				_ = os.WriteFile(capture, []byte(m.Params.CWD), 0o600)
			}
			reply(m.ID, config())
		case "session/load":
			logCWD(m.Method, m.Params.CWD)
			if m.Params.SessionID != sessionID && m.Params.SessionID != "opaque:forked" {
				os.Exit(3)
			}
			sessionID = m.Params.SessionID
			switch os.Getenv("PI_ACP_FIXTURE_REPLAY_MODE") {
			case "opencode-compact":
				chunk("user_message", "hi")
				chunk("agent_message", "hello")
				chunk("user_message", "/compact")
				update(obj{"sessionUpdate": "session_info_update", "_meta": obj{"opencode/compaction": obj{"status": "completed", "messageId": "msg_cmp_1", "reason": "manual"}}})
			case "agy-checkpoints":
				chunk("user_message", "after early archive")
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-1455", "content": obj{"type": "text", "text": "step 1455 ok"}})
				chunk("user_message", "mid-turn auto task")
				update(obj{"sessionUpdate": "agent_thought_chunk", "messageId": "step-1507", "content": obj{"type": "text", "text": "before auto compact"}})
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-1724", "content": obj{"type": "text", "text": "after auto compact"}})
				chunk("user_message", "/compact")
			default:
				if data, err := os.ReadFile("remote"); err == nil {
					chunk("user_message", string(data))
					chunk("agent_thought", "think")
					tool("completed", false)
					chunk("agent_message", "hello")
				}
			}
			reply(m.ID, obj{"sessionId": sessionID, "configOptions": config()["configOptions"]})
		case "session/fork":
			logCWD(m.Method, m.Params.CWD)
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
		case "_session/steering":
			value := m.Params.Prompt[0].Text
			logPrompt("steer:" + value)
			switch value {
			case "race-prompt-required":
				reply(m.ID, obj{"outcome": "promptRequired", "reason": "noRunningTurn"})
				if waitingSteer != 0 {
					id := waitingSteer
					waitingSteer = 0
					chunk("agent_message", "primary-done")
					reply(id, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 10, "outputTokens": 4}})
				}
			case "bg-method-steer":
				reply(m.ID, obj{"outcome": "injected"})
			case "race-already-idle":
				if waitingSteer != 0 {
					id := waitingSteer
					waitingSteer = 0
					chunk("agent_message", "primary-finished")
					reply(id, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 10, "outputTokens": 4}})
					time.Sleep(40 * time.Millisecond)
				}
				reply(m.ID, obj{"outcome": "promptRequired", "reason": "noRunningTurn"})
			default:
				reply(m.ID, obj{"outcome": "injected"})
				if waitingSteer != 0 {
					id := waitingSteer
					waitingSteer = 0
					chunk("agent_message", "steered:"+value)
					reply(id, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 30, "outputTokens": 12}})
				}
			}
		case "session/prompt":
			value := m.Params.Prompt[0].Text
			switch value {
			case "wait":
				waiting = m.ID
				chunk("agent_thought", "waiting")
			case "wait-steer":
				waitingSteer = m.ID
				logPrompt("prompt:" + value)
				chunk("agent_message", "before-steer")
			case "wait-tool-cancel":
				waiting = m.ID
				logPrompt("prompt:" + value)
				tool("in_progress", true)
			case "wait-ag":
				agSteerWait = m.ID
				logPrompt("prompt:" + value)
				chunk("agent_message", "ag-before")
			case "wait-ag-cancel":
				agSteerWait = m.ID
				logPrompt("prompt:" + value)
				chunk("agent_thought", "ag-working")
			case "ag-steer-early-p1":
				logPrompt("ag-steer:" + value)
				if agSteerWait != 0 {
					p1 := agSteerWait
					agSteerWait = 0
					// Resolve P1 early while P2 continues streaming.
					reply(p1, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 10, "outputTokens": 3}})
				}
				time.Sleep(40 * time.Millisecond)
				chunk("agent_message", "ag-after")
				reply(m.ID, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 20, "outputTokens": 7}})
			case "ag-steer-busy":
				if agSteerWait != 0 {
					// Reject overlapping prompt with -32603, then finish P1 shortly after.
					send(obj{"id": m.ID, "error": obj{"code": -32603, "message": "Can't add this prompt to session"}})
					p1 := agSteerWait
					agSteerWait = 0
					go func() {
						time.Sleep(40 * time.Millisecond)
						chunk("agent_message", "p1-completed")
						reply(p1, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 11, "outputTokens": 4}})
					}()
				} else {
					logPrompt("prompt:" + value)
					chunk("agent_message", "fallback-ran")
					reply(m.ID, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 12, "outputTokens": 5}})
				}
			case "ag-steer-hold":
				if agSteerWait != 0 {
					agSteerID = m.ID
				} else {
					logPrompt("prompt:" + value)
					chunk("agent_message", "rescued-steer-ran")
					reply(m.ID, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 9, "outputTokens": 4}})
				}
			case "wait-ag-bg":
				agSteerWait = m.ID
				logPrompt("prompt:" + value)
				bgTool("bg1", "in_progress", "sleep 30", "")
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-1", "content": obj{"type": "text", "text": "bg-started"}})
			case "ag-bg-steer-then-finish":
				logPrompt("ag-steer:" + value)
				update(obj{"sessionUpdate": "agent_thought_chunk", "messageId": "step-2", "content": obj{"type": "text", "text": "thinking-after-steer"}})
				if agSteerWait != 0 {
					p1 := agSteerWait
					agSteerWait = 0
					reply(p1, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 15, "outputTokens": 5}})
				}
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-2", "content": obj{"type": "text", "text": "reply-before-bg-done"}})
				time.Sleep(30 * time.Millisecond)
				bgTool("bg1", "completed", "sleep 30", "BG_DONE")
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-3", "content": obj{"type": "text", "text": "reply-after-bg-done"}})
				reply(m.ID, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 25, "outputTokens": 8}})
			case "ag-bg-steer-early-p1-cancel":
				logPrompt("ag-steer:" + value)
				agSteerID = m.ID
				if agSteerWait != 0 {
					p1 := agSteerWait
					agSteerWait = 0
					reply(p1, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 12, "outputTokens": 4}})
				}
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-4", "content": obj{"type": "text", "text": "answering-before-cancel"}})
			case "ag-bg-end-turn":
				logPrompt("prompt:" + value)
				bgTool("bg-keep", "in_progress", "daemon", "")
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-10", "content": obj{"type": "text", "text": "daemon-launched"}})
				reply(m.ID, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 42, "outputTokens": 13}})
			case "wait-ag-parallel":
				agSteerWait = m.ID
				logPrompt("prompt:" + value)
				bgTool("bg-par", "in_progress", "long-bg", "")
				bgTool("fg-par", "in_progress", "quick-fg", "")
			case "ag-steer-silent-next":
				logPrompt("ag-steer:" + value)
				bgTool("fg-par", "completed", "quick-fg", "FG_OK")
				bgTool("fg-next", "in_progress", "next-step", "")
				bgTool("fg-next", "completed", "next-step", "NEXT_OK")
				update(obj{"sessionUpdate": "agent_message_chunk", "messageId": "step-20", "content": obj{"type": "text", "text": "after-silent-tool"}})
				if agSteerWait != 0 {
					p1 := agSteerWait
					agSteerWait = 0
					reply(p1, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 10, "outputTokens": 3}})
				}
				reply(m.ID, obj{"stopReason": "end_turn", "usage": obj{"inputTokens": 14, "outputTokens": 6}})
			case "wait-tool-bg-method":
				waitingSteer = m.ID
				logPrompt("prompt:" + value)
				bgTool("bg-m", "in_progress", "bg-worker", "")
				chunk("agent_message", "working-with-bg")
			case "finish-wait-now":
				reply(m.ID, obj{"stopReason": "end_turn"})
			case "/compact wait":
				waiting = m.ID
				update(obj{"sessionUpdate": "session_info_update", "_meta": obj{"opencode/compaction": obj{"status": "started", "messageId": "msg_wait", "reason": "manual"}}})
			case "/compact":
				switch os.Getenv("PI_ACP_FIXTURE_COMPACT_MODE") {
				case "opencode":
					update(obj{"sessionUpdate": "session_info_update", "_meta": obj{"opencode/compaction": obj{"status": "started", "messageId": "msg_cmp_live", "reason": "manual"}}})
					time.Sleep(30 * time.Millisecond)
					update(obj{"sessionUpdate": "session_info_update", "_meta": obj{"opencode/compaction": obj{"status": "completed", "messageId": "msg_cmp_live", "reason": "manual"}}})
					reply(m.ID, obj{"stopReason": "end_turn"})
				case "standard-acp":
					update(obj{"sessionUpdate": "compaction_update", "compactionId": "cmp_std_1", "status": "in_progress", "reason": "manual", "tokensBefore": 88000})
					update(obj{"sessionUpdate": "compaction_summary_chunk", "compactionId": "cmp_std_1", "content": obj{"type": "text", "text": "## Standard\n"}})
					update(obj{"sessionUpdate": "compaction_summary_chunk", "compactionId": "cmp_std_1", "content": obj{"type": "text", "text": "Summary body."}})
					update(obj{"sessionUpdate": "compaction_update", "compactionId": "cmp_std_1", "status": "completed", "reason": "manual", "tokensBefore": 88000})
					reply(m.ID, obj{"stopReason": "end_turn"})
				case "agy-silent":
					if trPath := os.Getenv("PI_ACP_FIXTURE_WRITE_AGY_TRANSCRIPT"); trPath != "" {
						line := `{"step_index":2,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-14T10:00:00Z","content":"<USER_REQUEST>\n/compact\n</USER_REQUEST>"}` + "\n" +
							`{"step_index":3,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-14T10:00:05Z","input_tokens":12000,"cache_read_tokens":34000,"content":"<summary>\n## AGY Local Summary\nPreserved context.\n</summary>"}` + "\n"
						_ = os.MkdirAll(filepath.Dir(trPath), 0o755)
						_ = os.WriteFile(trPath, []byte(line), 0o600)
					}
					update(obj{"sessionUpdate": "usage_update", "used": 2500, "size": 100000})
					reply(m.ID, obj{"stopReason": "end_turn"})
				default:
					reply(m.ID, obj{"stopReason": "end_turn"})
				}
			case "/compact fallback":
				update(obj{"sessionUpdate": "usage_update", "used": 2500, "size": 100000})
				reply(m.ID, obj{"stopReason": "end_turn"})
			case "disconnected":
				os.Exit(5)
			default:
				logPrompt(value)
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
			if waiting != 0 {
				reply(waiting, obj{"stopReason": "cancelled"})
				waiting = 0
			}
			if waitingSteer != 0 {
				reply(waitingSteer, obj{"stopReason": "cancelled"})
				waitingSteer = 0
			}
			if agSteerWait != 0 {
				reply(agSteerWait, obj{"stopReason": "cancelled"})
				agSteerWait = 0
			}
			if agSteerID != 0 {
				reply(agSteerID, obj{"stopReason": "cancelled"})
				agSteerID = 0
			}
		case "session/close":
			reply(m.ID, obj{})
		}
	}
}

func fixtureBackendNamed(t *testing.T, backendID, binaryName, defaultModel string) (*Service, BackendSettings) {
	t.Helper()
	t.Setenv("PI_ACP_FIXTURE", "yes")
	t.Setenv("PI_ACP_FIXTURE_BACKEND", backendID)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), binaryName)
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
	settings := BackendSettings{Enabled: true, Executable: path, DefaultModel: defaultModel}
	s := backendService(t, app.ProductionConfig{AgentDir: t.TempDir(), WorkingDir: t.TempDir()}, false)
	if err = s.SaveBackend(backendID, settings); err != nil {
		t.Fatal(err)
	}
	return s, settings
}

func fixtureBackend(t *testing.T) (*Service, BackendSettings) {
	t.Helper()
	return fixtureBackendNamed(t, "opencode", "opencode", "test/b")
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

func TestExternalAwarenessQueueForkAndDelete(t *testing.T) {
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
	if !state.Backend.Capabilities.Delete || !state.Backend.Capabilities.Fork || !state.Backend.Capabilities.SystemPrompt || state.Backend.Capabilities.Steer {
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

	// Midpoint branch fork rejected (without handoff fallback); leaf branch fork succeeds.
	if _, err := s.Dispatch(ctx, state.SessionID, ForkCommand{EntryID: snap.Entries[0].ID(), Position: agent.ForkAt}); err == nil || !strings.Contains(err.Error(), "对话末尾") || strings.Contains(err.Error(), "交接") {
		t.Fatalf("expected midpoint external fork error mentioning leaf only, got: %v", err)
	}
	forkRes, err := s.Dispatch(ctx, state.SessionID, ForkCommand{EntryID: *snap.LeafID, Position: agent.ForkAt})
	if err != nil {
		t.Fatalf("leaf external fork failed: %v", err)
	}
	forkID := *forkRes.(ForkResult).SessionID
	if forkID == "" || forkID == state.SessionID {
		t.Fatalf("invalid forked id %q", forkID)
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

func waitExternalStreaming(t *testing.T, s *Service, id string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		live, active, err := s.ReadLiveSession(id)
		if err != nil || !active {
			t.Fatalf("live read while streaming: active=%v err=%v", active, err)
		}
		if live.PromptRunning && live.State.Agent.Streaming != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for external streaming chunk")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitExternalIdle(t *testing.T, s *Service, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		live, active, err := s.ReadLiveSession(id)
		if err != nil || !active {
			t.Fatalf("live read waiting for idle: active=%v err=%v", active, err)
		}
		if !live.PromptRunning {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for external session to settle")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExternalOpenCodeSteerAndFollowUp(t *testing.T) {
	ctx := t.Context()
	prompts := filepath.Join(t.TempDir(), "prompts.txt")
	t.Setenv("PI_ACP_FIXTURE_STEER_METHOD", "yes")
	t.Setenv("PI_ACP_FIXTURE_PROMPTS", prompts)

	s, _ := fixtureBackend(t)
	state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "opencode"})
	if err != nil {
		t.Fatal(err)
	}
	id := state.SessionID
	if !state.Backend.Capabilities.Steer {
		t.Fatalf("expected Steer capability true, got %+v", state.Backend.Capabilities)
	}

	// Standalone SteerCommand while idle is rejected cleanly.
	if _, err := s.Dispatch(ctx, id, SteerCommand{Message: "too-early"}); err == nil {
		t.Fatal("expected idle SteerCommand to fail")
	}

	// 1) Mid-run steer via _session/steering -> injected.
	events, err := s.SubscribeReadEvents(ReadEventOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()

	p1Res, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-steer"})
	if err != nil {
		t.Fatal(err)
	}
	p1Op := p1Res.(PromptStartedResult).OperationID
	waitExternalStreaming(t, s, id)

	steerRes, err := s.Dispatch(ctx, id, PromptCommand{Message: "adjust-course", StreamingBehavior: agent.StreamingSteer})
	if err != nil {
		t.Fatalf("steer prompt failed: %v", err)
	}
	steerOp := steerRes.(PromptStartedResult).OperationID
	if steerOp == p1Op {
		t.Fatalf("expected distinct operation IDs, got %d", steerOp)
	}

	seenOps := map[uint64]OperationEvent{}
	for len(seenOps) < 2 {
		ev := awaitExternal(t, events)
		seenOps[ev.OperationID] = ev
	}
	if seenOps[p1Op].Status != OperationCompleted || seenOps[steerOp].Status != OperationCompleted {
		t.Fatalf("unexpected operation events: %+v", seenOps)
	}
	waitExternalIdle(t, s, id)

	snap, err := s.SnapshotSession(id, "")
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{"wait-steer", "before-steer", "adjust-course", "steered:adjust-course"}
	if len(snap.Entries) != len(wantOrder) {
		t.Fatalf("entries len=%d, want %d", len(snap.Entries), len(wantOrder))
	}
	for i, want := range wantOrder {
		if !strings.Contains(string(snap.Entries[i].RawJSON()), want) {
			t.Fatalf("entry[%d] = %s, want substring %q", i, snap.Entries[i].RawJSON(), want)
		}
	}
	statsRes, err := s.Dispatch(ctx, id, GetSessionStatsCommand{})
	if err != nil {
		t.Fatal(err)
	}
	stats := statsRes.(GetSessionStatsResult)
	if stats.Stats.Tokens.Total != 42 || stats.Accounting.Latest == nil || stats.Accounting.Latest.Output != 12 {
		t.Fatalf("unexpected stats after steer: %+v %+v", stats.Stats, stats.Accounting)
	}

	// 2) promptRequired race while turn is still settling: steer prepends ahead of FollowUpCommand.
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-steer"}); err != nil {
		t.Fatal(err)
	}
	waitExternalStreaming(t, s, id)
	if _, err := s.Dispatch(ctx, id, FollowUpCommand{Message: "queued-later"}); err != nil {
		t.Fatalf("FollowUpCommand failed: %v", err)
	}
	if _, err := s.Dispatch(ctx, id, SteerCommand{Message: "race-prompt-required"}); err != nil {
		t.Fatalf("SteerCommand promptRequired fallback failed: %v", err)
	}
	waitExternalIdle(t, s, id)

	// 3) promptRequired race after turn has already finished settling locally:
	// PromptCommand{StreamingSteer} falls through cleanly to start a normal prompt.
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-steer"}); err != nil {
		t.Fatal(err)
	}
	waitExternalStreaming(t, s, id)
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "race-already-idle", StreamingBehavior: agent.StreamingSteer}); err != nil {
		t.Fatalf("Steer prompt fallthrough failed: %v", err)
	}
	waitExternalIdle(t, s, id)

	// 4) Abort while tool is running with deferred steer + queued follow_up:
	// both survive Abort and execute in steer-then-followUp order.
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-tool-cancel"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		live, active, err := s.ReadLiveSession(id)
		if err != nil || !active {
			t.Fatalf("waiting for running tool: active=%v err=%v", active, err)
		}
		if len(live.State.Agent.ToolsRunning) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for running tool")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "steer-while-tool", StreamingBehavior: agent.StreamingSteer}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "followup-after-abort", StreamingBehavior: agent.StreamingFollowUp}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Dispatch(ctx, id, AbortCommand{}); err != nil {
		t.Fatal(err)
	}
	waitExternalIdle(t, s, id)

	gotLog, err := os.ReadFile(prompts)
	if err != nil {
		t.Fatal(err)
	}
	wantLines := []string{
		"prompt:wait-steer",
		"steer:adjust-course",
		"prompt:wait-steer",
		"steer:race-prompt-required",
		"race-prompt-required",
		"queued-later",
		"prompt:wait-steer",
		"steer:race-already-idle",
		"race-already-idle",
		"prompt:wait-tool-cancel",
		"steer:steer-while-tool",
		"steer-while-tool",
		"followup-after-abort",
	}
	if got := strings.TrimSpace(string(gotLog)); got != strings.Join(wantLines, "\n") {
		t.Fatalf("unexpected prompt/steer order:\ngot:\n%s\nwant:\n%s", got, strings.Join(wantLines, "\n"))
	}
}

func TestExternalAntigravityPromptSteer(t *testing.T) {
	ctx := t.Context()
	prompts := filepath.Join(t.TempDir(), "prompts.txt")
	t.Setenv("PI_ACP_FIXTURE_PROMPTS", prompts)

	s, _ := fixtureBackendNamed(t, "antigravity", "agy", "test-model")
	state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	id := state.SessionID
	if !state.Backend.Capabilities.Steer {
		t.Fatalf("expected antigravity 1.5.29 Steer capability true, got %+v", state.Backend.Capabilities)
	}

	events, err := s.SubscribeReadEvents(ReadEventOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()

	// 1) Overlapping session/prompt steer where P1 resolves early while P2 keeps streaming.
	p1Res, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-ag"})
	if err != nil {
		t.Fatal(err)
	}
	p1Op := p1Res.(PromptStartedResult).OperationID
	waitExternalStreaming(t, s, id)

	p2Res, err := s.Dispatch(ctx, id, PromptCommand{Message: "ag-steer-early-p1", StreamingBehavior: agent.StreamingSteer})
	if err != nil {
		t.Fatalf("antigravity steer prompt failed: %v", err)
	}
	p2Op := p2Res.(PromptStartedResult).OperationID

	ev1 := awaitExternal(t, events)
	if ev1.OperationID != p1Op || ev1.Status != OperationCompleted {
		t.Fatalf("expected P1 to complete first, got %+v", ev1)
	}
	// Session must remain busy while P2 is still streaming!
	liveMid, active, err := s.ReadLiveSession(id)
	if err != nil || !active || !liveMid.PromptRunning {
		t.Fatalf("session flipped idle prematurely after P1 early resolve: active=%v running=%v err=%v", active, liveMid.PromptRunning, err)
	}
	ev2 := awaitExternal(t, events)
	if ev2.OperationID != p2Op || ev2.Status != OperationCompleted {
		t.Fatalf("expected P2 to complete second, got %+v", ev2)
	}
	waitExternalIdle(t, s, id)

	snap, err := s.SnapshotSession(id, "")
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{"wait-ag", "ag-before", "ag-steer-early-p1", "ag-after"}
	if len(snap.Entries) != len(wantOrder) {
		t.Fatalf("entries len=%d, want %d", len(snap.Entries), len(wantOrder))
	}
	for i, want := range wantOrder {
		if !strings.Contains(string(snap.Entries[i].RawJSON()), want) {
			t.Fatalf("entry[%d] = %s, want %q", i, snap.Entries[i].RawJSON(), want)
		}
	}
	statsRes, err := s.Dispatch(ctx, id, GetSessionStatsCommand{})
	if err != nil {
		t.Fatal(err)
	}
	stats := statsRes.(GetSessionStatsResult)
	if stats.Stats.Tokens.Input != 30 || stats.Stats.Tokens.Output != 10 || stats.Accounting.Latest == nil || stats.Accounting.Latest.Output != 7 {
		t.Fatalf("unexpected combined usage stats: %+v %+v", stats.Stats, stats.Accounting)
	}

	// 2) Non-fatal -32603 rejection on P2 does not disturb P1 and falls back ahead of follow-up queue.
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-ag"}); err != nil {
		t.Fatal(err)
	}
	waitExternalStreaming(t, s, id)
	if _, err := s.Dispatch(ctx, id, FollowUpCommand{Message: "after-fallback"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "ag-steer-busy", StreamingBehavior: agent.StreamingSteer}); err != nil {
		t.Fatal(err)
	}
	waitExternalIdle(t, s, id)

	gotLog, err := os.ReadFile(prompts)
	if err != nil {
		t.Fatal(err)
	}
	wantLines := []string{
		"prompt:wait-ag",
		"ag-steer:ag-steer-early-p1",
		"prompt:wait-ag",
		"prompt:ag-steer-busy",
		"after-fallback",
	}
	if got := strings.TrimSpace(string(gotLog)); got != strings.Join(wantLines, "\n") {
		t.Fatalf("unexpected antigravity prompt order:\ngot:\n%s\nwant:\n%s", got, strings.Join(wantLines, "\n"))
	}

	// 3) Abort while an uncommitted steer and follow-up are pending:
	// both survive Abort and execute automatically (steer first, then follow-up).
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-ag-cancel"}); err != nil {
		t.Fatal(err)
	}
	waitExternalStreaming(t, s, id)
	if _, err := s.Dispatch(ctx, id, SteerCommand{Message: "ag-steer-hold"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "ag-followup-after-abort", StreamingBehavior: agent.StreamingFollowUp}); err != nil {
		t.Fatal(err)
	}
	busyState, ok, err := s.LiveState(id)
	if err != nil || !ok || !busyState.IsPromptRunning ||
		len(busyState.QueuedMessages.Steering) != 1 || busyState.QueuedMessages.Steering[0] != "ag-steer-hold" ||
		len(busyState.QueuedMessages.FollowUp) != 1 || busyState.QueuedMessages.FollowUp[0] != "ag-followup-after-abort" {
		t.Fatalf("expected uncommitted steer + followUp visible in queue: %+v ok=%v err=%v", busyState, ok, err)
	}
	if _, err := s.Dispatch(ctx, id, AbortCommand{}); err != nil {
		t.Fatal(err)
	}
	waitExternalIdle(t, s, id)

	gotLog, err = os.ReadFile(prompts)
	if err != nil {
		t.Fatal(err)
	}
	wantAfterAbort := []string{
		"prompt:wait-ag",
		"ag-steer:ag-steer-early-p1",
		"prompt:wait-ag",
		"prompt:ag-steer-busy",
		"after-fallback",
		"prompt:wait-ag-cancel",
		"prompt:ag-steer-hold",
		"ag-followup-after-abort",
	}
	if got := strings.TrimSpace(string(gotLog)); got != strings.Join(wantAfterAbort, "\n") {
		t.Fatalf("unexpected antigravity order after abort rescue:\ngot:\n%s\nwant:\n%s", got, strings.Join(wantAfterAbort, "\n"))
	}

	// 4) Abort with empty queue stops cleanly with stopReason=cancelled.
	if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-ag-cancel"}); err != nil {
		t.Fatal(err)
	}
	waitExternalStreaming(t, s, id)
	if _, err := s.Dispatch(ctx, id, AbortCommand{}); err != nil {
		t.Fatal(err)
	}
	waitExternalIdle(t, s, id)
	afterAbort, ok, err := s.LiveState(id)
	if err != nil || !ok || afterAbort.Backend.StopReason != "cancelled" || afterAbort.PendingMessageCount != 0 {
		t.Fatalf("unexpected state after empty-queue cancel: %+v ok=%v err=%v", afterAbort, ok, err)
	}
}

func TestExternalCompactionProtocolAndLocal(t *testing.T) {
	ctx := t.Context()

	t.Run("opencode live, abort_compaction, and session/load replay", func(t *testing.T) {
		t.Setenv("PI_ACP_FIXTURE_COMPACT_MODE", "opencode")
		s, _ := fixtureBackend(t)
		state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "opencode"})
		if err != nil {
			t.Fatal(err)
		}
		id := state.SessionID

		// Establish prior context usage (26 tokens) so manual compaction records tokensBefore.
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "hello"}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)

		// Live /compact with OpenCode _meta["opencode/compaction"] started -> completed.
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "/compact"}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)

		runs, err := s.ReadRuns(id, session.RunsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(runs.Page.Items) != 2 {
			t.Fatalf("expected 2 runs, got %d", len(runs.Page.Items))
		}
		compactRun := runs.Page.Items[1]
		if compactRun.Result == nil || compactRun.Run.ProcessCount != 0 {
			t.Fatalf("expected standalone /compact run Result promoted with ProcessCount=0, got %+v", compactRun.Run)
		}
		raw := string(compactRun.Result.RawJSON())
		if !strings.Contains(raw, `"customType":"compaction"`) || !strings.Contains(raw, `"kind":"manual"`) || !strings.Contains(raw, `"tokensBefore":26`) {
			t.Fatalf("unexpected compaction entry: %s", raw)
		}

		// AbortCompactionCommand must cleanly cancel an in-flight external compaction.
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "/compact wait"}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			st, ok, err := s.LiveState(id)
			if err != nil {
				t.Fatal(err)
			}
			if ok && st.IsCompacting && st.Phase == agent.PhaseCompacting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for IsCompacting, got %+v", st)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := s.Dispatch(ctx, id, AbortCompactionCommand{}); err != nil {
			t.Fatalf("AbortCompactionCommand failed: %v", err)
		}
		waitExternalIdle(t, s, id)
		afterAbort, ok, err := s.LiveState(id)
		if err != nil || !ok || afterAbort.IsCompacting || afterAbort.Backend.StopReason != "cancelled" {
			t.Fatalf("unexpected state after abort_compaction: %+v ok=%v err=%v", afterAbort, ok, err)
		}

		// Reopen with OpenCode session/load replay containing completed compaction meta.
		t.Setenv("PI_ACP_FIXTURE_REPLAY_MODE", "opencode-compact")
		s2 := backendService(t, s.production, false)
		replayedRuns, err := s2.ReadRuns(id, session.RunsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(replayedRuns.Page.Items) != 2 || replayedRuns.Page.Items[1].Result == nil {
			t.Fatalf("unexpected replayed opencode compaction runs: %+v", replayedRuns.Page.Items)
		}
		if !strings.Contains(string(replayedRuns.Page.Items[1].Result.RawJSON()), `"customType":"compaction"`) {
			t.Fatalf("replayed /compact result missing compaction entry: %s", replayedRuns.Page.Items[1].Result.RawJSON())
		}
	})

	t.Run("standard ACP compaction_update and compaction_summary_chunk", func(t *testing.T) {
		t.Setenv("PI_ACP_FIXTURE_COMPACT_MODE", "standard-acp")
		s, _ := fixtureBackend(t)
		state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "opencode"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Dispatch(ctx, state.SessionID, PromptCommand{Message: "/compact"}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, state.SessionID)

		runs, err := s.ReadRuns(state.SessionID, session.RunsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(runs.Page.Items) != 1 || runs.Page.Items[0].Result == nil {
			t.Fatalf("expected 1 run with compaction result, got %+v", runs.Page.Items)
		}
		raw := string(runs.Page.Items[0].Result.RawJSON())
		if !strings.Contains(raw, `## Standard\nSummary body.`) || !strings.Contains(raw, `"tokensBefore":88000`) || !strings.Contains(raw, `"kind":"manual"`) {
			t.Fatalf("unexpected standard ACP compaction entry: %s", raw)
		}
	})

	t.Run("antigravity live local checkpoint, fallback, and session/load replay", func(t *testing.T) {
		convID := "22222222-3333-4444-5555-666666666666"
		geminiDir := t.TempDir()
		appDir := filepath.Join(geminiDir, "agy-test")
		trPath := filepath.Join(appDir, "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")

		t.Setenv("PI_ACP_FIXTURE_SESSION_ID", convID)
		t.Setenv("PI_ACP_FIXTURE_COMPACT_MODE", "agy-silent")
		t.Setenv("PI_ACP_FIXTURE_WRITE_AGY_TRANSCRIPT", trPath)

		s, settings := fixtureBackendNamed(t, "antigravity", "agy", "test-model")
		// Pass --gemini-dir and --app-data-dir so LocalSession points at our temp dir.
		settings.Arguments = []string{"--gemini-dir", geminiDir, "--app-data-dir", appDir}
		if err := s.SaveBackend("antigravity", settings); err != nil {
			t.Fatal(err)
		}

		// 1) Live /compact with local CHECKPOINT present: gets full summary + 46,000 tokensBefore.
		state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "antigravity"})
		if err != nil {
			t.Fatal(err)
		}
		id := state.SessionID
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "/compact"}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)
		runs, err := s.ReadRuns(id, session.RunsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(runs.Page.Items) != 1 || runs.Page.Items[0].Result == nil {
			t.Fatalf("expected 1 run with local checkpoint result, got %+v", runs.Page.Items)
		}
		raw := string(runs.Page.Items[0].Result.RawJSON())
		if !strings.Contains(raw, `## AGY Local Summary\nPreserved context.`) || !strings.Contains(raw, `"tokensBefore":46000`) || !strings.Contains(raw, `"kind":"manual"`) {
			t.Fatalf("unexpected live antigravity checkpoint entry: %s", raw)
		}

		// 2) Live /compact fallback when no new local CHECKPOINT exists (delete transcript file).
		if err := os.Remove(trPath); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "/compact fallback"}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)
		runs, err = s.ReadRuns(id, session.RunsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(runs.Page.Items) != 2 || runs.Page.Items[1].Result == nil {
			t.Fatalf("expected fallback compaction on 2nd /compact, got %+v", runs.Page.Items)
		}
		rawFallback := string(runs.Page.Items[1].Result.RawJSON())
		if !strings.Contains(rawFallback, `"customType":"compaction"`) || !strings.Contains(rawFallback, `"tokensBefore":2500`) {
			t.Fatalf("unexpected fallback compaction entry: %s", rawFallback)
		}

		// 3) Replay with leading cleared checkpoints + mid-turn auto-compaction + trailing manual /compact.
		replayTranscript := strings.Join([]string{
			`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T05:00:00Z","content":"<USER_REQUEST>\npruned early prompt\n</USER_REQUEST>"}`,
			`{"step_index":403,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-11T05:10:00Z","input_tokens":3000,"cache_read_tokens":510000,"content":"<summary>\nEarly Checkpoint 403\n</summary>"}`,
			`{"step_index":993,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T06:00:00Z","content":"<USER_REQUEST>\npruned pre-1346 prompt\n</USER_REQUEST>"}`,
			`{"step_index":1346,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-11T07:00:00Z","input_tokens":5000,"cache_read_tokens":512000,"content":"<summary>\nLeading Checkpoint 1346\n</summary>"}`,
			`{"step_index":1454,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T08:00:00Z","content":"<USER_REQUEST>\nafter early archive\n</USER_REQUEST>"}`,
			`{"step_index":1506,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T09:00:00Z","content":"<USER_REQUEST>\nmid-turn auto task\n</USER_REQUEST>"}`,
			`{"step_index":1723,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-11T09:15:00Z","input_tokens":6000,"cache_read_tokens":511000,"content":"<summary>\nMid-Turn Auto 1723\n</summary>"}`,
			`{"step_index":2926,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-14T03:22:00Z","content":"<USER_REQUEST>\n/compact \n</USER_REQUEST>"}`,
			`{"step_index":2927,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-14T03:22:50Z","input_tokens":8000,"cache_read_tokens":367000,"content":"<summary>\nTrailing Manual 2927\n</summary>"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(trPath, []byte(replayTranscript), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PI_ACP_FIXTURE_REPLAY_MODE", "agy-checkpoints")
		s2 := backendService(t, s.production, false)

		replayedRuns, err := s2.ReadRuns(id, session.RunsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		// Expect 5 runs: [cp403], [cp1346], [user "after early archive" -> step-1455], [user "mid-turn auto task" -> process(thought, cp1723) -> step-1724], [user "/compact" -> cp2927].
		if len(replayedRuns.Page.Items) != 5 {
			t.Fatalf("expected 5 replayed runs, got %d", len(replayedRuns.Page.Items))
		}
		if !strings.Contains(string(replayedRuns.Page.Items[0].Header.RawJSON()), "Early Checkpoint 403") {
			t.Fatalf("run[0] = %s", replayedRuns.Page.Items[0].Header.RawJSON())
		}
		if !strings.Contains(string(replayedRuns.Page.Items[1].Header.RawJSON()), "Leading Checkpoint 1346") {
			t.Fatalf("run[1] = %s", replayedRuns.Page.Items[1].Header.RawJSON())
		}
		if !strings.Contains(string(replayedRuns.Page.Items[2].Header.RawJSON()), "after early archive") {
			t.Fatalf("run[2] = %s", replayedRuns.Page.Items[2].Header.RawJSON())
		}
		// Mid-turn auto-compaction 1723 must sit inside run[3] between step-1507 thought and step-1724 answer.
		midHist, err := s2.ReadHistory(id, session.HistoryQuery{RunID: replayedRuns.Page.Items[3].Run.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(midHist.Page.Items) != 4 ||
			!strings.Contains(string(midHist.Page.Items[1].Entry.RawJSON()), "before auto compact") ||
			!strings.Contains(string(midHist.Page.Items[2].Entry.RawJSON()), "Mid-Turn Auto 1723") ||
			!strings.Contains(string(midHist.Page.Items[3].Entry.RawJSON()), "after auto compact") {
			t.Fatalf("unexpected mid-turn auto-compaction placement: len=%d", len(midHist.Page.Items))
		}
		// Trailing manual /compact run[4] promotes cp2927 directly to Result.
		if replayedRuns.Page.Items[4].Result == nil ||
			!strings.Contains(string(replayedRuns.Page.Items[4].Result.RawJSON()), "Trailing Manual 2927") ||
			!strings.Contains(string(replayedRuns.Page.Items[4].Result.RawJSON()), `"tokensBefore":375000`) {
			t.Fatalf("unexpected trailing /compact run[4]: %+v", replayedRuns.Page.Items[4])
		}
	})
}

func TestExternalAsyncToolsSteerAndOrdering(t *testing.T) {
	ctx := t.Context()

	t.Run("antigravity background tool detaches for steer, preserves append order, prevents abort duplicate, and settles cleanly on end_turn", func(t *testing.T) {
		prompts := filepath.Join(t.TempDir(), "prompts.txt")
		t.Setenv("PI_ACP_FIXTURE_PROMPTS", prompts)

		s, _ := fixtureBackendNamed(t, "antigravity", "agy", "test-model")
		state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "antigravity"})
		if err != nil {
			t.Fatal(err)
		}
		id := state.SessionID

		// 1) Launch P1 with background tool bg1 + text update -> bg1 detaches.
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-ag-bg"}); err != nil {
			t.Fatal(err)
		}
		waitExternalStreaming(t, s, id)
		liveBeforeSteer, active, err := s.ReadLiveSession(id)
		if err != nil || !active || len(liveBeforeSteer.State.Agent.ToolsRunning) != 1 {
			t.Fatalf("expected 1 running background tool, got active=%v tools=%+v err=%v", active, liveBeforeSteer.State.Agent.ToolsRunning, err)
		}
		detailsJSON, _ := json.Marshal(liveBeforeSteer.State.Agent.ToolsRunning[0].Update)
		if liveBeforeSteer.State.Agent.ToolsRunning[0].Update == nil || !strings.Contains(string(detailsJSON), `"background":true`) {
			t.Fatalf("expected detached tool details to carry background:true, got %+v", liveBeforeSteer.State.Agent.ToolsRunning[0].Update)
		}

		// Send overlapping steer while bg1 is still running; bg1 finishes AFTER P2 text starts.
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "ag-bg-steer-then-finish", StreamingBehavior: agent.StreamingSteer}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)

		snap, err := s.SnapshotSession(id, "")
		if err != nil {
			t.Fatal(err)
		}
		wantSeq := []string{
			"wait-ag-bg",
			`"toolCall"`,
			"bg-started",
			"ag-bg-steer-then-finish",
			"reply-before-bg-done",
			"BG_DONE",
			"reply-after-bg-done",
		}
		if len(snap.Entries) != len(wantSeq) {
			var dump []string
			for i, e := range snap.Entries {
				dump = append(dump, fmt.Sprintf("[%d] %s", i, e.RawJSON()))
			}
			t.Fatalf("entries len=%d, want %d:\n%s", len(snap.Entries), len(wantSeq), strings.Join(dump, "\n"))
		}
		for i, want := range wantSeq {
			if !strings.Contains(string(snap.Entries[i].RawJSON()), want) {
				t.Fatalf("entry[%d] = %s, want substring %q", i, snap.Entries[i].RawJSON(), want)
			}
		}
		if !strings.Contains(string(snap.Entries[5].RawJSON()), `"background":true`) || strings.Contains(string(snap.Entries[5].RawJSON()), `"isError":true`) {
			t.Fatalf("unexpected bg1 toolResult entry: %s", snap.Entries[5].RawJSON())
		}

		// 2) Background tool + steer accepted (P1 resolved early) + Abort -> steer MUST NOT be rescued/re-sent!
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-ag-bg"}); err != nil {
			t.Fatal(err)
		}
		waitExternalStreaming(t, s, id)
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "ag-bg-steer-early-p1-cancel", StreamingBehavior: agent.StreamingSteer}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			st, ok, err := s.LiveState(id)
			if err == nil && ok && st.IsPromptRunning && len(st.QueuedMessages.Steering) == 0 {
				live, _, _ := s.ReadLiveSession(id)
				if live.State.Agent.Streaming != nil {
					raw, _ := json.Marshal(live.State.Agent.Streaming.Message)
					if strings.Contains(string(raw), "answering-before-cancel") {
						break
					}
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if _, err := s.Dispatch(ctx, id, AbortCommand{}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)

		afterCancel, ok, err := s.LiveState(id)
		if err != nil || !ok || afterCancel.PendingMessageCount != 0 || afterCancel.Backend.StopReason != "cancelled" {
			t.Fatalf("expected clean cancelled state with zero pending after abort: %+v ok=%v err=%v", afterCancel, ok, err)
		}
		gotLog, err := os.ReadFile(prompts)
		if err != nil {
			t.Fatal(err)
		}
		if count := strings.Count(string(gotLog), "ag-bg-steer-early-p1-cancel"); count != 1 {
			t.Fatalf("steer was sent %d times (must be exactly 1, never duplicated on abort):\n%s", count, gotLog)
		}

		// 3) Clean end_turn while a detached background tool is still open.
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "ag-bg-end-turn"}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)

		runs, err := s.ReadRuns(id, session.RunsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		lastRun := runs.Page.Items[len(runs.Page.Items)-1]
		if lastRun.Result == nil || !strings.Contains(string(lastRun.Result.RawJSON()), "daemon-launched") {
			t.Fatalf("expected daemon-launched assistant as Run.Result, got %+v", lastRun.Result)
		}
		if !strings.Contains(string(lastRun.Result.RawJSON()), `"input":42`) || !strings.Contains(string(lastRun.Result.RawJSON()), `"output":13`) {
			t.Fatalf("expected final assistant to preserve turn usage, got %s", lastRun.Result.RawJSON())
		}
		runHist, err := s.ReadHistory(id, session.HistoryQuery{RunID: lastRun.Run.ID})
		if err != nil {
			t.Fatal(err)
		}
		lastItem := runHist.Page.Items[len(runHist.Page.Items)-1].Entry.RawJSON()
		if !strings.Contains(string(lastItem), `"status":"background"`) ||
			!strings.Contains(string(lastItem), `"background":true`) ||
			strings.Contains(string(lastItem), `"isError":true`) {
			t.Fatalf("expected detached background tool to settle cleanly as non-error background, got %s", lastItem)
		}

		// 4) Parallel sync + async batch, followed by a silent next-step tool_call (no thinking/text).
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-ag-parallel"}); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			live, active, err := s.ReadLiveSession(id)
			if err == nil && active && len(live.State.Agent.ToolsRunning) == 2 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "ag-steer-silent-next", StreamingBehavior: agent.StreamingSteer}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)

		snapAll, err := s.SnapshotSession(id, "")
		if err != nil {
			t.Fatal(err)
		}
		startIdx := -1
		for i, e := range snapAll.Entries {
			if strings.Contains(string(e.RawJSON()), "wait-ag-parallel") {
				startIdx = i
				break
			}
		}
		if startIdx < 0 {
			t.Fatalf("wait-ag-parallel entry not found")
		}
		tail := snapAll.Entries[startIdx:]
		wantParallel := []string{
			"wait-ag-parallel",
			"bg-par",
			"fg-par",
			"FG_OK",
			"ag-steer-silent-next",
			"fg-next",
			"NEXT_OK",
			"after-silent-tool",
			`"status":"background"`,
		}
		if len(tail) != len(wantParallel) {
			var dump []string
			for i, e := range tail {
				dump = append(dump, fmt.Sprintf("[%d] %s", i, e.RawJSON()))
			}
			t.Fatalf("parallel tail len=%d, want %d:\n%s", len(tail), len(wantParallel), strings.Join(dump, "\n"))
		}
		for i, want := range wantParallel {
			if !strings.Contains(string(tail[i].RawJSON()), want) {
				t.Fatalf("parallel tail[%d] = %s, want %q", i, tail[i].RawJSON(), want)
			}
		}
	})

	t.Run("steer method commits immediately behind detached background tool and does not re-send on abort", func(t *testing.T) {
		prompts := filepath.Join(t.TempDir(), "prompts.txt")
		t.Setenv("PI_ACP_FIXTURE_PROMPTS", prompts)
		t.Setenv("PI_ACP_FIXTURE_STEER_METHOD", "yes")

		s, _ := fixtureBackend(t)
		state, err := s.NewSession(ctx, NewSessionOptions{CWD: s.DefaultCWD(), Backend: "opencode"})
		if err != nil {
			t.Fatal(err)
		}
		id := state.SessionID

		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "wait-tool-bg-method"}); err != nil {
			t.Fatal(err)
		}
		waitExternalStreaming(t, s, id)
		if _, err := s.Dispatch(ctx, id, PromptCommand{Message: "bg-method-steer", StreamingBehavior: agent.StreamingSteer}); err != nil {
			t.Fatal(err)
		}
		liveState, ok, err := s.LiveState(id)
		if err != nil || !ok || len(liveState.QueuedMessages.Steering) != 0 {
			t.Fatalf("expected _session/steering behind detached bg tool to commit immediately, got %+v ok=%v err=%v", liveState, ok, err)
		}
		if _, err := s.Dispatch(ctx, id, AbortCommand{}); err != nil {
			t.Fatal(err)
		}
		waitExternalIdle(t, s, id)

		gotLog, err := os.ReadFile(prompts)
		if err != nil {
			t.Fatal(err)
		}
		if count := strings.Count(string(gotLog), "bg-method-steer"); count != 1 {
			t.Fatalf("steer method prompt sent %d times (must be 1, not rescued on abort):\n%s", count, gotLog)
		}
		snap, err := s.SnapshotSession(id, "")
		if err != nil {
			t.Fatal(err)
		}
		last := string(snap.Entries[len(snap.Entries)-1].RawJSON())
		if !strings.Contains(last, `"status":"interrupted"`) {
			t.Fatalf("expected bg-m to settle as interrupted on cancel, got %s", last)
		}
	})
}

func TestBackendHistoryStreamingIDAfterCompaction(t *testing.T) {
	h, err := newBackendHistory(backendBinding{Info: SessionInfo{ID: "acp-seq-test", Backend: "antigravity", CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.appendCompaction("cmp-1", "## Summary", 50000, true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := h.update(acp.Update{SessionUpdate: "agent_message_chunk", Content: json.RawMessage(`{"type":"text","text":"streaming hello"}`)}, false); err != nil {
		t.Fatal(err)
	}
	snap := &agent.ReadSnapshot{MessageCount: 0}
	if err := h.live(snap); err != nil {
		t.Fatal(err)
	}
	if snap.Streaming == nil {
		t.Fatalf("expected streaming snapshot")
	}
	existing, err := h.manager.ReadSnapshot(session.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range existing.Entries {
		if entry.ID() == snap.Streaming.ID {
			t.Fatalf("streaming ID %q collides with committed entry %q", snap.Streaming.ID, entry.ID())
		}
	}
	if want := fmt.Sprintf("m%x", h.seq+1); snap.Streaming.ID != want {
		t.Fatalf("streaming ID = %q, want %q", snap.Streaming.ID, want)
	}
}
