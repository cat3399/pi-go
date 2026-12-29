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
	copied.Args = append([]string(nil), req.Args...)
	copied.EnvOverlay = append([]string(nil), req.EnvOverlay...)
	copied.UnsetEnv = append([]string(nil), req.UnsetEnv...)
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
		Args:           req.Args,
		WorkingDir:     req.WorkingDir,
		EnvOverlay:     req.EnvOverlay,
		UnsetEnv:       req.UnsetEnv,
		ShellPath:      req.ShellPath,
		CommandPrefix:  req.CommandPrefix,
		InheritHostEnv: false,
		BaseEnv:        d.execBaseEnv,
		StdoutOnly:     req.StdoutOnly,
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
func (c *countingFileIO) WriteAtomic(ctx context.Context, p string, r io.Reader, perm fs.FileMode, mode env.WriteMode) error {
	return c.inner.WriteAtomic(ctx, p, r, perm, mode)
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
	wantHint := fmt.Sprintf(
		`Full output archived on Core as %s (read via pi-go tool args ["artifact", "read", %q, "--offset", "1", "--limit", "100"]).`,
		filepath.Base(fullPath),
		filepath.Base(fullPath),
	)
	if !strings.Contains(overflowRes.Text(), wantHint) {
		t.Fatalf("remote truncation footer must emit unified Core artifact hint %q, got:\n%s", wantHint, overflowRes.Text())
	}
	if strings.Contains(overflowRes.Text(), fullPath) {
		t.Fatalf("remote truncation footer must NOT expose unreachable Core-host absolute path %q, got:\n%s", fullPath, overflowRes.Text())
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

			// 2. Grep with ignoreCase, context, glob, and exact vs exceeded match limit.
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
				strings.Contains(grepRes.Text, "matches limit reached") {
				t.Fatalf("Grep exact-limit output =\n%s", grepRes.Text)
			}
			grepLimOne := 1
			grepTruncRes, err := suite.Grep(ctx, GrepInput{
				Pattern:    "needle",
				Glob:       &grepGlob,
				IgnoreCase: &ignoreCase,
				Context:    &ctxLines,
				Limit:      &grepLimOne,
			})
			if err != nil || !strings.Contains(grepTruncRes.Text, "1 matches limit reached") {
				t.Fatalf("Grep exceeded-limit output = (%q, %v)", grepTruncRes.Text, err)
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
	logPath, _ := runRes.Details["fullOutputPath"].(string)
	wantTermHint := fmt.Sprintf(
		`Full output archived on Core as %s (read via pi-go tool args ["artifact", "read", %q, "--offset", "1", "--limit", "100"]).`,
		filepath.Base(logPath),
		filepath.Base(logPath),
	)
	if !strings.Contains(runRes.Text, wantTermHint) {
		t.Fatalf("remote terminal truncated output missing unified Core artifact hint %q:\n%s", wantTermHint, runRes.Text)
	}
	if logPath != "" && strings.Contains(runRes.Text, logPath) {
		t.Fatalf("remote terminal truncated output exposed Core-host absolute path %q:\n%s", logPath, runRes.Text)
	}
	if !strings.Contains(openRes.Text, "env:docker-dev") || !strings.Contains(runRes.Text, "env:docker-dev") {
		t.Fatalf("terminal tool open/run text missing env:docker-dev: open=%q run=%q", openRes.Text, runRes.Text)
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
func (d *fakeMemDriver) WriteAtomic(_ context.Context, p string, r io.Reader, perm fs.FileMode, mode env.WriteMode) error {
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

func TestRemoteWindowsShellFreeRGArgsAndNoInjection(t *testing.T) {
	t.Parallel()

	winDrv := newFakeMemDriver("win-search", env.PathStyleWindows, `C:\repo`, `C:\Users\dev`)
	winDrv.putFile(`C:\repo\src\main.go`, "package main\n// needle & | %PATH% ^ \"quote\"\n", 0o644)

	suite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: `C:\repo`,
		Env:        winDrv,
	})
	if err != nil {
		t.Fatalf("NewFilesystemSuite Windows: %v", err)
	}

	var calls []env.ExecRequest
	winDrv.onExecSink = func(_ context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		copied := req
		copied.Args = append([]string(nil), req.Args...)
		calls = append(calls, copied)
		if req.Command != "" {
			t.Errorf("Windows remote search MUST NOT construct shell Command string, got %q", req.Command)
		}
		if !req.StdoutOnly {
			t.Errorf("Windows remote search should set StdoutOnly=true")
		}
		if len(req.Args) == 0 || req.Args[0] != "rg" {
			return env.ExitStatus{}, fmt.Errorf("unexpected argv: %v", req.Args)
		}
		if len(req.Args) > 1 && req.Args[1] == "--files" {
			_ = sink([]byte("src\\main.go\r\n"))
			return env.ExitStatus{Code: 0, HasCode: true}, nil
		}
		matchLine := `{"type":"match","data":{"path":{"text":"src\\main.go"},"lines":{"text":"// needle & | %PATH% ^ \"quote\"\n"},"line_number":2}}`
		_ = sink([]byte(matchLine + "\r\n"))
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}

	findRes, err := suite.Find(context.Background(), FindInput{Pattern: `**/*.go`})
	if err != nil {
		t.Fatalf("Windows remote Find: %v", err)
	}
	if findRes.Text != "src/main.go" {
		t.Fatalf("Windows remote Find text = %q, want %q", findRes.Text, "src/main.go")
	}

	// Pass Windows cmd.exe metacharacters in BOTH pattern and glob; verify zero shell Command string and exact literal argv elements!
	literal := true
	nastyPattern := `needle & | %PATH% ^ "quote"`
	nastyGlob := `*.go & | %PATH% ^ "g"`
	grepRes, err := suite.Grep(context.Background(), GrepInput{
		Pattern: nastyPattern,
		Glob:    &nastyGlob,
		Literal: &literal,
	})
	if err != nil {
		t.Fatalf("Windows remote Grep: %v", err)
	}
	if grepRes.Text != `src/main.go:2: // needle & | %PATH% ^ "quote"` {
		t.Fatalf("Windows remote Grep text = %q", grepRes.Text)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 shell-free rg exec calls, got %d", len(calls))
	}
	foundPatternArg := false
	foundGlobArg := false
	for _, arg := range calls[1].Args {
		if arg == nastyPattern {
			foundPatternArg = true
		}
		if arg == "--glob="+nastyGlob {
			foundGlobArg = true
		}
	}
	if !foundPatternArg || !foundGlobArg {
		t.Fatalf("Windows remote grep argv did not pass raw pattern/glob cleanly: %v", calls[1].Args)
	}

	// When rg is missing on Windows (ErrNotFound OR Windows exit 9009), fail cleanly with a descriptive error (and ZERO cmd.exe execution!).
	for _, tc := range []struct {
		name   string
		status env.ExitStatus
		err    error
	}{
		{"exec.ErrNotFound", env.ExitStatus{}, exec.ErrNotFound},
		{"windows exit 9009", env.ExitStatus{Code: 9009, HasCode: true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			winDrv.onExecSink = func(_ context.Context, req env.ExecRequest, _ env.OutputSink) (env.ExitStatus, error) {
				if req.Command != "" {
					t.Errorf("missing-rg fallback unexpectedly ran shell Command: %q", req.Command)
				}
				return tc.status, tc.err
			}
			if _, err := suite.Find(context.Background(), FindInput{Pattern: "*.go"}); !errors.Is(err, ErrUnsupportedFilesystemFeature) || !strings.Contains(err.Error(), "rg") {
				t.Fatalf("Windows missing-rg Find err = %v, want clear ErrUnsupportedFilesystemFeature mentioning rg", err)
			}
			if _, err := suite.Grep(context.Background(), GrepInput{Pattern: nastyPattern, Literal: &literal}); !errors.Is(err, ErrUnsupportedFilesystemFeature) || !strings.Contains(err.Error(), "rg") {
				t.Fatalf("Windows missing-rg Grep err = %v, want clear ErrUnsupportedFilesystemFeature mentioning rg", err)
			}
		})
	}
}

type closableTestDriver struct {
	env.Driver
	closed atomic.Bool
}

func (c *closableTestDriver) Close() error {
	c.closed.Store(true)
	return c.Driver.Close()
}

func (c *closableTestDriver) Exec(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
	if c.closed.Load() {
		return env.ExitStatus{}, fmt.Errorf("%w: stale driver was closed", env.ErrOffline)
	}
	return c.Driver.Exec(ctx, req, sink)
}

func (c *closableTestDriver) FileIO() env.FileIO {
	return &closableFileIO{parent: c, inner: c.Driver.FileIO()}
}

type closableFileIO struct {
	parent *closableTestDriver
	inner  env.FileIO
}

func (f *closableFileIO) check() error {
	if f.parent.closed.Load() {
		return fmt.Errorf("%w: stale driver was closed", env.ErrOffline)
	}
	return nil
}
func (f *closableFileIO) Stat(ctx context.Context, p string) (env.FileInfo, error) {
	if err := f.check(); err != nil {
		return env.FileInfo{}, err
	}
	return f.inner.Stat(ctx, p)
}
func (f *closableFileIO) Lstat(ctx context.Context, p string) (env.FileInfo, error) {
	if err := f.check(); err != nil {
		return env.FileInfo{}, err
	}
	return f.inner.Lstat(ctx, p)
}
func (f *closableFileIO) Readlink(ctx context.Context, p string) (string, error) {
	if err := f.check(); err != nil {
		return "", err
	}
	return f.inner.Readlink(ctx, p)
}
func (f *closableFileIO) Realpath(ctx context.Context, p string) (string, error) {
	if err := f.check(); err != nil {
		return "", err
	}
	return f.inner.Realpath(ctx, p)
}
func (f *closableFileIO) ReadDir(ctx context.Context, p string) ([]env.DirEntry, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	return f.inner.ReadDir(ctx, p)
}
func (f *closableFileIO) OpenRead(ctx context.Context, p string) (io.ReadCloser, env.FileInfo, error) {
	if err := f.check(); err != nil {
		return nil, env.FileInfo{}, err
	}
	return f.inner.OpenRead(ctx, p)
}
func (f *closableFileIO) WriteAtomic(ctx context.Context, p string, r io.Reader, perm fs.FileMode, mode env.WriteMode) error {
	if err := f.check(); err != nil {
		return err
	}
	return f.inner.WriteAtomic(ctx, p, r, perm, mode)
}
func (f *closableFileIO) MkdirAll(ctx context.Context, p string, perm fs.FileMode) error {
	if err := f.check(); err != nil {
		return err
	}
	return f.inner.MkdirAll(ctx, p, perm)
}
func (f *closableFileIO) Remove(ctx context.Context, p string) error {
	if err := f.check(); err != nil {
		return err
	}
	return f.inner.Remove(ctx, p)
}
func (f *closableFileIO) RemoveAll(ctx context.Context, p string) error {
	if err := f.check(); err != nil {
		return err
	}
	return f.inner.RemoveAll(ctx, p)
}

func TestBashEnvResolverReacquiresLiveDriverAfterClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell bash resolver test")
	}
	t.Setenv("OPENAI_API_KEY", "test-secret-never-leak-resolver")

	dir := t.TempDir()
	home := t.TempDir()
	drv1 := &closableTestDriver{Driver: newTestRemoteDriver(t, "ssh-swap", dir, home, map[string]string{"GEN": "v1"}, "/usr/bin:/bin")}
	drv2 := &closableTestDriver{Driver: newTestRemoteDriver(t, "ssh-swap", dir, home, map[string]string{"GEN": "v2"}, "/usr/bin:/bin")}

	var mu sync.Mutex
	active := env.Driver(drv1)
	var resolveCount atomic.Int32

	bash, err := NewBash(BashOptions{
		WorkingDir:  dir,
		Environment: os.Environ(), // Must be ignored for remote driver!
		EnvID:       "ssh-swap",
		EnvResolver: func(context.Context) (env.Driver, error) {
			resolveCount.Add(1)
			mu.Lock()
			defer mu.Unlock()
			return active, nil
		},
		ShellPath: "/bin/sh",
	})
	if err != nil {
		t.Fatalf("NewBash with EnvResolver: %v", err)
	}

	cmd, _ := NewBashInput(`printf 'GEN=%s|KEY=%s\n' "$GEN" "$OPENAI_API_KEY"`, nil)
	res1, err := bash.Execute(context.Background(), cmd)
	if err != nil || res1.Text() != "GEN=v1|KEY=\n" {
		t.Fatalf("first execute = (%q, %v), want GEN=v1|KEY=\\n", res1.Text(), err)
	}

	// Simulate Manager.SaveConfig closing drv1 and swapping in drv2.
	_ = drv1.Close()
	mu.Lock()
	active = drv2
	mu.Unlock()

	res2, err := bash.Execute(context.Background(), cmd)
	if err != nil || res2.Text() != "GEN=v2|KEY=\n" {
		t.Fatalf("second execute after close/swap = (%q, %v), want GEN=v2|KEY=\\n", res2.Text(), err)
	}

	standalone, err := bash.ExecuteStandalone(context.Background(), `printf 'STANDALONE=%s\n' "$GEN"`, nil)
	if err != nil || standalone.Output != "STANDALONE=v2\n" {
		t.Fatalf("standalone execute after swap = (%+v, %v)", standalone, err)
	}

	if got := resolveCount.Load(); got != 3 {
		t.Fatalf("EnvResolver call count = %d, want 3", got)
	}
}

func TestLocalBashUnifiedDriverConfigEnvAndUnsetEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell local driver test")
	}
	dir := t.TempDir()
	localDrv := env.NewLocalDriver(env.Config{
		ID:         env.LocalID,
		Driver:     env.DriverLocal,
		DefaultCWD: dir,
		Env: map[string]string{
			"LOCAL_CFG_ONLY": "from-local-cfg",
			"OVERRIDABLE":    "from-cfg",
			"PI_SESSION_ID":  "stale-from-cfg",
		},
	})

	bash, err := NewBash(BashOptions{
		WorkingDir: dir,
		Env:        localDrv,
		Environment: []string{
			"PATH=/usr/bin:/bin",
			"HOST_KEEP=yes",
			"OVERRIDABLE=from-host",
			"PI_MODEL=stale-from-host",
			"PI_ENVIRONMENT_ID=stale-env-id",
		},
		ShellPath: "/bin/sh",
	})
	if err != nil {
		t.Fatalf("NewBash local driver: %v", err)
	}

	// 1. Plain execution: gets HOST_KEEP + LOCAL_CFG_ONLY (Config.Env wins over host), scrubs ALL stale PI_* via UnsetEnv.
	cmd, _ := NewBashInput(`printf 'H=%s|C=%s|O=%s|SID=%s|MOD=%s|EID=%s|EXEC=%s\n' "$HOST_KEEP" "$LOCAL_CFG_ONLY" "$OVERRIDABLE" "$PI_SESSION_ID" "$PI_MODEL" "$PI_ENVIRONMENT_ID" "$PI_EXECUTABLE"`, nil)
	res, err := bash.Execute(context.Background(), cmd)
	if err != nil {
		t.Fatalf("local bash execute: %v", err)
	}
	if want := "H=yes|C=from-local-cfg|O=from-cfg|SID=|MOD=|EID=|EXEC=\n"; res.Text() != want {
		t.Fatalf("local bash output = %q, want %q", res.Text(), want)
	}

	// 2. Per-call session + additional overlay wins over Config.Env and sets PI_* cleanly on local.
	ctx := WithBashSessionEnvironment(context.Background(), BashSessionEnvironment{
		Executable: "/usr/local/bin/pi-go",
		SessionID:  "sess-local-1",
		Model:      "gpt-5",
	})
	ctx = WithAdditionalBashEnvironment(ctx, map[string]string{
		"OVERRIDABLE":       "from-call",
		"PI_ENVIRONMENT_ID": "local",
	})
	res2, err := bash.Execute(ctx, cmd)
	if err != nil {
		t.Fatalf("local bash with context: %v", err)
	}
	if want := "H=yes|C=from-local-cfg|O=from-call|SID=sess-local-1|MOD=gpt-5|EID=local|EXEC=/usr/local/bin/pi-go\n"; res2.Text() != want {
		t.Fatalf("local bash with ctx output = %q, want %q", res2.Text(), want)
	}
}

