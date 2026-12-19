package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/terminal"
)

// testRemoteDriver wraps an env.LocalDriver rooted at a temp directory while
// presenting itself as a non-local Driver (e.g. DriverSSH) and recording every
// ExecRequest and FileIO.OpenRead call for strict contract assertions.
type testRemoteDriver struct {
	mu          sync.Mutex
	id          string
	kind        env.DriverKind
	pathStyle   env.PathStyle
	defaultCWD  string
	homeDir     string
	cfg         env.Config
	execBaseEnv []string
	backing     *env.LocalDriver
	fileIO      *countingFileIO
	execCalls   []env.ExecRequest
	onExec      func(ctx context.Context, req env.ExecRequest)
}

func newTestRemoteDriver(t *testing.T, id string, rootDir string, homeDir string, cfgEnv map[string]string, execPath string) *testRemoteDriver {
	t.Helper()
	if resolved, err := filepath.EvalSymlinks(rootDir); err == nil {
		rootDir = resolved
	}
	if homeDir != "" {
		if resolved, err := filepath.EvalSymlinks(homeDir); err == nil {
			homeDir = resolved
		}
	}
	roots := []string{rootDir}
	if homeDir != "" {
		roots = append(roots, homeDir)
	}
	cfg := env.Config{
		ID:         id,
		Name:       id,
		Driver:     env.DriverSSH,
		DefaultCWD: rootDir,
		ShellPath:  "/bin/sh",
		Env:        cfgEnv,
	}
	backing := env.NewLocalDriverWithRoots(env.Config{
		ID:         id,
		Driver:     env.DriverLocal,
		DefaultCWD: rootDir,
		ShellPath:  "/bin/sh",
	}, roots)
	baseEnv := []string{"PATH=" + execPath, "HOME=" + homeDir}
	d := &testRemoteDriver{
		id:          id,
		kind:        env.DriverSSH,
		pathStyle:   env.PathStylePOSIX,
		defaultCWD:  rootDir,
		homeDir:     homeDir,
		cfg:         cfg,
		execBaseEnv: baseEnv,
		backing:     backing,
	}
	d.fileIO = &countingFileIO{inner: backing.FileIO()}
	return d
}

func (d *testRemoteDriver) ID() string               { return d.id }
func (d *testRemoteDriver) Kind() env.DriverKind     { return d.kind }
func (d *testRemoteDriver) PathStyle() env.PathStyle { return d.pathStyle }
func (d *testRemoteDriver) SnapshotInfo() env.Info {
	return env.Info{
		ID:         d.id,
		Name:       d.id,
		Driver:     d.kind,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		PathStyle:  d.pathStyle,
		DefaultCWD: d.defaultCWD,
		HomeDir:    d.homeDir,
		Status:     env.StatusOnline,
		Capabilities: env.Capabilities{
			Exec:   true,
			FileIO: true,
			PTY:    true,
			Search: true,
		},
		Config: d.cfg.Redacted(),
	}
}
func (d *testRemoteDriver) Exec(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
	d.mu.Lock()
	copied := req
	copied.EnvOverlay = append([]string(nil), req.EnvOverlay...)
	copied.BaseEnv = append([]string(nil), req.BaseEnv...)
	d.execCalls = append(d.execCalls, copied)
	hook := d.onExec
	d.mu.Unlock()
	if hook != nil {
		hook(ctx, copied)
	}

	// Execute against the backing local driver with a clean remote base env
	// (deliberately excluding Core's os.Environ()) so env leak tests prove both
	// request-level AND runtime-level isolation.
	return d.backing.Exec(ctx, env.ExecRequest{
		Command:        req.Command,
		WorkingDir:     req.WorkingDir,
		EnvOverlay:     req.EnvOverlay,
		ShellPath:      req.ShellPath,
		CommandPrefix:  req.CommandPrefix,
		InheritHostEnv: false,
		BaseEnv:        d.execBaseEnv,
	}, sink)
}
func (d *testRemoteDriver) OpenPTY(ctx context.Context, opts env.PTYOptions) (env.PTYSession, error) {
	return d.backing.OpenPTY(ctx, env.PTYOptions{
		WorkingDir:     opts.WorkingDir,
		ShellPath:      opts.ShellPath,
		EnvOverlay:     opts.EnvOverlay,
		InheritHostEnv: false,
		BaseEnv:        d.execBaseEnv,
		Cols:           opts.Cols,
		Rows:           opts.Rows,
	})
}
func (d *testRemoteDriver) FileIO() env.FileIO                     { return d.fileIO }
func (d *testRemoteDriver) Ping(context.Context) (env.Info, error) { return d.SnapshotInfo(), nil }
func (d *testRemoteDriver) Close() error                           { return d.backing.Close() }
func (d *testRemoteDriver) recordedExecs() []env.ExecRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]env.ExecRequest(nil), d.execCalls...)
}

type countingFileIO struct {
	inner     env.FileIO
	openReads atomic.Int64
}

func (c *countingFileIO) Stat(ctx context.Context, p string) (env.FileInfo, error) {
	return c.inner.Stat(ctx, p)
}
func (c *countingFileIO) Lstat(ctx context.Context, p string) (env.FileInfo, error) {
	return c.inner.Lstat(ctx, p)
}
func (c *countingFileIO) Readlink(ctx context.Context, p string) (string, error) {
	return c.inner.Readlink(ctx, p)
}
func (c *countingFileIO) Realpath(ctx context.Context, p string) (string, error) {
	return c.inner.Realpath(ctx, p)
}
func (c *countingFileIO) ReadDir(ctx context.Context, p string) ([]env.DirEntry, error) {
	return c.inner.ReadDir(ctx, p)
}
func (c *countingFileIO) OpenRead(ctx context.Context, p string) (io.ReadCloser, env.FileInfo, error) {
	c.openReads.Add(1)
	return c.inner.OpenRead(ctx, p)
}
func (c *countingFileIO) WriteAtomic(ctx context.Context, p string, r io.Reader, perm fs.FileMode) error {
	return c.inner.WriteAtomic(ctx, p, r, perm)
}
func (c *countingFileIO) MkdirAll(ctx context.Context, p string, perm fs.FileMode) error {
	return c.inner.MkdirAll(ctx, p, perm)
}
func (c *countingFileIO) Remove(ctx context.Context, p string) error {
	return c.inner.Remove(ctx, p)
}
func (c *countingFileIO) RemoveAll(ctx context.Context, p string) error {
	return c.inner.RemoveAll(ctx, p)
}

