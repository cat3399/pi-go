package control_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/session"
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
	for _, want := range []string{"env", "session", "docs", "skill", "artifact"} {
		if !strings.Contains(help, want) {
			t.Fatalf("root help missing %q:\n%s", want, help)
		}
	}
	if help2, err := control.Execute(ctx, control.Deps{}, nil, "", nil); err != nil || help2 != help {
		t.Fatalf("empty args help = %q, %v", help2, err)
	}
	for _, disallowed := range []string{"web", "tui", "update", "auth", "serve", "worker", "models", "login", "logout"} {
		if _, err := control.Execute(ctx, control.Deps{}, []string{disallowed}, "", nil); err == nil {
			t.Fatalf("command %q should be rejected by strict whitelist", disallowed)
		}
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
	wantUse := "Switched active environment to gpu-1 (cwd: " + remoteDir + "). Subsequent tool calls now run in gpu-1"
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

func TestControlAssetsDocsSkillsArtifactsAndSecurity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	docsDir := filepath.Join(root, "docs")
	artifactDir := filepath.Join(agentDir, "artifacts")
	outsideSecret := filepath.Join(root, "secret.txt")

	for _, dir := range []string{
		filepath.Join(docsDir, "guides"),
		filepath.Join(agentDir, "skills", "deploy"),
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
		_ = os.Symlink(outsideSecret, filepath.Join(agentDir, "skills", "deploy", "escape.txt"))
	}

	// Skills
	if err := os.WriteFile(filepath.Join(agentDir, "skills", "deploy", "SKILL.md"), []byte("---\nname: deploy\ndescription: Deploy service\n---\nRun deploy steps.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "skills", "deploy", "checklist.txt"), []byte("check-1\ncheck-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "skills", "quick.md"), []byte("---\nname: quick\ndescription: Quick standalone skill\n---\nQuick instructions.\n"), 0o600); err != nil {
		t.Fatal(err)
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

	// skill list & read
	skillList, err := control.Execute(ctx, deps, []string{"skill", "list"}, "", nil)
	if err != nil || !strings.Contains(skillList, "deploy") || !strings.Contains(skillList, "Deploy service") || !strings.Contains(skillList, "quick") {
		t.Fatalf("skill list = %q, %v", skillList, err)
	}
	skillBody, err := control.Execute(ctx, deps, []string{"skill", "read", "deploy"}, "", nil)
	if err != nil || !strings.Contains(skillBody, "Run deploy steps.") {
		t.Fatalf("skill read deploy = %q, %v", skillBody, err)
	}
	skillSub, err := control.Execute(ctx, deps, []string{"skill", "read", "deploy", "checklist.txt"}, "", nil)
	if err != nil || !strings.Contains(skillSub, "check-2") {
		t.Fatalf("skill read deploy checklist.txt = %q, %v", skillSub, err)
	}
	// skill traversal & symlink escape rejection
	if _, err := control.Execute(ctx, deps, []string{"skill", "read", "deploy", "../../../secret.txt"}, "", nil); err == nil {
		t.Fatal("skill read traversal should be rejected")
	}
	if runtime.GOOS != "windows" {
		if _, err := control.Execute(ctx, deps, []string{"skill", "read", "deploy", "escape.txt"}, "", nil); err == nil {
			t.Fatal("skill read symlink escape should be rejected")
		}
	}
	if _, err := control.Execute(ctx, deps, []string{"skill", "read", "quick", "deploy/SKILL.md"}, "", nil); err == nil {
		t.Fatal("standalone skill read sibling file should be rejected")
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