func TestFilesystemEnvResolverReacquiresLiveDriverAfterClose(t *testing.T) {
	t.Parallel()

	drv1 := &closableTestDriver{Driver: newFakeMemDriver("fs-swap", env.PathStylePOSIX, "/workspace", "/home/dev")}
	drv2 := &closableTestDriver{Driver: newFakeMemDriver("fs-swap", env.PathStylePOSIX, "/workspace", "/home/dev")}
	drv1.Driver.(*fakeMemDriver).putFile("/workspace/a.txt", "from-v1\n", 0o644)
	drv2.Driver.(*fakeMemDriver).putFile("/workspace/a.txt", "from-v2\n", 0o644)

	var mu sync.Mutex
	active := env.Driver(drv1)

	suite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: "/workspace",
		EnvID:      "fs-swap",
		EnvResolver: func(context.Context) (env.Driver, error) {
			mu.Lock()
			defer mu.Unlock()
			return active, nil
		},
	})
	if err != nil {
		t.Fatalf("NewFilesystemSuite with EnvResolver: %v", err)
	}

	ctx := context.Background()
	r1, err := suite.Read(ctx, ReadInput{Path: "a.txt"})
	if err != nil || r1.Text != "from-v1\n" {
		t.Fatalf("Read v1 = (%q, %v)", r1.Text, err)
	}

	// Simulate Manager.SaveConfig closing drv1 and swapping in drv2.
	_ = drv1.Close()
	mu.Lock()
	active = drv2
	mu.Unlock()

	r2, err := suite.Read(ctx, ReadInput{Path: "a.txt"})
	if err != nil || r2.Text != "from-v2\n" {
		t.Fatalf("Read v2 after close/swap = (%q, %v)", r2.Text, err)
	}
	if _, err := suite.Edit(ctx, EditInput{Path: "a.txt", Edits: []Edit{{OldText: "from-v2", NewText: "edited-v2"}}}); err != nil {
		t.Fatalf("Edit v2 after close/swap: %v", err)
	}
	if got := drv2.Driver.(*fakeMemDriver).getFile("/workspace/a.txt"); got != "edited-v2\n" {
		t.Fatalf("v2 file after Edit = %q", got)
	}
	if _, err := suite.Write(ctx, WriteInput{Path: "b.txt", Content: "written-v2\n"}); err != nil {
		t.Fatalf("Write v2 after close/swap: %v", err)
	}
	lsRes, err := suite.Ls(ctx, LsInput{})
	if err != nil || lsRes.Text != "a.txt\nb.txt" {
		t.Fatalf("Ls v2 after close/swap = (%q, %v)", lsRes.Text, err)
	}
}