func TestRemoteBashStreamingCancellationArtifactAndEnvIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell remote bash integration test")
	}

	t.Setenv("OPENAI_API_KEY", "test-openai-sentinel-never-leak")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-sentinel-never-leak")

	remoteDir := t.TempDir()
	homeDir := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "core-artifacts")
	driver := newTestRemoteDriver(t, "ssh-build", remoteDir, homeDir, map[string]string{
		"REMOTE_CFG_VAR": "from-driver-config",
		"OVERRIDE_VAR":   "config-val",
	}, "/usr/bin:/bin")

	bash, err := NewBash(BashOptions{
		WorkingDir:        remoteDir,
		Environment:       os.Environ(), // Deliberately pass Core host env; remote mode MUST ignore it!
		Env:               driver,
		ShellPath:         "/bin/sh",
		CommandPrefix:     "PREFIX_COUNT=$(( ${PREFIX_COUNT:-0} + 1 ))",
		ArtifactDirectory: artifactDir,
		MaxOutputLines:    5,
		MaxOutputBytes:    200,
	})
	if err != nil {
		t.Fatalf("NewBash remote: %v", err)
	}

	// 1. Env isolation + single CommandPrefix application + safe per-call overlay.
	ctx := WithBashSessionEnvironment(context.Background(), BashSessionEnvironment{
		Executable:     "/Users/core/bin/pi-go",
		SessionID:      "sess-remote-42",
		SessionFile:    "/Users/core/session.jsonl",
		Provider:       "openai",
		Model:          "gpt-5",
		ReasoningLevel: "medium",
	})
	ctx = WithAdditionalBashEnvironment(ctx, map[string]string{
		"PI_SESSION_TOKEN":     "core-secret-token-must-strip",
		"PI_SESSION_ENDPOINT":  "http://127.0.0.1:9999/session",
		"PI_SESSION_AGENT_DIR": "/Users/core/.pi",
		"SAFE_OVERLAY":         "hello-safe",
		"OVERRIDE_VAR":         "overlay-val",
	})

	input, err := NewBashInput(`printf 'OPENAI=%s|ANTHROPIC=%s|TOKEN=%s|EXEC=%s|CFG=%s|OVER=%s|SAFE=%s|SESS=%s|PREFIX=%s\n' "$OPENAI_API_KEY" "$ANTHROPIC_API_KEY" "$PI_SESSION_TOKEN" "$PI_EXECUTABLE" "$REMOTE_CFG_VAR" "$OVERRIDE_VAR" "$SAFE_OVERLAY" "$PI_SESSION_ID" "$PREFIX_COUNT"`, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := bash.Execute(ctx, input)
	if err != nil {
		t.Fatalf("Execute remote bash: %v (text=%q)", err, res.Text())
	}
	wantLine := "OPENAI=|ANTHROPIC=|TOKEN=|EXEC=|CFG=from-driver-config|OVER=overlay-val|SAFE=hello-safe|SESS=sess-remote-42|PREFIX=1\n"
	if res.Text() != wantLine {
		t.Fatalf("remote bash output =\n%q\nwant:\n%q", res.Text(), wantLine)
	}

	calls := driver.recordedExecs()
	if len(calls) != 1 {
		t.Fatalf("exec call count = %d, want 1", len(calls))
	}
	if calls[0].InheritHostEnv {
		t.Fatal("remote ExecRequest had InheritHostEnv=true")
	}
	if len(calls[0].BaseEnv) != 0 {
		t.Fatalf("remote ExecRequest had non-empty BaseEnv: %v", calls[0].BaseEnv)
	}
	for _, entry := range calls[0].EnvOverlay {
		k, _, _ := strings.Cut(entry, "=")
		switch k {
		case "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "PI_SESSION_TOKEN", "PI_SESSION_ENDPOINT", "PI_SESSION_AGENT_DIR", "PI_EXECUTABLE", "PI_SESSION_FILE":
			t.Fatalf("forbidden Core variable %q leaked into remote EnvOverlay: %v", k, calls[0].EnvOverlay)
		}
	}

	// 2. Standalone bash must NOT apply model-only CommandPrefix.
	standaloneRes, err := bash.ExecuteStandalone(context.Background(), `printf 'PREFIX=%s\n' "$PREFIX_COUNT"`, nil)
	if err != nil {
		t.Fatalf("ExecuteStandalone remote: %v", err)
	}
	if standaloneRes.Output != "PREFIX=\n" {
		t.Fatalf("standalone applied CommandPrefix: %q", standaloneRes.Output)
	}

	// 3. Non-zero exit code -> FailureExitStatus.
	failInput, _ := NewBashInput("echo oops; exit 7", nil)
	failRes, failErr := bash.Execute(context.Background(), failInput)
	var bf *BashFailure
	if !errors.As(failErr, &bf) || bf.Kind() != FailureExitStatus {
		t.Fatalf("non-zero exit = (%#v, %v), want FailureExitStatus", failRes, failErr)
	}
	if code, ok := failRes.ExitCode(); !ok || code != 7 {
		t.Fatalf("exit code = (%d, %v), want (7, true)", code, ok)
	}

	// 4. Timeout -> FailureTimeout (ErrCommandTimedOut propagation).
	timeoutDur := 150 * time.Millisecond
	timeoutInput, _ := NewBashInput("sleep 5", &timeoutDur)
	_, timeoutErr := bash.Execute(context.Background(), timeoutInput)
	if !errors.As(timeoutErr, &bf) || bf.Kind() != FailureTimeout || !errors.Is(timeoutErr, ErrCommandTimedOut) {
		t.Fatalf("timeout error = %v, want FailureTimeout wrapping ErrCommandTimedOut", timeoutErr)
	}

	// 5. Caller cancellation -> FailureCancelled.
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	sleepInput, _ := NewBashInput("sleep 5", nil)
	_, cancelErr := bash.Execute(cancelCtx, sleepInput)
	if !errors.As(cancelErr, &bf) || bf.Kind() != FailureCancelled {
		t.Fatalf("cancel error = %v, want FailureCancelled", cancelErr)
	}

	// 6. Overflow output -> Core centralized spill artifact (zero write to remote!).
	overflowInput, _ := NewBashInput(`i=1; while [ "$i" -le 12 ]; do printf 'line-%02d\n' "$i"; i=$((i+1)); done`, nil)
	overflowRes, err := bash.Execute(context.Background(), overflowInput)
	if err != nil {
		t.Fatalf("overflow bash: %v", err)
	}
	fullPath, hasArtifact := overflowRes.FullOutputPath()
	if !hasArtifact {
		t.Fatalf("expected FullOutputPath for overflow output, got text=%q", overflowRes.Text())
	}
	if filepath.Dir(fullPath) != filepath.Clean(artifactDir) {
		t.Fatalf("artifact path %q is not inside Core artifactDir %q", fullPath, artifactDir)
	}
	if !strings.Contains(overflowRes.Text(), "Core artifact "+filepath.Base(fullPath)) || !strings.Contains(overflowRes.Text(), "pi-go control tool") {
		t.Fatalf("remote truncation footer must distinguish Core artifact reference, got:\n%s", overflowRes.Text())
	}
	// Verify remote working dir has ZERO spill files written to it.
	remoteEntries, err := os.ReadDir(remoteDir)
	if err != nil || len(remoteEntries) != 0 {
		t.Fatalf("remote workingDir should remain empty (zero double-write), got %v, err=%v", remoteEntries, err)
	}
	// Verify Core artifact is readable via ReadCoreArtifact using basename ref.
	page1, err := ReadCoreArtifact(artifactDir, filepath.Base(fullPath), 1, 5)
	if err != nil {
		t.Fatalf("ReadCoreArtifact page 1: %v", err)
	}
	if page1.TotalLines != 12 || !page1.HasMore || page1.NextOffset != 6 || page1.Content != "line-01\nline-02\nline-03\nline-04\nline-05" {
		t.Fatalf("page1 = %+v", page1)
	}
	page3, err := ReadCoreArtifact(artifactDir, fullPath, 11, 5)
	if err != nil {
		t.Fatalf("ReadCoreArtifact page 3: %v", err)
	}
	if page3.HasMore || page3.NextOffset != 0 || page3.Content != "line-11\nline-12" {
		t.Fatalf("page3 = %+v", page3)
	}
}

