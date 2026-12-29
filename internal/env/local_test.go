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

func TestLocalDriverExecStreamingAndCancelTree(t *testing.T) {
	drv := NewLocalDriver(Config{
		ID:            LocalID,
		Driver:        DriverLocal,
		CommandPrefix: "export PREFIX_SET=yes",
		Env:           map[string]string{"CFG_VAR": "from_cfg"},
	})
	defer drv.Close()

	var out bytes.Buffer
	status, err := drv.Exec(context.Background(), ExecRequest{
		Command:    `printf 'out:%s:%s:%s\n' "$PREFIX_SET" "$CFG_VAR" "$REQ_VAR"; echo "errline" >&2; exit 7`,
		EnvOverlay: []string{"REQ_VAR=from_req"},
	}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if err != nil {
		t.Fatalf("Exec returned error: %v", err)
	}
	if !status.HasCode || status.Code != 7 {
		t.Fatalf("status = %+v, want exit code 7", status)
	}
	got := out.String()
	if !strings.Contains(got, "out:yes:from_cfg:from_req") || !strings.Contains(got, "errline") {
		t.Fatalf("unexpected output: %q", got)
	}

	// Cancel kills entire child process tree (Unix process group verification).
	if runtime.GOOS != "windows" {
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var mu sync.Mutex
		var combined bytes.Buffer
		started := make(chan struct{})
		var startedOnce sync.Once

		done := make(chan error, 1)
		go func() {
			_, runErr := drv.Exec(ctx, ExecRequest{
				Command: `sleep 60 & echo $! > ` + posixQuote(pidFile) + `; echo READY; wait`,
			}, func(b []byte) error {
				mu.Lock()
				combined.Write(b)
				if strings.Contains(combined.String(), "READY") {
					startedOnce.Do(func() { close(started) })
				}
				mu.Unlock()
				return nil
			})
			done <- runErr
		}()

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for child process to start")
		}

		pidBytes, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read pidFile: %v", err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if err != nil || childPID <= 0 {
			t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
		}

		cancel()
		select {
		case runErr := <-done:
			if !errors.Is(runErr, ErrInterrupted) {
				t.Fatalf("expected ErrInterrupted, got %v", runErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Exec did not exit after cancel")
		}

		// Verify child process is actually gone (reaped / killed).
		testWaitPIDGone(t, childPID)
	}
}

func TestLocalDriverPTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PTY test")
	}
	drv := NewLocalDriver(Config{ID: LocalID, Driver: DriverLocal})
	defer drv.Close()

	sess, err := drv.OpenPTY(context.Background(), PTYOptions{
		ShellPath:  "/bin/sh",
		Cols:       80,
		Rows:       24,
		EnvOverlay: []string{"PTY_TEST_VAR=hello_pty"},
	})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	defer sess.Close()

	if err := sess.Resize(100, 40); err != nil {
		t.Fatalf("Resize: %v", err)
	}

	var buf bytes.Buffer
	var bufMu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, rErr := sess.Read(tmp)
			if n > 0 {
				bufMu.Lock()
				buf.Write(tmp[:n])
				bufMu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()

	if _, err := sess.Write([]byte("echo MARK:$PTY_TEST_VAR\nexit 0\n")); err != nil {
		t.Fatalf("PTY Write: %v", err)
	}

	waitDone := make(chan struct{})
	var status ExitStatus
	var waitErr error
	go func() {
		status, waitErr = sess.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		_ = sess.Close()
		t.Fatal("PTY Wait timed out")
	}
	_ = sess.Close()
	<-readDone

	if waitErr != nil {
		t.Fatalf("PTY Wait err: %v", waitErr)
	}
	if !status.HasCode || status.Code != 0 {
		t.Fatalf("PTY exit status = %+v, want 0", status)
	}
	bufMu.Lock()
	got := buf.String()
	bufMu.Unlock()
	if !strings.Contains(got, "MARK:hello_pty") {
		t.Fatalf("PTY output missing marker: %q", got)
	}
}