func TestRemoteFindAndGrepExactLimitNonTruncation(t *testing.T) {
	t.Parallel()

	drv := newFakeMemDriver("exact-limit", env.PathStylePOSIX, "/repo", "/home/dev")
	drv.putFile("/repo/a.go", "l1\nneedle1\nl3\n", 0o644)
	drv.putFile("/repo/b.go", "l1\nneedle2\nl3\n", 0o644)

	suite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: "/repo",
		Env:        drv,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Find with exact count == limit (2 files, limit=2) MUST NOT emit truncation banner.
	drv.onExecSink = func(_ context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		_ = sink([]byte("a.go\nb.go\n"))
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}
	lim2 := 2
	exactFind, err := suite.Find(context.Background(), FindInput{Pattern: "*.go", Limit: &lim2})
	if err != nil {
		t.Fatalf("exact Find: %v", err)
	}
	if exactFind.Text != "a.go\nb.go" || exactFind.Details != nil {
		t.Fatalf("exact-limit Find falsely truncated: text=%q details=%v", exactFind.Text, exactFind.Details)
	}

	// Find with count == limit+1 (3 files, limit=2) MUST emit truncation banner and return only 2.
	drv.onExecSink = func(_ context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		_ = sink([]byte("a.go\nb.go\nc.go\n"))
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}
	overFind, err := suite.Find(context.Background(), FindInput{Pattern: "*.go", Limit: &lim2})
	if err != nil {
		t.Fatalf("exceeded Find: %v", err)
	}
	if !strings.Contains(overFind.Text, "2 results limit reached") || overFind.Details["resultLimitReached"] != 2 || strings.Contains(overFind.Text, "c.go") {
		t.Fatalf("exceeded Find = (text=%q, details=%v)", overFind.Text, overFind.Details)
	}

	// 2. Grep (rg JSON) with exact count == limit (2 matches, limit=2, context=1) MUST NOT emit truncation banner.
	rgTwoMatches := strings.Join([]string{
		`{"type":"begin","data":{"path":{"text":"a.go"}}}`,
		`{"type":"context","data":{"path":{"text":"a.go"},"lines":{"text":"l1\n"},"line_number":1}}`,
		`{"type":"match","data":{"path":{"text":"a.go"},"lines":{"text":"needle1\n"},"line_number":2}}`,
		`{"type":"context","data":{"path":{"text":"a.go"},"lines":{"text":"l3\n"},"line_number":3}}`,
		`{"type":"end","data":{"path":{"text":"a.go"}}}`,
		`{"type":"begin","data":{"path":{"text":"b.go"}}}`,
		`{"type":"context","data":{"path":{"text":"b.go"},"lines":{"text":"l1\n"},"line_number":1}}`,
		`{"type":"match","data":{"path":{"text":"b.go"},"lines":{"text":"needle2\n"},"line_number":2}}`,
		`{"type":"context","data":{"path":{"text":"b.go"},"lines":{"text":"l3\n"},"line_number":3}}`,
		`{"type":"end","data":{"path":{"text":"b.go"}}}`,
		`{"type":"summary","data":{}}`,
	}, "\n") + "\n"

	drv.onExecSink = func(_ context.Context, _ env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		_ = sink([]byte(rgTwoMatches))
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}
	ctx1 := 1
	exactGrep, err := suite.Grep(context.Background(), GrepInput{Pattern: "needle", Context: &ctx1, Limit: &lim2})
	if err != nil {
		t.Fatalf("exact Grep: %v", err)
	}
	if strings.Contains(exactGrep.Text, "matches limit reached") || exactGrep.Details != nil {
		t.Fatalf("exact-limit Grep falsely truncated: text=%q details=%v", exactGrep.Text, exactGrep.Details)
	}
	if !strings.Contains(exactGrep.Text, "b.go:2: needle2") || !strings.Contains(exactGrep.Text, "b.go-3- l3") {
		t.Fatalf("exact-limit Grep missing match or trailing context: %q", exactGrep.Text)
	}

	// Grep with 3rd match in c.go: MUST emit truncation banner, keep b.go-3- after-context, and NOT leak c.go's before-context!
	rgThreeMatches := rgTwoMatches + strings.Join([]string{
		`{"type":"begin","data":{"path":{"text":"c.go"}}}`,
		`{"type":"context","data":{"path":{"text":"c.go"},"lines":{"text":"before3\n"},"line_number":1}}`,
		`{"type":"match","data":{"path":{"text":"c.go"},"lines":{"text":"needle3\n"},"line_number":2}}`,
	}, "\n") + "\n"
	drv.onExecSink = func(_ context.Context, _ env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
		_ = sink([]byte(rgThreeMatches))
		return env.ExitStatus{Code: 0, HasCode: true}, nil
	}
	overGrep, err := suite.Grep(context.Background(), GrepInput{Pattern: "needle", Context: &ctx1, Limit: &lim2})
	if err != nil {
		t.Fatalf("exceeded Grep: %v", err)
	}
	if !strings.Contains(overGrep.Text, "2 matches limit reached") || overGrep.Details["matchLimitReached"] != 2 {
		t.Fatalf("exceeded Grep missing limit notice: text=%q details=%v", overGrep.Text, overGrep.Details)
	}
	if !strings.Contains(overGrep.Text, "b.go-3- l3") {
		t.Fatalf("exceeded Grep dropped after-context of 2nd match: %q", overGrep.Text)
	}
	if strings.Contains(overGrep.Text, "c.go") || strings.Contains(overGrep.Text, "before3") || strings.Contains(overGrep.Text, "needle3") {
		t.Fatalf("exceeded Grep leaked 3rd match or its before-context: %q", overGrep.Text)
	}
}

