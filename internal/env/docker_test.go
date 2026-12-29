package env

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFakeDockerCLI(t *testing.T, containerHome string) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "fake-docker")
	script := `#!/bin/sh
set -eu
if [ "$1" = inspect ]; then
  echo "$4 ${PI_TEST_DOCKER_START:-initial} true"
  exit 0
fi
if [ "${1:-}" != "exec" ]; then
  echo "unsupported subcommand: ${1:-}" >&2
  exit 2
fi
shift
wd=""
env_args=""
# Collect explicit -e arguments using positional array manipulation via eval-free loop
env_cmd="env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=` + containerHome + ` CONTAINER_NATIVE=yes"
while [ $# -gt 0 ]; do
  case "$1" in
    -i|-t|-it|-ti) shift ;;
    -u) shift 2 ;;
    -w) wd="$2"; shift 2 ;;
    -e)
      kv="$2"
      shift 2
      # Append safely via single-quote escaping
      esc=$(printf '%s' "$kv" | sed "s/'/'\\\\''/g")
      env_cmd="$env_cmd '$esc'"
      ;;
    *) break ;;
  esac
done
# Next arg is container name
container="$1"
shift
if [ "$container" != "test-container" ]; then
  echo "no such container: $container" >&2
  exit 1
fi
if [ -n "$wd" ]; then
  cd "$wd"
fi
exec sh -c "$env_cmd \"\$@\"" -- "$@"
`
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker CLI: %v", err)
	}
	return binPath
}

