package env

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultDockerKillTimeout = 3 * time.Second

// DockerDriver executes commands, PTYs, and FileIO inside a running container
// via the local docker (or podman) CLI with zero in-container installation.
type DockerDriver struct {
	mu             sync.Mutex
	cfg            Config
	info           Info
	closed         bool
	onStatusChange func(Info)
}

// NewDockerDriver creates a lazy DockerDriver (zero process I/O at construction).
func NewDockerDriver(cfg Config) (*DockerDriver, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Driver != DriverDocker || cfg.Docker == nil {
		return nil, fmt.Errorf("%w: docker config is required", ErrInvalidConfig)
	}
	cloned := cfg.Clone()
	if strings.TrimSpace(cloned.Name) == "" {
		cloned.Name = cloned.ID
	}
	return &DockerDriver{
		cfg: cloned,
		info: Info{
			ID:          cloned.ID,
			Name:        cloned.Name,
			Description: cloned.Description,
			Driver:      DriverDocker,
			PathStyle:   PathStylePOSIX,
			DefaultCWD:  cloned.DefaultCWD,
			Status:      StatusOffline,
			Capabilities: Capabilities{
				Exec:   true,
				FileIO: true,
				PTY:    true,
				Search: true,
			},
			Config: cloned.Redacted(),
		},
	}, nil
}

func (d *DockerDriver) ID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.ID
}

func (d *DockerDriver) Kind() DriverKind {
	return DriverDocker
}

func (d *DockerDriver) PathStyle() PathStyle {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.info.PathStyle == "" {
		return PathStylePOSIX
	}
	return d.info.PathStyle
}

// SnapshotInfo returns cached driver metadata with ZERO process/network I/O.
func (d *DockerDriver) SnapshotInfo() Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.info
	out.Config = d.cfg.Redacted()
	return out
}

func (d *DockerDriver) Close() error {
	d.mu.Lock()
	d.closed = true
	d.info.Status = StatusOffline
	d.mu.Unlock()
	return nil
}

func (d *DockerDriver) binaryAndDockerConfig() (string, DockerConfig, Config) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cfg := d.cfg.Clone()
	dc := *cfg.Docker
	bin := strings.TrimSpace(dc.Binary)
	if bin == "" {
		bin = "docker"
	}
	return bin, dc, cfg
}

func (d *DockerDriver) cliEnv(dc DockerConfig) []string {
	envSlice := os.Environ()
	if host := strings.TrimSpace(dc.Host); host != "" {
		envSlice = dedupeEnv(append(envSlice, "DOCKER_HOST="+host), runtime.GOOS == "windows")
	}
	return envSlice
}

func (d *DockerDriver) ensureConnected(ctx context.Context) error {
	d.mu.Lock()
	online := d.info.Status == StatusOnline && !d.closed
	d.mu.Unlock()
	if online {
		return nil
	}
	_, err := d.Ping(ctx)
	return err
}

func (d *DockerDriver) Ping(ctx context.Context) (Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return d.SnapshotInfo(), interruptedErr(ctx)
	}
	bin, dc, _ := d.binaryAndDockerConfig()
	args := []string{"exec"}
	if u := strings.TrimSpace(dc.User); u != "" {
		args = append(args, "-u", u)
	}
	args = append(args, dc.Container, "sh", "-c", `uname -s; uname -m; printf '%s\n' "$HOME"; pwd`)

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = d.cliEnv(dc)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		d.mu.Lock()
		d.info.Status = StatusError
		d.info.LastError = err.Error()
		out := d.info
		out.Config = d.cfg.Redacted()
		cb := d.onStatusChange
		d.mu.Unlock()
		if cb != nil {
			cb(out)
		}
		return out, err
	}

	lines := strings.Split(strings.TrimRight(stdout.String(), "\r\n"), "\n")
	d.mu.Lock()
	if len(lines) >= 1 && strings.TrimSpace(lines[0]) != "" {
		osName, style := normalizeOS(lines[0])
		d.info.OS = osName
		d.info.PathStyle = style
	}
	if len(lines) >= 2 && strings.TrimSpace(lines[1]) != "" {
		d.info.Arch = normalizeArch(lines[1])
	}
	if len(lines) >= 3 && strings.TrimSpace(lines[2]) != "" {
		d.info.HomeDir = strings.TrimSpace(lines[2])
	}
	if len(lines) >= 4 && strings.TrimSpace(lines[3]) != "" && d.info.DefaultCWD == "" {
		d.info.DefaultCWD = strings.TrimSpace(lines[3])
	}
	d.info.Status = StatusOnline
	d.info.LastError = ""
	out := d.info
	out.Config = d.cfg.Redacted()
	cb := d.onStatusChange
	d.mu.Unlock()

	if cb != nil {
		cb(out)
	}
	return out, nil
}