type oversizedStreamDriver struct {
	*fakeMemDriver
	declaredSize int64
	streamBytes  int64
	bytesRead    atomic.Int64
}

func (d *oversizedStreamDriver) FileIO() env.FileIO { return d }

func (d *oversizedStreamDriver) OpenRead(_ context.Context, p string) (io.ReadCloser, env.FileInfo, error) {
	return io.NopCloser(&countingRepeatedReader{
			remaining: d.streamBytes,
			readCount: &d.bytesRead,
		}), env.FileInfo{
			Name:      env.BasePath(d.style, p),
			Path:      env.CleanPath(d.style, p),
			Size:      d.declaredSize,
			Mode:      0o644,
			IsRegular: true,
		}, nil
}

type countingRepeatedReader struct {
	remaining int64
	readCount *atomic.Int64
}

func (r *countingRepeatedReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	for i := 0; i < n; i++ {
		p[i] = 'a'
	}
	r.remaining -= int64(n)
	r.readCount.Add(int64(n))
	return n, nil
}

func TestRemoteEditBoundedMemoryLimit(t *testing.T) {
	t.Parallel()

	// 1. Declared size > DefaultMaxEditBytes fails fast with ZERO bytes read from the stream.
	fastDrv := &oversizedStreamDriver{
		fakeMemDriver: newFakeMemDriver("big-edit-declared", env.PathStylePOSIX, "/repo", "/home/dev"),
		declaredSize:  DefaultMaxEditBytes + 1,
		streamBytes:   DefaultMaxEditBytes + 1024,
	}
	fastDrv.putFile("/repo/huge.bin", "placeholder", 0o644)
	fastSuite, err := NewFilesystemSuite(FilesystemOptions{WorkingDir: "/repo", Env: fastDrv})
	if err != nil {
		t.Fatal(err)
	}
	_, err = fastSuite.Edit(context.Background(), EditInput{
		Path:  "huge.bin",
		Edits: []Edit{{OldText: "a", NewText: "b"}},
	})
	if !errors.Is(err, ErrFilesystemReadTooLarge) {
		t.Fatalf("declared oversized Edit err = %v, want ErrFilesystemReadTooLarge", err)
	}
	if read := fastDrv.bytesRead.Load(); read != 0 {
		t.Fatalf("declared oversized Edit read %d bytes; expected 0 (fast-fail before read)", read)
	}

	// 2. Lying/zero declared size streaming > maxEditBytes stops immediately at the bound without OOMing!
	streamDrv := &oversizedStreamDriver{
		fakeMemDriver: newFakeMemDriver("big-edit-stream", env.PathStylePOSIX, "/repo", "/home/dev"),
		declaredSize:  0,
		streamBytes:   1 << 30, // 1 GiB virtual stream
	}
	streamDrv.putFile("/repo/stream.bin", "placeholder", 0o644)
	streamSuite, err := NewFilesystemSuite(FilesystemOptions{WorkingDir: "/repo", Env: streamDrv})
	if err != nil {
		t.Fatal(err)
	}
	streamSuite.maxEditBytes = 64 * 1024 // 64 KiB bound for fast deterministic test
	_, err = streamSuite.Edit(context.Background(), EditInput{
		Path:  "stream.bin",
		Edits: []Edit{{OldText: "a", NewText: "b"}},
	})
	if !errors.Is(err, ErrFilesystemReadTooLarge) {
		t.Fatalf("streaming oversized Edit err = %v, want ErrFilesystemReadTooLarge", err)
	}
	// Must stop within one read chunk (32 KiB) of the 64 KiB cap, never reading the 1 GiB stream!
	if read := streamDrv.bytesRead.Load(); read > 128*1024 {
		t.Fatalf("streaming oversized Edit read %d bytes past 64 KiB bound", read)
	}
}

