package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/session"
)

func TestSessionCLIControlsBorrowedOwnerAndRejectsOtherSessions(t *testing.T) {
	ctx := context.Background()
	manager, err := session.InMemorySessionManager(t.TempDir(), session.NewSessionOptions{ID: "live-cli-test"})
	if err != nil {
		t.Fatal(err)
	}
	scripted, _ := provider.NewScriptedProvider(provider.ScriptedConfig{})
	current, err := agent.NewSession(agent.SessionConfig{Provider: scripted, SessionManager: manager})
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close(ctx)
	server := httptest.NewServer(sessionControlHandler(application.BorrowSessionContext(current), "fixture-token"))
	defer server.Close()
	t.Setenv("PI_SESSION_ID", manager.SessionID())
	t.Setenv("PI_SESSION_ENDPOINT", server.URL+"/session")
	t.Setenv("PI_SESSION_TOKEN", "fixture-token")
	invoke := func(input string, args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		code := RunSession(ctx, args, strings.NewReader(input), &stdout, &stderr)
		return stdout.String(), stderr.String(), code
	}
	output, stderr, code := invoke("continue in module A\n", "--json", "context", "new", "--handoff-stdin", "--request-id", "retry-one")
	if code != 0 {
		t.Fatalf("new: %d %s", code, stderr)
	}
	var change agent.ContextChangeResult
	if err := json.Unmarshal([]byte(output), &change); err != nil || change.State != "completed" {
		t.Fatalf("change %s %v", output, err)
	}
	count := len(manager.Entries())
	_, stderr, code = invoke("continue in module A\n", "context", "new", "--handoff-stdin", "--request-id", "retry-one")
	if code != 0 || len(manager.Entries()) != count {
		t.Fatalf("retry: %d %s", code, stderr)
	}
	_, stderr, code = invoke("different", "context", "new", "--handoff-stdin", "--request-id", "retry-one")
	if code == 0 || len(manager.Entries()) != count {
		t.Fatal("conflicting request accepted", stderr)
	}
	for _, credentials := range []struct{ id, token string }{{manager.SessionID(), "bad-token"}, {"another-session", "fixture-token"}} {
		request := sessionControlRequest{SessionID: credentials.id, Action: "change", Change: agent.ContextChangeRequest{Mode: "handoff", Handoff: "unauthorized"}}
		if _, err := callSessionControl(ctx, server.URL+"/session", credentials.token, request); err == nil {
			t.Fatal("unauthorized command succeeded")
		}
	}
	if len(manager.Entries()) != count {
		t.Fatal("rejected control changed transcript")
	}
	data, _ := json.Marshal(sessionControlRequest{SessionID: manager.SessionID(), Action: "status"})
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/session", bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer fixture-token")
	request.Header.Set("Origin", "https://unrelated.example")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatal("browser origin accepted")
	}
	output, stderr, code = invoke("", "--json", "context", "status")
	if code != 0 || !strings.Contains(output, change.WindowID) {
		t.Fatal("status did not reflect owner", stderr)
	}
}

func TestSessionCLIHelpDoesNotRequireASelectedSession(t *testing.T) {
	t.Setenv("PI_SESSION_ID", "")
	t.Setenv("PI_SESSION_ENDPOINT", "")
	for _, args := range [][]string{{"--help"}, {"history", "--help"}, {"history", "read", "--help"}, {"context", "--help"}, {"context", "new", "--help"}} {
		var stdout, stderr bytes.Buffer
		if code := RunSession(context.Background(), args, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("%v: %d %s", args, code, stderr.String())
		}
	}
}

type stubExternalTarget struct {
	state application.State
}

func (s stubExternalTarget) SessionID() string { return s.state.SessionID }
func (s stubExternalTarget) Info() application.SessionInfo {
	backendID := ""
	if s.state.Backend != nil {
		backendID = s.state.Backend.ID
	}
	return application.SessionInfo{
		ID:            s.state.SessionID,
		Backend:       backendID,
		EnvironmentID: s.state.EnvironmentID,
		CWD:           s.state.CWD,
	}
}
func (s stubExternalTarget) LiveState() (application.State, error) { return s.state, nil }
func (s stubExternalTarget) ReadHistoryView(session.HistoryViewQuery) (session.HistoryView, error) {
	return session.HistoryView{SessionID: s.state.SessionID}, nil
}
func (s stubExternalTarget) Dispatch(context.Context, application.Command) (application.CommandResult, error) {
	return nil, context.Canceled
}

