package control_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/tool"
)

// fakeRemoteDriver wraps a LocalDriver's filesystem/exec over a temp root
// while presenting itself as a non-local Worker driver so we can deterministically
// test security invariants (InheritHostEnv/BaseEnv), cross-env cp, and remote ops.
type fakeRemoteDriver struct {
	id         string
	info       env.Info
	inner      *env.LocalDriver
	mu         sync.Mutex
	execReqs   []env.ExecRequest
	execHook   func(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error)
	pingCalled bool
}

func newFakeRemoteDriver(id, name, desc, root string, cfgEnv map[string]string) *fakeRemoteDriver {
	cfg := env.Config{
		ID:          id,
		Name:        name,
		Description: desc,
		Driver:      env.DriverWorker,
		DefaultCWD:  root,
		Env:         cfgEnv,
	}
	inner := env.NewLocalDriver(env.Config{
		ID:         env.LocalID,
		Driver:     env.DriverLocal,
		DefaultCWD: root,
		Env:        cfgEnv,
	})
	return &fakeRemoteDriver{
		id: id,
		info: env.Info{
			ID:          id,
			Name:        name,
			Description: desc,
			Driver:      env.DriverWorker,
			OS:          "linux",
			Arch:        "amd64",
			PathStyle:   env.LocalPathStyle(),
			DefaultCWD:  root,
			HomeDir:     root,
			Status:      env.StatusOnline,
			Capabilities: env.Capabilities{
				Exec:   true,
				FileIO: true,
				PTY:    true,
				Search: true,
			},
			Config: cfg.Redacted(),
		},
		inner: inner,
	}
}

func (f *fakeRemoteDriver) ID() string               { return f.id }
func (f *fakeRemoteDriver) Kind() env.DriverKind     { return env.DriverWorker }
func (f *fakeRemoteDriver) SnapshotInfo() env.Info   { return f.info }
func (f *fakeRemoteDriver) PathStyle() env.PathStyle { return f.info.PathStyle }
func (f *fakeRemoteDriver) FileIO() env.FileIO       { return f.inner.FileIO() }
func (f *fakeRemoteDriver) OpenPTY(ctx context.Context, opts env.PTYOptions) (env.PTYSession, error) {
	return f.inner.OpenPTY(ctx, opts)
}
func (f *fakeRemoteDriver) Ping(ctx context.Context) (env.Info, error) {
	f.mu.Lock()
	f.pingCalled = true
	f.mu.Unlock()
	return f.info, nil
}
func (f *fakeRemoteDriver) Close() error { return nil }
func (f *fakeRemoteDriver) Exec(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
	f.mu.Lock()
	f.execReqs = append(f.execReqs, req)
	hook := f.execHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, req, sink)
	}
	// Run using a clean isolated env without Core secrets if hook is nil.
	safeReq := req
	safeReq.InheritHostEnv = false
	safeReq.BaseEnv = []string{"PATH=" + os.Getenv("PATH")}
	return f.inner.Exec(ctx, safeReq, sink)
}

type fakeEnvAccess struct {
	mu           sync.RWMutex
	drivers      map[string]env.Driver
	acquireCount map[string]int
}

func newFakeEnvAccess(drivers ...env.Driver) *fakeEnvAccess {
	m := make(map[string]env.Driver, len(drivers))
	for _, d := range drivers {
		m[d.ID()] = d
	}
	return &fakeEnvAccess{
		drivers:      m,
		acquireCount: make(map[string]int),
	}
}

func (a *fakeEnvAccess) List() []env.Info {
	a.mu.RLock()
	defer a.mu.RUnlock()
	infos := make([]env.Info, 0, len(a.drivers))
	if local, ok := a.drivers[env.LocalID]; ok {
		infos = append(infos, local.SnapshotInfo())
	}
	for id, d := range a.drivers {
		if id == env.LocalID {
			continue
		}
		infos = append(infos, d.SnapshotInfo())
	}
	return infos
}

func (a *fakeEnvAccess) GetInfo(id string) (env.Info, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	d, ok := a.drivers[env.NormalizeID(id)]
	if !ok {
		return env.Info{}, false
	}
	return d.SnapshotInfo(), true
}

func (a *fakeEnvAccess) Acquire(_ context.Context, id string) (env.Driver, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	norm := env.NormalizeID(id)
	a.acquireCount[norm]++
	d, ok := a.drivers[norm]
	if !ok {
		return nil, env.ErrNotFound
	}
	return d, nil
}

type fakeSessionAccess struct {
	sessionID       string
	primaryEnvID    string
	activeEnvID     string
	activeCWD       string
	liveInfo        control.SessionLiveInfo
	switchFn        func(ctx context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error)
	contextStatusFn func() (agent.ContextStatus, error)
	contextChangeFn func(ctx context.Context, req agent.ContextChangeRequest) (agent.ContextChangeResult, error)
	historyFn       func(q session.HistoryViewQuery) (session.HistoryView, error)
}

func (s *fakeSessionAccess) SessionID() string     { return s.sessionID }
func (s *fakeSessionAccess) EnvironmentID() string { return s.primaryEnvID }
func (s *fakeSessionAccess) ActiveEnvironment() (string, string) {
	return s.activeEnvID, s.activeCWD
}
func (s *fakeSessionAccess) AdmitExecution(ctx context.Context) (context.Context, error) {
	return ctx, nil
}

func (s *fakeSessionAccess) SwitchEnvironment(ctx context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error) {
	if s.switchFn != nil {
		return s.switchFn(ctx, envID, cwd)
	}
	return agent.EnvironmentChangeResult{State: "completed", EnvironmentID: envID, CWD: cwd}, nil
}
func (s *fakeSessionAccess) ContextStatus() (agent.ContextStatus, error) {
	if s.contextStatusFn != nil {
		return s.contextStatusFn()
	}
	return agent.ContextStatus{
		SessionID:       s.sessionID,
		WindowID:        session.InitialContextWindow,
		EstimatedTokens: 1200,
		ContextWindow:   128000,
		RemainingTokens: 126800,
		ReserveTokens:   16384,
		ReminderTokens:  25600,
		AutoCompaction:  true,
	}, nil
}
func (s *fakeSessionAccess) RequestContextChange(ctx context.Context, req agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
	if s.contextChangeFn != nil {
		return s.contextChangeFn(ctx, req)
	}
	return agent.ContextChangeResult{RequestID: "req-1", Mode: req.Mode, State: "accepted"}, nil
}
func (s *fakeSessionAccess) ReadHistoryView(q session.HistoryViewQuery) (session.HistoryView, error) {
	if s.historyFn != nil {
		return s.historyFn(q)
	}
	return session.HistoryView{SessionID: s.sessionID, View: q.View}, nil
}
func (s *fakeSessionAccess) LiveInfo() control.SessionLiveInfo {
	return s.liveInfo
}

type fakeAssets struct {
	agentDir    string
	docsDir     string
	readmePath  string
	artifactDir string
}

func (a fakeAssets) AgentDir() string    { return a.agentDir }
func (a fakeAssets) DocsDir() string     { return a.docsDir }
func (a fakeAssets) ReadmePath() string  { return a.readmePath }
func (a fakeAssets) ArtifactDir() string { return a.artifactDir }