func TestTerminalToolConsistentEnvVisibilityLocalAndRemote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX terminal tool test")
	}

	// Verify terminalSpecification clarifies active env cwd and environment binding.
	spec := terminalSpecification()
	desc := spec.Description()
	if !strings.Contains(desc, "active execution environment") || !strings.Contains(desc, "stays bound to the environment") {
		t.Fatalf("terminalSpecification description missing env clarity: %q", desc)
	}
	if !strings.Contains(string(spec.ParametersJSON()), "active execution environment's working directory") {
		t.Fatalf("terminalSpecification cwd schema missing active execution environment wording: %s", spec.ParametersJSON())
	}

	// Verify local terminal tool output includes env:local across open, list, run, and read.
	svc := terminal.New(terminal.Options{
		CWD:         t.TempDir(),
		Shell:       "/bin/sh",
		Environment: []string{"PATH=/usr/bin:/bin", "PS1=", "PS2="},
	})
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })

	tt := terminalTool{service: svc}
	openRes, err := tt.ExecuteJSON(context.Background(), []byte(`{"action":"open","wait_ms":0}`))
	if err != nil {
		t.Fatalf("local terminal open: %v", err)
	}
	if !strings.Contains(openRes.Text, "env:local") {
		t.Fatalf("local terminal open text missing env:local: %q", openRes.Text)
	}
	id, _ := openRes.Details["terminalId"].(string)

	listRes, err := tt.ExecuteJSON(context.Background(), []byte(`{"action":"list"}`))
	if err != nil || !strings.Contains(listRes.Text, "env:local") {
		t.Fatalf("local terminal list text missing env:local: (%q, %v)", listRes.Text, err)
	}

	runArgs, _ := json.Marshal(map[string]any{"action": "run", "id": id, "command": "printf 'HELLO\\n'", "wait_ms": 200})
	runRes, err := tt.ExecuteJSON(context.Background(), runArgs)
	if err != nil || !strings.Contains(runRes.Text, "env:local") {
		t.Fatalf("local terminal run text missing env:local: (%q, %v)", runRes.Text, err)
	}

	readArgs, _ := json.Marshal(map[string]any{"action": "read", "id": id, "wait_ms": 0})
	readRes, err := tt.ExecuteJSON(context.Background(), readArgs)
	if err != nil || !strings.Contains(readRes.Text, "env:local") {
		t.Fatalf("local terminal read text missing env:local: (%q, %v)", readRes.Text, err)
	}
}