func TestDockerDriverPingExecSecurityCancelAndFileIO(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake docker script test")
	}
	containerHome := t.TempDir()
	fakeDocker := writeFakeDockerCLI(t, containerHome)

	drv, err := NewDockerDriver(Config{
		ID:     "docker-dev",
		Name:   "Docker Dev",
		Driver: DriverDocker,
		Env:    map[string]string{"DOCKER_CFG_VAR": "from_cfg"},
		Docker: &DockerConfig{
			Container: "test-container",
			Binary:    fakeDocker,
		},
	})
	if err != nil {
		t.Fatalf("NewDockerDriver: %v", err)
	}
	defer drv.Close()

	ctx := context.Background()

	// 0. Initial status before any probe is StatusReady (zero process I/O).
	if initInfo := drv.SnapshotInfo(); initInfo.Status != StatusReady || initInfo.LastError != "" {
		t.Fatalf("expected initial Docker StatusReady, got %+v", initInfo)
	}

	// 1. Ping probes OS/Arch/HomeDir and keeps honest StatusReady (stateless CLI).
	info, err := drv.Ping(ctx)
	if err != nil {
		t.Fatalf("Docker Ping: %v", err)
	}
	if info.Status != StatusReady || info.LastError != "" || info.OS == "" || info.Arch == "" || info.HomeDir != containerHome {
		t.Fatalf("unexpected Docker Ping info: %+v", info)
	}

	// 2. SECURITY INVARIANT: Core host OPENAI_API_KEY and BaseEnv MUST NOT leak into container!
	t.Setenv("OPENAI_API_KEY", "ephemeral-core-secret-never-in-docker")
	var out bytes.Buffer
	st, err := drv.Exec(ctx, ExecRequest{
		Command:        "env",
		WorkingDir:     containerHome,
		InheritHostEnv: true,
		BaseEnv:        []string{"OPENAI_API_KEY=from-base", "CORE_SECRET=nope"},
		EnvOverlay:     []string{"REQ_DOCKER_VAR=allowed"},
	}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("Docker Exec env: st=%+v err=%v", st, err)
	}
	envStr := out.String()
	if strings.Contains(envStr, "OPENAI_API_KEY") || strings.Contains(envStr, "CORE_SECRET") {
		t.Fatalf("SECURITY VIOLATION: Core host/BaseEnv leaked into Docker container: %s", envStr)
	}
	if !strings.Contains(envStr, "CONTAINER_NATIVE=yes") || !strings.Contains(envStr, "DOCKER_CFG_VAR=from_cfg") || !strings.Contains(envStr, "REQ_DOCKER_VAR=allowed") {
		t.Fatalf("missing expected container env: %s", envStr)
	}

	// 3. Cancel kills spawned child process inside container via PGID kill!
	pidFile := filepath.Join(containerHome, "docker_child.pid")
	execCtx, cancel := context.WithCancel(ctx)
	ready := make(chan struct{})
	var readyOnce sync.Once
	done := make(chan error, 1)
	go func() {
		_, runErr := drv.Exec(execCtx, ExecRequest{
			Command: `sleep 60 & echo $! > ` + posixQuote(pidFile) + `; echo READY; wait`,
		}, func(b []byte) error {
			if strings.Contains(string(b), "READY") {
				readyOnce.Do(func() { close(ready) })
			}
			return nil
		})
		done <- runErr
	}()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for docker exec child")
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pidFile: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid pid: %q", string(pidBytes))
	}

	cancel()
	select {
	case runErr := <-done:
		if !errors.Is(runErr, ErrInterrupted) {
			t.Fatalf("expected ErrInterrupted, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Docker Exec did not exit after cancel")
	}

	testWaitPIDGone(t, childPID)

	// 4. FileIO suite (zero-install streaming via docker exec -i).
	fio := drv.FileIO()
	subDir := filepath.Join(containerHome, "proj")
	if err := fio.MkdirAll(ctx, subDir, 0o755); err != nil {
		t.Fatalf("Docker MkdirAll: %v", err)
	}
	filePath := filepath.Join(subDir, "stream.dat")
	bigBody := strings.Repeat("docker-stream-chunk-", 5000) // ~100 KiB
	if err := fio.WriteAtomic(ctx, filePath, strings.NewReader(bigBody), 0o640, WriteReplace); err != nil {
		t.Fatalf("Docker WriteAtomic: %v", err)
	}
	rc, fi, err := fio.OpenRead(ctx, filePath)
	if err != nil {
		t.Fatalf("Docker OpenRead: %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(gotBytes) != bigBody || fi.Size != int64(len(bigBody)) || !fi.IsRegular {
		t.Fatalf("Docker OpenRead mismatch: len=%d err=%v fi=%+v", len(gotBytes), err, fi)
	}

	// Dotfile + space filename in ReadDir
	dotPath := filepath.Join(subDir, ".hidden file")
	if err := fio.WriteAtomic(ctx, dotPath, strings.NewReader("h"), 0o644, WriteReplace); err != nil {
		t.Fatalf("WriteAtomic dotfile: %v", err)
	}
	entries, err := fio.ReadDir(ctx, subDir)
	if err != nil {
		t.Fatalf("Docker ReadDir: %v", err)
	}
	names := make(map[string]DirEntry)
	for _, e := range entries {
		names[e.Name] = e
	}
	if _, ok := names["stream.dat"]; !ok {
		t.Fatalf("ReadDir missing stream.dat: %+v", entries)
	}
	if _, ok := names[".hidden file"]; !ok {
		t.Fatalf("ReadDir missing '.hidden file': %+v", entries)
	}

	// FIFO rejected with ErrNotRegularFile
	fifoPath := filepath.Join(subDir, "f.pipe")
	if err := testMkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if r, _, err := fio.OpenRead(ctx, fifoPath); !errors.Is(err, ErrNotRegularFile) {
		if r != nil {
			_ = r.Close()
		}
		t.Fatalf("Docker OpenRead(FIFO) = %v, want ErrNotRegularFile", err)
	}

	// Symlink + Lstat + Readlink + Realpath
	linkPath := filepath.Join(subDir, "sym")
	if err := os.Symlink(filePath, linkPath); err != nil {
		t.Fatal(err)
	}
	ls, err := fio.Lstat(ctx, linkPath)
	if err != nil || !ls.IsSymlink || ls.Target != filePath {
		t.Fatalf("Docker Lstat symlink = (%+v, %v)", ls, err)
	}
	if rl, err := fio.Readlink(ctx, linkPath); err != nil || rl != filePath {
		t.Fatalf("Docker Readlink = (%q, %v)", rl, err)
	}
	if rp, err := fio.Realpath(ctx, linkPath); err != nil || !strings.HasSuffix(rp, "stream.dat") {
		t.Fatalf("Docker Realpath = (%q, %v)", rp, err)
	}

	if err := fio.Remove(ctx, dotPath); err != nil {
		t.Fatalf("Docker Remove: %v", err)
	}
	if err := fio.RemoveAll(ctx, subDir); err != nil {
		t.Fatalf("Docker RemoveAll: %v", err)
	}
	if _, err := fio.Stat(ctx, subDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected removed dir not exist, got %v", err)
	}

	// 5. PTY over DockerDriver (go-pty wrapping docker exec -it)
	ptySess, err := drv.OpenPTY(ctx, PTYOptions{
		WorkingDir: containerHome,
		ShellPath:  "/bin/sh",
		EnvOverlay: []string{"DOCKER_PTY_VAR=ok_pty"},
		Cols:       80,
		Rows:       24,
	})
	if err != nil {
		t.Fatalf("Docker OpenPTY: %v", err)
	}
	if err := ptySess.Resize(100, 30); err != nil {
		t.Fatalf("Docker PTY Resize: %v", err)
	}
	var ptyBuf bytes.Buffer
	var ptyMu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, rErr := ptySess.Read(tmp)
			if n > 0 {
				ptyMu.Lock()
				ptyBuf.Write(tmp[:n])
				ptyMu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()
	if _, err := ptySess.Write([]byte("echo DPTY:$DOCKER_PTY_VAR\nexit 0\n")); err != nil {
		t.Fatalf("Docker PTY Write: %v", err)
	}
	waitDone := make(chan ExitStatus, 1)
	go func() {
		s, _ := ptySess.Wait()
		waitDone <- s
	}()
	select {
	case s := <-waitDone:
		if !s.HasCode || s.Code != 0 {
			t.Fatalf("Docker PTY exit = %+v", s)
		}
	case <-time.After(5 * time.Second):
		_ = ptySess.Close()
		t.Fatal("Docker PTY timed out")
	}
	_ = ptySess.Close()
	<-readDone
	ptyMu.Lock()
	ptyStr := ptyBuf.String()
	ptyMu.Unlock()
	if !strings.Contains(ptyStr, "DPTY:ok_pty") {
		t.Fatalf("Docker PTY output missing marker: %q", ptyStr)
	}
}

func TestDockerDriverExecArgsStdoutOnlyAndMkdirAllPreservesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake docker test")
	}
	containerHome := t.TempDir()
	fakeDocker := writeFakeDockerCLI(t, containerHome)

	drv, err := NewDockerDriver(Config{
		ID:            "docker-args",
		Driver:        DriverDocker,
		CommandPrefix: "echo PREFIX_MUST_NOT_RUN",
		Docker: &DockerConfig{
			Container: "test-container",
			Binary:    fakeDocker,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	ctx := context.Background()

	// 1. Direct ExecRequest.Args bypasses sh -c and discards stderr when StdoutOnly=true.
	var out bytes.Buffer
	st, err := drv.Exec(ctx, ExecRequest{
		Args:       []string{"/bin/sh", "-c", `printf 'DARG:%s\n' "$1"; printf 'DERR\n' >&2`, "--", `$(echo INJECTED); 'quoted'`},
		WorkingDir: containerHome,
		StdoutOnly: true,
	}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("Docker Exec(Args, StdoutOnly) = (%+v, %v)", st, err)
	}
	got := strings.TrimSpace(out.String())
	want := `DARG:$(echo INJECTED); 'quoted'`
	if got != want {
		t.Fatalf("Docker Args output = %q, want %q", got, want)
	}
	if strings.Contains(got, "DERR") || strings.Contains(got, "PREFIX_MUST_NOT_RUN") {
		t.Fatalf("stderr or command prefix leaked: %q", got)
	}

	// 2. P1-7: MkdirAll on an existing 0700 directory preserves its existing mode (never chmods to 0755).
	existingDir := filepath.Join(containerHome, "private-dir")
	if err := os.Mkdir(existingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := drv.FileIO().MkdirAll(ctx, existingDir, 0o755); err != nil {
		t.Fatalf("Docker MkdirAll(existing): %v", err)
	}
	info, err := os.Stat(existingDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("Docker MkdirAll clobbered existing dir mode: got %04o, want 0700", info.Mode().Perm())
	}
}

func TestDockerDriverArgsCancelKillsContainerProcessAndStatusModel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake docker test")
	}
	containerHome := t.TempDir()
	fakeDocker := writeFakeDockerCLI(t, containerHome)

	drv, err := NewDockerDriver(Config{
		ID:     "docker-args-cancel",
		Driver: DriverDocker,
		Docker: &DockerConfig{
			Container: "test-container",
			Binary:    fakeDocker,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	ctx := context.Background()

	// 1. Exec with len(req.Args) > 0 + StdoutOnly: verify container-side PGID
	// cleanup kills the isolated container child on ctx cancel AND stdout is
	// never polluted by PGID markers or stderr.
	pidFile := filepath.Join(containerHome, "docker_args_child.pid")
	execCtx, cancel := context.WithCancel(ctx)
	ready := make(chan struct{})
	var readyOnce sync.Once
	var stdoutMu sync.Mutex
	var stdoutBuf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, runErr := drv.Exec(execCtx, ExecRequest{
			Args: []string{
				"/bin/sh", "-c",
				`sleep 60 & echo $! > "$1"; printf 'ARGS_READY\n'; printf 'ARGS_STDERR_MUST_BE_HIDDEN\n' >&2; wait`,
				"_", pidFile,
			},
			WorkingDir: containerHome,
			StdoutOnly: true,
		}, func(b []byte) error {
			stdoutMu.Lock()
			stdoutBuf.Write(b)
			if strings.Contains(stdoutBuf.String(), "ARGS_READY") {
				readyOnce.Do(func() { close(ready) })
			}
			stdoutMu.Unlock()
			return nil
		})
		done <- runErr
	}()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for docker Args exec child")
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pidFile: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid pid: %q", string(pidBytes))
	}

	cancel()
	select {
	case runErr := <-done:
		if !errors.Is(runErr, ErrInterrupted) {
			t.Fatalf("expected ErrInterrupted, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Docker Args Exec did not exit after cancel")
	}

	// Verify container child (running in its own isolated PGID) was actually killed!
	testWaitPIDGone(t, childPID)

	stdoutMu.Lock()
	gotStdout := stdoutBuf.String()
	stdoutMu.Unlock()
	if strings.TrimSpace(gotStdout) != "ARGS_READY" {
		t.Fatalf("Args StdoutOnly polluted: got %q, want ARGS_READY", gotStdout)
	}

	// 2. Unreachable container transitions to StatusError (and clears probed);
	// recovery transitions back to StatusReady.
	var statusMu sync.Mutex
	var statuses []Status
	badDrv, err := NewDockerDriver(Config{
		ID:     "docker-bad",
		Driver: DriverDocker,
		Docker: &DockerConfig{
			Container: "missing-container",
			Binary:    fakeDocker,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer badDrv.Close()
	badDrv.onStatusChange = func(info Info) {
		statusMu.Lock()
		statuses = append(statuses, info.Status)
		statusMu.Unlock()
	}

	if snap := badDrv.SnapshotInfo(); snap.Status != StatusReady {
		t.Fatalf("initial status = %q, want ready", snap.Status)
	}
	if _, err := badDrv.Ping(ctx); err == nil {
		t.Fatal("expected Ping failure on missing container")
	}
	if snap := badDrv.SnapshotInfo(); snap.Status != StatusError || snap.LastError == "" {
		t.Fatalf("after failed Ping: status=%q lastError=%q", snap.Status, snap.LastError)
	}

	// Switch container back to reachable one and verify Exec clears StatusError -> StatusReady.
	badDrv.mu.Lock()
	badDrv.cfg.Docker.Container = "test-container"
	badDrv.mu.Unlock()
	if err := badDrv.ensureConnected(ctx); err != nil {
		t.Fatalf("ensureConnected after recovery: %v", err)
	}
	if snap := badDrv.SnapshotInfo(); snap.Status != StatusReady || snap.LastError != "" {
		t.Fatalf("after recovery: status=%q lastError=%q", snap.Status, snap.LastError)
	}

	// Container-unreachable during Exec sets StatusError and clears probed.
	badDrv.mu.Lock()
	badDrv.cfg.Docker.Container = "missing-container"
	badDrv.mu.Unlock()
	_, _ = badDrv.Exec(ctx, ExecRequest{Command: "echo hi", StdoutOnly: true}, nil)
	if snap := badDrv.SnapshotInfo(); snap.Status != StatusError || snap.LastError == "" {
		t.Fatalf("after unreachable Exec: status=%q lastError=%q", snap.Status, snap.LastError)
	}
	badDrv.mu.Lock()
	stillProbed := badDrv.probed
	badDrv.mu.Unlock()
	if stillProbed {
		t.Fatalf("expected probed=false after unreachable Exec")
	}

	statusMu.Lock()
	gotStatuses := append([]Status(nil), statuses...)
	statusMu.Unlock()
	if len(gotStatuses) < 3 || gotStatuses[0] != StatusError || gotStatuses[1] != StatusReady || gotStatuses[2] != StatusError {
		t.Fatalf("unexpected status transitions: %v", gotStatuses)
	}

	// 3. Batched posixShellFileIO.ReadDir across >256 entries + tricky names.
	batchDir := filepath.Join(containerHome, "batched_dir")
	if err := os.MkdirAll(batchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const fileCount = 270
	for i := 0; i < fileCount; i++ {
		p := filepath.Join(batchDir, "entry_"+strconv.Itoa(i)+".txt")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(batchDir, ".dot file"), []byte("d"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(batchDir, "-leading-dash"), []byte("dash"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(batchDir, "sub dir"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(batchDir, "entry_0.txt"), filepath.Join(batchDir, "sym link")); err != nil {
		t.Fatal(err)
	}
	if err := testMkfifo(filepath.Join(batchDir, "a.fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := drv.FileIO().ReadDir(ctx, batchDir)
	if err != nil {
		t.Fatalf("batched ReadDir: %v", err)
	}
	if len(entries) != fileCount+5 {
		t.Fatalf("batched ReadDir count = %d, want %d", len(entries), fileCount+5)
	}
	byName := make(map[string]DirEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	if e, ok := byName[".dot file"]; !ok || !e.IsRegular || e.Size != 1 {
		t.Fatalf("missing/invalid .dot file: %+v", e)
	}
	if e, ok := byName["-leading-dash"]; !ok || !e.IsRegular || e.Size != 4 {
		t.Fatalf("missing/invalid -leading-dash: %+v", e)
	}
	if e, ok := byName["sub dir"]; !ok || !e.IsDir {
		t.Fatalf("missing/invalid sub dir: %+v", e)
	}
	if e, ok := byName["sym link"]; !ok || !e.IsSymlink {
		t.Fatalf("missing/invalid sym link: %+v", e)
	}
	if e, ok := byName["a.fifo"]; !ok || e.IsRegular || e.IsDir {
		t.Fatalf("missing/invalid a.fifo: %+v", e)
	}
}

func TestDockerConfigContainerValidation(t *testing.T) {
	valid := []string{"test-container", "c1", "my_ctr.1-a", "0123abcdef", "A"}
	for _, name := range valid {
		cfg := Config{
			ID:     "docker-valid",
			Driver: DriverDocker,
			Docker: &DockerConfig{Container: name},
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"--privileged",
		"-e",
		"-bad",
		".leading-dot",
		"_leading-underscore",
		" leading-space",
		"trailing-space ",
		"two words",
		"slash/name",
		"line\nbreak",
		"null\x00byte",
		"semi;colon",
	}
	for _, name := range invalid {
		cfg := Config{
			ID:     "docker-invalid",
			Driver: DriverDocker,
			Docker: &DockerConfig{Container: name},
		}
		if err := cfg.Validate(); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("Validate(%q) = %v, want ErrInvalidConfig", name, err)
		}
	}
}

func TestPOSIXUnsetPrefixAndDockerUnsetEnv(t *testing.T) {
	// 1. Direct unit tests for posixUnsetPrefix.
	got := posixUnsetPrefix(
		[]string{"KEEP_UNSET", "OVERRIDE_ME", "1BAD", "BAD;id", "A=B", " SPACED", "", "KEEP_UNSET", "SECOND_VAR"},
		map[string]string{"OVERRIDE_ME": "val"},
	)
	want := "unset KEEP_UNSET SECOND_VAR 2>/dev/null || true; "
	if got != want {
		t.Fatalf("posixUnsetPrefix() = %q, want %q", got, want)
	}
	if empty := posixUnsetPrefix([]string{"OVERRIDE_ME", "1BAD", "BAD;id"}, map[string]string{"OVERRIDE_ME": "1"}); empty != "" {
		t.Fatalf("expected empty unset prefix when all keys invalid/overridden, got %q", empty)
	}

	// 2. Verify generated Docker exec/PTY wrappers include unset for UnsetEnv,
	// skip invalid names, and skip keys re-set in EnvOverlay.
	dc := DockerConfig{Container: "test-container"}
	cfg := Config{
		ID:     "docker-unset",
		Driver: DriverDocker,
		Env:    map[string]string{"CFG_DROP": "1", "CFG_KEEP": "2"},
		Docker: &dc,
	}
	unsetList := []string{"CONTAINER_NATIVE", "CFG_DROP", "REOVERRIDE", "1INVALID", "INJ;touch /tmp/x"}
	overlayList := []string{"REOVERRIDE=fresh"}

	cmdArgs, err := buildDockerExecArgs(dc, cfg, ExecRequest{
		Command:    "env",
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	}, "tok")
	if err != nil {
		t.Fatalf("buildDockerExecArgs(Command): %v", err)
	}
	cmdLauncher := cmdArgs[len(cmdArgs)-1]
	wantPrefix := "unset CONTAINER_NATIVE CFG_DROP 2>/dev/null || true; "
	if !strings.HasPrefix(cmdLauncher, wantPrefix) {
		t.Fatalf("Command launcher = %q, want prefix %q", cmdLauncher, wantPrefix)
	}
	if strings.Contains(cmdLauncher, "1INVALID") || strings.Contains(cmdLauncher, "INJ;") || strings.Contains(cmdLauncher, "unset CONTAINER_NATIVE CFG_DROP REOVERRIDE") {
		t.Fatalf("Command launcher leaked invalid or overridden key: %q", cmdLauncher)
	}

	argvArgs, err := buildDockerExecArgs(dc, cfg, ExecRequest{
		Args:       []string{"env"},
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	}, "tok")
	if err != nil {
		t.Fatalf("buildDockerExecArgs(Args): %v", err)
	}
	// argvArgs ends with: "sh", "-c", launcher, "_", "env"
	argvLauncher := argvArgs[len(argvArgs)-3]
	if !strings.HasPrefix(argvLauncher, wantPrefix) {
		t.Fatalf("Args launcher = %q, want prefix %q", argvLauncher, wantPrefix)
	}

	ptyExplicit := buildDockerPTYArgs(dc, cfg, PTYOptions{
		ShellPath:  "/bin/sh",
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	ptyExplicitCmd := ptyExplicit[len(ptyExplicit)-1]
	if !strings.HasPrefix(ptyExplicitCmd, wantPrefix+"exec '/bin/sh'") {
		t.Fatalf("PTY explicit shell cmd = %q, want prefix %q", ptyExplicitCmd, wantPrefix+"exec '/bin/sh'")
	}

	ptyDefault := buildDockerPTYArgs(dc, cfg, PTYOptions{
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	ptyDefaultCmd := ptyDefault[len(ptyDefault)-1]
	if !strings.HasPrefix(ptyDefaultCmd, wantPrefix+"if command -v bash") {
		t.Fatalf("PTY default shell cmd = %q, want prefix %q", ptyDefaultCmd, wantPrefix+"if command -v bash")
	}

	// 3. End-to-end execution through fake Docker CLI (which injects CONTAINER_NATIVE=yes).
	if runtime.GOOS == "windows" {
		return
	}
	containerHome := t.TempDir()
	fakeDocker := writeFakeDockerCLI(t, containerHome)
	drv, err := NewDockerDriver(Config{
		ID:     "docker-unset-e2e",
		Driver: DriverDocker,
		Env:    map[string]string{"CFG_DROP": "from-cfg", "CFG_KEEP": "keep-cfg"},
		Docker: &DockerConfig{Container: "test-container", Binary: fakeDocker},
	})
	if err != nil {
		t.Fatalf("NewDockerDriver: %v", err)
	}
	defer drv.Close()

	ctx := context.Background()
	runCheck := func(req ExecRequest) string {
		t.Helper()
		var out bytes.Buffer
		st, err := drv.Exec(ctx, req, func(b []byte) error {
			out.Write(b)
			return nil
		})
		if err != nil || !st.HasCode || st.Code != 0 {
			t.Fatalf("Docker Exec = (%+v, %v), out=%q", st, err, out.String())
		}
		return out.String()
	}

	// Shell Command mode
	cmdOut := runCheck(ExecRequest{
		Command:    `printf 'N=%s|D=%s|K=%s|R=%s\n' "${CONTAINER_NATIVE:-unset}" "${CFG_DROP:-unset}" "${CFG_KEEP:-unset}" "${REOVERRIDE:-unset}"`,
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	if strings.TrimSpace(cmdOut) != "N=unset|D=unset|K=keep-cfg|R=fresh" {
		t.Fatalf("Docker Command UnsetEnv output = %q", cmdOut)
	}

	// Direct Args mode (len(req.Args) > 0)
	argsOut := runCheck(ExecRequest{
		Args:       []string{"sh", "-c", `printf 'N=%s|D=%s|K=%s|R=%s\n' "${CONTAINER_NATIVE:-unset}" "${CFG_DROP:-unset}" "${CFG_KEEP:-unset}" "${REOVERRIDE:-unset}"`},
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	if strings.TrimSpace(argsOut) != "N=unset|D=unset|K=keep-cfg|R=fresh" {
		t.Fatalf("Docker Args UnsetEnv output = %q", argsOut)
	}

	// OpenPTY mode
	ptySess, err := drv.OpenPTY(ctx, PTYOptions{
		ShellPath:  "/bin/sh",
		Cols:       80,
		Rows:       24,
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	if err != nil {
		t.Fatalf("Docker OpenPTY: %v", err)
	}
	defer ptySess.Close()

	var ptyBuf bytes.Buffer
	var ptyMu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, rErr := ptySess.Read(tmp)
			if n > 0 {
				ptyMu.Lock()
				ptyBuf.Write(tmp[:n])
				ptyMu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()
	_, _ = ptySess.Write([]byte(`printf 'PTY:%s|%s|%s|%s\n' "${CONTAINER_NATIVE:-unset}" "${CFG_DROP:-unset}" "${CFG_KEEP:-unset}" "${REOVERRIDE:-unset}"` + "\nexit 0\n"))
	_, _ = ptySess.Wait()
	_ = ptySess.Close()
	<-readDone
	ptyMu.Lock()
	ptyOut := ptyBuf.String()
	ptyMu.Unlock()
	if !strings.Contains(ptyOut, "PTY:unset|unset|keep-cfg|fresh") {
		t.Fatalf("Docker OpenPTY UnsetEnv output = %q", ptyOut)
	}
}

func TestDockerSelectionDetectsRestartBeforeCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX Docker fixture")
	}
	root := t.TempDir()
	mgr, err := NewManager(ManagerOptions{AgentDir: t.TempDir(), LocalCWD: root})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	_, err = mgr.SaveConfig(Config{ID: "docker-job", Driver: DriverDocker, DefaultCWD: root, Docker: &DockerConfig{Container: "test-container", Binary: writeFakeDockerCLI(t, root)}})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := mgr.Bind("docker-job")
	if err != nil {
		t.Fatal(err)
	}
	ctx := binding.Context(context.Background())
	d, err := mgr.Acquire(ctx, "docker-job")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.FileIO().Stat(ctx, root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_TEST_DOCKER_START", "second-start")
	if _, err := d.Exec(ctx, ExecRequest{Command: "touch should-not-exist"}, nil); !errors.Is(err, ErrOffline) || binding.Valid() {
		t.Fatalf("stale docker selection: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "should-not-exist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("command ran on the new container")
	}
	fresh, err := mgr.Bind("docker-job")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.FileIO().Stat(fresh.Context(context.Background()), root); err != nil {
		t.Fatal(err)
	}
}