func TestLocalDriverFileIOAndAllowedRoots(t *testing.T) {
	ctx := context.Background()
	baseDir := t.TempDir()
	allowedDir := filepath.Join(baseDir, "allowed")
	outsideDir := filepath.Join(baseDir, "outside")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	drv := NewLocalDriverWithRoots(Config{ID: "confined", Driver: DriverLocal}, []string{allowedDir})
	defer drv.Close()
	fio := drv.FileIO()

	// MkdirAll + WriteAtomic + OpenRead inside allowed root.
	nestedDir := filepath.Join(allowedDir, "sub", "dir")
	if err := fio.MkdirAll(ctx, nestedDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	filePath := filepath.Join(nestedDir, "hello.txt")
	if err := fio.WriteAtomic(ctx, filePath, strings.NewReader("v1"), 0o640, WriteReplace); err != nil {
		t.Fatalf("WriteAtomic v1: %v", err)
	}
	if err := fio.WriteAtomic(ctx, filePath, strings.NewReader("must not replace"), 0o600, WriteCreate); !errors.Is(err, os.ErrExist) {
		t.Fatalf("create over existing target: %v", err)
	}
	if err := fio.WriteAtomic(ctx, filePath, strings.NewReader("version-two"), 0o640, WriteReplace); err != nil {
		t.Fatalf("WriteAtomic v2 overwrite: %v", err)
	}

	rc, fi, err := fio.OpenRead(ctx, filePath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(data) != "version-two" || fi.Size != int64(len("version-two")) || !fi.IsRegular {
		t.Fatalf("OpenRead mismatch: data=%q info=%+v", string(data), fi)
	}

	// ReadDir returns full metadata in one call.
	entries, err := fio.ReadDir(ctx, nestedDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "hello.txt" || entries[0].Size != int64(len("version-two")) || !entries[0].IsRegular {
		t.Fatalf("ReadDir entries = %+v", entries)
	}

	// FIFO rejection with ErrNotRegularFile (without hanging!).
	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(allowedDir, "pipe.fifo")
		if err := testMkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}
		openDone := make(chan error, 1)
		go func() {
			r, _, oErr := fio.OpenRead(ctx, fifoPath)
			if r != nil {
				_ = r.Close()
			}
			openDone <- oErr
		}()
		select {
		case oErr := <-openDone:
			if !errors.Is(oErr, ErrNotRegularFile) {
				t.Fatalf("OpenRead(FIFO) = %v, want ErrNotRegularFile", oErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("OpenRead(FIFO) hung!")
		}
	}

	// Symlink inside allowed root pointing inside vs outside.
	if runtime.GOOS != "windows" {
		goodLink := filepath.Join(allowedDir, "good-link")
		if err := os.Symlink(filePath, goodLink); err != nil {
			t.Fatal(err)
		}
		ls, err := fio.Lstat(ctx, goodLink)
		if err != nil || !ls.IsSymlink || ls.Target != filePath {
			t.Fatalf("Lstat goodLink = (%+v, %v)", ls, err)
		}
		rl, err := fio.Readlink(ctx, goodLink)
		if err != nil || rl != filePath {
			t.Fatalf("Readlink = (%q, %v)", rl, err)
		}
		rp, err := fio.Realpath(ctx, goodLink)
		if err != nil || !strings.HasSuffix(rp, "hello.txt") {
			t.Fatalf("Realpath = (%q, %v)", rp, err)
		}

		// Symlink escaping allowed root MUST be denied!
		escapeLink := filepath.Join(allowedDir, "escape-link")
		if err := os.Symlink(secretFile, escapeLink); err != nil {
			t.Fatal(err)
		}
		if _, _, err := fio.OpenRead(ctx, escapeLink); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("OpenRead(escape symlink) = %v, want ErrAccessDenied", err)
		}
		if _, err := fio.Stat(ctx, escapeLink); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("Stat(escape symlink) = %v, want ErrAccessDenied", err)
		}
	}

	// Direct outside path denied for FileIO and Exec WorkingDir.
	if _, _, err := fio.OpenRead(ctx, secretFile); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("OpenRead(outside) = %v, want ErrAccessDenied", err)
	}
	if err := fio.WriteAtomic(ctx, filepath.Join(outsideDir, "x.txt"), strings.NewReader("nope"), 0o644, WriteReplace); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("WriteAtomic(outside) = %v, want ErrAccessDenied", err)
	}
	if _, err := drv.Exec(ctx, ExecRequest{Command: "pwd", WorkingDir: outsideDir}, nil); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("Exec(outside WorkingDir) = %v, want ErrAccessDenied", err)
	}

	// Remove & RemoveAll inside allowed root.
	if err := fio.Remove(ctx, filePath); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := fio.RemoveAll(ctx, filepath.Join(allowedDir, "sub")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := fio.Stat(ctx, filepath.Join(allowedDir, "sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected removed dir to not exist, got %v", err)
	}
}