type failingStatFileIO struct {
	statErr error
}

func (f failingStatFileIO) Stat(context.Context, string) (env.FileInfo, error) {
	return env.FileInfo{}, f.statErr
}
func (f failingStatFileIO) Lstat(context.Context, string) (env.FileInfo, error) {
	return env.FileInfo{}, f.statErr
}
func (f failingStatFileIO) Readlink(context.Context, string) (string, error) { return "", f.statErr }
func (f failingStatFileIO) Realpath(context.Context, string) (string, error) { return "", f.statErr }
func (f failingStatFileIO) ReadDir(context.Context, string) ([]env.DirEntry, error) {
	return nil, f.statErr
}
func (f failingStatFileIO) OpenRead(context.Context, string) (io.ReadCloser, env.FileInfo, error) {
	return nil, env.FileInfo{}, f.statErr
}
func (f failingStatFileIO) WriteAtomic(context.Context, string, io.Reader, fs.FileMode, env.WriteMode) error {
	return f.statErr
}
func (f failingStatFileIO) MkdirAll(context.Context, string, fs.FileMode) error { return f.statErr }
func (f failingStatFileIO) Remove(context.Context, string) error                { return f.statErr }
func (f failingStatFileIO) RemoveAll(context.Context, string) error             { return f.statErr }

type failingStatDriver struct {
	id   string
	kind env.DriverKind
	fio  env.FileIO
}

func (d failingStatDriver) ID() string               { return d.id }
func (d failingStatDriver) Kind() env.DriverKind     { return d.kind }
func (d failingStatDriver) PathStyle() env.PathStyle { return env.PathStylePOSIX }
func (d failingStatDriver) SnapshotInfo() env.Info {
	return env.Info{
		ID:         d.id,
		Driver:     d.kind,
		PathStyle:  env.PathStylePOSIX,
		DefaultCWD: "/workspace",
		HomeDir:    "/home/dev",
	}
}
func (d failingStatDriver) Exec(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error) {
	return env.ExitStatus{}, env.ErrUnsupported
}
func (d failingStatDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, env.ErrUnsupported
}
func (d failingStatDriver) FileIO() env.FileIO                     { return d.fio }
func (d failingStatDriver) Ping(context.Context) (env.Info, error) { return d.SnapshotInfo(), nil }
func (d failingStatDriver) Close() error                           { return nil }