func TestReadCoreArtifactPaginationAndSecurity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// File without trailing newline.
	bashFile := filepath.Join(dir, "pi-bash-sample.log")
	if err := os.WriteFile(bashFile, []byte("first\nsecond\nthird"), 0o600); err != nil {
		t.Fatal(err)
	}
	p1, err := ReadCoreArtifact(dir, "pi-bash-sample.log", 1, 1)
	if err != nil {
		t.Fatalf("p1: %v", err)
	}
	if p1.Content != "first" || p1.TotalLines != 3 || !p1.HasMore || p1.NextOffset != 2 {
		t.Fatalf("p1 = %+v", p1)
	}
	p3, err := ReadCoreArtifact(dir, "pi-bash-sample.log", 3, 5)
	if err != nil {
		t.Fatalf("p3: %v", err)
	}
	if p3.Content != "third" || p3.TotalLines != 3 || p3.HasMore || p3.NextOffset != 0 {
		t.Fatalf("p3 = %+v", p3)
	}
	if _, err := ReadCoreArtifact(dir, "pi-bash-sample.log", 4, 5); !errors.Is(err, ErrFilesystemPath) {
		t.Fatalf("beyond EOF error = %v, want ErrFilesystemPath", err)
	}

	// Terminal log in Core temp dir read with empty artifactDir.
	termDir, err := os.MkdirTemp("", "pi-terminal-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(termDir) })
	termLog := filepath.Join(termDir, "term_0123456789abcdef.log")
	if err := os.WriteFile(termLog, []byte("t1\r\nt2\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tp, err := ReadCoreArtifact("", termLog, 1, 10)
	if err != nil {
		t.Fatalf("terminal artifact read: %v", err)
	}
	if tp.Content != "t1\nt2" || tp.TotalLines != 2 || tp.HasMore {
		t.Fatalf("tp = %+v", tp)
	}

	// Byte-limit truncation.
	bigFile := filepath.Join(dir, "pi-bash-big.log")
	line := strings.Repeat("x", 1024) + "\n"
	if err := os.WriteFile(bigFile, []byte(strings.Repeat(line, 80)), 0o600); err != nil {
		t.Fatal(err)
	}
	bigPage, err := ReadCoreArtifact(dir, "pi-bash-big.log", 1, 100)
	if err != nil {
		t.Fatalf("bigPage: %v", err)
	}
	if !bigPage.Truncated || !bigPage.HasMore || bigPage.NextOffset <= 1 || len(bigPage.Content) > DefaultFilesystemMaxBytes {
		t.Fatalf("bigPage = %+v (len=%d)", bigPage, len(bigPage.Content))
	}

	// Security rejections.
	outside := filepath.Join(t.TempDir(), "pi-bash-outside.log")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretTxt := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secretTxt, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		dir  string
		ref  string
	}{
		{"empty ref", dir, ""},
		{"traversal", dir, "../pi-bash-outside.log"},
		{"outside abs", dir, outside},
		{"non-artifact filename", dir, "secret.txt"},
		{"relative without dir", "", "pi-bash-sample.log"},
	} {
		if _, err := ReadCoreArtifact(tc.dir, tc.ref, 1, 10); !errors.Is(err, ErrArtifactSecurity) {
			t.Errorf("%s: err = %v, want ErrArtifactSecurity", tc.name, err)
		}
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "pi-bash-link.log")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadCoreArtifact(dir, "pi-bash-link.log", 1, 10); !errors.Is(err, ErrArtifactSecurity) {
			t.Fatalf("symlink artifact err = %v, want ErrArtifactSecurity", err)
		}
	}
}