func (d *DockerDriver) Exec(ctx context.Context, req ExecRequest, sink OutputSink) (ExitStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExitStatus{}, interruptedErr(ctx)
	}
	bin, dc, cfg := d.binaryAndDockerConfig()

	// CRITICAL SECURITY INVARIANT: Ignore req.InheritHostEnv and req.BaseEnv!
	// Only pass cfg.Env + req.EnvOverlay via -e K=V into the container.
	overlay := mergeEnvOverlays(cfg.Env, req.EnvOverlay, false)

	workDir := req.WorkingDir
	if workDir == "" {
		workDir = cfg.DefaultCWD
	}

	args := []string{"exec"}
	if u := strings.TrimSpace(dc.User); u != "" {
		args = append(args, "-u", u)
	}
	if workDir != "" {
		args = append(args, "-w", workDir)
	}
	for _, kv := range overlay {
		args = append(args, "-e", kv)
	}
	args = append(args, dc.Container)

	// Direct argv execution: bypass sh -c completely.
	if len(req.Args) > 0 {
		if strings.TrimSpace(req.Args[0]) == "" {
			return ExitStatus{}, fmt.Errorf("%w: exec args[0] is empty", ErrInvalidConfig)
		}
		args = append(args, req.Args...)
		cmd := exec.Command(bin, args...)
		cmd.Env = d.cliEnv(dc)
		configureExecProcessGroup(cmd)
		return runLocalCmdStreaming(ctx, cmd, sink, req.StdoutOnly)
	}

	shellPath := req.ShellPath
	if shellPath == "" {
		shellPath = cfg.ShellPath
	}
	if shellPath == "" {
		shellPath = "sh"
	}
	prefix := req.CommandPrefix
	if prefix == "" {
		prefix = cfg.CommandPrefix
	}
	fullCmd := prependCommandPrefix(prefix, req.Command)
	token := generatePGIDToken()
	script := buildPGIDWrappedCommand(token, "", nil, fullCmd)
	launcher := buildIsolatedPOSIXLauncher(shellPath, script)
	args = append(args, "sh", "-c", launcher)

	cmd := exec.Command(bin, args...)
	cmd.Env = d.cliEnv(dc)
	configureExecProcessGroup(cmd)

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return ExitStatus{}, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return ExitStatus{}, fmt.Errorf("create stderr pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if err := cmd.Start(); err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return ExitStatus{}, err
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()

	tracker := newRemoteProcessTracker()
	var sinkMu sync.Mutex
	var sinkErr atomic.Pointer[error]
	cancelCh := make(chan struct{})
	var cancelOnce sync.Once
	triggerCancel := func() {
		cancelOnce.Do(func() { close(cancelCh) })
	}

	safeSink := func(chunk []byte) error {
		sinkMu.Lock()
		defer sinkMu.Unlock()
		if sinkErr.Load() != nil {
			return *sinkErr.Load()
		}
		if err := callOutputSink(sink, chunk); err != nil {
			e := err
			sinkErr.Store(&e)
			triggerCancel()
			return err
		}
		return nil
	}

	var stderrSink OutputSink = safeSink
	if req.StdoutOnly {
		stderrSink = nil
	}
	stderrFilter := newPGIDFilterWriter(token, tracker, stderrSink)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := stdoutR.Read(buf)
			if n > 0 {
				if err := safeSink(append([]byte(nil), buf[:n]...)); err != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := stderrR.Read(buf)
			if n > 0 {
				if _, err := stderrFilter.Write(buf[:n]); err != nil {
					return
				}
			}
			if rErr != nil {
				_ = stderrFilter.Flush()
				return
			}
		}
	}()

	waitDone := make(chan struct{})
	waitCh := make(chan localWaitResult, 1)
	go func() {
		waitCh <- interpretLocalWait(cmd.Wait(), cmd.ProcessState)
		close(waitDone)
	}()

	var wr localWaitResult
	var interrupted error
	select {
	case wr = <-waitCh:
	case <-ctx.Done():
		interrupted = interruptedErr(ctx)
		target, _ := tracker.wait(defaultMarkerWaitTimeout, waitDone)
		d.killContainerProcess(bin, dc, target)
		_ = killProcessTree(cmd.Process)
		_ = stdoutR.Close()
		_ = stderrR.Close()
		wr = <-waitCh
	case <-cancelCh:
		target, _ := tracker.wait(defaultMarkerWaitTimeout, waitDone)
		d.killContainerProcess(bin, dc, target)
		_ = killProcessTree(cmd.Process)
		_ = stdoutR.Close()
		_ = stderrR.Close()
		wr = <-waitCh
	}

	_ = stdoutR.Close()
	_ = stderrR.Close()
	wg.Wait()

	if se := sinkErr.Load(); se != nil {
		return wr.status, *se
	}
	if interrupted != nil {
		return wr.status, interrupted
	}
	if ctx.Err() != nil {
		return wr.status, interruptedErr(ctx)
	}
	return wr.status, wr.err
}