func TestCopyPathAcrossDrivers(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()

	srcDrv := NewLocalDriver(Config{ID: "src", Driver: DriverLocal})
	dstDrv := NewLocalDriver(Config{ID: "dst", Driver: DriverLocal})

	// Build source tree: single file + nested directory.
	if err := os.MkdirAll(filepath.Join(srcRoot, "tree", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "single.txt"), []byte("single-file-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "tree", "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "tree", "nested", "b.bin"), bytes.Repeat([]byte{0x42}, 80_000), 0o640); err != nil {
		t.Fatal(err)
	}

	// Single file CopyPath
	n, err := CopyPath(ctx, srcDrv, filepath.Join(srcRoot, "single.txt"), dstDrv, filepath.Join(dstRoot, "copied", "single.txt"))
	if err != nil {
		t.Fatalf("CopyPath single: %v", err)
	}
	if n != int64(len("single-file-content")) {
		t.Fatalf("CopyPath single bytes = %d", n)
	}
	got, err := os.ReadFile(filepath.Join(dstRoot, "copied", "single.txt"))
	if err != nil || string(got) != "single-file-content" {
		t.Fatalf("copied single file mismatch: (%q, %v)", string(got), err)
	}

	// Recursive directory CopyPath
	n, err = CopyPath(ctx, srcDrv, filepath.Join(srcRoot, "tree"), dstDrv, filepath.Join(dstRoot, "tree-copy"))
	if err != nil {
		t.Fatalf("CopyPath dir: %v", err)
	}
	if n != int64(len("alpha")+80_000) {
		t.Fatalf("CopyPath dir bytes = %d, want %d", n, len("alpha")+80_000)
	}
	gotA, err := os.ReadFile(filepath.Join(dstRoot, "tree-copy", "a.txt"))
	if err != nil || string(gotA) != "alpha" {
		t.Fatalf("tree-copy/a.txt = (%q, %v)", string(gotA), err)
	}
	gotB, err := os.ReadFile(filepath.Join(dstRoot, "tree-copy", "nested", "b.bin"))
	if err != nil || len(gotB) != 80_000 {
		t.Fatalf("tree-copy/nested/b.bin len=%d err=%v", len(gotB), err)
	}
}

func TestLocalDriverExecArgsDirectAndStdoutOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX direct argv test")
	}
	ctx := context.Background()
	dir := t.TempDir()
	drv := NewLocalDriver(Config{
		ID:            LocalID,
		Driver:        DriverLocal,
		DefaultCWD:    dir,
		CommandPrefix: "echo PREFIX_MUST_NOT_RUN",
	})

	// Direct Args execution bypasses shell interpretation (no injection, no CommandPrefix).
	var out bytes.Buffer
	st, err := drv.Exec(ctx, ExecRequest{
		Args:       []string{"/bin/sh", "-c", `printf 'OUT:%s|%s\n' "$1" "$2"; printf 'ERR_HIDDEN\n' >&2`, "--", `$(echo INJECTED); rm -rf /`, `a\b'c"d`},
		WorkingDir: dir,
		StdoutOnly: true,
	}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("LocalDriver Exec(Args, StdoutOnly) = (%+v, %v)", st, err)
	}
	got := strings.TrimSpace(out.String())
	want := `OUT:$(echo INJECTED); rm -rf /|a\b'c"d`
	if got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
	if strings.Contains(got, "ERR_HIDDEN") || strings.Contains(got, "PREFIX_MUST_NOT_RUN") {
		t.Fatalf("unexpected stderr or command prefix leaked: %q", got)
	}

	// Empty Args[0] rejected cleanly.
	if _, err := drv.Exec(ctx, ExecRequest{Args: []string{""}}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Exec(empty args[0]) = %v, want ErrInvalidConfig", err)
	}
}