func TestRemoteFilesystemReadWriteEditLs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX remote filesystem integration test")
	}

	remoteDir := t.TempDir()
	homeDir := t.TempDir()
	driver := newTestRemoteDriver(t, "ssh-fs", remoteDir, homeDir, nil, "/usr/bin:/bin")

	suite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: remoteDir,
		Env:        driver,
		MaxLines:   5,
		MaxBytes:   2048,
	})
	if err != nil {
		t.Fatalf("NewFilesystemSuite remote: %v", err)
	}
	ctx := context.Background()

	// 1. Write (nested dirs + UTF-16 length + @ prefix).
	wRes, err := suite.Write(ctx, WriteInput{Path: "@nested/dir/hello.txt", Content: "\ufeffline1\r\nconsole.log(‘hi’);\r\nline3\r\nline4\r\nline5\r\nline6\r\n"})
	if err != nil {
		t.Fatalf("remote Write: %v", err)
	}
	if !strings.Contains(wRes.Text, "Successfully wrote") {
		t.Fatalf("write text = %q", wRes.Text)
	}

	// 2. Read with offset & limit + truncation.
	rRes, err := suite.Read(ctx, ReadInput{Path: "nested/dir/hello.txt"})
	if err != nil {
		t.Fatalf("remote Read: %v", err)
	}
	if !strings.Contains(rRes.Text, "Showing lines 1-5 of 7") || !strings.Contains(rRes.Text, "Use offset=6") {
		t.Fatalf("remote Read truncation = %q", rRes.Text)
	}
	off := 2
	lim := 2
	rSlice, err := suite.Read(ctx, ReadInput{Path: "nested/dir/hello.txt", Offset: &off, Limit: &lim})
	if err != nil {
		t.Fatalf("remote Read slice: %v", err)
	}
	if !strings.Contains(rSlice.Text, "console.log(‘hi’);") || !strings.Contains(rSlice.Text, "more lines in file. Use offset=4") {
		t.Fatalf("remote Read slice = %q", rSlice.Text)
	}

	// 3. Tilde expansion uses remote driver's HomeDir, NOT Core's $HOME.
	if err := os.WriteFile(filepath.Join(homeDir, "remote-home.txt"), []byte("from remote home\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	homeRead, err := suite.Read(ctx, ReadInput{Path: "~/remote-home.txt"})
	if err != nil || homeRead.Text != "from remote home\n" {
		t.Fatalf("remote tilde Read = (%q, %v)", homeRead.Text, err)
	}

	// 4. Non-regular file (directory) rejection.
	if _, err := suite.Read(ctx, ReadInput{Path: "nested/dir"}); !errors.Is(err, ErrUnsupportedFilesystemFeature) {
		t.Fatalf("remote Read dir err = %v, want ErrUnsupportedFilesystemFeature", err)
	}

	// 5. Image read + auto-resize over remote FileIO.
	imgPath := filepath.Join(remoteDir, "wide.png")
	img := image.NewNRGBA(image.Rect(0, 0, 2200, 1100))
	for y := 0; y < 1100; y += 10 {
		for x := 0; x < 2200; x += 10 {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 120, B: 200, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	imgRes, err := suite.Read(ctx, ReadInput{Path: "wide.png"})
	if err != nil {
		t.Fatalf("remote Read image: %v", err)
	}
	if len(imgRes.Content) != 2 || !strings.Contains(imgRes.Text, "original 2200x1100, displayed at 2000x1000") {
		t.Fatalf("remote Read image result = (%q, content len=%d)", imgRes.Text, len(imgRes.Content))
	}

	// 6. Edit (fuzzy smart quotes + CRLF + BOM preservation + diff/patch).
	eRes, err := suite.Edit(ctx, EditInput{
		Path: "nested/dir/hello.txt",
		Edits: []Edit{
			{OldText: "console.log('hi');", NewText: "console.log('updated');"},
			{OldText: "line5", NewText: "LINE5"},
		},
	})
	if err != nil {
		t.Fatalf("remote Edit: %v", err)
	}
	if !strings.Contains(eRes.Text, "Successfully replaced 2 block(s)") {
		t.Fatalf("edit text = %q", eRes.Text)
	}
	if diff, _ := eRes.Details["diff"].(string); !strings.Contains(diff, "updated") {
		t.Fatalf("edit diff missing change: %v", eRes.Details)
	}
	if patch, _ := eRes.Details["patch"].(string); !strings.Contains(patch, "--- nested/dir/hello.txt") {
		t.Fatalf("edit patch missing header: %v", eRes.Details)
	}
	editedBytes, err := os.ReadFile(filepath.Join(remoteDir, "nested/dir/hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(editedBytes), "\ufeffline1\r\nconsole.log('updated');\r\n") || !strings.Contains(string(editedBytes), "LINE5\r\n") {
		t.Fatalf("edited content lost BOM/CRLF or edits: %q", editedBytes)
	}

	// 7. Write through symlink updates target & preserves permissions.
	target := filepath.Join(remoteDir, "target.txt")
	if err := os.WriteFile(target, []byte("old"), 0o640); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(remoteDir, "alias.txt")
	if err := os.Symlink("target.txt", alias); err != nil {
		t.Fatal(err)
	}
	if _, err := suite.Write(ctx, WriteInput{Path: "alias.txt", Content: "via-symlink"}); err != nil {
		t.Fatalf("remote Write through symlink: %v", err)
	}
	if linfo, err := os.Lstat(alias); err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("remote Write replaced symlink itself: %v, %v", linfo, err)
	}
	if got, _ := os.ReadFile(target); string(got) != "via-symlink" {
		t.Fatalf("symlink target content = %q", got)
	}
	if tinfo, _ := os.Stat(target); tinfo.Mode().Perm() != 0o640 {
		t.Fatalf("symlink target perm = %o, want 0640", tinfo.Mode().Perm())
	}

	// 8. Ls (sorting, dotfiles, dir suffix, symlink to dir, broken symlink skipped, limit).
	if err := os.WriteFile(filepath.Join(remoteDir, ".dotfile"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nested", filepath.Join(remoteDir, "dir-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("does-not-exist", filepath.Join(remoteDir, "broken-link")); err != nil {
		t.Fatal(err)
	}
	lsRes, err := suite.Ls(ctx, LsInput{})
	if err != nil {
		t.Fatalf("remote Ls: %v", err)
	}
	lsLines := strings.Split(lsRes.Text, "\n")
	if strings.Contains(lsRes.Text, "broken-link") {
		t.Fatalf("broken symlink should be skipped in Ls: %q", lsRes.Text)
	}
	wantContains := []string{".dotfile", "dir-link/", "nested/", "target.txt", "wide.png"}
	for _, want := range wantContains {
		found := false
		for _, got := range lsLines {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("remote Ls missing %q in %v", want, lsLines)
		}
	}
	lsLim := 2
	lsLimited, err := suite.Ls(ctx, LsInput{Limit: &lsLim})
	if err != nil || !strings.Contains(lsLimited.Text, "2 entries limit reached") {
		t.Fatalf("remote Ls limit = (%q, %v)", lsLimited.Text, err)
	}
}

func TestRemoteMutationQueueIsolationAndSerialization(t *testing.T) {
	t.Parallel()

	// 1. Same path on DIFFERENT environments MUST NOT block each other.
	enteredA := make(chan struct{})
	enteredB := make(chan struct{})
	release := make(chan struct{})

	makeBarrierDriver := func(id string, entered chan struct{}) *fakeMemDriver {
		d := newFakeMemDriver(id, env.PathStylePOSIX, "/workspace", "/home/dev")
		d.putFile("/workspace/shared.txt", "initial\n", 0o644)
		d.onWrite = func(p string) {
			close(entered)
			<-release
		}
		return d
	}

	drvA := makeBarrierDriver("env-one", enteredA)
	drvB := makeBarrierDriver("env-two", enteredB)
	suiteA, err := NewFilesystemSuite(FilesystemOptions{WorkingDir: "/workspace", Env: drvA})
	if err != nil {
		t.Fatal(err)
	}
	suiteB, err := NewFilesystemSuite(FilesystemOptions{WorkingDir: "/workspace", Env: drvB})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)
	go func() {
		defer wg.Done()
		_, e := suiteA.Write(context.Background(), WriteInput{Path: "shared.txt", Content: "from-A"})
		errCh <- e
	}()
	go func() {
		defer wg.Done()
		_, e := suiteB.Write(context.Background(), WriteInput{Path: "shared.txt", Content: "from-B"})
		errCh <- e
	}()

	// Both goroutines MUST enter WriteAtomic simultaneously before release is closed.
	select {
	case <-enteredA:
	case <-time.After(2 * time.Second):
		t.Fatal("env-one write did not start")
	}
	select {
	case <-enteredB:
	case <-time.After(2 * time.Second):
		t.Fatal("env-two write blocked on env-one's mutationQueue lock for the same path!")
	}
	close(release)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		if e != nil {
			t.Fatalf("parallel cross-env write failed: %v", e)
		}
	}

	// 2. Concurrent edits on the SAME (envId, path) MUST serialize so both survive.
	drvSame := newFakeMemDriver("env-same", env.PathStylePOSIX, "/workspace", "/home/dev")
	drvSame.putFile("/workspace/concurrent.txt", "alpha\nbeta\ngamma\n", 0o644)
	drvSame.readDelay = 15 * time.Millisecond
	suiteSame, err := NewFilesystemSuite(FilesystemOptions{WorkingDir: "/workspace", Env: drvSame})
	if err != nil {
		t.Fatal(err)
	}

	var editWG sync.WaitGroup
	editWG.Add(2)
	editErrs := make(chan error, 2)
	go func() {
		defer editWG.Done()
		_, e := suiteSame.Edit(context.Background(), EditInput{
			Path:  "concurrent.txt",
			Edits: []Edit{{OldText: "alpha", NewText: "ALPHA"}},
		})
		editErrs <- e
	}()
	go func() {
		defer editWG.Done()
		_, e := suiteSame.Edit(context.Background(), EditInput{
			Path:  "concurrent.txt",
			Edits: []Edit{{OldText: "gamma", NewText: "GAMMA"}},
		})
		editErrs <- e
	}()
	editWG.Wait()
	close(editErrs)
	for e := range editErrs {
		if e != nil {
			t.Fatalf("concurrent same-env edit error: %v", e)
		}
	}
	finalContent := drvSame.getFile("/workspace/concurrent.txt")
	if finalContent != "ALPHA\nbeta\nGAMMA\n" {
		t.Fatalf("serialized concurrent edits lost an update: got %q", finalContent)
	}
}

func TestRemoteFilesystemGrepAndFindRGAndPOSIXFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX remote grep/find integration test")
	}

	type searchMode struct {
		name     string
		execPath string
		hasRG    bool
	}
	modes := []searchMode{
		{name: "posix-fallback", execPath: "/usr/bin:/bin", hasRG: false},
	}
	if rgPath, err := exec.LookPath("rg"); err == nil {
		rgDir := filepath.Dir(rgPath)
		if rgDir != "/usr/bin" && rgDir != "/bin" {
			modes = append(modes, searchMode{name: "rg", execPath: rgDir + ":/usr/bin:/bin", hasRG: true})
		} else {
			// rg lives in /usr/bin or /bin; create a clean bin dir with only grep & find for posix-fallback.
			noRGDir := t.TempDir()
			for _, bin := range []string{"sh", "find", "grep", "printf"} {
				if p, err := exec.LookPath(bin); err == nil {
					_ = os.Symlink(p, filepath.Join(noRGDir, bin))
				}
			}
			modes[0].execPath = noRGDir
			modes = append(modes, searchMode{name: "rg", execPath: rgDir + ":/usr/bin:/bin", hasRG: true})
		}
	}

	for _, mode := range modes {
		mode := mode
		t.Run(mode.name, func(t *testing.T) {
			remoteDir := t.TempDir()
			homeDir := t.TempDir()
			driver := newTestRemoteDriver(t, "ssh-search-"+mode.name, remoteDir, homeDir, nil, mode.execPath)

			writeFixture := func(rel, content string) {
				full := filepath.Join(remoteDir, rel)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeFixture("a.go", "package a\n// Needle alpha\nvar afterA = 1\n")
			writeFixture("sub/b.go", "package sub\n// beforeB\n// needle beta\n// afterB\n")
			writeFixture("sub/c.md", "# Needle doc\n")
			writeFixture(".hidden/secret.txt", "Needle hidden\n")
			writeFixture("long.txt", strings.Repeat("a", 520)+" NEEDLE_LONG\n")
			writeFixture(".gitignore", "ignored.txt\n")
			writeFixture("ignored.txt", "Needle ignored\n")
			writeFixture(".git/config", "Needle inside git\n")

			suite, err := NewFilesystemSuite(FilesystemOptions{
				WorkingDir: remoteDir,
				Env:        driver,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			driver.fileIO.openReads.Store(0)

			// 1. Find with glob & brace glob & limit.
			findGo, err := suite.Find(ctx, FindInput{Pattern: "**/*.go"})
			if err != nil {
				t.Fatalf("Find **/*.go: %v", err)
			}
			if findGo.Text != "a.go\nsub/b.go" {
				t.Fatalf("Find **/*.go = %q, want %q", findGo.Text, "a.go\nsub/b.go")
			}
			findBrace, err := suite.Find(ctx, FindInput{Pattern: "*.{go,md}"})
			if err != nil {
				t.Fatalf("Find brace: %v", err)
			}
			if findBrace.Text != "a.go\nsub/b.go\nsub/c.md" {
				t.Fatalf("Find brace = %q", findBrace.Text)
			}
			findLim := 1
			findLimited, err := suite.Find(ctx, FindInput{Pattern: "**/*.go", Limit: &findLim})
			if err != nil || !strings.Contains(findLimited.Text, "1 results limit reached") {
				t.Fatalf("Find limit = (%q, %v)", findLimited.Text, err)
			}
			if mode.hasRG {
				findTxt, err := suite.Find(ctx, FindInput{Pattern: "**/*.txt"})
				if err != nil {
					t.Fatalf("Find **/*.txt: %v", err)
				}
				if strings.Contains(findTxt.Text, "ignored.txt") || !strings.Contains(findTxt.Text, ".hidden/secret.txt") {
					t.Fatalf("Find rg gitignore/hidden = %q", findTxt.Text)
				}
			}

			// 2. Grep with ignoreCase, context, glob, and match limit.
			ignoreCase := true
			ctxLines := 1
			grepGlob := "*.go"
			grepLim := 2
			grepRes, err := suite.Grep(ctx, GrepInput{
				Pattern:    "needle",
				Glob:       &grepGlob,
				IgnoreCase: &ignoreCase,
				Context:    &ctxLines,
				Limit:      &grepLim,
			})
			if err != nil {
				t.Fatalf("Grep: %v", err)
			}
			if !strings.Contains(grepRes.Text, "a.go:2: // Needle alpha") ||
				!strings.Contains(grepRes.Text, "a.go-3- var afterA = 1") ||
				!strings.Contains(grepRes.Text, "sub/b.go-2- // beforeB") ||
				!strings.Contains(grepRes.Text, "sub/b.go:3: // needle beta") ||
				!strings.Contains(grepRes.Text, "sub/b.go-4- // afterB") ||
				strings.Contains(grepRes.Text, "c.md") ||
				strings.Contains(grepRes.Text, ".git/") ||
				!strings.Contains(grepRes.Text, "2 matches limit reached") {
				t.Fatalf("Grep output =\n%s", grepRes.Text)
			}

			// 3. Single-file Grep + literal match.
			literal := true
			singlePath := "sub/b.go"
			singleRes, err := suite.Grep(ctx, GrepInput{
				Pattern: "needle beta",
				Path:    &singlePath,
				Literal: &literal,
			})
			if err != nil {
				t.Fatalf("single-file Grep: %v", err)
			}
			if singleRes.Text != "b.go:3: // needle beta" {
				t.Fatalf("single-file Grep = %q", singleRes.Text)
			}

			// 4. Long line truncation (500 chars).
			longRes, err := suite.Grep(ctx, GrepInput{Pattern: "NEEDLE_LONG"})
			if err != nil {
				t.Fatalf("long line Grep: %v", err)
			}
			if !strings.Contains(longRes.Text, "... [truncated]") || longRes.Details["linesTruncated"] != true {
				t.Fatalf("long line Grep = (%q, %v)", longRes.Text, longRes.Details)
			}

			// 5. No matches.
			noneRes, err := suite.Grep(ctx, GrepInput{Pattern: "DEFINITELY_NOT_PRESENT_XYZ"})
			if err != nil || noneRes.Text != "No matches found" {
				t.Fatalf("no matches Grep = (%q, %v)", noneRes.Text, err)
			}

			// 6. Verify ZERO FileIO.OpenRead calls happened during Grep & Find!
			if reads := driver.fileIO.openReads.Load(); reads != 0 {
				t.Fatalf("remote Grep/Find performed %d FileIO.OpenRead calls; must execute target-side via Exec", reads)
			}
		})
	}
}

func TestRemoteCrossOSLexicalPaths(t *testing.T) {
	t.Parallel()

	// POSIX remote paths tested purely lexically (independent of Core host FS).
	posixDrv := newFakeMemDriver("linux-ssh", env.PathStylePOSIX, "/workspace/app", "/home/alice")
	posixDrv.putFile("/workspace/app/pkg/main.go", "package pkg\n", 0o644)
	posixDrv.putFile("/home/alice/cfg.json", `{"ok":true}`+"\n", 0o644)

	posixSuite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: "/workspace/app//sub/..",
		Env:        posixDrv,
	})
	if err != nil {
		t.Fatalf("NewFilesystemSuite POSIX: %v", err)
	}
	if posixSuite.WorkingDir() != "/workspace/app" {
		t.Fatalf("POSIX WorkingDir = %q, want /workspace/app", posixSuite.WorkingDir())
	}
	if res, err := posixSuite.Read(context.Background(), ReadInput{Path: "src/../pkg/main.go"}); err != nil || res.Text != "package pkg\n" {
		t.Fatalf("POSIX relative Read = (%q, %v)", res.Text, err)
	}
	if res, err := posixSuite.Read(context.Background(), ReadInput{Path: "~/cfg.json"}); err != nil || res.Text != "{\"ok\":true}\n" {
		t.Fatalf("POSIX tilde Read = (%q, %v)", res.Text, err)
	}

	// Windows remote paths tested purely lexically from macOS/Linux/Windows!
	winDrv := newFakeMemDriver("win-worker", env.PathStyleWindows, `C:\Users\dev\repo`, `C:\Users\dev`)
	winDrv.cfg.Env = map[string]string{"Path": `C:\Windows\System32`}
	winDrv.putFile(`C:\Users\dev\repo\cmd\main.go`, "package main\n", 0o644)
	winDrv.putFile(`C:\Users\dev\settings.json`, "{}\n", 0o644)

	winSuite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: `C:\Users\dev\repo\sub\..`,
		Env:        winDrv,
	})
	if err != nil {
		t.Fatalf("NewFilesystemSuite Windows: %v", err)
	}
	if winSuite.WorkingDir() != `C:\Users\dev\repo` {
		t.Fatalf("Windows WorkingDir = %q, want C:\\Users\\dev\\repo", winSuite.WorkingDir())
	}
	if res, err := winSuite.Read(context.Background(), ReadInput{Path: `sub\..\cmd\main.go`}); err != nil || res.Text != "package main\n" {
		t.Fatalf("Windows relative Read = (%q, %v)", res.Text, err)
	}
	if res, err := winSuite.Read(context.Background(), ReadInput{Path: `~\settings.json`}); err != nil || res.Text != "{}\n" {
		t.Fatalf("Windows tilde Read = (%q, %v)", res.Text, err)
	}

	// Windows Bash WorkingDir & case-insensitive overlay merging.
	var capturedReq env.ExecRequest
	winDrv.onExec = func(_ context.Context, req env.ExecRequest) (env.ExitStatus, error) {
		capturedReq = req
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}
	winBash, err := NewBash(BashOptions{
		WorkingDir: `C:\Users\dev\repo\sub\..`,
		Env:        winDrv,
	})
	if err != nil {
		t.Fatalf("NewBash Windows remote: %v", err)
	}
	if winBash.WorkingDir() != `C:\Users\dev\repo` {
		t.Fatalf("Windows Bash WorkingDir = %q", winBash.WorkingDir())
	}
	winCtx := WithBashExecutionContext(context.Background(), BashExecutionContext{
		WorkingDir:  `nested\dir`,
		Environment: map[string]string{"PATH": `C:\Custom`},
	})
	in, _ := NewBashInput("echo hi", nil)
	if _, err := winBash.Execute(winCtx, in); err != nil {
		t.Fatalf("Windows Bash Execute: %v", err)
	}
	if capturedReq.WorkingDir != `C:\Users\dev\repo\nested\dir` {
		t.Fatalf("Windows Exec WorkingDir = %q", capturedReq.WorkingDir)
	}
	if len(capturedReq.EnvOverlay) != 1 || capturedReq.EnvOverlay[0] != `PATH=C:\Custom` {
		t.Fatalf("Windows case-folded EnvOverlay = %v, want [PATH=C:\\Custom]", capturedReq.EnvOverlay)
	}
}

