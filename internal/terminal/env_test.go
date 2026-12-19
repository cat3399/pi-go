package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/env"
)

type recordedRemotePTYDriver struct {
	mu          sync.Mutex
	id          string
	kind        env.DriverKind
	pathStyle   env.PathStyle
	info        env.Info
	openCalls   []env.PTYOptions
	openPTYFunc func(ctx context.Context, opts env.PTYOptions) (env.PTYSession, error)
	pingFunc    func(ctx context.Context) (env.Info, error)
}

func (d *recordedRemotePTYDriver) ID() string               { return d.id }
func (d *recordedRemotePTYDriver) Kind() env.DriverKind     { return d.kind }
func (d *recordedRemotePTYDriver) PathStyle() env.PathStyle { return d.pathStyle }
func (d *recordedRemotePTYDriver) SnapshotInfo() env.Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.info
	out.ID = d.id
	out.Driver = d.kind
	out.PathStyle = d.pathStyle
	out.Config = d.info.Config.Redacted()
	return out
}
func (d *recordedRemotePTYDriver) Exec(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error) {
	return env.ExitStatus{}, env.ErrUnsupported
}
func (d *recordedRemotePTYDriver) OpenPTY(ctx context.Context, opts env.PTYOptions) (env.PTYSession, error) {
	d.mu.Lock()
	copied := opts
	copied.EnvOverlay = append([]string(nil), opts.EnvOverlay...)
	copied.BaseEnv = append([]string(nil), opts.BaseEnv...)
	d.openCalls = append(d.openCalls, copied)
	fn := d.openPTYFunc
	d.mu.Unlock()
	return fn(ctx, opts)
}
func (d *recordedRemotePTYDriver) FileIO() env.FileIO { return nil }
func (d *recordedRemotePTYDriver) Ping(ctx context.Context) (env.Info, error) {
	if d.pingFunc != nil {
		return d.pingFunc(ctx)
	}
	return d.SnapshotInfo(), nil
}
func (d *recordedRemotePTYDriver) Close() error { return nil }
func (d *recordedRemotePTYDriver) lastOpenCall() (env.PTYOptions, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.openCalls) == 0 {
		return env.PTYOptions{}, false
	}
	return d.openCalls[len(d.openCalls)-1], true
}

type fakePTYSession struct {
	mu         sync.Mutex
	pr         *io.PipeReader
	pw         *io.PipeWriter
	writes     bytes.Buffer
	resizes    [][2]int
	waitDone   chan struct{}
	exitStatus env.ExitStatus
	closeOnce  sync.Once
	onWrite    func(data []byte, pw *io.PipeWriter)
}

func newFakePTYSession(onWrite func(data []byte, pw *io.PipeWriter)) *fakePTYSession {
	pr, pw := io.Pipe()
	return &fakePTYSession{
		pr:         pr,
		pw:         pw,
		waitDone:   make(chan struct{}),
		exitStatus: env.ExitStatus{Code: 0, HasCode: true},
		onWrite:    onWrite,
	}
}

func (s *fakePTYSession) Read(p []byte) (int, error) {
	return s.pr.Read(p)
}

func (s *fakePTYSession) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.writes.Write(p)
	cb := s.onWrite
	s.mu.Unlock()
	if cb != nil {
		cb(append([]byte(nil), p...), s.pw)
	}
	return len(p), nil
}

func (s *fakePTYSession) Resize(cols, rows int) error {
	s.mu.Lock()
	s.resizes = append(s.resizes, [2]int{cols, rows})
	s.mu.Unlock()
	return nil
}

func (s *fakePTYSession) Wait() (env.ExitStatus, error) {
	<-s.waitDone
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitStatus, nil
}

func (s *fakePTYSession) Close() error {
	s.closeOnce.Do(func() {
		_ = s.pw.Close()
		_ = s.pr.Close()
		close(s.waitDone)
	})
	return nil
}

