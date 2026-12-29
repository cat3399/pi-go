package model

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cat3399/pi-go/internal/env"
)

type fakeModelEnvDriver struct {
	id    string
	kind  env.DriverKind
	style env.PathStyle
	fio   *fakeModelFileIO
}

func newFakeModelEnvDriver(id string, kind env.DriverKind, style env.PathStyle) *fakeModelEnvDriver {
	return &fakeModelEnvDriver{
		id:    id,
		kind:  kind,
		style: style,
		fio:   &fakeModelFileIO{style: style, files: map[string][]byte{}},
	}
}

func (d *fakeModelEnvDriver) ID() string               { return d.id }
func (d *fakeModelEnvDriver) Kind() env.DriverKind     { return d.kind }
func (d *fakeModelEnvDriver) PathStyle() env.PathStyle { return d.style }
func (d *fakeModelEnvDriver) FileIO() env.FileIO       { return d.fio }
func (d *fakeModelEnvDriver) Close() error {
	d.fio.closed.Store(true)
	return nil
}
func (d *fakeModelEnvDriver) SnapshotInfo() env.Info {
	return env.Info{ID: d.id, Driver: d.kind, PathStyle: d.style, Status: env.StatusOnline, Capabilities: env.Capabilities{FileIO: true}}
}
func (d *fakeModelEnvDriver) Ping(context.Context) (env.Info, error) { return d.SnapshotInfo(), nil }
func (d *fakeModelEnvDriver) Exec(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error) {
	return env.ExitStatus{}, env.ErrUnsupported
}
func (d *fakeModelEnvDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, env.ErrUnsupported
}

type fakeModelFileIO struct {
	mu     sync.RWMutex
	style  env.PathStyle
	files  map[string][]byte
	reads  []string
	closed atomic.Bool
}

func (f *fakeModelFileIO) put(path, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := env.PathKey(f.style, env.CleanPath(f.style, path))
	f.files[key] = []byte(content)
}

func (f *fakeModelFileIO) OpenRead(_ context.Context, path string) (io.ReadCloser, env.FileInfo, error) {
	if f.closed.Load() {
		return nil, env.FileInfo{}, env.ErrOffline
	}
	f.mu.Lock()
	f.reads = append(f.reads, path)
	key := env.PathKey(f.style, env.CleanPath(f.style, path))
	data, ok := f.files[key]
	f.mu.Unlock()
	if !ok {
		return nil, env.FileInfo{}, env.ErrNotFound
	}
	copied := append([]byte(nil), data...)
	return io.NopCloser(bytes.NewReader(copied)), env.FileInfo{
		Name:      env.BasePath(f.style, path),
		Path:      path,
		Size:      int64(len(copied)),
		Mode:      0o644,
		IsRegular: true,
	}, nil
}

func (f *fakeModelFileIO) Stat(context.Context, string) (env.FileInfo, error) {
	return env.FileInfo{}, env.ErrUnsupported
}
func (f *fakeModelFileIO) Lstat(context.Context, string) (env.FileInfo, error) {
	return env.FileInfo{}, env.ErrUnsupported
}
func (f *fakeModelFileIO) Readlink(context.Context, string) (string, error) {
	return "", env.ErrUnsupported
}
func (f *fakeModelFileIO) Realpath(context.Context, string) (string, error) {
	return "", env.ErrUnsupported
}
func (f *fakeModelFileIO) ReadDir(context.Context, string) ([]env.DirEntry, error) {
	return nil, env.ErrUnsupported
}
func (f *fakeModelFileIO) WriteAtomic(context.Context, string, io.Reader, fs.FileMode, env.WriteMode) error {
	return env.ErrUnsupported
}
func (f *fakeModelFileIO) MkdirAll(context.Context, string, fs.FileMode) error {
	return env.ErrUnsupported
}
func (f *fakeModelFileIO) Remove(context.Context, string) error    { return env.ErrUnsupported }
func (f *fakeModelFileIO) RemoveAll(context.Context, string) error { return env.ErrUnsupported }