func (d *DockerDriver) killContainerProcess(bin string, dc DockerConfig, target remoteProcessTarget) {
	killScript := buildProcessKillCommand(target)
	if killScript == "" {
		return
	}
	killCtx, cancel := context.WithTimeout(context.Background(), defaultDockerKillTimeout)
	defer cancel()
	args := []string{"exec"}
	if u := strings.TrimSpace(dc.User); u != "" {
		args = append(args, "-u", u)
	}
	args = append(args, dc.Container, "sh", "-c", killScript)
	killCmd := exec.CommandContext(killCtx, bin, args...)
	killCmd.Env = d.cliEnv(dc)
	_ = killCmd.Run()
}

func (d *DockerDriver) OpenPTY(ctx context.Context, opts PTYOptions) (PTYSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, interruptedErr(ctx)
	}
	bin, dc, cfg := d.binaryAndDockerConfig()

	// CRITICAL SECURITY INVARIANT: Ignore opts.InheritHostEnv and opts.BaseEnv!
	overlay := mergeEnvOverlays(cfg.Env, opts.EnvOverlay, false)
	if envLookup(overlay, "TERM", false) == "" {
		overlay = append(overlay, "TERM=xterm-256color")
	}

	workDir := opts.WorkingDir
	if workDir == "" {
		workDir = cfg.DefaultCWD
	}
	shellPath := opts.ShellPath
	if shellPath == "" {
		shellPath = cfg.ShellPath
	}

	args := []string{"exec", "-it"}
	if u := strings.TrimSpace(dc.User); u != "" {
		args = append(args, "-u", u)
	}
	if workDir != "" {
		args = append(args, "-w", workDir)
	}
	for _, kv := range overlay {
		args = append(args, "-e", kv)
	}
	args = append(args, dc.Container)
	if shellPath != "" {
		args = append(args, shellPath)
	} else {
		args = append(args, "sh", "-c", "if command -v bash >/dev/null 2>&1; then exec bash; else exec sh; fi")
	}

	envSlice := d.cliEnv(dc)
	if envLookup(envSlice, "TERM", runtime.GOOS == "windows") == "" {
		envSlice = append(envSlice, "TERM=xterm-256color")
	}
	return startLocalPTYCommand(bin, args, "", envSlice, opts.Cols, opts.Rows)
}

func (d *DockerDriver) FileIO() FileIO {
	return &posixShellFileIO{
		run:        d.runShellFileOp,
		streamRead: d.streamShellFileOp,
	}
}

func (d *DockerDriver) runShellFileOp(ctx context.Context, script string, stdin io.Reader, stdout io.Writer, stderr io.Writer) (ExitStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExitStatus{}, interruptedErr(ctx)
	}
	bin, dc, _ := d.binaryAndDockerConfig()
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	if u := strings.TrimSpace(dc.User); u != "" {
		args = append(args, "-u", u)
	}
	args = append(args, dc.Container, "sh", "-c", script)

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = d.cliEnv(dc)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return ExitStatus{}, interruptedErr(ctx)
	}
	wr := interpretLocalWait(err, cmd.ProcessState)
	return wr.status, wr.err
}

func (d *DockerDriver) streamShellFileOp(ctx context.Context, script string) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, interruptedErr(ctx)
	}
	bin, dc, _ := d.binaryAndDockerConfig()
	args := []string{"exec"}
	if u := strings.TrimSpace(dc.User); u != "" {
		args = append(args, "-u", u)
	}
	args = append(args, dc.Container, "sh", "-c", script)

	cmdCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cmdCtx, bin, args...)
	cmd.Env = d.cliEnv(dc)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &dockerStreamReadCloser{
		r:      stdout,
		cmd:    cmd,
		cancel: cancel,
		stderr: &stderrBuf,
	}, nil
}

type dockerStreamReadCloser struct {
	r         io.ReadCloser
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	stderr    *bytes.Buffer
	closeOnce sync.Once
	closeErr  error
}

func (s *dockerStreamReadCloser) Read(p []byte) (int, error) {
	return s.r.Read(p)
}

func (s *dockerStreamReadCloser) Close() error {
	s.closeOnce.Do(func() {
		_ = s.r.Close()
		s.cancel()
		err := s.cmd.Wait()
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) && !errors.Is(err, context.Canceled) {
				s.closeErr = err
			}
		}
	})
	return s.closeErr
}