func TestLocalDriverExecAndPTYUnsetEnvAndCfgMerge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell env test")
	}
	t.Setenv("PI_HOST_SCRUB_ME", "leaked_from_host")
	t.Setenv("PI_HOST_KEEP_ME", "kept_from_host")

	drv := NewLocalDriver(Config{
		ID:     LocalID,
		Driver: DriverLocal,
		Env: map[string]string{
			"CFG_KEEP":  "from_cfg",
			"CFG_SCRUB": "cfg_secret",
			"BOTH_VAR":  "cfg_val",
		},
	})
	defer drv.Close()

	// 1. Exec scrubs UnsetEnv from host, BaseEnv, and cfg.Env, while letting EnvOverlay set explicit values.
	var out bytes.Buffer
	st, err := drv.Exec(context.Background(), ExecRequest{
		Command:    `printf '%s|%s|%s|%s|%s|%s\n' "${PI_HOST_SCRUB_ME:-unset}" "${PI_HOST_KEEP_ME:-unset}" "${CFG_KEEP:-unset}" "${CFG_SCRUB:-unset}" "${BOTH_VAR:-unset}" "${RE_ADDED:-unset}"`,
		UnsetEnv:   []string{"PI_HOST_SCRUB_ME", "CFG_SCRUB", "RE_ADDED"},
		EnvOverlay: []string{"BOTH_VAR=overlay_val", "RE_ADDED=explicit_ok"},
		StdoutOnly: true,
	}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("Exec UnsetEnv = (%+v, %v)", st, err)
	}
	want := "unset|kept_from_host|from_cfg|unset|overlay_val|explicit_ok"
	if got := strings.TrimSpace(out.String()); got != want {
		t.Fatalf("Exec env = %q, want %q", got, want)
	}

	// 2. Non-nil empty BaseEnv with InheritHostEnv=false MUST NOT inherit host env.
	var emptyOut bytes.Buffer
	st, err = drv.Exec(context.Background(), ExecRequest{
		Args:           []string{"/bin/sh", "-c", `printf '%s|%s\n' "${PI_HOST_KEEP_ME:-unset}" "${CFG_KEEP:-unset}"`},
		InheritHostEnv: false,
		BaseEnv:        []string{},
		UnsetEnv:       []string{"CFG_KEEP"},
		StdoutOnly:     true,
	}, func(b []byte) error {
		emptyOut.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("Exec empty BaseEnv = (%+v, %v)", st, err)
	}
	if got := strings.TrimSpace(emptyOut.String()); got != "unset|unset" {
		t.Fatalf("Exec empty BaseEnv leaked: %q", got)
	}

	// 3. OpenPTY scrubs UnsetEnv and applies cfg.Env + EnvOverlay consistently.
	sess, err := drv.OpenPTY(context.Background(), PTYOptions{
		ShellPath:  "/bin/sh",
		Cols:       80,
		Rows:       24,
		UnsetEnv:   []string{"PI_HOST_SCRUB_ME", "CFG_SCRUB"},
		EnvOverlay: []string{"PTY_OV=yes"},
	})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	defer sess.Close()

	var ptyBuf bytes.Buffer
	var ptyMu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, rErr := sess.Read(tmp)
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
	_, _ = sess.Write([]byte(`printf 'PTY:%s|%s|%s|%s\n' "${PI_HOST_SCRUB_ME:-unset}" "${CFG_SCRUB:-unset}" "${CFG_KEEP:-unset}" "${PTY_OV:-unset}"` + "\nexit 0\n"))
	_, _ = sess.Wait()
	_ = sess.Close()
	<-readDone
	ptyMu.Lock()
	ptyOut := ptyBuf.String()
	ptyMu.Unlock()
	if !strings.Contains(ptyOut, "PTY:unset|unset|from_cfg|yes") {
		t.Fatalf("OpenPTY env mismatch: %q", ptyOut)
	}
}

func TestLocalDriverAllowedRootsNonExistentUnderSymlinkedAncestor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinked ancestor AllowedRoots test")
	}
	ctx := context.Background()
	realBase := t.TempDir()
	linkContainer := t.TempDir()
	symBase := filepath.Join(linkContainer, "sym-tmp")
	if err := os.Symlink(realBase, symBase); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// Configure AllowedRoots with a path that does NOT yet exist beneath a symlinked
	// ancestor (mirroring macOS /tmp/new-root -> /private/tmp/new-root).
	futureRootViaLink := filepath.Join(symBase, "new-root")
	futureRootReal := filepath.Join(realBase, "new-root")
	drv := NewLocalDriverWithRoots(Config{ID: "sym-confined", Driver: DriverLocal}, []string{futureRootViaLink})
	defer drv.Close()

	fio := drv.FileIO()
	if err := fio.MkdirAll(ctx, futureRootViaLink, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) under symlinked ancestor failed: %v", futureRootViaLink, err)
	}
	targetFile := filepath.Join(futureRootViaLink, "ok.txt")
	if err := fio.WriteAtomic(ctx, targetFile, strings.NewReader("allowed-ok"), 0o600, WriteReplace); err != nil {
		t.Fatalf("WriteAtomic(%q): %v", targetFile, err)
	}
	// Reading via either the symlinked path or resolved real path succeeds.
	for _, p := range []string{targetFile, filepath.Join(futureRootReal, "ok.txt")} {
		rc, _, err := fio.OpenRead(ctx, p)
		if err != nil {
			t.Fatalf("OpenRead(%q): %v", p, err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(data) != "allowed-ok" {
			t.Fatalf("OpenRead(%q) = (%q, %v)", p, string(data), err)
		}
	}
	// Paths outside futureRoot remain strictly denied via both symlink and real paths.
	for _, escaped := range []string{filepath.Join(symBase, "escape.txt"), filepath.Join(realBase, "escape.txt")} {
		if err := fio.WriteAtomic(ctx, escaped, strings.NewReader("nope"), 0o600, WriteReplace); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("WriteAtomic(%q) = %v, want ErrAccessDenied", escaped, err)
		}
	}
}