func TestRemoteTerminalEnvironmentIsolationAndLexicalPaths(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-openai-sentinel-do-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-sentinel-do-not-leak")

	var activeSess *fakePTYSession
	driver := &recordedRemotePTYDriver{
		id:        "ssh-dev",
		kind:      env.DriverSSH,
		pathStyle: env.PathStylePOSIX,
		info: env.Info{
			DefaultCWD: "/workspace/project",
			Config: env.Config{
				ID:        "ssh-dev",
				Driver:    env.DriverSSH,
				ShellPath: "/bin/bash",
				Env: map[string]string{
					"REMOTE_ONLY": "from-config",
					"OVERRIDE":    "from-config",
				},
			},
		},
		openPTYFunc: func(_ context.Context, _ env.PTYOptions) (env.PTYSession, error) {
			activeSess = newFakePTYSession(func(data []byte, pw *io.PipeWriter) {
				if bytes.Contains(data, []byte("\x03")) {
					_, _ = pw.Write([]byte("^C\n"))
					return
				}
				_, _ = pw.Write(append([]byte("ECHO:"), data...))
			})
			return activeSess, nil
		},
	}

	service := New(Options{
		Resolve: func() (Defaults, error) {
			// Deliberately pass Core's os.Environ() in Defaults.Environment to verify
			// remote startup ignores Core host env completely.
			return Defaults{
				CWD:         "/workspace/project",
				Environment: os.Environ(),
				Env:         driver,
			}, nil
		},
	})
	t.Cleanup(func() {
		if err := service.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	waitZero := time.Duration(0)
	opened, err := service.Do(context.Background(), Request{
		Action: Open,
		CWD:    "sub/../api",
		Wait:   &waitZero,
		Cols:   120,
		Rows:   40,
		Environment: map[string]string{
			"PI_SESSION_ID":        "sess-remote-1",
			"PI_SESSION_TOKEN":     "local-core-token-must-strip",
			"PI_SESSION_ENDPOINT":  "http://127.0.0.1:1234/session",
			"PI_SESSION_AGENT_DIR": "/Users/local/.pi",
			"PI_EXECUTABLE":        "/Users/local/bin/pi-go",
			"PI_SESSION_FILE":      "/Users/local/session.jsonl",
			"OVERRIDE":             "from-request",
		},
	}, Agent)
	if err != nil {
		t.Fatalf("open remote terminal: %v", err)
	}
	if opened.Terminal.EnvironmentID != "ssh-dev" {
		t.Fatalf("EnvironmentID = %q, want %q", opened.Terminal.EnvironmentID, "ssh-dev")
	}
	if opened.Terminal.CWD != "/workspace/project/api" {
		t.Fatalf("CWD = %q, want %q", opened.Terminal.CWD, "/workspace/project/api")
	}
	if opened.Terminal.Shell != "/bin/bash" {
		t.Fatalf("Shell = %q, want %q", opened.Terminal.Shell, "/bin/bash")
	}

	rawJSON, err := json.Marshal(opened.Terminal)
	if err != nil {
		t.Fatalf("marshal Info: %v", err)
	}
	if !strings.Contains(string(rawJSON), `"environmentId":"ssh-dev"`) {
		t.Fatalf("Info JSON missing environmentId: %s", rawJSON)
	}

	call, ok := driver.lastOpenCall()
	if !ok {
		t.Fatal("expected OpenPTY to be called")
	}
	if call.InheritHostEnv {
		t.Fatal("remote OpenPTY must set InheritHostEnv=false")
	}
	if len(call.BaseEnv) != 0 {
		t.Fatalf("remote OpenPTY must not pass BaseEnv, got %v", call.BaseEnv)
	}
	if call.WorkingDir != "/workspace/project/api" {
		t.Fatalf("OpenPTY WorkingDir = %q, want /workspace/project/api", call.WorkingDir)
	}
	if call.Cols != 120 || call.Rows != 40 {
		t.Fatalf("OpenPTY size = %dx%d, want 120x40", call.Cols, call.Rows)
	}

	envMap := make(map[string]string, len(call.EnvOverlay))
	for _, entry := range call.EnvOverlay {
		k, v, _ := strings.Cut(entry, "=")
		envMap[k] = v
	}
	for _, forbidden := range []string{
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"PI_SESSION_TOKEN",
		"PI_SESSION_ENDPOINT",
		"PI_SESSION_AGENT_DIR",
		"PI_EXECUTABLE",
		"PI_SESSION_FILE",
	} {
		if val, exists := envMap[forbidden]; exists {
			t.Fatalf("forbidden Core env %s=%q leaked into remote OpenPTY overlay", forbidden, val)
		}
	}
	if envMap["REMOTE_ONLY"] != "from-config" {
		t.Fatalf("REMOTE_ONLY = %q, want from-config", envMap["REMOTE_ONLY"])
	}
	if envMap["OVERRIDE"] != "from-request" {
		t.Fatalf("OVERRIDE = %q, want from-request", envMap["OVERRIDE"])
	}
	if envMap["PI_SESSION_ID"] != "sess-remote-1" {
		t.Fatalf("PI_SESSION_ID = %q, want sess-remote-1", envMap["PI_SESSION_ID"])
	}
	if envMap["TERM"] != "xterm-256color" || envMap["COLORTERM"] != "truecolor" {
		t.Fatalf("missing default terminal color env: %v", envMap)
	}

	// Verify Run, Write, Resize, Interrupt, and Core log file wiring.
	id := opened.Terminal.ID
	waitShort := 250 * time.Millisecond
	runRes, err := service.Do(context.Background(), Request{Action: Run, ID: id, Command: "hello", Wait: &waitShort}, Agent)
	if err != nil || !strings.Contains(runRes.Text, "ECHO:hello\n") {
		t.Fatalf("run = (%+v, %v)", runRes, err)
	}
	if _, err := service.Do(context.Background(), Request{Action: Resize, ID: id, Cols: 140, Rows: 45}, Agent); err != nil {
		t.Fatalf("resize: %v", err)
	}
	intRes, err := service.Do(context.Background(), Request{Action: Interrupt, ID: id, Wait: &waitShort}, Agent)
	if err != nil || !strings.Contains(intRes.Text, "^C") {
		t.Fatalf("interrupt = (%+v, %v)", intRes, err)
	}
	activeSess.mu.Lock()
	resizes := append([][2]int(nil), activeSess.resizes...)
	activeSess.mu.Unlock()
	if len(resizes) != 1 || resizes[0] != [2]int{140, 45} {
		t.Fatalf("resizes = %v, want [[140 45]]", resizes)
	}

	// Core log file must contain full stream locally on Core.
	logBytesRead, err := os.ReadFile(opened.Terminal.LogPath)
	if err != nil || !bytes.Contains(logBytesRead, []byte("ECHO:hello\n")) || !bytes.Contains(logBytesRead, []byte("^C")) {
		t.Fatalf("Core log content = %q, err = %v", logBytesRead, err)
	}

	closedRes, err := service.Do(context.Background(), Request{Action: Close, ID: id}, Agent)
	if err != nil || closedRes.Terminal.State != "exited" {
		t.Fatalf("close = (%+v, %v)", closedRes, err)
	}
}

func TestRemoteTerminalLifecycleAndSwitchEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PTY integration test")
	}
	t.Setenv("OPENAI_API_KEY", "test-openai-sentinel-switch")

	dirA := t.TempDir()
	dirB := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dirA); err == nil {
		dirA = resolved
	}
	if resolved, err := filepath.EvalSymlinks(dirB); err == nil {
		dirB = resolved
	}

	localA := env.NewLocalDriver(env.Config{
		ID:         "env-alpha",
		Driver:     env.DriverLocal,
		DefaultCWD: dirA,
		ShellPath:  "/bin/sh",
	})
	localB := env.NewLocalDriver(env.Config{
		ID:         "env-beta",
		Driver:     env.DriverLocal,
		DefaultCWD: dirB,
		ShellPath:  "/bin/sh",
	})

	makeRemoteAdapter := func(id, cwd string, backing *env.LocalDriver, tag string) *recordedRemotePTYDriver {
		return &recordedRemotePTYDriver{
			id:        id,
			kind:      env.DriverWorker,
			pathStyle: env.PathStylePOSIX,
			info: env.Info{
				DefaultCWD: cwd,
				Config: env.Config{
					ID:        id,
					Driver:    env.DriverWorker,
					ShellPath: "/bin/sh",
					Env: map[string]string{
						"PATH":    "/usr/bin:/bin",
						"PS1":     "",
						"PS2":     "",
						"ENV_TAG": tag,
					},
				},
			},
			openPTYFunc: func(ctx context.Context, opts env.PTYOptions) (env.PTYSession, error) {
				// Simulate a remote environment whose own base env does NOT contain Core's OPENAI_API_KEY.
				return backing.OpenPTY(ctx, env.PTYOptions{
					WorkingDir:     opts.WorkingDir,
					ShellPath:      opts.ShellPath,
					BaseEnv:        []string{"PATH=/usr/bin:/bin", "PS1=", "PS2="},
					EnvOverlay:     opts.EnvOverlay,
					InheritHostEnv: false,
					Cols:           opts.Cols,
					Rows:           opts.Rows,
				})
			},
		}
	}

	envA := makeRemoteAdapter("env-alpha", dirA, localA, "ALPHA")
	envB := makeRemoteAdapter("env-beta", dirB, localB, "BETA")

	var mu sync.Mutex
	currentDriver := envA
	currentCWD := dirA

	service := New(Options{
		Resolve: func() (Defaults, error) {
			mu.Lock()
			defer mu.Unlock()
			return Defaults{
				CWD:   currentCWD,
				Shell: "/bin/sh",
				Env:   currentDriver,
			}, nil
		},
	})
	t.Cleanup(func() {
		if err := service.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	waitZero := time.Duration(0)
	open1, err := service.Do(context.Background(), Request{Action: Open, Wait: &waitZero}, Agent)
	if err != nil {
		t.Fatalf("open env-alpha terminal: %v", err)
	}
	id1 := open1.Terminal.ID
	if open1.Terminal.EnvironmentID != "env-alpha" {
		t.Fatalf("t1 EnvironmentID = %q, want env-alpha", open1.Terminal.EnvironmentID)
	}

	readUntil := func(req Request, expected string) Result {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := service.Do(ctx, req, Agent)
		if err != nil {
			t.Fatalf("Do(%+v): %v", req, err)
		}
		text := res.Text
		for !strings.Contains(text, expected) {
			w := 250 * time.Millisecond
			res, err = service.Do(ctx, Request{Action: Read, ID: res.Terminal.ID, Wait: &w}, Agent)
			if err != nil {
				t.Fatalf("waiting for %q in %q: %v", expected, text, err)
			}
			text += res.Text
		}
		res.Text = text
		return res
	}

	readUntil(Request{Action: Run, ID: id1, Command: "stty -echo; printf 'READY1:%s:%s:%s\\n' \"$ENV_TAG\" \"$OPENAI_API_KEY\" \"$(pwd)\""}, "READY1:ALPHA::"+dirA+"\n")

	// Verify user-actor attribution and interactive interrupt work on remote PTY.
	waitShort := 150 * time.Millisecond
	if _, err := service.View(context.Background(), Request{Action: Write, ID: id1, Input: "printf 'USER_LINE\\n'\n", Wait: &waitShort}); err != nil {
		t.Fatalf("user write: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	agentOnly, err := service.Do(context.Background(), Request{Action: Read, ID: id1, Wait: &waitZero}, Agent)
	if err != nil || strings.Contains(agentOnly.Text, "USER_LINE") {
		t.Fatalf("user output leaked to agent-only read: %q, err=%v", agentOnly.Text, err)
	}
	withUser, err := service.Do(context.Background(), Request{Action: Read, ID: id1, Mode: "tail", IncludeUser: true}, Agent)
	if err != nil || !strings.Contains(withUser.Text, "USER_LINE\n") {
		t.Fatalf("include_user missing user output: %q, err=%v", withUser.Text, err)
	}

	// Switch Resolve() to env-beta — simulates SwitchEnvironment!
	mu.Lock()
	currentDriver = envB
	currentCWD = dirB
	mu.Unlock()

	open2, err := service.Do(context.Background(), Request{Action: Open, Wait: &waitZero}, Agent)
	if err != nil {
		t.Fatalf("open env-beta terminal: %v", err)
	}
	id2 := open2.Terminal.ID
	if open2.Terminal.EnvironmentID != "env-beta" {
		t.Fatalf("t2 EnvironmentID = %q, want env-beta", open2.Terminal.EnvironmentID)
	}
	readUntil(Request{Action: Run, ID: id2, Command: "stty -echo; printf 'READY2:%s:%s\\n' \"$ENV_TAG\" \"$(pwd)\""}, "READY2:BETA:"+dirB+"\n")

	// Existing terminal t1 MUST stay alive on its originating env-alpha PTY!
	stillA := readUntil(Request{Action: Run, ID: id1, Command: "printf 'STILL1:%s:%s\\n' \"$ENV_TAG\" \"$(pwd)\""}, "STILL1:ALPHA:"+dirA+"\n")
	if stillA.Terminal.EnvironmentID != "env-alpha" {
		t.Fatalf("t1 EnvironmentID after switch = %q, want env-alpha", stillA.Terminal.EnvironmentID)
	}

	// Interrupt a sleeping command on t1 and verify shell stays alive.
	waitTiny := 40 * time.Millisecond
	if _, err := service.Do(context.Background(), Request{Action: Run, ID: id1, Command: "sleep 30", Wait: &waitTiny}, Agent); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	if _, err := service.Do(context.Background(), Request{Action: Interrupt, ID: id1, Wait: &waitShort}, Agent); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	readUntil(Request{Action: Run, ID: id1, Command: "printf 'AFTER_INT\\n'"}, "AFTER_INT\n")

	// List must expose both terminals with their original EnvironmentIDs.
	listed, err := service.Do(context.Background(), Request{Action: List}, Agent)
	if err != nil || len(listed.Terminals) != 2 {
		t.Fatalf("list = (%+v, %v)", listed, err)
	}
	seenEnv := map[string]string{}
	for _, item := range listed.Terminals {
		seenEnv[item.ID] = item.EnvironmentID
	}
	if seenEnv[id1] != "env-alpha" || seenEnv[id2] != "env-beta" {
		t.Fatalf("listed env IDs = %v, want %s->env-alpha and %s->env-beta", seenEnv, id1, id2)
	}

	// Close t1 explicitly.
	if res, err := service.Do(context.Background(), Request{Action: Close, ID: id1}, Agent); err != nil || res.Terminal.State != "exited" {
		t.Fatalf("close t1 = (%+v, %v)", res, err)
	}
}

func TestRemoteTerminalArtifactDirCentralizationAndFallback(t *testing.T) {
	driver := &recordedRemotePTYDriver{
		id:        "ssh-artifacts",
		kind:      env.DriverSSH,
		pathStyle: env.PathStylePOSIX,
		info: env.Info{
			DefaultCWD: "/workspace",
			Config: env.Config{
				ID:        "ssh-artifacts",
				Driver:    env.DriverSSH,
				ShellPath: "/bin/sh",
			},
		},
		openPTYFunc: func(_ context.Context, _ env.PTYOptions) (env.PTYSession, error) {
			return newFakePTYSession(func(data []byte, pw *io.PipeWriter) {
				_, _ = pw.Write(append([]byte("OUT:"), data...))
			}), nil
		},
	}

	// P1-6: When ArtifactDir is configured, remote terminal logs are stored directly
	// inside ArtifactDir (with 0700 perms on Unix) so pi artifact read can read them.
	artDir := filepath.Join(t.TempDir(), "artifacts")
	svc := New(Options{
		ArtifactDir: artDir,
		Resolve: func() (Defaults, error) {
			return Defaults{
				CWD: "/workspace",
				Env: driver,
			}, nil
		},
	})
	defer func() {
		if err := svc.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}()

	waitZero := time.Duration(0)
	opened, err := svc.Do(context.Background(), Request{Action: Open, Wait: &waitZero}, Agent)
	if err != nil {
		t.Fatalf("open remote terminal with ArtifactDir: %v", err)
	}
	if filepath.Dir(opened.Terminal.LogPath) != artDir {
		t.Fatalf("LogPath = %q, want directory %q", opened.Terminal.LogPath, artDir)
	}
	wantBase := opened.Terminal.ID + ".log"
	if filepath.Base(opened.Terminal.LogPath) != wantBase {
		t.Fatalf("LogPath basename = %q, want %q", filepath.Base(opened.Terminal.LogPath), wantBase)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(artDir)
		if err != nil {
			t.Fatalf("stat artDir: %v", err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Fatalf("artDir perm = %o, want 0700 (required by Core artifact store)", fi.Mode().Perm())
		}
	}

	waitShort := 200 * time.Millisecond
	if _, err := svc.Do(context.Background(), Request{Action: Run, ID: opened.Terminal.ID, Command: "hello-art", Wait: &waitShort}, Agent); err != nil {
		t.Fatalf("run: %v", err)
	}
	raw, err := os.ReadFile(opened.Terminal.LogPath)
	if err != nil || !strings.Contains(string(raw), "OUT:hello-art") {
		t.Fatalf("centralized log content = %q, err=%v", string(raw), err)
	}

	// Fallback when ArtifactDir is empty: still creates pi-terminal-* temp directory.
	fallbackSvc := New(Options{
		Resolve: func() (Defaults, error) {
			return Defaults{
				CWD: "/workspace",
				Env: driver,
			}, nil
		},
	})
	defer func() {
		_ = fallbackSvc.Shutdown(context.Background())
	}()
	fbOpen, err := fallbackSvc.Do(context.Background(), Request{Action: Open, Wait: &waitZero}, Agent)
	if err != nil {
		t.Fatalf("open fallback terminal: %v", err)
	}
	if !strings.HasPrefix(filepath.Base(filepath.Dir(fbOpen.Terminal.LogPath)), "pi-terminal-") {
		t.Fatalf("fallback LogPath = %q, expected pi-terminal-* parent dir", fbOpen.Terminal.LogPath)
	}
}

func TestTerminalResolveDriverLiveSwapAfterClose(t *testing.T) {
	var closedV1 atomic.Bool
	makeDriver := func(version string, closedFlag *atomic.Bool) *recordedRemotePTYDriver {
		return &recordedRemotePTYDriver{
			id:        "ssh-live",
			kind:      env.DriverSSH,
			pathStyle: env.PathStylePOSIX,
			info: env.Info{
				DefaultCWD: "/workspace",
				Config: env.Config{
					ID:        "ssh-live",
					Driver:    env.DriverSSH,
					ShellPath: "/bin/sh",
					Env: map[string]string{
						"DRIVER_VERSION": version,
					},
				},
			},
			openPTYFunc: func(_ context.Context, opts env.PTYOptions) (env.PTYSession, error) {
				if closedFlag != nil && closedFlag.Load() {
					return nil, errors.New("stale driver was closed")
				}
				return newFakePTYSession(func(data []byte, pw *io.PipeWriter) {
					_, _ = pw.Write(append([]byte(version+":"), data...))
				}), nil
			},
		}
	}

	drvV1 := makeDriver("v1", &closedV1)
	drvV2 := makeDriver("v2", nil)

	var mu sync.Mutex
	liveDriver := drvV1
	var resolvedIDs []string

	svc := New(Options{
		CWD:           "/workspace",
		EnvironmentID: "ssh-live",
		ResolveDriver: func(_ context.Context, envID string) (env.Driver, error) {
			mu.Lock()
			defer mu.Unlock()
			resolvedIDs = append(resolvedIDs, envID)
			return liveDriver, nil
		},
	})
	t.Cleanup(func() {
		if err := svc.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	waitZero := time.Duration(0)
	waitShort := 250 * time.Millisecond

	// Open terminal 1 against driver v1.
	t1, err := svc.Do(context.Background(), Request{Action: Open, Wait: &waitZero}, Agent)
	if err != nil {
		t.Fatalf("open t1 on v1: %v", err)
	}
	res1, err := svc.Do(context.Background(), Request{Action: Run, ID: t1.Terminal.ID, Command: "hello", Wait: &waitShort}, Agent)
	if err != nil || !strings.Contains(res1.Text, "v1:hello") {
		t.Fatalf("t1 run = (%q, %v)", res1.Text, err)
	}

	// Simulate Manager.SaveConfig closing drvV1 and swapping in drvV2.
	closedV1.Store(true)
	mu.Lock()
	liveDriver = drvV2
	mu.Unlock()

	// Open terminal 2 MUST resolve drvV2 instead of hitting closed drvV1!
	t2, err := svc.Do(context.Background(), Request{Action: Open, Wait: &waitZero}, Agent)
	if err != nil {
		t.Fatalf("open t2 after driver swap: %v", err)
	}
	res2, err := svc.Do(context.Background(), Request{Action: Run, ID: t2.Terminal.ID, Command: "world", Wait: &waitShort}, Agent)
	if err != nil || !strings.Contains(res2.Text, "v2:world") {
		t.Fatalf("t2 run = (%q, %v)", res2.Text, err)
	}

	call2, ok := drvV2.lastOpenCall()
	if !ok {
		t.Fatal("expected drvV2.OpenPTY to be called")
	}
	foundV2 := false
	for _, entry := range call2.EnvOverlay {
		if entry == "DRIVER_VERSION=v2" {
			foundV2 = true
			break
		}
	}
	if !foundV2 {
		t.Fatalf("drvV2 OpenPTY EnvOverlay missing DRIVER_VERSION=v2: %v", call2.EnvOverlay)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(resolvedIDs) != 2 || resolvedIDs[0] != "ssh-live" || resolvedIDs[1] != "ssh-live" {
		t.Fatalf("resolvedIDs = %v, want [ssh-live ssh-live]", resolvedIDs)
	}
}

func TestLocalTerminalUnifiedDriverConfigEnvAndUnsetEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX local PTY test")
	}
	dir := t.TempDir()
	localDrv := env.NewLocalDriver(env.Config{
		ID:         env.LocalID,
		Driver:     env.DriverLocal,
		DefaultCWD: dir,
		ShellPath:  "/bin/sh",
		Env: map[string]string{
			"LOCAL_CFG_VAR": "from-local-cfg",
			"OVERRIDABLE":   "cfg-val",
			"PI_SESSION_ID": "stale-from-cfg",
		},
	})

	svc := New(Options{
		CWD:         dir,
		Shell:       "/bin/sh",
		Env:         localDrv,
		Environment: []string{"PATH=/usr/bin:/bin", "PS1=", "PS2=", "HOST_KEEP=yes", "PI_MODEL=stale-from-host"},
	})
	t.Cleanup(func() {
		if err := svc.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	readUntil := func(id, cmd, expected string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		r, err := svc.Do(ctx, Request{Action: Run, ID: id, Command: cmd}, Agent)
		if err != nil {
			t.Fatal(err)
		}
		text := r.Text
		for !strings.Contains(text, expected) {
			w := 200 * time.Millisecond
			r, err = svc.Do(ctx, Request{Action: Read, ID: id, Wait: &w}, Agent)
			if err != nil {
				t.Fatalf("waiting for %q in %q: %v", expected, text, err)
			}
			text += r.Text
		}
		return text
	}

	waitZero := time.Duration(0)
	// 1. User terminal: gets Config.Env + HOST_KEEP, scrubs stale PI_SESSION_ID (from Config.Env!) and PI_MODEL (from BaseEnv!).
	uOpen, err := svc.View(context.Background(), Request{Action: Open, Wait: &waitZero})
	if err != nil {
		t.Fatalf("open local user terminal: %v", err)
	}
	if uOpen.Terminal.EnvironmentID != env.LocalID {
		t.Fatalf("local user terminal EnvironmentID = %q, want %q", uOpen.Terminal.EnvironmentID, env.LocalID)
	}
	readUntil(uOpen.Terminal.ID, `stty -echo; printf 'U:%s:%s:%s:%s:%s\n' "$HOST_KEEP" "$LOCAL_CFG_VAR" "$OVERRIDABLE" "$PI_SESSION_ID" "$PI_MODEL"`, "U:yes:from-local-cfg:cfg-val::\n")

	// 2. Agent terminal: Request.Environment overrides Config.Env and injects live PI_SESSION_ID.
	aOpen, err := svc.Do(context.Background(), Request{
		Action: Open,
		Wait:   &waitZero,
		Environment: map[string]string{
			"PI_SESSION_ID": "live-sess-99",
			"OVERRIDABLE":   "req-val",
		},
	}, Agent)
	if err != nil {
		t.Fatalf("open local agent terminal: %v", err)
	}
	readUntil(aOpen.Terminal.ID, `stty -echo; printf 'A:%s:%s:%s:%s:%s\n' "$HOST_KEEP" "$LOCAL_CFG_VAR" "$OVERRIDABLE" "$PI_SESSION_ID" "$PI_MODEL"`, "A:yes:from-local-cfg:req-val:live-sess-99:\n")
}

func TestRemoteTerminalTildeCWDExpansion(t *testing.T) {
	openFake := func(_ context.Context, _ env.PTYOptions) (env.PTYSession, error) {
		return newFakePTYSession(nil), nil
	}

	// 1. POSIX remote driver expands "~" and "~/sub/dir" using info.HomeDir.
	t.Run("posix_tilde_expansion", func(t *testing.T) {
		drv := &recordedRemotePTYDriver{
			id:        "ssh-tilde",
			kind:      env.DriverSSH,
			pathStyle: env.PathStylePOSIX,
			info: env.Info{
				DefaultCWD: "/workspace",
				HomeDir:    "/home/remote-dev",
				Config:     env.Config{ID: "ssh-tilde", Driver: env.DriverSSH, ShellPath: "/bin/sh"},
			},
			openPTYFunc: openFake,
		}
		svc := New(Options{
			Resolve: func() (Defaults, error) {
				return Defaults{CWD: "/workspace", Env: drv}, nil
			},
		})
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })

		waitZero := time.Duration(0)
		resHome, err := svc.Do(context.Background(), Request{Action: Open, CWD: "~", Wait: &waitZero}, Agent)
		if err != nil {
			t.Fatalf("open CWD=~: %v", err)
		}
		if resHome.Terminal.CWD != "/home/remote-dev" {
			t.Fatalf("CWD(~) = %q, want /home/remote-dev", resHome.Terminal.CWD)
		}
		if call, ok := drv.lastOpenCall(); !ok || call.WorkingDir != "/home/remote-dev" {
			t.Fatalf("OpenPTY(~) WorkingDir = %q, want /home/remote-dev", call.WorkingDir)
		}

		resSub, err := svc.Do(context.Background(), Request{Action: Open, CWD: "~/repo/../app", Wait: &waitZero}, Agent)
		if err != nil {
			t.Fatalf("open CWD=~/repo/../app: %v", err)
		}
		if resSub.Terminal.CWD != "/home/remote-dev/app" {
			t.Fatalf("CWD(~/repo/../app) = %q, want /home/remote-dev/app", resSub.Terminal.CWD)
		}
		if call, ok := drv.lastOpenCall(); !ok || call.WorkingDir != "/home/remote-dev/app" {
			t.Fatalf("OpenPTY(~/repo/../app) WorkingDir = %q, want /home/remote-dev/app", call.WorkingDir)
		}
	})

	// 2. Windows remote driver expands "~", "~/sub", and "~\sub" using PathStyleWindows.
	t.Run("windows_tilde_expansion", func(t *testing.T) {
		drv := &recordedRemotePTYDriver{
			id:        "win-worker",
			kind:      env.DriverWorker,
			pathStyle: env.PathStyleWindows,
			info: env.Info{
				DefaultCWD: `C:\work`,
				HomeDir:    `C:\Users\alice`,
				Config:     env.Config{ID: "win-worker", Driver: env.DriverWorker, ShellPath: "pwsh.exe"},
			},
			openPTYFunc: openFake,
		}
		svc := New(Options{
			Resolve: func() (Defaults, error) {
				return Defaults{CWD: `C:\work`, Env: drv}, nil
			},
		})
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })

		waitZero := time.Duration(0)
		for _, tc := range []struct {
			input string
			want  string
		}{
			{`~`, `C:\Users\alice`},
			{`~/proj`, `C:\Users\alice\proj`},
			{`~\proj\sub`, `C:\Users\alice\proj\sub`},
		} {
			res, err := svc.Do(context.Background(), Request{Action: Open, CWD: tc.input, Wait: &waitZero}, Agent)
			if err != nil {
				t.Fatalf("open CWD=%q: %v", tc.input, err)
			}
			if res.Terminal.CWD != tc.want {
				t.Fatalf("CWD(%q) = %q, want %q", tc.input, res.Terminal.CWD, tc.want)
			}
			if call, ok := drv.lastOpenCall(); !ok || call.WorkingDir != tc.want {
				t.Fatalf("OpenPTY(%q) WorkingDir = %q, want %q", tc.input, call.WorkingDir, tc.want)
			}
		}
	})

	// 3. When SnapshotInfo().HomeDir is empty initially, ResolveEnvPath probes Ping(ctx).
	t.Run("probes_homedir_via_ping_when_uncached", func(t *testing.T) {
		var pinged atomic.Bool
		drv := &recordedRemotePTYDriver{
			id:        "ssh-lazy-home",
			kind:      env.DriverSSH,
			pathStyle: env.PathStylePOSIX,
			info: env.Info{
				DefaultCWD: "/workspace",
				HomeDir:    "", // unprobed
				Config:     env.Config{ID: "ssh-lazy-home", Driver: env.DriverSSH, ShellPath: "/bin/sh"},
			},
			openPTYFunc: openFake,
		}
		drv.pingFunc = func(context.Context) (env.Info, error) {
			pinged.Store(true)
			out := drv.SnapshotInfo()
			out.HomeDir = "/home/probed"
			return out, nil
		}
		svc := New(Options{
			Resolve: func() (Defaults, error) {
				return Defaults{CWD: "/workspace", Env: drv}, nil
			},
		})
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })

		waitZero := time.Duration(0)
		res, err := svc.Do(context.Background(), Request{Action: Open, CWD: "~/code", Wait: &waitZero}, Agent)
		if err != nil {
			t.Fatalf("open CWD=~/code with lazy Ping: %v", err)
		}
		if !pinged.Load() {
			t.Fatal("expected ResolveEnvPath to probe HomeDir via Ping")
		}
		if res.Terminal.CWD != "/home/probed/code" {
			t.Fatalf("CWD = %q, want /home/probed/code", res.Terminal.CWD)
		}
	})
}