func TestRemoteRuntimeReadsProjectSettingsViaDriverAndDoesNotLeakGlobalShell(t *testing.T) {
	agentDir := t.TempDir()
	writeFile(t, filepath.Join(agentDir, "settings.json"), `{
  "shellPath": "/opt/homebrew/bin/zsh",
  "shellCommandPrefix": "local-prefix",
  "theme": "dark",
  "defaultModel": "global-model",
  "steeringMode": "all"
}`)

	drv := newFakeModelEnvDriver("ssh-prod", env.DriverSSH, env.PathStylePOSIX)
	drv.fio.put("/workspace/app/.pi-go/settings.json", `{
  "defaultModel": "remote-project-model",
  "followUpMode": "all"
}`)

	// 1. Untrusted remote runtime: inherits global non-shell settings, does NOT read
	// remote project settings, and does NOT leak local shellPath/shellCommandPrefix.
	untrusted, err := NewRuntime(Options{
		AgentDir:       agentDir,
		WorkingDir:     "/workspace//app/.",
		ProjectTrusted: false,
		Env:            drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := untrusted.Snapshot().Settings
	if got.Theme != "dark" || got.DefaultModel != "global-model" || got.SteeringMode != "all" {
		t.Fatalf("untrusted remote non-shell settings = %#v", got)
	}
	if got.ShellPath != "" || got.ShellCommandPrefix != "" {
		t.Fatalf("local shell settings leaked into untrusted remote runtime: shellPath=%q prefix=%q", got.ShellPath, got.ShellCommandPrefix)
	}

	// 2. Trusted remote runtime: reads project .pi-go/settings.json via Env.FileIO
	// and still does NOT leak Core global shellPath/shellCommandPrefix.
	trusted, err := NewRuntime(Options{
		AgentDir:       agentDir,
		WorkingDir:     "/workspace//app/.",
		ProjectTrusted: true,
		Env:            drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	got = trusted.Snapshot().Settings
	if got.Theme != "dark" || got.DefaultModel != "remote-project-model" || got.FollowUpMode != "all" {
		t.Fatalf("trusted remote settings = %#v", got)
	}
	if got.ShellPath != "" || got.ShellCommandPrefix != "" {
		t.Fatalf("local shell settings leaked into trusted remote runtime: shellPath=%q prefix=%q", got.ShellPath, got.ShellCommandPrefix)
	}

	// Verify SetGlobalSettings preserves Core's global shellPath on disk without
	// leaking it into the remote runtime's effective snapshot.
	if err := trusted.SetGlobalSettings(context.Background(), func(s *Settings) error {
		s.Theme = "light"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got = trusted.Snapshot().Settings
	if got.Theme != "light" || got.DefaultModel != "remote-project-model" || got.ShellPath != "" || got.ShellCommandPrefix != "" {
		t.Fatalf("remote settings after SetGlobalSettings = %#v", got)
	}
	rawGlobal, err := os.ReadFile(filepath.Join(agentDir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawGlobal), `"/opt/homebrew/bin/zsh"`) || !strings.Contains(string(rawGlobal), `"local-prefix"`) {
		t.Fatalf("SetGlobalSettings erased Core global shell settings:\n%s", rawGlobal)
	}

	// 3. When the remote project explicitly configures its own shellPath/prefix,
	// those remote values take effect.
	drv.fio.put("/workspace/app/.pi-go/settings.json", `{
  "defaultModel": "remote-project-model",
  "shellPath": "/bin/bash",
  "shellCommandPrefix": "set -euo pipefail"
}`)
	if err := trusted.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	got = trusted.Snapshot().Settings
	if got.ShellPath != "/bin/bash" || got.ShellCommandPrefix != "set -euo pipefail" {
		t.Fatalf("remote project shell settings ignored: shellPath=%q prefix=%q", got.ShellPath, got.ShellCommandPrefix)
	}

	// 4. LoadEffectiveSettingsForEnv mirrors Runtime.Snapshot().Settings.
	effective, err := LoadEffectiveSettingsForEnv(context.Background(), agentDir, "/workspace/app", true, drv)
	if err != nil {
		t.Fatal(err)
	}
	if effective.DefaultModel != "remote-project-model" || effective.ShellPath != "/bin/bash" || effective.ShellCommandPrefix != "set -euo pipefail" {
		t.Fatalf("LoadEffectiveSettingsForEnv = %#v", effective)
	}
}

func TestRemoteRuntimeWindowsLexicalProjectSettingsPath(t *testing.T) {
	agentDir := t.TempDir()
	writeFile(t, filepath.Join(agentDir, "settings.json"), `{"shellPath":"/bin/zsh","theme":"dark"}`)

	drv := newFakeModelEnvDriver("win-worker", env.DriverWorker, env.PathStyleWindows)
	drv.fio.put(`C:\Workspace\App\.pi-go\settings.json`, `{"defaultModel":"win-model"}`)

	rt, err := NewRuntime(Options{
		AgentDir:       agentDir,
		WorkingDir:     `C:\Workspace\App\`,
		ProjectTrusted: true,
		Env:            drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := rt.Snapshot().Settings
	if got.DefaultModel != "win-model" || got.Theme != "dark" || got.ShellPath != "" {
		t.Fatalf("windows remote settings = %#v", got)
	}
	drv.fio.mu.RLock()
	reads := append([]string(nil), drv.fio.reads...)
	drv.fio.mu.RUnlock()
	if len(reads) != 1 || reads[0] != `C:\Workspace\App\.pi-go\settings.json` {
		t.Fatalf("windows remote settings reads = %#v", reads)
	}
}

func TestLocalDriverPreservesGlobalShellInheritance(t *testing.T) {
	agentDir := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(agentDir, "settings.json"), `{"shellPath":"/bin/zsh","shellCommandPrefix":"local-prefix"}`)
	writeFile(t, filepath.Join(cwd, ".pi-go", "settings.json"), `{"defaultModel":"local-project-model"}`)

	localDrv := newFakeModelEnvDriver(env.LocalID, env.DriverLocal, env.LocalPathStyle())
	rt, err := NewRuntime(Options{
		AgentDir:       agentDir,
		WorkingDir:     cwd,
		ProjectTrusted: true,
		Env:            localDrv,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := rt.Snapshot().Settings
	if got.ShellPath != "/bin/zsh" || got.ShellCommandPrefix != "local-prefix" || got.DefaultModel != "local-project-model" {
		t.Fatalf("local driver settings = %#v", got)
	}
}

func TestRuntimeEnvResolverSurvivesClosedPreviousDriver(t *testing.T) {
	agentDir := t.TempDir()
	writeFile(t, filepath.Join(agentDir, "settings.json"), `{
  "shellPath": "/opt/homebrew/bin/zsh",
  "shellCommandPrefix": "local-prefix",
  "theme": "dark"
}`)

	// Stale static driver that is already closed; EnvResolver must take precedence.
	staleStatic := newFakeModelEnvDriver("oci", env.DriverSSH, env.PathStylePOSIX)
	_ = staleStatic.Close()

	drvV1 := newFakeModelEnvDriver("oci", env.DriverSSH, env.PathStylePOSIX)
	drvV1.fio.put("/srv/app/.pi-go/settings.json", `{"defaultModel":"model-v1"}`)

	drvV2 := newFakeModelEnvDriver("oci", env.DriverSSH, env.PathStylePOSIX)
	drvV2.fio.put("/srv/app/.pi-go/settings.json", `{"defaultModel":"model-v2","shellPath":"/bin/bash"}`)

	var mu sync.Mutex
	currentDriver := env.Driver(drvV1)
	var resolveErr error

	rt, err := NewRuntime(Options{
		AgentDir:       agentDir,
		WorkingDir:     "/srv/app",
		ProjectTrusted: true,
		Env:            staleStatic,
		EnvResolver: func(context.Context) (env.Driver, error) {
			mu.Lock()
			defer mu.Unlock()
			if resolveErr != nil {
				return nil, resolveErr
			}
			return currentDriver, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SettingsError(); err != nil {
		t.Fatalf("unexpected initial SettingsError: %v", err)
	}
	got := rt.Snapshot().Settings
	if got.DefaultModel != "model-v1" || got.ShellPath != "" || got.ShellCommandPrefix != "" {
		t.Fatalf("initial settings via EnvResolver = %#v", got)
	}

	// Simulate Manager.SaveConfig closing drvV1 and replacing it with drvV2.
	_ = drvV1.Close()
	mu.Lock()
	currentDriver = drvV2
	mu.Unlock()

	if err := rt.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := rt.SettingsError(); err != nil {
		t.Fatalf("SettingsError after swapping driver = %v", err)
	}
	got = rt.Snapshot().Settings
	if got.DefaultModel != "model-v2" || got.ShellPath != "/bin/bash" || got.ShellCommandPrefix != "" {
		t.Fatalf("reloaded settings via replacement driver = %#v", got)
	}

	// SetGlobalSettings also uses the live resolved driver and preserves remote isolation.
	if err := rt.SetGlobalSettings(context.Background(), func(s *Settings) error {
		s.Theme = "light"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got = rt.Snapshot().Settings
	if got.Theme != "light" || got.DefaultModel != "model-v2" || got.ShellPath != "/bin/bash" || got.ShellCommandPrefix != "" {
		t.Fatalf("settings after SetGlobalSettings = %#v", got)
	}

	// When the remote environment goes offline during Reload, Runtime keeps its
	// last healthy project settings, records the error, and STILL never leaks
	// Core global shellPath/shellCommandPrefix.
	mu.Lock()
	resolveErr = env.ErrOffline
	mu.Unlock()

	if err := rt.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(rt.SettingsError(), env.ErrOffline) {
		t.Fatalf("SettingsError while offline = %v, want env.ErrOffline", rt.SettingsError())
	}
	got = rt.Snapshot().Settings
	if got.DefaultModel != "model-v2" || got.ShellCommandPrefix != "" {
		t.Fatalf("offline reload settings corrupted or leaked local shell: %#v", got)
	}
}
