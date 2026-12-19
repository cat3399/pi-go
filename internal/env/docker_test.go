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

	// 1. Ping
	info, err := drv.Ping(ctx)
	if err != nil {
		t.Fatalf("Docker Ping: %v", err)
	}
	if info.Status != StatusOnline || info.OS == "" || info.Arch == "" || info.HomeDir != containerHome {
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
	if err := fio.WriteAtomic(ctx, filePath, strings.NewReader(bigBody), 0o640); err != nil {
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
	if err := fio.WriteAtomic(ctx, dotPath, strings.NewReader("h"), 0o644); err != nil {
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