func TestControlStrictWhitelistAndHelp(t *testing.T) {
	ctx := context.Background()
	help, err := control.Execute(ctx, control.Deps{}, []string{"--help"}, "", nil)
	if err != nil {
		t.Fatalf("--help error = %v", err)
	}
	for _, want := range []string{"env", "session", "docs", "artifact"} {
		if !strings.Contains(help, want) {
			t.Fatalf("root help missing %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "skill") {
		t.Fatalf("root help unexpectedly advertised removed skill subcommand:\n%s", help)
	}
	if help2, err := control.Execute(ctx, control.Deps{}, nil, "", nil); err != nil || help2 != help {
		t.Fatalf("empty args help = %q, %v", help2, err)
	}
	for _, disallowed := range []string{"skill", "web", "tui", "update", "auth", "serve", "worker", "models", "login", "logout"} {
		if _, err := control.Execute(ctx, control.Deps{}, []string{disallowed}, "", nil); err == nil {
			t.Fatalf("command %q should be rejected by strict whitelist", disallowed)
		}
	}
	if _, err := control.Execute(ctx, control.Deps{}, []string{"skill", "list"}, "", nil); err == nil || !strings.Contains(err.Error(), "unknown or disallowed") {
		t.Fatalf("skill list = %v, want unknown or disallowed command error", err)
	}
}

func TestControlEnvCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell exec test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	remoteDir := t.TempDir()

	localDrv := env.NewLocalDriver(env.Config{
		ID:          env.LocalID,
		Name:        "Local",
		Description: "Core host",
		Driver:      env.DriverLocal,
		DefaultCWD:  localDir,
	})
	remoteDrv := newFakeRemoteDriver("gpu-1", "GPU Box", "A100 training node", remoteDir, map[string]string{"REMOTE_ONLY": "yes"})
	envs := newFakeEnvAccess(localDrv, remoteDrv)

	var lastSwitch struct{ envID, cwd string }
	sess := &fakeSessionAccess{
		sessionID:    "sess-1",
		primaryEnvID: env.LocalID,
		activeEnvID:  env.LocalID,
		activeCWD:    localDir,
		switchFn: func(_ context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error) {
			lastSwitch.envID, lastSwitch.cwd = envID, cwd
			return agent.EnvironmentChangeResult{
				State:         "accepted",
				EnvironmentID: envID,
				CWD:           cwd,
			}, nil
		},
	}
	deps := control.Deps{Envs: envs, Session: sess}

	// 1. env list (zero network I/O: no Acquire, no Ping)
	out, err := control.Execute(ctx, deps, []string{"env", "list"}, "", nil)
	if err != nil {
		t.Fatalf("env list: %v", err)
	}
	if !strings.Contains(out, "local *") || !strings.Contains(out, "gpu-1") || !strings.Contains(out, "A100 training node") || !strings.Contains(out, "linux/amd64") {
		t.Fatalf("env list output = %q", out)
	}
	if envs.acquireCount["gpu-1"] != 0 || remoteDrv.pingCalled {
		t.Fatalf("env list must perform zero network I/O: acquire=%d ping=%v", envs.acquireCount["gpu-1"], remoteDrv.pingCalled)
	}

	// env list --json
	jsonOut, err := control.Execute(ctx, deps, []string{"env", "list", "--json"}, "", nil)
	if err != nil {
		t.Fatalf("env list --json: %v", err)
	}
	var infos []env.Info
	if err := json.Unmarshal([]byte(jsonOut), &infos); err != nil || len(infos) != 2 {
		t.Fatalf("env list --json = %q, err=%v", jsonOut, err)
	}

	// 2. env info
	infoOut, err := control.Execute(ctx, deps, []string{"env", "info", "gpu-1"}, "", nil)
	if err != nil {
		t.Fatalf("env info: %v", err)
	}
	if !strings.Contains(infoOut, "id=gpu-1") || !strings.Contains(infoOut, "driver=worker") || !strings.Contains(infoOut, "status=online") {
		t.Fatalf("env info output = %q", infoOut)
	}
	if _, err := control.Execute(ctx, deps, []string{"env", "info", "missing"}, "", nil); !errors.Is(err, env.ErrNotFound) {
		t.Fatalf("env info missing = %v, want ErrNotFound", err)
	}

	// 3. env use (mid-run accepted switch returns clear present-tense guidance for subsequent tool calls)
	useOut, err := control.Execute(ctx, deps, []string{"env", "use", "gpu-1", remoteDir}, "", nil)
	if err != nil {
		t.Fatalf("env use: %v", err)
	}
	if lastSwitch.envID != "gpu-1" || lastSwitch.cwd != remoteDir {
		t.Fatalf("switch args = %+v", lastSwitch)
	}
	wantUse := "Queued environment switch to gpu-1 (cwd: " + remoteDir + ") [worker, linux/amd64, posix]. It takes effect after this tool batch"
	if !strings.Contains(useOut, wantUse) || strings.Contains(strings.ToLower(useOut), "next turn") {
		t.Fatalf("env use output = %q, want %q without confusing 'next turn'", useOut, wantUse)
	}
	useJSONOut, err := control.Execute(ctx, deps, []string{"env", "use", "gpu-1", remoteDir, "--json"}, "", nil)
	if err != nil {
		t.Fatalf("env use --json: %v", err)
	}
	var useRes agent.EnvironmentChangeResult
	if err := json.Unmarshal([]byte(useJSONOut), &useRes); err != nil || useRes.State != "accepted" || useRes.EnvironmentID != "gpu-1" || useRes.CWD != remoteDir {
		t.Fatalf("env use --json = %q (parsed=%+v err=%v)", useJSONOut, useRes, err)
	}
	if _, err := control.Execute(ctx, deps, []string{"env", "use", "does-not-exist"}, "", nil); !errors.Is(err, env.ErrNotFound) {
		t.Fatalf("env use nonexistent = %v, want ErrNotFound", err)
	}

	// 4. env exec (streaming report + ctx cancellation + never inherits Core host env for non-local!)
	var streamed []string
	execOut, err := control.Execute(ctx, deps, []string{"env", "exec", "gpu-1", "--cwd", remoteDir, "--", "printf 'hello\\nworld\\n'"}, "", func(chunk string) {
		streamed = append(streamed, chunk)
	})
	if err != nil {
		t.Fatalf("env exec: %v", err)
	}
	if !strings.Contains(execOut, "hello") || !strings.Contains(execOut, "world") {
		t.Fatalf("env exec output = %q", execOut)
	}
	if !strings.Contains(strings.Join(streamed, ""), "hello") {
		t.Fatalf("env exec did not stream via report callback: %v", streamed)
	}
	if len(remoteDrv.execReqs) != 1 || remoteDrv.execReqs[0].InheritHostEnv || len(remoteDrv.execReqs[0].BaseEnv) != 0 {
		t.Fatalf("SECURITY VIOLATION: remote execReq inherited host env: %+v", remoteDrv.execReqs[0])
	}

	// env exec cancellation
	cancelCtx, cancel := context.WithCancel(ctx)
	remoteDrv.execHook = func(c context.Context, _ env.ExecRequest, _ env.OutputSink) (env.ExitStatus, error) {
		cancel()
		<-c.Done()
		return env.ExitStatus{}, c.Err()
	}
	if _, err := control.Execute(cancelCtx, deps, []string{"env", "exec", "gpu-1", "sleep 5"}, "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled env exec = %v, want context.Canceled", err)
	}
	remoteDrv.execHook = nil

	// 5. env write (stdin and --content), read, edit, ls, grep, find
	if _, err := control.Execute(ctx, deps, []string{"env", "write", "gpu-1", "sub/notes.txt"}, "alpha\nbeta\ngamma\n", nil); err != nil {
		t.Fatalf("env write stdin: %v", err)
	}
	if _, err := control.Execute(ctx, deps, []string{"env", "write", "gpu-1", "sub/other.md", "--content", "Hello World\n"}, "", nil); err != nil {
		t.Fatalf("env write --content: %v", err)
	}
	readOut, err := control.Execute(ctx, deps, []string{"env", "read", "gpu-1", "sub/notes.txt", "--offset", "2", "--limit", "1"}, "", nil)
	if err != nil {
		t.Fatalf("env read: %v", err)
	}
	if !strings.Contains(readOut, "beta") || strings.Contains(readOut, "alpha") {
		t.Fatalf("env read offset/limit = %q", readOut)
	}
	if _, err := control.Execute(ctx, deps, []string{"env", "edit", "gpu-1", "sub/notes.txt", "--old", "beta", "--new", "BETA_EDITED"}, "", nil); err != nil {
		t.Fatalf("env edit: %v", err)
	}
	editedOut, err := control.Execute(ctx, deps, []string{"env", "read", "gpu-1", "sub/notes.txt"}, "", nil)
	if err != nil || !strings.Contains(editedOut, "BETA_EDITED") {
		t.Fatalf("env read after edit = %q, %v", editedOut, err)
	}
	lsOut, err := control.Execute(ctx, deps, []string{"env", "ls", "gpu-1", "sub"}, "", nil)
	if err != nil || !strings.Contains(lsOut, "notes.txt") || !strings.Contains(lsOut, "other.md") {
		t.Fatalf("env ls = %q, %v", lsOut, err)
	}
	grepOut, err := control.Execute(ctx, deps, []string{"env", "grep", "gpu-1", "beta_edited", "sub", "-i", "--glob", "*.txt"}, "", nil)
	if err != nil || !strings.Contains(grepOut, "BETA_EDITED") {
		t.Fatalf("env grep = %q, %v", grepOut, err)
	}
	findOut, err := control.Execute(ctx, deps, []string{"env", "find", "gpu-1", "*.md", "sub"}, "", nil)
	if err != nil || !strings.Contains(findOut, "other.md") {
		t.Fatalf("env find = %q, %v", findOut, err)
	}

	// 6. env cp (remote -> local file and directory)
	cpOut, err := control.Execute(ctx, deps, []string{"env", "cp", "gpu-1:sub/notes.txt", "local:copied.txt"}, "", nil)
	if err != nil {
		t.Fatalf("env cp file: %v", err)
	}
	if !strings.Contains(cpOut, "Copied") {
		t.Fatalf("env cp output = %q", cpOut)
	}
	copiedBytes, err := os.ReadFile(filepath.Join(localDir, "copied.txt"))
	if err != nil || !strings.Contains(string(copiedBytes), "BETA_EDITED") {
		t.Fatalf("copied file = %q, %v", string(copiedBytes), err)
	}
}