func TestRemoteTerminalToolHintAndDetails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX remote terminal tool test")
	}

	remoteDir := t.TempDir()
	driver := newTestRemoteDriver(t, "docker-dev", remoteDir, t.TempDir(), map[string]string{
		"PATH": "/usr/bin:/bin",
		"PS1":  "",
		"PS2":  "",
	}, "/usr/bin:/bin")

	svc := terminal.New(terminal.Options{
		Resolve: func() (terminal.Defaults, error) {
			return terminal.Defaults{
				CWD:   remoteDir,
				Shell: "/bin/sh",
				Env:   driver,
			}, nil
		},
	})
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })

	tt := terminalTool{service: svc}
	openRes, err := tt.ExecuteJSON(context.Background(), []byte(`{"action":"open","wait_ms":0}`))
	if err != nil {
		t.Fatalf("terminal tool open: %v", err)
	}
	if openRes.Details["environmentId"] != "docker-dev" {
		t.Fatalf("terminal tool open details = %v, want environmentId=docker-dev", openRes.Details)
	}
	id, _ := openRes.Details["terminalId"].(string)

	listRes, err := tt.ExecuteJSON(context.Background(), []byte(`{"action":"list"}`))
	if err != nil || !strings.Contains(listRes.Text, "env:docker-dev") {
		t.Fatalf("terminal tool list = (%q, %v)", listRes.Text, err)
	}

	// Trigger truncated output and verify Core artifact hint in tool text.
	runArgs, _ := json.Marshal(map[string]any{
		"action":    "run",
		"id":        id,
		"command":   "i=0; while [ $i -lt 200 ]; do printf '0123456789\\n'; i=$((i+1)); done",
		"wait_ms":   500,
		"max_bytes": 64,
		"max_lines": 5,
	})
	runRes, err := tt.ExecuteJSON(context.Background(), runArgs)
	if err != nil {
		t.Fatalf("terminal tool run: %v", err)
	}
	if runRes.Details["truncated"] != true {
		// Read tail if output arrived asynchronously after run's short idle wait.
		tailArgs, _ := json.Marshal(map[string]any{
			"action":    "read",
			"id":        id,
			"mode":      "tail",
			"wait_ms":   500,
			"max_bytes": 64,
			"max_lines": 5,
		})
		runRes, err = tt.ExecuteJSON(context.Background(), tailArgs)
		if err != nil {
			t.Fatalf("terminal tool tail: %v", err)
		}
	}
	if !strings.Contains(runRes.Text, "Core artifact") || !strings.Contains(runRes.Text, "pi-go control tool") {
		t.Fatalf("remote terminal truncated output missing Core artifact hint:\n%s", runRes.Text)
	}
}

