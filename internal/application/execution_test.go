package application

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/testenv"
)

func requireExecutionOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newWorkerWorkspace(t *testing.T) (*Service, string, string) {
	t.Helper()
	ctx := context.Background()
	local, err := filepath.EvalSymlinks(t.TempDir())
	requireExecutionOK(t, err)
	remote, err := filepath.EvalSymlinks(t.TempDir())
	requireExecutionOK(t, err)
	dir := testenv.AgentDir(t)
	requireExecutionOK(t, os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"defaultProvider":"gateway","defaultModel":"a"}`), 0600))
	s := projectTestService(t, local, dir)
	requireExecutionOK(t, s.WriteModelProvider(ctx, "gateway", json.RawMessage(`{"api":"openai-completions","baseUrl":"http://localhost:1/v1","apiKey":"fixture","models":[{"id":"a"},{"id":"b"}]}`)))
	startConnectedWorker(t, s, "work", remote)
	return s, local, remote
}

func TestCommandPrefixAppliedOnceAcrossExecutionRoutes(t *testing.T) {
	ctx := context.Background()
	s, local, remote := newWorkerWorkspace(t)
	_, err := s.SaveEnvironment(ctx, env.Config{ID: "work", Driver: env.DriverWorker, DefaultCWD: remote, CommandPrefix: "printf 'prefix|'"})
	requireExecutionOK(t, err)
	st, err := s.NewSession(ctx, NewSessionOptions{EnvironmentID: "work", CWD: remote})
	requireExecutionOK(t, err)
	text, err := s.ExecuteControl(ctx, st.SessionID, []string{"env", "exec", "work", "printf 'body'"}, "", nil)
	requireExecutionOK(t, err)
	cmd, err := s.Dispatch(ctx, st.SessionID, BashCommand{Command: "printf 'body'"})
	requireExecutionOK(t, err)
	if !strings.Contains(text, "prefix|body") || strings.Count(text, "prefix|") != 1 || cmd.(BashResult).Result.Output != "prefix|body" {
		t.Fatalf("worker env exec = %q, bash = %q", text, cmd.(BashResult).Result.Output)
	}
	_, err = s.SaveEnvironment(ctx, env.Config{ID: env.LocalID, Driver: env.DriverLocal, DefaultCWD: local, CommandPrefix: "printf 'local|'"})
	requireExecutionOK(t, err)
	_, err = s.Dispatch(ctx, st.SessionID, SwitchEnvironmentCommand{EnvironmentID: env.LocalID, CWD: local})
	requireExecutionOK(t, err)
	cmd, err = s.Dispatch(ctx, st.SessionID, BashCommand{Command: "printf 'body'"})
	requireExecutionOK(t, err)
	if got := cmd.(BashResult).Result.Output; got != "local|body" {
		t.Fatalf("local prefix: %q", got)
	}
}

func TestWorkspaceModelDefaultsAndShellIsolation(t *testing.T) {
	ctx := context.Background()
	s, local, remote := newWorkerWorkspace(t)
	requireExecutionOK(t, os.MkdirAll(filepath.Join(remote, ".pi-go"), 0700))
	requireExecutionOK(t, os.WriteFile(filepath.Join(remote, ".pi-go", "settings.json"), []byte(`{"defaultProvider":"gateway","defaultModel":"b","enabledModels":["gateway/b"],"shellCommandPrefix":"printf 'remote_project|'"}`), 0600))
	_, err := s.TrustProject(ctx, "work", remote)
	requireExecutionOK(t, err)
	models, err := s.ListWorkspaceModels(ctx, "work", remote)
	requireExecutionOK(t, err)
	if models.DefaultModel == nil {
		t.Fatal("no projected workspace model")
	}
	native := NewSessionOptions{EnvironmentID: "work", CWD: remote}
	st, err := s.NewSession(ctx, native)
	requireExecutionOK(t, err)
	web := native
	web.Provider = models.DefaultModel.Provider
	web.ModelID = models.DefaultModel.ModelID
	wst, err := s.NewSession(ctx, web)
	requireExecutionOK(t, err)
	if st.Model.ID() != "b" || wst.Model.ID() != "b" {
		t.Fatalf("session default %s, workspace selector %s", st.Model.ID(), wst.Model.ID())
	}
	cmd, err := s.Dispatch(ctx, st.SessionID, BashCommand{Command: "printf 'body'"})
	requireExecutionOK(t, err)
	if got := cmd.(BashResult).Result.Output; got != "body" {
		t.Fatalf("project shell leaked into execution: %q", got)
	}
	_, err = s.Dispatch(ctx, st.SessionID, SwitchEnvironmentCommand{EnvironmentID: env.LocalID, CWD: local})
	requireExecutionOK(t, err)
	cmd, err = s.Dispatch(ctx, st.SessionID, BashCommand{Command: "printf 'body'"})
	requireExecutionOK(t, err)
	if got := cmd.(BashResult).Result.Output; got != "body" {
		t.Fatalf("project shell leaked into execution: %q", got)
	}
}

func TestDeletedEnvironmentSuspendsAllSessionExecution(t *testing.T) {
	ctx := context.Background()
	s, local, remote := newWorkerWorkspace(t)
	st, err := s.NewSession(ctx, NewSessionOptions{CWD: local})
	requireExecutionOK(t, err)
	_, err = s.Dispatch(ctx, st.SessionID, SwitchEnvironmentCommand{EnvironmentID: "work", CWD: remote})
	requireExecutionOK(t, err)
	requireExecutionOK(t, s.DeleteEnvironment(ctx, "work"))
	live, ok, err := s.LiveState(st.SessionID)
	requireExecutionOK(t, err)
	info, err := s.ExecuteControl(ctx, st.SessionID, []string{"session", "info", "--json"}, "", nil)
	requireExecutionOK(t, err)
	var view struct {
		ActiveEnvironmentID string
		ActiveOffline       bool
		ActiveStatus        string
	}
	requireExecutionOK(t, json.Unmarshal([]byte(info), &view))
	_, err = s.Dispatch(ctx, st.SessionID, BashCommand{Command: "printf 'body'"})
	if !ok || !live.ActiveEnvOffline || !view.ActiveOffline || view.ActiveEnvironmentID != "work" || !errors.Is(err, env.ErrOffline) || !strings.Contains(err.Error(), "env use") {
		t.Fatalf("deleted target live=%t offline=%t control=%+v err=%v", ok, live.ActiveEnvOffline, view, err)
	}
	assertExecutionSuspended(t, s, st.SessionID)
	_, err = s.Dispatch(ctx, st.SessionID, SwitchEnvironmentCommand{EnvironmentID: "missing"})
	if err == nil {
		t.Fatal("nonexistent environment selected")
	}
	_, err = s.Dispatch(ctx, st.SessionID, ReloadCommand{})
	requireExecutionOK(t, err)
	assertExecutionSuspended(t, s, st.SessionID)
	agentDir := s.AgentDir()
	requireExecutionOK(t, s.Close(ctx))
	reopened := projectTestService(t, local, agentDir)
	token, _ := startConnectedWorker(t, reopened, "work", remote)
	assertExecutionSuspended(t, reopened, st.SessionID)
	_, err = reopened.Dispatch(ctx, st.SessionID, SwitchEnvironmentCommand{EnvironmentID: "work", CWD: remote})
	requireExecutionOK(t, err)
	cmd, err := reopened.Dispatch(ctx, st.SessionID, BashCommand{Command: "pwd"})
	requireExecutionOK(t, err)
	if got := strings.TrimSpace(cmd.(BashResult).Result.Output); got != remote {
		t.Fatalf("wrong resumed cwd: %s", got)
	}
	requireExecutionOK(t, reopened.Close(ctx))
	third := projectTestService(t, local, agentDir)
	connectWorkerWithToken(t, third, "work", remote, token)
	_, err = third.Dispatch(ctx, st.SessionID, BashCommand{Command: "pwd"})
	requireExecutionOK(t, err)
}

func assertExecutionSuspended(t *testing.T, s *Service, id string) {
	t.Helper()
	ctx := context.Background()
	for _, args := range [][]string{{"env", "exec", "local", "pwd"}, {"env", "cp", "local:/file", "work:/file"}, {"env", "read", "local:/file"}} {
		if _, err := s.ExecuteControl(ctx, id, args, "", nil); err == nil || !strings.Contains(err.Error(), "env use") {
			t.Fatalf("suspended %v: %v", args, err)
		}
	}
	if _, err := s.ExecuteControl(ctx, id, []string{"env", "list"}, "", nil); err != nil {
		t.Fatalf("env list while suspended: %v", err)
	}
	if _, err := s.Dispatch(ctx, id, BashCommand{Command: "pwd"}); !errors.Is(err, env.ErrOffline) || !strings.Contains(err.Error(), "env use") {
		t.Fatalf("suspended bash: %v", err)
	}
}

func TestInactiveSessionInfoUsesBranchTarget(t *testing.T) {
	ctx := context.Background()
	s, local, remote := newWorkerWorkspace(t)
	d, err := session.SessionDirForEnvAgentDir("local", env.PathStylePOSIX, local, s.AgentDir())
	requireExecutionOK(t, err)
	mgr, err := session.CreateSessionManagerWithOptions(local, d, session.ManagerOptions{NewSession: session.NewSessionOptions{ID: "session-a", EnvironmentID: "local", PathStyle: env.PathStylePOSIX}})
	requireExecutionOK(t, err)
	user, _ := llm.NewUserTextMessage("hello", time.Now())
	_, err = mgr.AppendLLMMessage(ctx, user)
	requireExecutionOK(t, err)
	tb, _ := llm.NewTextBlock("hi")
	msg, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	_, err = mgr.AppendLLMMessage(ctx, msg)
	requireExecutionOK(t, err)
	_, err = mgr.AppendEnvironmentChange("work", remote, env.PathStylePOSIX)
	requireExecutionOK(t, err)
	requireExecutionOK(t, mgr.Close())
	meta, err := s.ReadSessionMetadata("session-a")
	requireExecutionOK(t, err)
	raw, err := s.ExecuteControl(ctx, "session-a", []string{"session", "info", "--json"}, "", nil)
	requireExecutionOK(t, err)
	var view struct {
		ActiveEnvironmentID string
		ActiveCWD           string
	}
	requireExecutionOK(t, json.Unmarshal([]byte(raw), &view))
	if meta.ActiveEnvironmentID != "work" || view.ActiveEnvironmentID != "work" || meta.ActiveCWD != remote || view.ActiveCWD != remote {
		t.Fatalf("inactive targets differ, metadata %s:%s control %+v", meta.ActiveEnvironmentID, meta.ActiveCWD, view)
	}
}

func TestImportOverridePersistsOnCopyOnly(t *testing.T) {
	ctx := context.Background()
	original, err := filepath.EvalSymlinks(t.TempDir())
	requireExecutionOK(t, err)
	replacement, err := filepath.EvalSymlinks(t.TempDir())
	requireExecutionOK(t, err)
	s := projectTestService(t, t.TempDir(), testenv.AgentDir(t))
	mgr, err := session.CreateSessionManager(original, t.TempDir(), session.NewSessionOptions{ID: "import-with-cwd"})
	requireExecutionOK(t, err)
	appendCatalogMessage(t, mgr, "question", time.UnixMilli(1000), false)
	appendCatalogMessage(t, mgr, "answer", time.UnixMilli(2000), true)
	path, _ := mgr.SessionFile()
	requireExecutionOK(t, mgr.Close())
	st, err := s.NewSession(ctx, NewSessionOptions{CWD: replacement})
	requireExecutionOK(t, err)
	imp, err := s.ImportSession(ctx, st.SessionID, path, replacement)
	requireExecutionOK(t, err)
	cmd, err := s.Dispatch(ctx, imp.State.SessionID, BashCommand{Command: "printf '%s' \"$PWD\""})
	requireExecutionOK(t, err)
	if imp.State.CWD != replacement || imp.State.ActiveCWD != replacement || cmd.(BashResult).Result.Output != replacement {
		t.Fatalf("import primary=%s active=%s output=%q", imp.State.CWD, imp.State.ActiveCWD, cmd.(BashResult).Result.Output)
	}
	agentDir := s.AgentDir()
	requireExecutionOK(t, s.Close(ctx))
	fresh := projectTestService(t, replacement, agentDir)
	meta, err := fresh.ReadSessionMetadata(imp.State.SessionID)
	requireExecutionOK(t, err)
	if meta.ActiveCWD != replacement {
		t.Fatalf("import reverted on reopen: %s", meta.ActiveCWD)
	}
	src, err := session.OpenSessionManager(path, filepath.Dir(path), "")
	requireExecutionOK(t, err)
	defer src.Close()
	if src.Cwd() != original {
		t.Fatalf("import modified source cwd: %s", src.Cwd())
	}
}

func TestLocalGitHonorsDriverSettings(t *testing.T) {
	ctx := context.Background()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	requireExecutionOK(t, err)
	s := projectTestService(t, cwd, testenv.AgentDir(t))
	runLocalGit(t, cwd, "init", "-q")
	runLocalGit(t, cwd, "commit", "--allow-empty", "-m", "initial")
	requireExecutionOK(t, os.WriteFile(filepath.Join(cwd, "new.txt"), []byte("demo"), 0600))
	ignoreFile := filepath.Join(t.TempDir(), "ignore")
	requireExecutionOK(t, os.WriteFile(ignoreFile, []byte("new.txt\n"), 0600))
	_, err = s.SaveEnvironment(ctx, env.Config{ID: env.LocalID, Driver: env.DriverLocal, DefaultCWD: cwd, Env: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.excludesFile", "GIT_CONFIG_VALUE_0": ignoreFile}})
	requireExecutionOK(t, err)
	view, err := s.GetGitStatus(ctx, env.LocalID, cwd)
	requireExecutionOK(t, err)
	if len(view.Files) != 0 {
		t.Fatalf("driver Git excludes ignored: %v", view.Files)
	}
}