func TestRemoteFilesystemStatErrorsNotMaskedAsNotFound(t *testing.T) {
	transportErr := errors.New("ssh transport broken pipe")
	cases := []struct {
		name        string
		statErr     error
		wantWrapped error
		wantSubstr  string
		forbidNotF  bool
	}{
		{
			name:        "offline_propagated",
			statErr:     fmt.Errorf("%w: worker disconnected", env.ErrOffline),
			wantWrapped: env.ErrOffline,
			forbidNotF:  true,
		},
		{
			name:        "access_denied_propagated",
			statErr:     fmt.Errorf("%w: outside allowed roots", env.ErrAccessDenied),
			wantWrapped: env.ErrAccessDenied,
			forbidNotF:  true,
		},
		{
			name:        "transport_error_propagated",
			statErr:     transportErr,
			wantWrapped: transportErr,
			forbidNotF:  true,
		},
		{
			name:       "not_exist_translated",
			statErr:    &os.PathError{Op: "stat", Path: "/workspace/missing", Err: fs.ErrNotExist},
			wantSubstr: "path not found: /workspace/missing",
		},
	}

	target := "/workspace/missing"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv := failingStatDriver{
				id:   "remote-err",
				kind: env.DriverWorker,
				fio:  failingStatFileIO{statErr: tc.statErr},
			}
			suite, err := NewFilesystemSuite(FilesystemOptions{
				WorkingDir: "/workspace",
				Env:        drv,
			})
			if err != nil {
				t.Fatalf("NewFilesystemSuite: %v", err)
			}

			checkErr := func(op string, opErr error) {
				t.Helper()
				if opErr == nil {
					t.Fatalf("%s: expected error, got nil", op)
				}
				if tc.wantWrapped != nil && !errors.Is(opErr, tc.wantWrapped) {
					t.Fatalf("%s: err = %v, want errors.Is(_, %v)", op, opErr, tc.wantWrapped)
				}
				if tc.forbidNotF && strings.Contains(opErr.Error(), "path not found") {
					t.Fatalf("%s: error was masked as path not found: %v", op, opErr)
				}
				if tc.wantSubstr != "" && !strings.Contains(opErr.Error(), tc.wantSubstr) {
					t.Fatalf("%s: err = %q, want substring %q", op, opErr.Error(), tc.wantSubstr)
				}
			}

			_, lsErr := suite.Ls(context.Background(), LsInput{Path: &target})
			checkErr("Ls", lsErr)

			_, findErr := suite.Find(context.Background(), FindInput{Pattern: "*", Path: &target})
			checkErr("Find", findErr)

			_, grepErr := suite.Grep(context.Background(), GrepInput{Pattern: "foo", Path: &target})
			checkErr("Grep", grepErr)
		})
	}
}

func TestRemoteGrepPOSIXFallbackSemicolonPattern(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX rg-less fallback grep test")
	}

	// Build a clean PATH containing only sh, find, grep, printf (explicitly NO rg).
	noRGDir := t.TempDir()
	for _, bin := range []string{"sh", "find", "grep", "printf"} {
		p, err := exec.LookPath(bin)
		if err != nil {
			t.Skipf("required POSIX binary %q not found: %v", bin, err)
		}
		if err := os.Symlink(p, filepath.Join(noRGDir, bin)); err != nil {
			t.Fatal(err)
		}
	}

	remoteDir := t.TempDir()
	homeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(remoteDir, "code.js"), []byte("const x = 1;\nconst obj = {};\nconst clean = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	driver := newTestRemoteDriver(t, "ssh-posix-semi", remoteDir, homeDir, nil, noRGDir)
	suite, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: remoteDir,
		Env:        driver,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Searching for ";" MUST NOT terminate find's -exec clause!
	resSemi, err := suite.Grep(context.Background(), GrepInput{Pattern: ";"})
	if err != nil {
		t.Fatalf("Grep(\";\") in rg-less POSIX fallback failed: %v", err)
	}
	if !strings.Contains(resSemi.Text, "code.js:1: const x = 1;") || !strings.Contains(resSemi.Text, "code.js:2: const obj = {};") {
		t.Fatalf("Grep(\";\") unexpected output:\n%s", resSemi.Text)
	}

	// Searching for "{}" literally MUST NOT be substituted with filenames by find!
	literal := true
	resBraces, err := suite.Grep(context.Background(), GrepInput{Pattern: "{}", Literal: &literal})
	if err != nil {
		t.Fatalf("Grep(\"{}\") in rg-less POSIX fallback failed: %v", err)
	}
	if !strings.Contains(resBraces.Text, "code.js:2: const obj = {};") {
		t.Fatalf("Grep(\"{}\") unexpected output:\n%s", resBraces.Text)
	}
}