// --- Pure in-memory fake env.Driver for cross-OS lexical and concurrency tests ---

type fakeMemFile struct {
	data []byte
	perm fs.FileMode
}

type fakeMemDriver struct {
	mu         sync.Mutex
	id         string
	style      env.PathStyle
	defaultCWD string
	homeDir    string
	cfg        env.Config
	files      map[string]*fakeMemFile
	dirs       map[string]bool
	readDelay  time.Duration
	onWrite    func(path string)
	onExec     func(ctx context.Context, req env.ExecRequest) (env.ExitStatus, error)
	onExecSink func(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error)
}

func newFakeMemDriver(id string, style env.PathStyle, defaultCWD, homeDir string) *fakeMemDriver {
	d := &fakeMemDriver{
		id:         id,
		style:      style,
		defaultCWD: env.CleanPath(style, defaultCWD),
		homeDir:    env.CleanPath(style, homeDir),
		cfg:        env.Config{ID: id, Driver: env.DriverWorker, DefaultCWD: defaultCWD},
		files:      make(map[string]*fakeMemFile),
		dirs:       make(map[string]bool),
	}
	d.ensureDirLocked(d.defaultCWD)
	if d.homeDir != "" {
		d.ensureDirLocked(d.homeDir)
	}
	return d
}

func (d *fakeMemDriver) key(p string) string {
	return env.PathKey(d.style, p)
}