func TestControlSessionCommands(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	cwd := t.TempDir()

	// Create two real session managers: active session + secondary saved session.
	sessionsDir := filepath.Join(agentDir, "sessions", "--test--")
	activeMgr, err := session.CreateSessionManager(cwd, sessionsDir, session.NewSessionOptions{ID: "sess-active"})
	if err != nil {
		t.Fatal(err)
	}
	defer activeMgr.Close()
	u1, err := llm.NewUserTextMessage("find the needle in haystack", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := activeMgr.AppendLLMMessage(ctx, u1); err != nil {
		t.Fatal(err)
	}

	otherMgr, err := session.CreateSessionManager(cwd, sessionsDir, session.NewSessionOptions{ID: "sess-other"})
	if err != nil {
		t.Fatal(err)
	}
	defer otherMgr.Close()
	uOther, err := llm.NewUserTextMessage("secondary session memory", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherMgr.AppendLLMMessage(ctx, uOther); err != nil {
		t.Fatal(err)
	}

	var capturedReq agent.ContextChangeRequest
	tokens := uint64(4200)
	pct := 3.3
	sess := &fakeSessionAccess{
		sessionID:    "sess-active",
		primaryEnvID: env.LocalID,
		activeEnvID:  "worker-1",
		activeCWD:    "/workspace",
		liveInfo: control.SessionLiveInfo{
			SessionID:           "sess-active",
			EnvironmentID:       env.LocalID,
			ActiveEnvironmentID: "worker-1",
			ActiveCWD:           "/workspace",
			Provider:            "openai",
			Model:               "gpt-5",
			ThinkingLevel:       "medium",
			SessionName:         "Demo",
			Phase:               "idle",
			MessageCount:        1,
			ContextUsage:        &agent.ContextUsage{Tokens: &tokens, ContextWindow: 128000, Percent: &pct},
		},
		contextChangeFn: func(_ context.Context, req agent.ContextChangeRequest) (agent.ContextChangeResult, error) {
			capturedReq = req
			return agent.ContextChangeResult{RequestID: "req-99", Mode: req.Mode, State: "accepted"}, nil
		},
		historyFn: func(q session.HistoryViewQuery) (session.HistoryView, error) {
			return activeMgr.ReadHistoryView(q)
		},
	}

	deps := control.Deps{
		Session: sess,
		Assets:  fakeAssets{agentDir: agentDir},
		ListSessions: func() ([]session.SessionInfo, error) {
			return []session.SessionInfo{
				{ID: "sess-active", EnvironmentID: env.LocalID, Cwd: cwd, Name: "Demo"},
				{ID: "sess-other", EnvironmentID: "worker-1", Cwd: "/workspace", Name: "Other"},
			}, nil
		},
		ReadHistoryByID: func(id string, q session.HistoryViewQuery) (session.HistoryView, error) {
			if id == "sess-other" {
				return otherMgr.ReadHistoryView(q)
			}
			return session.HistoryView{}, errors.New("not found")
		},
	}

	// session info (text & JSON)
	infoText, err := control.Execute(ctx, deps, []string{"session", "info"}, "", nil)
	if err != nil || !strings.Contains(infoText, "session=sess-active") || !strings.Contains(infoText, "activeEnvironment=worker-1") || !strings.Contains(infoText, "model=openai/gpt-5") {
		t.Fatalf("session info = %q, %v", infoText, err)
	}
	infoJSON, err := control.Execute(ctx, deps, []string{"session", "info", "--json"}, "", nil)
	if err != nil {
		t.Fatalf("session info --json: %v", err)
	}
	var decodedInfo control.SessionLiveInfo
	if err := json.Unmarshal([]byte(infoJSON), &decodedInfo); err != nil || decodedInfo.ActiveEnvironmentID != "worker-1" {
		t.Fatalf("decoded session info = %+v, err=%v", decodedInfo, err)
	}

	// session list
	listText, err := control.Execute(ctx, deps, []string{"session", "list"}, "", nil)
	if err != nil || !strings.Contains(listText, "sess-active") || !strings.Contains(listText, "sess-other") {
		t.Fatalf("session list = %q, %v", listText, err)
	}

	// session context status
	statusOut, err := control.Execute(ctx, deps, []string{"session", "context", "status"}, "", nil)
	if err != nil || !strings.Contains(statusOut, "Session sess-active") || !strings.Contains(statusOut, "Estimated used: 1200") {
		t.Fatalf("session context status = %q, %v", statusOut, err)
	}

	// session context new --handoff-stdin
	newOut, err := control.Execute(ctx, deps, []string{"session", "context", "new", "--handoff-stdin", "--request-id", "h1"}, "progress summary via stdin", nil)
	if err != nil || !strings.Contains(newOut, "handoff: accepted") {
		t.Fatalf("session context new --handoff-stdin = %q, %v", newOut, err)
	}
	if capturedReq.Mode != "handoff" || capturedReq.Handoff != "progress summary via stdin" || capturedReq.ID != "h1" {
		t.Fatalf("captured handoff req = %+v", capturedReq)
	}

	// session context new --handoff TEXT
	if _, err := control.Execute(ctx, deps, []string{"session", "context", "new", "--handoff", "inline handoff"}, "", nil); err != nil {
		t.Fatalf("session context new --handoff: %v", err)
	}
	if capturedReq.Handoff != "inline handoff" {
		t.Fatalf("captured inline handoff = %q", capturedReq.Handoff)
	}

	// session context new --handoff-file PATH MUST fail when deps.Envs is nil
	// (never fall back to unconfined host os.ReadFile).
	handoffPath := filepath.Join(cwd, "handoff.txt")
	if err := os.WriteFile(handoffPath, []byte("file handoff body"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Execute(ctx, deps, []string{"session", "context", "new", "--handoff-file", handoffPath}, "", nil); err == nil {
		t.Fatal("expected --handoff-file to reject when deps.Envs is nil")
	}

	// With deps.Envs configured, --handoff-file reads strictly through active environment FileIO.
	handoffDrv := env.NewLocalDriverWithRoots(env.Config{ID: "worker-1", Driver: env.DriverLocal, DefaultCWD: cwd}, []string{cwd})
	depsWithEnv := deps
	depsWithEnv.Envs = newFakeEnvAccess(handoffDrv)
	sess.activeCWD = cwd
	if _, err := control.Execute(ctx, depsWithEnv, []string{"session", "context", "new", "--handoff-file", "handoff.txt"}, "", nil); err != nil {
		t.Fatalf("session context new --handoff-file with Envs: %v", err)
	}
	if capturedReq.Handoff != "file handoff body" {
		t.Fatalf("captured file handoff = %q", capturedReq.Handoff)
	}
	// Restore session activeCWD for remaining assertions.
	sess.activeCWD = "/workspace/repo"

	// Reject multiple handoff sources
	if _, err := control.Execute(ctx, deps, []string{"session", "context", "new", "--handoff-stdin", "--handoff", "x"}, "y", nil); err == nil {
		t.Fatal("expected error when both --handoff-stdin and --handoff are specified")
	}

	// session context compact
	if _, err := control.Execute(ctx, deps, []string{"session", "context", "compact", "--instructions", "focus on tests"}, "", nil); err != nil {
		t.Fatalf("session context compact: %v", err)
	}
	if capturedReq.Mode != "compact" || capturedReq.Instructions != "focus on tests" {
		t.Fatalf("captured compact req = %+v", capturedReq)
	}

	// session history read / search (--query and positional) / windows / --id other
	histRead, err := control.Execute(ctx, deps, []string{"session", "history", "read", "--view", "dialogue"}, "", nil)
	if err != nil || !strings.Contains(histRead, "find the needle in haystack") {
		t.Fatalf("session history read = %q, %v", histRead, err)
	}
	histSearchFlag, err := control.Execute(ctx, deps, []string{"session", "history", "search", "--query", "NEEDLE"}, "", nil)
	if err != nil || !strings.Contains(histSearchFlag, "needle") {
		t.Fatalf("session history search --query = %q, %v", histSearchFlag, err)
	}
	histSearchPos, err := control.Execute(ctx, deps, []string{"session", "history", "search", "haystack", "--view", "dialogue"}, "", nil)
	if err != nil || !strings.Contains(histSearchPos, "haystack") {
		t.Fatalf("session history search positional = %q, %v", histSearchPos, err)
	}
	histWindows, err := control.Execute(ctx, deps, []string{"session", "history", "windows", "--json"}, "", nil)
	if err != nil || !strings.Contains(histWindows, session.InitialContextWindow) {
		t.Fatalf("session history windows = %q, %v", histWindows, err)
	}
	histOther, err := control.Execute(ctx, deps, []string{"session", "history", "read", "--id", "sess-other"}, "", nil)
	if err != nil || !strings.Contains(histOther, "secondary session memory") {
		t.Fatalf("session history read --id sess-other = %q, %v", histOther, err)
	}
}

func TestControlAssetsDocsArtifactsAndSecurity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	docsDir := filepath.Join(root, "docs")
	artifactDir := filepath.Join(agentDir, "artifacts")
	outsideSecret := filepath.Join(root, "secret.txt")

	for _, dir := range []string{
		filepath.Join(docsDir, "guides"),
		artifactDir,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	readmePath := filepath.Join(root, "README.md")
	if err := os.WriteFile(readmePath, []byte("# Core README\nLine 2\nLine 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "usage.md"), []byte("usage line 1\nusage line 2\nusage line 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "guides", "remote.md"), []byte("remote guide\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Symlink(outsideSecret, filepath.Join(docsDir, "escape.md"))
	}

	// Overflow artifact
	artifactName := "pi-bash-overflow123.log"
	if err := os.WriteFile(filepath.Join(artifactDir, artifactName), []byte("line1\nline2\nline3\nline4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	deps := control.Deps{
		Assets: fakeAssets{
			agentDir:    agentDir,
			docsDir:     docsDir,
			readmePath:  readmePath,
			artifactDir: artifactDir,
		},
	}

	// docs list (root & subdir)
	docsList, err := control.Execute(ctx, deps, []string{"docs", "list"}, "", nil)
	if err != nil || !strings.Contains(docsList, "README.md") || !strings.Contains(docsList, "usage.md") || !strings.Contains(docsList, "guides/") {
		t.Fatalf("docs list = %q, %v", docsList, err)
	}
	subList, err := control.Execute(ctx, deps, []string{"docs", "list", "guides"}, "", nil)
	if err != nil || !strings.Contains(subList, "remote.md") {
		t.Fatalf("docs list guides = %q, %v", subList, err)
	}

	// docs read (README.md, usage.md, docs/usage.md, offset/limit)
	readmeOut, err := control.Execute(ctx, deps, []string{"docs", "read", "README.md", "--offset", "2", "--limit", "1"}, "", nil)
	if err != nil || !strings.Contains(readmeOut, "Line 2") || strings.Contains(readmeOut, "Core README") {
		t.Fatalf("docs read README.md = %q, %v", readmeOut, err)
	}
	usageOut, err := control.Execute(ctx, deps, []string{"docs", "read", "docs/usage.md"}, "", nil)
	if err != nil || !strings.Contains(usageOut, "usage line 1") {
		t.Fatalf("docs read docs/usage.md = %q, %v", usageOut, err)
	}

	// docs traversal & symlink escape rejection
	for _, bad := range []string{"../secret.txt", "docs/../../secret.txt", outsideSecret} {
		if _, err := control.Execute(ctx, deps, []string{"docs", "read", bad}, "", nil); err == nil {
			t.Fatalf("docs read %q should be rejected", bad)
		}
	}
	if _, err := control.Execute(ctx, deps, []string{"docs", "list", ".."}, "", nil); err == nil {
		t.Fatal("docs list .. should be rejected")
	}
	if runtime.GOOS != "windows" {
		if _, err := control.Execute(ctx, deps, []string{"docs", "read", "escape.md"}, "", nil); err == nil {
			t.Fatal("docs read symlink escape should be rejected")
		}
	}

	// artifact read (by ref, offset/limit, json, rejection of bad ref)
	artOut, err := control.Execute(ctx, deps, []string{"artifact", "read", artifactName, "--offset", "2", "--limit", "2"}, "", nil)
	if err != nil || !strings.Contains(artOut, "line2\nline3") || !strings.Contains(artOut, "--offset 4") {
		t.Fatalf("artifact read = %q, %v", artOut, err)
	}
	if _, err := control.Execute(ctx, deps, []string{"artifact", "read", "../secret.txt"}, "", nil); err == nil {
		t.Fatal("artifact read traversal should be rejected")
	}
}

func TestControlToolAdapter(t *testing.T) {
	ctx := context.Background()
	remoteDir := t.TempDir()
	remoteDrv := newFakeRemoteDriver("box", "Box", "test box", remoteDir, nil)
	remoteDrv.execHook = func(_ context.Context, _ env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		_ = sink([]byte("chunk-1\n"))
		_ = sink([]byte("chunk-2\n"))
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}
	deps := control.Deps{Envs: newFakeEnvAccess(remoteDrv)}
	exec, def, resTool := control.NewTool(deps)

	if exec.Name() != control.ToolName || def.Name() != control.ToolName || resTool.Name != control.ToolName {
		t.Fatalf("names = %q / %q / %q", exec.Name(), def.Name(), resTool.Name)
	}
	if def.Strict() {
		t.Fatal("control tool definition strict should be false because stdin is optional")
	}
	if !strings.Contains(def.Description(), "Core docs,") || strings.Contains(def.Description(), "docs/skills") || strings.Contains(def.Description(), "skill") {
		t.Fatalf("control tool description unexpected: %q", def.Description())
	}
	if !strings.Contains(resTool.Snippet, "Core docs,") || strings.Contains(resTool.Snippet, "docs/skills") || strings.Contains(resTool.Snippet, "skill") {
		t.Fatalf("control tool snippet unexpected: %q", resTool.Snippet)
	}

	// Reject unknown properties (additionalProperties: false)
	if _, err := exec.Execute(ctx, "call-1", []byte(`{"args":["--help"],"extra":123}`), nil); err == nil {
		t.Fatal("expected error for unknown property")
	}
	// Reject missing args
	if _, err := exec.Execute(ctx, "call-2", []byte(`{}`), nil); err == nil {
		t.Fatal("expected error for missing args")
	}

	// Streaming ToolUpdate
	var updates []string
	out, err := exec.Execute(ctx, "call-3", []byte(`{"args":["env","exec","box","echo ok"]}`), func(u agent.ToolUpdate) {
		updates = append(updates, u.Text)
	})
	if err != nil {
		t.Fatalf("Execute env exec: %v", err)
	}
	if !strings.Contains(out.Text, "chunk-1") || !strings.Contains(out.Text, "chunk-2") {
		t.Fatalf("output = %q", out.Text)
	}
	if len(updates) < 2 {
		t.Fatalf("expected streamed ToolUpdates, got %v", updates)
	}

	// Pre-cancelled context
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := exec.Execute(cctx, "call-4", []byte(`{"args":["--help"]}`), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Execute = %v, want context.Canceled", err)
	}

	// Ensure unused imports don't creep in (sanity check interfaces).
	var _ io.Closer = remoteDrv
	var _ fs.FileMode = 0
}

func TestControlEnvExecOverflowSpillsToCoreArtifacts(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote")
	artifactDir := filepath.Join(root, "artifacts")
	if err := os.MkdirAll(remoteDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Build > 50 KiB output (~75 KiB across 1000 lines).
	var bigPayload strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&bigPayload, "line-%04d %s\n", i, strings.Repeat("A", 65))
	}
	fullBig := bigPayload.String()
	if len(fullBig) <= tool.DefaultMaxOutputBytes {
		t.Fatalf("test fixture too small: %d bytes", len(fullBig))
	}

	remoteDrv := newFakeRemoteDriver("gpu-1", "GPU Box", "A100", remoteDir, nil)
	remoteDrv.execHook = func(_ context.Context, _ env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		// Emit in multiple chunks.
		raw := []byte(fullBig)
		for off := 0; off < len(raw); off += 4096 {
			end := off + 4096
			if end > len(raw) {
				end = len(raw)
			}
			if err := sink(raw[off:end]); err != nil {
				return env.ExitStatus{}, err
			}
		}
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}

	deps := control.Deps{
		Envs:   newFakeEnvAccess(remoteDrv),
		Assets: fakeAssets{artifactDir: artifactDir},
	}

	// 1. Direct control.Execute overflow > 50 KiB spills to Core artifact and prints consistent hint.
	out, err := control.Execute(ctx, deps, []string{"env", "exec", "gpu-1", "big-cmd"}, "", nil)
	if err != nil {
		t.Fatalf("env exec >50KiB: %v", err)
	}
	if len(out) > tool.DefaultMaxOutputBytes {
		t.Fatalf("inline env exec output exceeded %d bytes: got %d", tool.DefaultMaxOutputBytes, len(out))
	}
	if !strings.Contains(out, "line-1000") {
		t.Fatalf("expected tail line-1000 in inline output")
	}
	reHint := regexp.MustCompile(`Full output archived on Core as (pi-control-[A-Za-z0-9._-]+\.log) \(read via pi-go tool args \["artifact", "read", "(pi-control-[A-Za-z0-9._-]+\.log)", "--offset", "1", "--limit", "100"\]\)\.`)
	matches := reHint.FindStringSubmatch(out)
	if len(matches) != 3 || matches[1] != matches[2] {
		t.Fatalf("missing or malformed Core artifact continuation hint:\n%s", out[max(0, len(out)-400):])
	}
	ref := matches[1]

	// Verify artifact can be read back from line 1 via `artifact read`.
	page1, err := control.Execute(ctx, deps, []string{"artifact", "read", ref, "--offset", "1", "--limit", "3"}, "", nil)
	if err != nil {
		t.Fatalf("artifact read %s: %v", ref, err)
	}
	if !strings.Contains(page1, "line-0001") || !strings.Contains(page1, "line-0003") || strings.Contains(page1, "line-0004") {
		t.Fatalf("artifact read page1 = %q", page1)
	}
	if !strings.Contains(page1, "Continue with: pi-go artifact read "+ref+" --offset 4") {
		t.Fatalf("artifact read continuation hint should use pi-go: %q", page1)
	}

	// 2. Through control.NewTool(deps), env exec overflow MUST NOT double-truncate or create a 2nd artifact.
	toolArtifactDir := filepath.Join(root, "tool-artifacts")
	if err := os.MkdirAll(toolArtifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	toolDeps := control.Deps{
		Envs:   newFakeEnvAccess(remoteDrv),
		Assets: fakeAssets{artifactDir: toolArtifactDir},
	}
	toolExec, _, _ := control.NewTool(toolDeps)
	toolOut, err := toolExec.Execute(ctx, "call-big", []byte(`{"args":["env","exec","gpu-1","big-cmd"]}`), nil)
	if err != nil {
		t.Fatalf("tool env exec: %v", err)
	}
	if !reHint.MatchString(toolOut.Text) {
		t.Fatalf("tool env exec missing consistent hint:\n%s", toolOut.Text[max(0, len(toolOut.Text)-400):])
	}
	entries, err := os.ReadDir(toolArtifactDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 artifact file (no double truncation), got %d", len(entries))
	}

	// 3. Overflow by line count (>2000 lines, <50 KiB) also spills to Core artifact.
	var manyLines strings.Builder
	for i := 1; i <= 2500; i++ {
		fmt.Fprintf(&manyLines, "L%d\n", i)
	}
	remoteDrv.execHook = func(_ context.Context, _ env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		_ = sink([]byte(manyLines.String()))
		return env.ExitStatus{Code: 1, HasCode: true}, nil
	}
	lineOut, lineErr := control.Execute(ctx, deps, []string{"env", "exec", "gpu-1", "many-lines"}, "", nil)
	if lineErr == nil || !strings.Contains(lineErr.Error(), "code 1") {
		t.Fatalf("expected exit code 1 error, got %v", lineErr)
	}
	lineMatches := reHint.FindStringSubmatch(lineOut)
	if len(lineMatches) != 3 {
		t.Fatalf("expected >2000-line output to spill to artifact even on non-zero exit:\n%s", lineOut[max(0, len(lineOut)-400):])
	}
	linePage, err := control.Execute(ctx, deps, []string{"artifact", "read", lineMatches[1], "--offset", "1", "--limit", "2"}, "", nil)
	if err != nil || !strings.Contains(linePage, "L1\nL2") {
		t.Fatalf("artifact read for >2000-line spill = (%q, %v)", linePage, err)
	}

	// 4. Without ArtifactDir, gracefully bounds tail output without spilling to disk.
	noAssetDeps := control.Deps{Envs: newFakeEnvAccess(remoteDrv)}
	noAssetOut, _ := control.Execute(ctx, noAssetDeps, []string{"env", "exec", "gpu-1", "many-lines"}, "", nil)
	if !strings.Contains(noAssetOut, "Output truncated.") || strings.Contains(noAssetOut, "archived on Core") {
		t.Fatalf("no-artifact overflow output = %q", noAssetOut[max(0, len(noAssetOut)-300):])
	}

	// 5. Through control.NewTool(deps) WITH a non-nil progress report callback,
	// env exec overflow MUST STILL spill to 1 Core artifact AND stream progress updates!
	remoteDrv.execHook = func(_ context.Context, _ env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		raw := []byte(fullBig)
		for off := 0; off < len(raw); off += 4096 {
			end := min(off+4096, len(raw))
			if err := sink(raw[off:end]); err != nil {
				return env.ExitStatus{}, err
			}
		}
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}
	toolStreamArtifactDir := filepath.Join(root, "tool-stream-artifacts")
	if err := os.MkdirAll(toolStreamArtifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	toolStreamExec, _, _ := control.NewTool(control.Deps{
		Envs:   newFakeEnvAccess(remoteDrv),
		Assets: fakeAssets{artifactDir: toolStreamArtifactDir},
	})
	var toolUpdates strings.Builder
	toolStreamOut, err := toolStreamExec.Execute(ctx, "call-big-stream", []byte(`{"args":["env","exec","gpu-1","big-cmd"]}`), func(u agent.ToolUpdate) {
		toolUpdates.WriteString(u.Text)
	})
	if err != nil {
		t.Fatalf("tool env exec with report: %v", err)
	}
	if !reHint.MatchString(toolStreamOut.Text) {
		t.Fatalf("tool env exec with report missing Core artifact hint:\n%s", toolStreamOut.Text[max(0, len(toolStreamOut.Text)-400):])
	}
	if toolUpdates.Len() != len(fullBig) {
		t.Fatalf("tool progress updates length = %d, want %d", toolUpdates.Len(), len(fullBig))
	}
	toolStreamEntries, err := os.ReadDir(toolStreamArtifactDir)
	if err != nil || len(toolStreamEntries) != 1 {
		t.Fatalf("expected 1 artifact file for native tool with report, got %d (err=%v)", len(toolStreamEntries), err)
	}

	// 6. Direct-streamed control.Execute(..., nonNilReport) (e.g. CLI loopback)
	// MUST NOT create orphan artifacts on Core disk while streaming full output!
	cliArtifactDir := filepath.Join(root, "cli-stream-artifacts")
	if err := os.MkdirAll(cliArtifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cliDeps := control.Deps{
		Envs:   newFakeEnvAccess(remoteDrv),
		Assets: fakeAssets{artifactDir: cliArtifactDir},
	}
	var streamedCLI strings.Builder
	cliOut, err := control.Execute(ctx, cliDeps, []string{"env", "exec", "gpu-1", "big-cmd"}, "", func(chunk string) {
		streamedCLI.WriteString(chunk)
	})
	if err != nil {
		t.Fatalf("streamed control.Execute env exec: %v", err)
	}
	if streamedCLI.String() != fullBig {
		t.Fatalf("streamed CLI output length = %d, want %d", streamedCLI.Len(), len(fullBig))
	}
	if strings.Contains(cliOut, "archived on Core") {
		t.Fatalf("direct-streamed CLI env exec unexpectedly archived an orphan artifact:\n%s", cliOut[max(0, len(cliOut)-300):])
	}
	cliEntries, err := os.ReadDir(cliArtifactDir)
	if err != nil || len(cliEntries) != 0 {
		t.Fatalf("direct-streamed CLI env exec leaked %d orphan artifacts (err=%v)", len(cliEntries), err)
	}

	// 7. Explicit Deps.SkipExecSpill disables spilling even without a report callback or via NewTool.
	skipArtifactDir := filepath.Join(root, "skip-spill-artifacts")
	if err := os.MkdirAll(skipArtifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skipDeps := control.Deps{
		Envs:          newFakeEnvAccess(remoteDrv),
		Assets:        fakeAssets{artifactDir: skipArtifactDir},
		SkipExecSpill: true,
	}
	skipOut, err := control.Execute(ctx, skipDeps, []string{"env", "exec", "gpu-1", "big-cmd"}, "", nil)
	if err != nil {
		t.Fatalf("SkipExecSpill env exec: %v", err)
	}
	if strings.Contains(skipOut, "archived on Core") || !strings.Contains(skipOut, "Output truncated.") {
		t.Fatalf("SkipExecSpill output unexpected:\n%s", skipOut[max(0, len(skipOut)-300):])
	}
	skipToolExec, _, _ := control.NewTool(skipDeps)
	skipToolOut, err := skipToolExec.Execute(ctx, "call-skip", []byte(`{"args":["env","exec","gpu-1","big-cmd"]}`), nil)
	if err != nil {
		t.Fatalf("SkipExecSpill tool exec: %v", err)
	}
	if strings.Contains(skipToolOut.Text, "archived on Core") {
		t.Fatalf("SkipExecSpill tool output archived unexpectedly:\n%s", skipToolOut.Text[max(0, len(skipToolOut.Text)-300):])
	}
	skipEntries, err := os.ReadDir(skipArtifactDir)
	if err != nil || len(skipEntries) != 0 {
		t.Fatalf("SkipExecSpill wrote %d artifacts, want 0 (err=%v)", len(skipEntries), err)
	}
}

func TestControlEnvTestDisableSwitchAndWave1Statuses(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	localDir := t.TempDir()

	// Real *env.Manager with Wave 1 drivers: local (online), ssh (ready), docker (ready), disconnected worker (offline).
	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if _, err := mgr.SaveConfig(env.Config{
		ID:         "ssh-box",
		Name:       "SSH Box",
		Driver:     env.DriverSSH,
		DefaultCWD: "/srv/app",
		SSH:        &env.SSHConfig{Host: "127.0.0.1", Port: 2222, User: "dev"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SaveConfig(env.Config{
		ID:         "dkr-box",
		Name:       "Docker Box",
		Driver:     env.DriverDocker,
		DefaultCWD: "/workspace",
		Docker:     &env.DockerConfig{Container: "dev-container"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SaveConfig(env.Config{
		ID:     "wrk-off",
		Name:   "Offline Worker",
		Driver: env.DriverWorker,
		Worker: &env.WorkerConfig{TokenHash: env.HashToken("test-token-value")},
	}); err != nil {
		t.Fatal(err)
	}

	deps := control.Deps{Envs: mgr}

	// 1. Wave 1 honest statuses in env list & env info (zero network I/O!).
	listOut, err := control.Execute(ctx, deps, []string{"env", "list"}, "", nil)
	if err != nil {
		t.Fatalf("env list: %v", err)
	}
	for _, want := range []string{
		"local\tname=Local\tdriver=local\tstatus=online",
		"ssh-box\tname=SSH Box\tdriver=ssh\tstatus=ready",
		"dkr-box\tname=Docker Box\tdriver=docker\tstatus=ready",
		"wrk-off\tname=Offline Worker\tdriver=worker\tstatus=offline",
	} {
		if !strings.Contains(listOut, want) {
			t.Fatalf("env list missing %q:\n%s", want, listOut)
		}
	}

	sshInfo, err := control.Execute(ctx, deps, []string{"env", "info", "ssh-box"}, "", nil)
	if err != nil || !strings.Contains(sshInfo, "driver=ssh") || !strings.Contains(sshInfo, "status=ready") {
		t.Fatalf("env info ssh-box = (%q, %v)", sshInfo, err)
	}
	dkrInfo, err := control.Execute(ctx, deps, []string{"env", "info", "dkr-box"}, "", nil)
	if err != nil || !strings.Contains(dkrInfo, "driver=docker") || !strings.Contains(dkrInfo, "status=ready") {
		t.Fatalf("env info dkr-box = (%q, %v)", dkrInfo, err)
	}
	wrkInfo, err := control.Execute(ctx, deps, []string{"env", "info", "wrk-off"}, "", nil)
	if err != nil || !strings.Contains(wrkInfo, "driver=worker") || !strings.Contains(wrkInfo, "status=offline") {
		t.Fatalf("env info wrk-off = (%q, %v)", wrkInfo, err)
	}

	// 2. env test <id> works automatically against *env.Manager (via Test type assertion).
	testText, err := control.Execute(ctx, deps, []string{"env", "test", "local"}, "", nil)
	if err != nil || !strings.HasPrefix(testText, "OK local (driver=local, status=online") {
		t.Fatalf("env test local = (%q, %v)", testText, err)
	}
	testJSON, err := control.Execute(ctx, deps, []string{"env", "test", "local", "--json"}, "", nil)
	if err != nil {
		t.Fatalf("env test local --json: %v", err)
	}
	var probed env.Info
	if err := json.Unmarshal([]byte(testJSON), &probed); err != nil || probed.ID != env.LocalID || probed.Status != env.StatusOnline {
		t.Fatalf("env test local --json = %q (parsed=%+v err=%v)", testJSON, probed, err)
	}
	if _, err := control.Execute(ctx, deps, []string{"env", "test", "wrk-off"}, "", nil); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("env test wrk-off = %v, want ErrOffline", err)
	}
	if _, err := control.Execute(ctx, deps, []string{"env", "test", "missing"}, "", nil); !errors.Is(err, env.ErrNotFound) {
		t.Fatalf("env test missing = %v, want ErrNotFound", err)
	}

	// 3. Explicit Deps.TestEnvironment takes precedence over Envs.
	var customTestedID string
	customDeps := control.Deps{
		Envs: mgr,
		TestEnvironment: func(_ context.Context, id string) (env.Info, error) {
			customTestedID = id
			return env.Info{
				ID:         id,
				Driver:     env.DriverWorker,
				Status:     env.StatusOnline,
				OS:         "linux",
				Arch:       "arm64",
				DefaultCWD: "/opt/work",
			}, nil
		},
	}
	customOut, err := control.Execute(ctx, customDeps, []string{"env", "test", "wrk-off"}, "", nil)
	if err != nil || customTestedID != "wrk-off" || customOut != "OK wrk-off (driver=worker, status=online, platform=linux/arm64, defaultCwd=/opt/work)" {
		t.Fatalf("custom TestEnvironment = (%q, %v), id=%q", customOut, err, customTestedID)
	}

	// 4. DisableEnvSwitch hides `use <id> [cwd]` from env --help and rejects env use cleanly.
	helpDefault, err := control.Execute(ctx, deps, []string{"env", "--help"}, "", nil)
	if err != nil || !strings.Contains(helpDefault, "use <id> [cwd]") || !strings.Contains(helpDefault, "test <id>") {
		t.Fatalf("default env --help = %q, %v", helpDefault, err)
	}
	switchCalled := false
	disabledDeps := control.Deps{
		Envs:             mgr,
		DisableEnvSwitch: true,
		Session: &fakeSessionAccess{
			switchFn: func(context.Context, string, string) (agent.EnvironmentChangeResult, error) {
				switchCalled = true
				return agent.EnvironmentChangeResult{}, nil
			},
		},
	}
	helpDisabled, err := control.Execute(ctx, disabledDeps, []string{"env", "--help"}, "", nil)
	if err != nil {
		t.Fatalf("disabled env --help: %v", err)
	}
	if strings.Contains(helpDisabled, "use <id>") {
		t.Fatalf("DisableEnvSwitch=true must omit `use` from env --help:\n%s", helpDisabled)
	}
	if !strings.Contains(helpDisabled, "test <id>") {
		t.Fatalf("DisableEnvSwitch=true should still include `test` in env --help:\n%s", helpDisabled)
	}
	if _, err := control.Execute(ctx, disabledDeps, []string{"env", "use", "ssh-box"}, "", nil); err == nil || !strings.Contains(err.Error(), "does not support switching") {
		t.Fatalf("disabled env use err = %v", err)
	}
	if switchCalled {
		t.Fatal("DisableEnvSwitch=true must reject env use before calling Session.SwitchEnvironment")
	}

	// 5. DisableEnvSwitch omits the ` *` active marker in `env list` even when Session reports an active environment.
	disabledWithActive := control.Deps{
		Envs:             mgr,
		DisableEnvSwitch: true,
		Session: &fakeSessionAccess{
			sessionID:   "ext-acp",
			activeEnvID: "ssh-box",
			activeCWD:   "/srv/app",
		},
	}
	extListOut, err := control.Execute(ctx, disabledWithActive, []string{"env", "list"}, "", nil)
	if err != nil {
		t.Fatalf("DisableEnvSwitch env list: %v", err)
	}
	if strings.Contains(extListOut, " *") {
		t.Fatalf("DisableEnvSwitch=true must omit ` *` active marker in env list:\n%s", extListOut)
	}
	enabledWithActive := disabledWithActive
	enabledWithActive.DisableEnvSwitch = false
	nativeListOut, err := control.Execute(ctx, enabledWithActive, []string{"env", "list"}, "", nil)
	if err != nil {
		t.Fatalf("native env list: %v", err)
	}
	if !strings.Contains(nativeListOut, "ssh-box *\t") {
		t.Fatalf("native env list missing ` *` active marker for ssh-box:\n%s", nativeListOut)
	}
}

func TestControlEnvExecShellFreeArgsAndUnsetEnvScrubbing(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()
	remoteDir := t.TempDir()

	// 1. Verify ExecRequest shape on a Windows-style remote driver:
	//    - multi-arg -> ExecRequest.Args set directly, Command empty (shell-free, no cmd.exe injection)
	//    - single-arg -> ExecRequest.Command set, Args empty
	//    - UnsetEnv populated with all stripped PI_* session keys
	winRemote := newFakeRemoteDriver("win-box", "Win Box", "Windows worker", remoteDir, nil)
	winRemote.info.OS = "windows"
	winRemote.info.PathStyle = env.PathStyleWindows
	winRemote.execHook = func(_ context.Context, _ env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		_ = sink([]byte("ok\n"))
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}

	localDrv := env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal, DefaultCWD: localDir})
	deps := control.Deps{Envs: newFakeEnvAccess(localDrv, winRemote)}

	multiArgs := []string{"python", "-c", `print("a & calc | %PATH% ^ >out")`}
	if _, err := control.Execute(ctx, deps, append([]string{"env", "exec", "win-box", "--"}, multiArgs...), "", nil); err != nil {
		t.Fatalf("multi-arg env exec: %v", err)
	}
	if _, err := control.Execute(ctx, deps, []string{"env", "exec", "win-box", "--", "echo single-shell"}, "", nil); err != nil {
		t.Fatalf("single-arg env exec: %v", err)
	}

	if len(winRemote.execReqs) != 2 {
		t.Fatalf("captured %d execReqs, want 2", len(winRemote.execReqs))
	}
	multiReq := winRemote.execReqs[0]
	if multiReq.Command != "" {
		t.Fatalf("multi-arg env exec set Command=%q, want empty (shell-free Args)", multiReq.Command)
	}
	if len(multiReq.Args) != len(multiArgs) {
		t.Fatalf("multi-arg env exec Args = %#v, want %#v", multiReq.Args, multiArgs)
	}
	for i := range multiArgs {
		if multiReq.Args[i] != multiArgs[i] {
			t.Fatalf("multi-arg env exec Args[%d] = %q, want %q", i, multiReq.Args[i], multiArgs[i])
		}
	}

	singleReq := winRemote.execReqs[1]
	if singleReq.Command != "echo single-shell" || len(singleReq.Args) != 0 {
		t.Fatalf("single-arg env exec = (Command=%q, Args=%#v)", singleReq.Command, singleReq.Args)
	}

	wantUnset := []string{
		"PI_SESSION_ENDPOINT",
		"PI_SESSION_TOKEN",
		"PI_SESSION_ID",
		"PI_SESSION_FILE",
		"PI_SESSION_AGENT_DIR",
		"PI_EXECUTABLE",
	}
	for idx, req := range winRemote.execReqs {
		unsetSet := map[string]bool{}
		for _, k := range req.UnsetEnv {
			unsetSet[k] = true
		}
		for _, key := range wantUnset {
			if !unsetSet[key] {
				t.Fatalf("execReq[%d].UnsetEnv = %v, missing %q", idx, req.UnsetEnv, key)
			}
		}
	}

	// 2. Real LocalDriver end-to-end check: ambient PI_SESSION_* and PI_EXECUTABLE
	//    must be scrubbed from local env exec while normal host vars remain intact.
	t.Setenv("PI_SESSION_ENDPOINT", "http://127.0.0.1:9999/session")
	t.Setenv("PI_SESSION_TOKEN", "secret-session-token-do-not-leak")
	t.Setenv("PI_SESSION_ID", "sess-ambient")
	t.Setenv("PI_SESSION_FILE", "/tmp/ambient.jsonl")
	t.Setenv("PI_SESSION_AGENT_DIR", "/tmp/ambient-agent")
	t.Setenv("PI_EXECUTABLE", "/tmp/ambient-pi-go")
	t.Setenv("PI_TEST_KEEP_HOST_VAR", "keep-visible")

	var checkCmd []string
	if runtime.GOOS == "windows" {
		checkCmd = []string{"env", "exec", "local", "--", `echo KEEP=%PI_TEST_KEEP_HOST_VAR% TOK=%PI_SESSION_TOKEN% END=%PI_SESSION_ENDPOINT% ID=%PI_SESSION_ID% FILE=%PI_SESSION_FILE% DIR=%PI_SESSION_AGENT_DIR% EXE=%PI_EXECUTABLE%`}
	} else {
		checkCmd = []string{"env", "exec", "local", "--", `printf 'KEEP=%s|TOK=%s|END=%s|ID=%s|FILE=%s|DIR=%s|EXE=%s\n' "$PI_TEST_KEEP_HOST_VAR" "$PI_SESSION_TOKEN" "$PI_SESSION_ENDPOINT" "$PI_SESSION_ID" "$PI_SESSION_FILE" "$PI_SESSION_AGENT_DIR" "$PI_EXECUTABLE"`}
	}
	localOut, err := control.Execute(ctx, deps, checkCmd, "", nil)
	if err != nil {
		t.Fatalf("local env exec scrub check: %v (out=%q)", err, localOut)
	}
	if !strings.Contains(localOut, "KEEP=keep-visible") {
		t.Fatalf("local env exec lost non-PI host env var: %q", localOut)
	}
	for _, leaked := range []string{
		"secret-session-token-do-not-leak",
		"127.0.0.1:9999",
		"sess-ambient",
		"/tmp/ambient.jsonl",
		"/tmp/ambient-agent",
		"/tmp/ambient-pi-go",
	} {
		if strings.Contains(localOut, leaked) {
			t.Fatalf("SECURITY VIOLATION: local env exec leaked %q in output: %q", leaked, localOut)
		}
	}

	// 3. Real LocalDriver multi-arg shell-free execution: metacharacters stay literal!
	if runtime.GOOS != "windows" {
		litOut, err := control.Execute(ctx, deps, []string{"env", "exec", "local", "--", "printf", "%s|%s\n", "a & b; $(echo INJECTED)", "c|d"}, "", nil)
		if err != nil {
			t.Fatalf("local multi-arg shell-free exec: %v", err)
		}
		if strings.TrimSpace(litOut) != "a & b; $(echo INJECTED)|c|d" {
			t.Fatalf("multi-arg output = %q, want literal metacharacters", litOut)
		}
	}
}

func TestControlSessionFlagParityAndIDValidation(t *testing.T) {
	ctx := context.Background()
	deps := control.Deps{
		Session: &fakeSessionAccess{
			sessionID:    "sess-live",
			primaryEnvID: env.LocalID,
			activeEnvID:  env.LocalID,
			activeCWD:    "/work",
			liveInfo: control.SessionLiveInfo{
				SessionID:           "sess-live",
				EnvironmentID:       env.LocalID,
				ActiveEnvironmentID: env.LocalID,
				ActiveCWD:           "/work",
				Provider:            "openai",
				Model:               "gpt-5",
			},
		},
		ListSessions: func() ([]session.SessionInfo, error) {
			return []session.SessionInfo{
				{ID: "sess-live", Cwd: "/work", EnvironmentID: env.LocalID, Name: "Live"},
			}, nil
		},
	}

	// Both `session info --json` and `session --json info` return valid SessionLiveInfo JSON.
	for _, args := range [][]string{
		{"session", "info", "--json"},
		{"session", "--json", "info"},
		{"session", "--json=true", "info"},
		{"session", "info", "--id", "sess-live", "--json"},
		{"session", "--id", "sess-live", "--json", "info"},
	} {
		out, err := control.Execute(ctx, deps, args, "", nil)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var info control.SessionLiveInfo
		if err := json.Unmarshal([]byte(out), &info); err != nil || info.SessionID != "sess-live" {
			t.Fatalf("%v decoded = (%+v, %v), raw=%q", args, info, err, out)
		}
	}

	// `session --json info --json=false` allows subcommand flag to override leading flag.
	textOverride, err := control.Execute(ctx, deps, []string{"session", "--json", "info", "--json=false"}, "", nil)
	if err != nil || !strings.Contains(textOverride, "session=sess-live") || strings.HasPrefix(strings.TrimSpace(textOverride), "{") {
		t.Fatalf("session --json info --json=false = (%q, %v)", textOverride, err)
	}

	// Both `session list --json` and `session --json list` return valid JSON arrays.
	for _, args := range [][]string{
		{"session", "list", "--json"},
		{"session", "--json", "list"},
	} {
		out, err := control.Execute(ctx, deps, args, "", nil)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var list []session.SessionInfo
		if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 1 || list[0].ID != "sess-live" {
			t.Fatalf("%v decoded = (%+v, %v), raw=%q", args, list, err, out)
		}
	}

	// Mismatched --id on info / list / context must fail honestly instead of silently returning the active session.
	for _, badArgs := range [][]string{
		{"session", "info", "--id", "sess-other"},
		{"session", "--id", "sess-other", "info"},
		{"session", "--id=sess-other", "--json", "info"},
		{"session", "--id", "sess-other", "list"},
		{"session", "--id", "sess-other", "context", "status"},
		{"session", "--id"},
		{"session", "info", "--id"},
		{"session", "--json=notabool", "info"},
	} {
		if out, err := control.Execute(ctx, deps, badArgs, "", nil); err == nil {
			t.Fatalf("%v unexpectedly succeeded with output: %q", badArgs, out)
		}
	}
}

func TestControlSessionInfoEnrichedEnvironmentMetadata(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	localDir := t.TempDir()

	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if _, err := mgr.SaveConfig(env.Config{
		ID:         "ssh-prod",
		Name:       "Prod SSH",
		Driver:     env.DriverSSH,
		DefaultCWD: "/srv/app",
		SSH:        &env.SSHConfig{Host: "127.0.0.1", Port: 2222},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SaveConfig(env.Config{
		ID:     "worker-down",
		Name:   "Down Worker",
		Driver: env.DriverWorker,
		Worker: &env.WorkerConfig{TokenHash: env.HashToken("tok")},
	}); err != nil {
		t.Fatal(err)
	}

	// Case A: SSH environment (StatusReady, NOT offline) enriched with zero network I/O.
	sshSess := &fakeSessionAccess{
		sessionID:    "sess-ssh",
		primaryEnvID: env.LocalID,
		activeEnvID:  "ssh-prod",
		activeCWD:    "/srv/app",
		liveInfo: control.SessionLiveInfo{
			SessionID:           "sess-ssh",
			EnvironmentID:       env.LocalID,
			ActiveEnvironmentID: "ssh-prod",
			ActiveCWD:           "/srv/app",
			Provider:            "openai",
			Model:               "gpt-5",
		},
	}
	sshText, err := control.Execute(ctx, control.Deps{Envs: mgr, Session: sshSess}, []string{"session", "info"}, "", nil)
	if err != nil {
		t.Fatalf("session info ssh: %v", err)
	}
	for _, want := range []string{
		"activeEnvironment=ssh-prod",
		"activeDriver=ssh",
		"activePathStyle=posix",
		"activeStatus=ready",
	} {
		if !strings.Contains(sshText, want) {
			t.Fatalf("session info ssh missing %q:\n%s", want, sshText)
		}
	}
	if strings.Contains(sshText, "activeOffline=") {
		t.Fatalf("ready SSH environment should not report activeOffline:\n%s", sshText)
	}
	sshJSON, err := control.Execute(ctx, control.Deps{Envs: mgr, Session: sshSess}, []string{"session", "info", "--json"}, "", nil)
	if err != nil {
		t.Fatalf("session info ssh --json: %v", err)
	}
	var decodedSSH control.SessionLiveInfo
	if err := json.Unmarshal([]byte(sshJSON), &decodedSSH); err != nil {
		t.Fatal(err)
	}
	if decodedSSH.ActiveDriver != "ssh" || decodedSSH.ActiveStatus != "ready" || decodedSSH.ActivePathStyle != "posix" || decodedSSH.ActiveOffline {
		t.Fatalf("decoded ssh session info = %+v", decodedSSH)
	}

	// Case B: Online worker with OS/Arch platform.
	remoteDrv := newFakeRemoteDriver("gpu-2", "GPU 2", "node", t.TempDir(), nil)
	gpuSess := &fakeSessionAccess{
		sessionID:    "sess-gpu",
		primaryEnvID: "gpu-2",
		activeEnvID:  "gpu-2",
		activeCWD:    "/work",
		liveInfo: control.SessionLiveInfo{
			SessionID:           "sess-gpu",
			EnvironmentID:       "gpu-2",
			ActiveEnvironmentID: "gpu-2",
			ActiveCWD:           "/work",
		},
	}
	gpuEnv := newFakeEnvAccess(remoteDrv)
	gpuText, err := control.Execute(ctx, control.Deps{Envs: gpuEnv, Session: gpuSess}, []string{"session", "info"}, "", nil)
	if err != nil {
		t.Fatalf("session info gpu: %v", err)
	}
	for _, want := range []string{"activeDriver=worker", "activePlatform=linux/amd64", "activeStatus=online"} {
		if !strings.Contains(gpuText, want) {
			t.Fatalf("session info gpu missing %q:\n%s", want, gpuText)
		}
	}
	if gpuEnv.acquireCount["gpu-2"] != 0 || remoteDrv.pingCalled {
		t.Fatalf("session info must perform zero network I/O: acquire=%d ping=%v", gpuEnv.acquireCount["gpu-2"], remoteDrv.pingCalled)
	}

	// Case C: Disconnected worker reports status=offline and activeOffline=true.
	offSess := &fakeSessionAccess{
		sessionID:    "sess-off",
		primaryEnvID: "worker-down",
		activeEnvID:  "worker-down",
		activeCWD:    "/remote",
		liveInfo: control.SessionLiveInfo{
			SessionID:           "sess-off",
			EnvironmentID:       "worker-down",
			ActiveEnvironmentID: "worker-down",
			ActiveCWD:           "/remote",
		},
	}
	offText, err := control.Execute(ctx, control.Deps{Envs: mgr, Session: offSess}, []string{"session", "info"}, "", nil)
	if err != nil {
		t.Fatalf("session info offline worker: %v", err)
	}
	if !strings.Contains(offText, "activeDriver=worker") || !strings.Contains(offText, "activeStatus=offline") || !strings.Contains(offText, "activeOffline=true") {
		t.Fatalf("session info offline worker = %q", offText)
	}
}

type noopProvider struct{}

func (noopProvider) Stream(context.Context, provider.Request) provider.EventStream {
	return nil
}

type noopToolExecutor struct{}

func (noopToolExecutor) Name() string { return "noop" }
func (noopToolExecutor) Execute(context.Context, string, []byte, func(agent.ToolUpdate)) (agent.ToolOutput, error) {
	return agent.ToolOutput{}, nil
}

func TestControlNewAgentSessionAccess(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cwd := filepath.Join(root, "work")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	mgr, err := session.CreateSessionManager(cwd, filepath.Join(root, "sessions"), session.NewSessionOptions{ID: "sess-shared"})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Nil-safe behavior when neither session nor fallback manager is provided.
	nilAccess := control.NewAgentSessionAccess(nil, nil)
	if nilAccess.SessionID() != "" || nilAccess.EnvironmentID() != env.LocalID {
		t.Fatalf("nil access = (%q, %q)", nilAccess.SessionID(), nilAccess.EnvironmentID())
	}
	if _, err := nilAccess.SwitchEnvironment(ctx, env.LocalID, cwd); err == nil {
		t.Fatal("expected nil access SwitchEnvironment to fail")
	}

	// Pre-bind behavior: uses fallbackManager for reads, rejects live mutations.
	var livePtr atomic.Pointer[agent.AgentSession]
	access := control.NewAgentSessionAccess(livePtr.Load, mgr)
	if access.SessionID() != "sess-shared" || access.EnvironmentID() != env.LocalID {
		t.Fatalf("pre-bind access = (%q, %q)", access.SessionID(), access.EnvironmentID())
	}
	if envID, activeCWD := access.ActiveEnvironment(); envID != env.LocalID || activeCWD != cwd {
		t.Fatalf("pre-bind ActiveEnvironment = (%q, %q)", envID, activeCWD)
	}
	preInfo := access.LiveInfo()
	if preInfo.SessionID != "sess-shared" || preInfo.ActiveEnvironmentID != env.LocalID || preInfo.ActiveCWD != cwd {
		t.Fatalf("pre-bind LiveInfo = %+v", preInfo)
	}
	if _, err := access.SwitchEnvironment(ctx, "worker-1", "/remote"); err == nil {
		t.Fatal("expected pre-bind SwitchEnvironment to fail")
	}
	if _, err := access.ContextStatus(); err == nil {
		t.Fatal("expected pre-bind ContextStatus to fail")
	}

	// Bind a real AgentSession and verify live projection + SwitchEnvironment through control.Execute.
	model, err := provider.NewModel(provider.ModelSpec{
		Provider:      "test-prov",
		API:           "test-api",
		ID:            "test-model",
		Name:          "Test Model",
		ContextWindow: 64000,
		MaxTokens:     4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	var switchedTo struct{ envID, cwd string }
	sess, err := agent.NewSession(agent.SessionConfig{
		Provider:       noopProvider{},
		SessionManager: mgr,
		Model:          model,
		Tool:           noopToolExecutor{},
		EnvironmentSwitcher: func(_ context.Context, envID, targetCWD string) (agent.EnvironmentSwitchTarget, error) {
			switchedTo.envID, switchedTo.cwd = envID, targetCWD
			return agent.EnvironmentSwitchTarget{
				EnvironmentID: envID,
				CWD:           targetCWD,
				PathStyle:     env.PathStylePOSIX,
				Executor:      noopToolExecutor{},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(ctx)
	livePtr.Store(sess)

	liveInfo := access.LiveInfo()
	if liveInfo.SessionID != "sess-shared" || liveInfo.Provider != "test-prov" || liveInfo.Model != "test-model" {
		t.Fatalf("bound LiveInfo = %+v", liveInfo)
	}
	if _, err := access.ContextStatus(); err != nil {
		t.Fatalf("bound ContextStatus: %v", err)
	}
	res, err := access.SwitchEnvironment(ctx, "worker-1", "/remote/repo")
	if err != nil || res.State != "completed" || switchedTo.envID != "worker-1" || switchedTo.cwd != "/remote/repo" {
		t.Fatalf("bound SwitchEnvironment = (%+v, %v), switchedTo=%+v", res, err, switchedTo)
	}
	if envID, activeCWD := access.ActiveEnvironment(); envID != "worker-1" || activeCWD != "/remote/repo" {
		t.Fatalf("post-switch ActiveEnvironment = (%q, %q)", envID, activeCWD)
	}
	// Verify SwitchEnvironmentWithSource recorded source="agent" in the session transcript.
	entries := mgr.Entries()
	var foundAgentChange bool
	for _, entry := range entries {
		if ch, ok := entry.EnvironmentChange(); ok && ch.EnvironmentID == "worker-1" && ch.CWD == "/remote/repo" {
			if ch.Source != "agent" {
				t.Fatalf("EnvironmentChange source = %q, want %q", ch.Source, "agent")
			}
			foundAgentChange = true
		}
	}
	if !foundAgentChange {
		t.Fatalf("expected persisted EnvironmentChange entry for worker-1")
	}
}

func TestControlNoStalePiCommandStrings(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	docsDir := filepath.Join(root, "docs")
	artifactDir := filepath.Join(agentDir, "artifacts")
	for _, dir := range []string{
		docsDir,
		artifactDir,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(docsDir, "long.md"), []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactDir, "pi-control-1.log"), []byte("1\n2\n3\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	deps := control.Deps{
		Assets: fakeAssets{agentDir: agentDir, docsDir: docsDir, artifactDir: artifactDir},
		Session: &fakeSessionAccess{
			sessionID: "s1",
		},
	}

	stalePattern := regexp.MustCompile(`(?i)\bpi (control|env|session|docs|artifact)\b`)
	checkText := func(label, text string) {
		t.Helper()
		if stalePattern.MatchString(text) {
			t.Fatalf("%s contains stale `pi ...` text:\n%s", label, text)
		}
	}

	// All help texts.
	for _, args := range [][]string{
		{"--help"},
		{"env", "--help"},
		{"env", "use", "--help"},
		{"env", "test", "--help"},
		{"env", "exec", "--help"},
		{"session", "--help"},
		{"session", "context", "--help"},
		{"session", "history", "--help"},
		{"docs", "--help"},
		{"artifact", "--help"},
	} {
		out, err := control.Execute(ctx, deps, args, "", nil)
		if err != nil {
			t.Fatalf("help %v: %v", args, err)
		}
		checkText(strings.Join(args, " "), out)
	}

	// All unknown-subcommand errors.
	for _, args := range [][]string{
		{"bogus"},
		{"skill", "list"},
		{"env", "bogus"},
		{"session", "bogus"},
		{"session", "context", "bogus"},
		{"session", "history", "bogus"},
		{"docs", "bogus"},
		{"artifact", "bogus"},
	} {
		_, err := control.Execute(ctx, deps, args, "", nil)
		if err == nil {
			t.Fatalf("expected error for %v", args)
		}
		checkText("error "+strings.Join(args, " "), err.Error())
		if !strings.Contains(err.Error(), "pi-go") {
			t.Fatalf("error for %v missing `pi-go`: %q", args, err.Error())
		}
	}

	// Pagination continuation hints for docs and artifact.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"docs", "read", "long.md", "--offset", "1", "--limit", "1"}, "Continue with: pi-go docs read long.md --offset 2"},
		{[]string{"artifact", "read", "pi-control-1.log", "--offset", "1", "--limit", "1"}, "Continue with: pi-go artifact read pi-control-1.log --offset 2"},
	} {
		out, err := control.Execute(ctx, deps, tc.args, "", nil)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		checkText(strings.Join(tc.args, " "), out)
		if !strings.Contains(out, tc.want) {
			t.Fatalf("%v output missing %q:\n%s", tc.args, tc.want, out)
		}
	}
}