func TestTerminalToolLocalTerminalUsesCoreHintWhenActiveEnvRemote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX terminal tool test")
	}

	localDir := t.TempDir()
	var activeRemote atomic.Bool
	remoteDriver := newFakeMemDriver("remote-box", env.PathStylePOSIX, "/remote/work", "/home/remote")

	svc := terminal.New(terminal.Options{
		Resolve: func() (terminal.Defaults, error) {
			if activeRemote.Load() {
				return terminal.Defaults{
					CWD:           "/remote/work",
					EnvironmentID: "remote-box",
					Env:           remoteDriver,
				}, nil
			}
			return terminal.Defaults{
				CWD:           localDir,
				Shell:         "/bin/sh",
				Environment:   []string{"PATH=/usr/bin:/bin", "PS1=", "PS2="},
				EnvironmentID: env.LocalID,
			}, nil
		},
	})
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })

	// 1. Open a LOCAL terminal while active env is local, and produce enough output to truncate.
	tt := terminalTool{service: svc}
	openRes, err := tt.ExecuteJSON(context.Background(), []byte(`{"action":"open","wait_ms":0}`))
	if err != nil {
		t.Fatalf("open local terminal: %v", err)
	}
	if openRes.Details["environmentId"] != env.LocalID {
		t.Fatalf("expected local terminal, got details=%v", openRes.Details)
	}
	id, _ := openRes.Details["terminalId"].(string)

	runArgs, _ := json.Marshal(map[string]any{
		"action":    "run",
		"id":        id,
		"command":   "i=0; while [ $i -lt 200 ]; do printf 'LINE_%03d_0123456789\\n' $i; i=$((i+1)); done; printf 'DONE_TRUNC_TEST\\n'",
		"wait_ms":   500,
		"max_bytes": 64,
		"max_lines": 5,
	})
	if _, err := tt.ExecuteJSON(context.Background(), runArgs); err != nil {
		t.Fatalf("run in local terminal: %v", err)
	}

	readFromZeroArgs, _ := json.Marshal(map[string]any{
		"action":    "read",
		"id":        id,
		"after":     0,
		"wait_ms":   0,
		"max_bytes": 64,
		"max_lines": 5,
	})

	// Wait deterministically for the shell loop to finish emitting output and trigger truncation.
	var localReadRes ToolResult
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		localReadRes, err = tt.ExecuteJSON(context.Background(), readFromZeroArgs)
		if err != nil {
			t.Fatalf("local read: %v", err)
		}
		if localReadRes.Details["truncated"] == true && strings.Contains(localReadRes.Text, "DONE_TRUNC_TEST") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if localReadRes.Details["truncated"] != true {
		t.Fatalf("expected truncated output from read(after=0), got details=%v text=%q", localReadRes.Details, localReadRes.Text)
	}
	logPath, _ := localReadRes.Details["fullOutputPath"].(string)
	if logPath == "" || !strings.Contains(localReadRes.Text, "Full output: "+logPath) {
		t.Fatalf("local active env read missing full output path %q:\n%s", logPath, localReadRes.Text)
	}
	wantHint := remoteCoreArtifactHint(logPath)

	// 3a. Reading truncated output of the SAME local terminal while ctx carries a remote PI_ENVIRONMENT_ID
	// MUST use remoteCoreArtifactHint and MUST NOT leak Core host logPath!
	remoteCtx := WithAdditionalBashEnvironment(context.Background(), map[string]string{
		"PI_ENVIRONMENT_ID": "remote-box",
	})
	ctxReadRes, err := tt.ExecuteJSON(remoteCtx, readFromZeroArgs)
	if err != nil {
		t.Fatalf("remote-ctx read: %v", err)
	}
	if !strings.Contains(ctxReadRes.Text, wantHint) {
		t.Fatalf("local terminal read with remote ctx missing Core artifact hint %q:\n%s", wantHint, ctxReadRes.Text)
	}
	if strings.Contains(ctxReadRes.Text, logPath) {
		t.Fatalf("local terminal read with remote ctx leaked Core host path %q:\n%s", logPath, ctxReadRes.Text)
	}

	// 3b. Reading truncated output of the SAME local terminal via a registry wired with a remote Bash
	// (even before svc.Resolve switches) MUST ALSO use remoteCoreArtifactHint!
	remoteBash, err := NewBash(BashOptions{
		WorkingDir: "/remote/work",
		Env:        remoteDriver,
		EnvID:      "remote-box",
	})
	if err != nil {
		t.Fatalf("NewBash(remote): %v", err)
	}
	remoteFS, err := NewFilesystemSuite(FilesystemOptions{
		WorkingDir: "/remote/work",
		Env:        remoteDriver,
		EnvID:      "remote-box",
	})
	if err != nil {
		t.Fatalf("NewFilesystemSuite(remote): %v", err)
	}
	reg, err := NewBuiltInRegistryWithTerminal(remoteBash, remoteFS, svc)
	if err != nil {
		t.Fatalf("NewBuiltInRegistryWithTerminal: %v", err)
	}
	regReadRes, err := reg.ExecuteJSON(context.Background(), TerminalToolName, readFromZeroArgs)
	if err != nil {
		t.Fatalf("remote-registry read: %v", err)
	}
	if !strings.Contains(regReadRes.Text, wantHint) {
		t.Fatalf("local terminal read via remote registry missing Core artifact hint %q:\n%s", wantHint, regReadRes.Text)
	}
	if strings.Contains(regReadRes.Text, logPath) {
		t.Fatalf("local terminal read via remote registry leaked Core host path %q:\n%s", logPath, regReadRes.Text)
	}

	// 3c. Reading truncated output of the SAME local terminal after switching active env to remote
	// via Service.Resolve (without ctx override or bash) MUST ALSO use remoteCoreArtifactHint!
	activeRemote.Store(true)
	switchedReadRes, err := tt.ExecuteJSON(context.Background(), readFromZeroArgs)
	if err != nil {
		t.Fatalf("switched-env read: %v", err)
	}
	if !strings.Contains(switchedReadRes.Text, wantHint) {
		t.Fatalf("local terminal read after remote switch missing Core artifact hint %q:\n%s", wantHint, switchedReadRes.Text)
	}
	if strings.Contains(switchedReadRes.Text, logPath) {
		t.Fatalf("local terminal read after remote switch leaked Core host path %q:\n%s", logPath, switchedReadRes.Text)
	}
}

func TestMissingRemoteDriverCannotSelectLocal(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewBash(BashOptions{WorkingDir: dir, EnvID: "missing"}); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("bash: %v", err)
	}
	if _, err := NewFilesystemSuite(FilesystemOptions{WorkingDir: dir, EnvID: "missing"}); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("filesystem: %v", err)
	}
}