func (d *fakeMemDriver) ensureDirLocked(p string) {
	cur := env.CleanPath(d.style, p)
	for cur != "" && cur != "." {
		d.dirs[d.key(cur)] = true
		parent := env.DirPath(d.style, cur)
		if parent == cur {
			break
		}
		cur = parent
	}
}

func (d *fakeMemDriver) putFile(p, content string, perm fs.FileMode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	clean := env.CleanPath(d.style, p)
	d.ensureDirLocked(env.DirPath(d.style, clean))
	d.files[d.key(clean)] = &fakeMemFile{data: []byte(content), perm: perm}
}

func (d *fakeMemDriver) getFile(p string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.files[d.key(p)]; f != nil {
		return string(f.data)
	}
	return ""
}

func (d *fakeMemDriver) ID() string               { return d.id }
func (d *fakeMemDriver) Kind() env.DriverKind     { return env.DriverWorker }
func (d *fakeMemDriver) PathStyle() env.PathStyle { return d.style }
func (d *fakeMemDriver) SnapshotInfo() env.Info {
	return env.Info{
		ID:         d.id,
		Driver:     env.DriverWorker,
		PathStyle:  d.style,
		DefaultCWD: d.defaultCWD,
		HomeDir:    d.homeDir,
		Status:     env.StatusOnline,
		Config:     d.cfg.Redacted(),
	}
}
func (d *fakeMemDriver) Exec(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
	if d.onExecSink != nil {
		return d.onExecSink(ctx, req, sink)
	}
	if d.onExec != nil {
		return d.onExec(ctx, req)
	}
	return env.ExitStatus{}, env.ErrUnsupported
}
func (d *fakeMemDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, env.ErrUnsupported
}
func (d *fakeMemDriver) FileIO() env.FileIO                     { return d }
func (d *fakeMemDriver) Ping(context.Context) (env.Info, error) { return d.SnapshotInfo(), nil }
func (d *fakeMemDriver) Close() error                           { return nil }