func TestSessionCLIInfoReadsExternalLiveState(t *testing.T) {
	env, closer, err := AttachExternalSession(stubExternalTarget{
		state: application.State{
			SessionID:     "acp-TESTSESSIONID12345678901234",
			CWD:           "/tmp/work",
			ThinkingLevel: "high",
			MessageCount:  4,
			Backend: &application.BackendState{
				ID:           "antigravity",
				Model:        "gemini-4-neon",
				Capabilities: acp.Capabilities{LoadSession: true, Fork: true, SystemPrompt: true},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	t.Setenv("PI_SESSION_ID", "acp-TESTSESSIONID12345678901234")
	t.Setenv("PI_SESSION_ENDPOINT", env["PI_SESSION_ENDPOINT"])
	t.Setenv("PI_SESSION_TOKEN", env["PI_SESSION_TOKEN"])

	var stdout, stderr bytes.Buffer
	if code := RunSession(context.Background(), []string{"--json", "info"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("info json failed: %d %s", code, stderr.String())
	}
	var got sessionLiveInfo
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Backend != "antigravity" || got.Model != "gemini-4-neon" || got.ThinkingLevel != "high" || got.MessageCount != 4 || got.Capabilities == nil || !got.Capabilities.Fork {
		t.Fatalf("unexpected live info: %+v", got)
	}
	stdout.Reset()
	if code := RunSession(context.Background(), []string{"info"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("info text failed: %d %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "model=antigravity/gemini-4-neon\n") {
		t.Fatalf("unexpected text output: %s", stdout.String())
	}
}

func TestSessionCLIInfoAndListTrailingFlagsAndEnvironmentFields(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	localCWD := t.TempDir()

	// 1. Live session info with trailing `--json` and switched active environment.
	controlEnv, closer, err := AttachExternalSession(stubExternalTarget{
		state: application.State{
			SessionID:           "acp-LIVEENV0123456789",
			EnvironmentID:       env.LocalID,
			CWD:                 localCWD,
			ActiveEnvironmentID: "prod-ssh",
			ActiveCWD:           "/srv/app",
			ThinkingLevel:       "medium",
			MessageCount:        3,
			Backend: &application.BackendState{
				ID:    "claude-code",
				Model: "claude-sonnet-4-5",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	t.Setenv("PI_SESSION_ID", "acp-LIVEENV0123456789")
	t.Setenv("PI_SESSION_ENDPOINT", controlEnv["PI_SESSION_ENDPOINT"])
	t.Setenv("PI_SESSION_TOKEN", controlEnv["PI_SESSION_TOKEN"])
	t.Setenv("PI_SESSION_AGENT_DIR", agentDir)

	var stdout, stderr bytes.Buffer
	if code := RunSession(ctx, []string{"info", "--json"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("session info --json failed: code=%d stderr=%s", code, stderr.String())
	}
	var liveInfo sessionLiveInfo
	if err := json.Unmarshal(stdout.Bytes(), &liveInfo); err != nil {
		t.Fatalf("decode session info --json: %v\nstdout=%s", err, stdout.String())
	}
	if liveInfo.EnvironmentID != env.LocalID || liveInfo.ActiveEnvironmentID != "prod-ssh" || liveInfo.ActiveCWD != "/srv/app" {
		t.Fatalf("unexpected live environment info: %+v", liveInfo)
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"info"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("session info text failed: code=%d stderr=%s", code, stderr.String())
	}
	for _, want := range []string{
		"environment=local\n",
		"active_environment=prod-ssh\n",
		"cwd=" + localCWD + "\n",
		"active_cwd=/srv/app\n",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("session info text missing %q:\n%s", want, stdout.String())
		}
	}

	// Trailing --json on `session list` works and includes live session environment.
	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"list", "--json"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("session list --json failed: code=%d stderr=%s", code, stderr.String())
	}
	var listed []application.SessionInfo
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("decode session list --json: %v\nstdout=%s", err, stdout.String())
	}
	if len(listed) == 0 || listed[0].ID != "acp-LIVEENV0123456789" || listed[0].EnvironmentID != env.LocalID {
		t.Fatalf("unexpected session list --json: %+v", listed)
	}

	// Extra positional args still rejected for info/list.
	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"info", "unexpected"}, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatalf("expected error for positional arg to session info")
	}
	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"list", "unexpected"}, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatalf("expected error for positional arg to session list")
	}

	// 2. Saved offline session with switched remote (unconfigured/offline) active environment.
	savedDir := filepath.Join(agentDir, "sessions", "saved")
	mgr, err := session.CreateSessionManager(localCWD, savedDir, session.NewSessionOptions{
		ID:            "saved-env-session",
		EnvironmentID: env.LocalID,
	})
	if err != nil {
		t.Fatal(err)
	}
	userMsg, err := llm.NewUserTextMessage("check remote status", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AppendLLMMessage(ctx, userMsg); err != nil {
		t.Fatal(err)
	}
	replyBlock, err := llm.NewTextBlock("switched to offline worker")
	if err != nil {
		t.Fatal(err)
	}
	prov := llm.AssistantProvenance{Provider: "openai", API: "openai-completions", Model: "gpt-5"}
	assistantMsg, err := llm.NewAssistantTextMessage([]llm.TextBlock{replyBlock}, llm.FinishStop, llm.Usage{}, time.Now(), prov)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AppendLLMMessage(ctx, assistantMsg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AppendEnvironmentChangeContext(ctx, "offline-worker", "/remote/work", env.PathStylePOSIX); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}

	clearSessionControlEnv(t)

	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"info", "--id", "saved-env-session", "--agent-dir", agentDir, "--json"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("offline session info --json failed: code=%d stderr=%s", code, stderr.String())
	}
	var offlineInfo sessionLiveInfo
	if err := json.Unmarshal(stdout.Bytes(), &offlineInfo); err != nil {
		t.Fatalf("decode offline session info JSON: %v\nstdout=%s", err, stdout.String())
	}
	if offlineInfo.EnvironmentID != env.LocalID ||
		offlineInfo.ActiveEnvironmentID != "offline-worker" ||
		offlineInfo.ActiveCWD != "/remote/work" ||
		!offlineInfo.ActiveEnvOffline {
		t.Fatalf("unexpected offline session info: %+v", offlineInfo)
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"info", "--id", "saved-env-session", "--agent-dir", agentDir}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("offline session info text failed: code=%d stderr=%s", code, stderr.String())
	}
	for _, want := range []string{
		"environment=local\n",
		"active_environment=offline-worker\n",
		"active_env_offline=true\n",
		"active_cwd=/remote/work\n",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("offline session info text missing %q:\n%s", want, stdout.String())
		}
	}

	// Offline `session list` text includes environment column and `--json` works after `list`.
	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"list", "--agent-dir", agentDir}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("offline session list text failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "saved-env-session\tlocal\t") {
		t.Fatalf("offline session list text missing environment column:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunSession(ctx, []string{"list", "--agent-dir", agentDir, "--json"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("offline session list --json failed: code=%d stderr=%s", code, stderr.String())
	}
	var offlineListed []application.SessionInfo
	if err := json.Unmarshal(stdout.Bytes(), &offlineListed); err != nil {
		t.Fatalf("decode offline session list --json: %v\nstdout=%s", err, stdout.String())
	}
	if len(offlineListed) != 1 || offlineListed[0].ID != "saved-env-session" || offlineListed[0].EnvironmentID != env.LocalID {
		t.Fatalf("unexpected offline session list: %+v", offlineListed)
	}
}

func TestContextHandoffInstructionMentionsRemoteEnvironments(t *testing.T) {
	if !strings.Contains(contextHandoffInstruction, "execution environments") {
		t.Fatalf("contextHandoffInstruction missing multi-environment guidance: %q", contextHandoffInstruction)
	}
}