func (d *fakeMemDriver) Stat(_ context.Context, p string) (env.FileInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	k := d.key(p)
	if f := d.files[k]; f != nil {
		return env.FileInfo{
			Name:      env.BasePath(d.style, p),
			Path:      env.CleanPath(d.style, p),
			Size:      int64(len(f.data)),
			Mode:      f.perm,
			IsRegular: true,
		}, nil
	}
	if d.dirs[k] {
		return env.FileInfo{
			Name:  env.BasePath(d.style, p),
			Path:  env.CleanPath(d.style, p),
			Mode:  fs.ModeDir | 0o755,
			IsDir: true,
		}, nil
	}
	return env.FileInfo{}, fmt.Errorf("%w: %s", fs.ErrNotExist, p)
}
func (d *fakeMemDriver) Lstat(ctx context.Context, p string) (env.FileInfo, error) {
	return d.Stat(ctx, p)
}
func (d *fakeMemDriver) Readlink(_ context.Context, p string) (string, error) {
	return "", fmt.Errorf("%w: %s", env.ErrUnsupported, p)
}
func (d *fakeMemDriver) Realpath(ctx context.Context, p string) (string, error) {
	if _, err := d.Stat(ctx, p); err != nil {
		return "", err
	}
	return env.CleanPath(d.style, p), nil
}
func (d *fakeMemDriver) ReadDir(_ context.Context, p string) ([]env.DirEntry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	clean := env.CleanPath(d.style, p)
	if !d.dirs[d.key(clean)] {
		return nil, fs.ErrNotExist
	}
	seen := make(map[string]env.DirEntry)
	for k, f := range d.files {
		if d.key(env.DirPath(d.style, k)) == d.key(clean) {
			name := env.BasePath(d.style, k)
			seen[name] = env.DirEntry{Name: name, Path: env.JoinPath(d.style, clean, name), Size: int64(len(f.data)), Mode: f.perm, IsRegular: true}
		}
	}
	out := make([]env.DirEntry, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func (d *fakeMemDriver) OpenRead(_ context.Context, p string) (io.ReadCloser, env.FileInfo, error) {
	if d.readDelay > 0 {
		time.Sleep(d.readDelay)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	k := d.key(p)
	if d.dirs[k] {
		return nil, env.FileInfo{}, fmt.Errorf("%w: %s", env.ErrNotRegularFile, p)
	}
	f := d.files[k]
	if f == nil {
		return nil, env.FileInfo{}, fmt.Errorf("%w: %s", fs.ErrNotExist, p)
	}
	copied := append([]byte(nil), f.data...)
	return io.NopCloser(bytes.NewReader(copied)), env.FileInfo{
		Name:      env.BasePath(d.style, p),
		Path:      env.CleanPath(d.style, p),
		Size:      int64(len(copied)),
		Mode:      f.perm,
		IsRegular: true,
	}, nil
}
func (d *fakeMemDriver) WriteAtomic(_ context.Context, p string, r io.Reader, perm fs.FileMode) error {
	if d.onWrite != nil {
		d.onWrite(p)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	clean := env.CleanPath(d.style, p)
	d.ensureDirLocked(env.DirPath(d.style, clean))
	if perm == 0 {
		perm = 0o644
	}
	d.files[d.key(clean)] = &fakeMemFile{data: data, perm: perm}
	return nil
}
func (d *fakeMemDriver) MkdirAll(_ context.Context, p string, _ fs.FileMode) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ensureDirLocked(p)
	return nil
}
func (d *fakeMemDriver) Remove(_ context.Context, p string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.files, d.key(p))
	return nil
}
func (d *fakeMemDriver) RemoveAll(_ context.Context, p string) error {
	return d.Remove(context.Background(), p)
}

func TestRemoteWindowsCmdModeMarkerNoTrailingSpaceAndTrimmed(t *testing.T) {
	t.Parallel()

	// P1-11: cmd.exe command strings MUST NOT emit a trailing space before &&
	// after mode markers (cmd.exe echoes trailing spaces literally!).
	findCmd := buildRemoteFindCommand(env.PathStyleWindows)
	if !strings.Contains(findCmd, "echo __PI_FIND_MODE__:rg&& ") || strings.Contains(findCmd, "echo __PI_FIND_MODE__:rg &&") {
		t.Fatalf("Windows remote find command has trailing space before &&: %s", findCmd)
	}
	grepCmd := buildRemoteGrepCommand(env.PathStyleWindows, remoteGrepSpec{
		pattern: "needle",
		target:  ".",
		isDir:   true,
		limit:   10,
	})
	if !strings.Contains(grepCmd, "echo __PI_GREP_MODE__:rg&& ") || strings.Contains(grepCmd, "echo __PI_GREP_MODE__:rg &&") {
		t.Fatalf("Windows remote grep command has trailing space before &&: %s", grepCmd)
	}

	// Even if a remote Windows shell echoes trailing whitespace on the mode marker,
	// parsing MUST TrimSpace and recognize "rg" mode cleanly.
	winDrv := newFakeMemDriver("win-search", env.PathStyleWindows, `C:\repo`, `C:\Users\dev`)
	winDrv.putFile(`C:\repo\src\main.go`, "package main\n// needle hit\n", 0o644)

	suite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: `C:\repo`,
		Env:        winDrv,
	})
	if err != nil {
		t.Fatalf("NewFilesystemSuite Windows: %v", err)
	}

	winDrv.onExecSink = func(_ context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		switch {
		case strings.Contains(req.Command, "__PI_FIND_MODE__:"):
			_ = sink([]byte("__PI_FIND_MODE__:rg \r\nsrc\\main.go\r\n"))
			return env.ExitStatus{Code: 0, HasCode: true}, nil
		case strings.Contains(req.Command, "__PI_GREP_MODE__:"):
			matchLine := `{"type":"match","data":{"path":{"text":"src\\main.go"},"lines":{"text":"// needle hit\n"},"line_number":2}}`
			_ = sink([]byte("__PI_GREP_MODE__:rg \r\n" + matchLine + "\r\n"))
			return env.ExitStatus{Code: 0, HasCode: true}, nil
		default:
			return env.ExitStatus{}, fmt.Errorf("unexpected cmd: %s", req.Command)
		}
	}

	findRes, err := suite.Find(context.Background(), FindInput{Pattern: "**/*.go"})
	if err != nil {
		t.Fatalf("Windows remote Find: %v", err)
	}
	if findRes.Text != "src/main.go" {
		t.Fatalf("Windows remote Find text = %q, want %q", findRes.Text, "src/main.go")
	}

	grepRes, err := suite.Grep(context.Background(), GrepInput{Pattern: "needle"})
	if err != nil {
		t.Fatalf("Windows remote Grep: %v", err)
	}
	if grepRes.Text != "src/main.go:2: // needle hit" {
		t.Fatalf("Windows remote Grep text = %q, want %q", grepRes.Text, "src/main.go:2: // needle hit")
	}
}
