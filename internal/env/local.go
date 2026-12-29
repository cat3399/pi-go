package env

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pty "github.com/aymanbagabas/go-pty"
	"github.com/cat3399/pi-go/internal/fileio"
)

const localPostExitIdleGrace = 100 * time.Millisecond

// LocalDriver executes commands, PTYs, and FileIO directly on the local host.
// When AllowedRoots is configured (e.g., when backing a WorkerClient), all
// filesystem paths and working directories are strictly confined to those roots.
type LocalDriver struct {
	mu              sync.RWMutex
	cfg             Config
	fallbackCWD     string
	allowedRoots    []string
	hubAllowedRoots []string
	homeDir         string
	fileIO          *localFileIO
}

// ValidateWorkerPaths checks the local paths exposed by a managed worker.
// Use the same physical path restrictions as a live file operation.
func ValidateWorkerPaths(ctx context.Context, cwd string, roots []string, shell string) error {
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("%w: expected an absolute working directory", ErrInvalidConfig)
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			return fmt.Errorf("%w: expected an absolute root %q", ErrInvalidConfig, root)
		}
	}
	local := NewLocalDriverWithRoots(Config{ID: LocalID}, roots)
	defer local.Close()
	for _, path := range append([]string{cwd}, roots...) {
		if _, err := ResolveTarget(ctx, local, "", path); err != nil {
			return err
		}
	}
	if shell != "" && (!filepath.IsAbs(shell) || !executableAt(shell)) {
		return fmt.Errorf("%w: invalid shell executable %q", ErrInvalidConfig, shell)
	}
	return nil
}

// NewLocalDriver creates an in-process LocalDriver.
func NewLocalDriver(cfg Config) *LocalDriver {
	var roots []string
	if cfg.Worker != nil && len(cfg.Worker.AllowedRoots) > 0 {
		roots = cfg.Worker.AllowedRoots
	}
	return NewLocalDriverWithRoots(cfg, roots)
}

// NewLocalDriverWithRoots creates an in-process LocalDriver confined to allowedRoots
// when allowedRoots is non-empty.
func NewLocalDriverWithRoots(cfg Config, allowedRoots []string) *LocalDriver {
	cloned := cfg.Clone()
	if strings.TrimSpace(cloned.ID) == "" {
		cloned.ID = LocalID
	}
	if cloned.Driver == "" {
		cloned.Driver = DriverLocal
	}
	if strings.TrimSpace(cloned.Name) == "" {
		if cloned.ID == LocalID {
			cloned.Name = "Local"
		} else {
			cloned.Name = cloned.ID
		}
	}
	home, _ := os.UserHomeDir()
	normalizedRoots := normalizeAllowedRoots(allowedRoots)
	d := &LocalDriver{
		cfg:          cloned,
		allowedRoots: normalizedRoots,
		homeDir:      home,
	}
	d.fileIO = &localFileIO{driver: d}
	return d
}

func normalizeAllowedRoots(roots []string) []string {
	if len(roots) == 0 {
		return nil
	}
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		if resolved, err := resolvePathWithExistingAncestor(abs); err == nil {
			abs = resolved
		}
		out = append(out, filepath.Clean(abs))
	}
	return out
}

func (d *LocalDriver) ID() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg.ID
}

func (d *LocalDriver) Kind() DriverKind {
	return DriverLocal
}

func (d *LocalDriver) PathStyle() PathStyle {
	return LocalPathStyle()
}

func (d *LocalDriver) setFallbackCWD(cwd string) {
	d.mu.Lock()
	d.fallbackCWD = cwd
	d.mu.Unlock()
}

func (d *LocalDriver) setHubAllowedRoots(roots []string) {
	normalized := normalizeAllowedRoots(roots)
	d.mu.Lock()
	d.hubAllowedRoots = normalized
	d.mu.Unlock()
}

func (d *LocalDriver) SnapshotInfo() Info {
	d.mu.RLock()
	cfg := d.cfg.Redacted()
	fallbackCWD := d.fallbackCWD
	cliRoots := append([]string(nil), d.allowedRoots...)
	hubRoots := append([]string(nil), d.hubAllowedRoots...)
	home := d.homeDir
	d.mu.RUnlock()

	defaultCWD := cfg.DefaultCWD
	if defaultCWD == "" {
		defaultCWD = fallbackCWD
	}
	if defaultCWD == "" {
		defaultCWD = pickAllowedDefaultRoot(cliRoots, hubRoots)
	}
	if defaultCWD == "" {
		if wd, err := os.Getwd(); err == nil {
			defaultCWD = wd
		}
	}
	return Info{
		ID:          cfg.ID,
		Name:        cfg.Name,
		Description: cfg.Description,
		Driver:      DriverLocal,
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		PathStyle:   LocalPathStyle(),
		DefaultCWD:  defaultCWD,
		HomeDir:     home,
		Status:      StatusOnline,
		Capabilities: Capabilities{
			Exec:   true,
			FileIO: true,
			PTY:    true,
			Search: true,
		},
		Config: cfg,
	}
}

func pickAllowedDefaultRoot(cliRoots, hubRoots []string) string {
	style := LocalPathStyle()
	switch {
	case len(cliRoots) > 0 && len(hubRoots) > 0:
		for _, hr := range hubRoots {
			if pathWithinAny(style, cliRoots, hr) {
				return hr
			}
		}
		for _, cr := range cliRoots {
			if pathWithinAny(style, hubRoots, cr) {
				return cr
			}
		}
		return ""
	case len(hubRoots) > 0:
		return hubRoots[0]
	case len(cliRoots) > 0:
		return cliRoots[0]
	default:
		return ""
	}
}

func pathWithinAny(style PathStyle, roots []string, candidate string) bool {
	for _, root := range roots {
		if PathWithin(style, root, candidate) {
			return true
		}
	}
	return false
}

func (d *LocalDriver) Ping(ctx context.Context) (Info, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return d.SnapshotInfo(), interruptedErr(ctx)
		}
	}
	return d.SnapshotInfo(), nil
}

func (d *LocalDriver) Close() error {
	return nil
}

func (d *LocalDriver) FileIO() FileIO {
	return d.fileIO
}

func (d *LocalDriver) buildLocalEnv(inheritHostEnv bool, baseEnv []string, overlay []string, unsetEnv []string) []string {
	d.mu.RLock()
	cfgEnv := d.cfg.Env
	d.mu.RUnlock()

	foldCase := runtime.GOOS == "windows"
	var base []string
	switch {
	case baseEnv != nil && inheritHostEnv:
		base = append(os.Environ(), baseEnv...)
	case baseEnv != nil:
		base = append([]string(nil), baseEnv...)
	default:
		base = os.Environ()
	}
	if len(cfgEnv) > 0 {
		base = append(base, mergeEnvOverlays(cfgEnv, nil, foldCase)...)
	}
	base = dedupeEnv(base, foldCase)
	if len(unsetEnv) > 0 {
		base = filterUnsetEnv(base, unsetEnv, foldCase)
	}
	if len(overlay) > 0 {
		base = dedupeEnv(append(base, overlay...), foldCase)
	}
	if base == nil {
		return []string{}
	}
	return base
}

func (d *LocalDriver) resolveLocalWorkingDir(requested string) (string, error) {
	d.mu.RLock()
	defaultCWD := d.cfg.DefaultCWD
	fallbackCWD := d.fallbackCWD
	cliRoots := append([]string(nil), d.allowedRoots...)
	hubRoots := append([]string(nil), d.hubAllowedRoots...)
	d.mu.RUnlock()

	hasConstraints := len(cliRoots) > 0 || len(hubRoots) > 0
	wd := requested
	if wd == "" {
		wd = defaultCWD
	}
	if wd == "" {
		wd = fallbackCWD
	}
	if wd == "" && hasConstraints {
		wd = pickAllowedDefaultRoot(cliRoots, hubRoots)
		if wd == "" {
			return "", fmt.Errorf("%w: no working directory satisfies both worker and hub allowed roots", ErrAccessDenied)
		}
	}
	if wd == "" {
		return "", nil
	}
	abs, err := filepath.Abs(wd)
	if err != nil {
		return "", err
	}
	if err := d.checkPathAllowed(abs, true); err != nil {
		return "", err
	}
	return abs, nil
}

func (d *LocalDriver) checkPathAllowed(target string, followLeaf bool) error {
	d.mu.RLock()
	cliRoots := d.allowedRoots
	hubRoots := d.hubAllowedRoots
	d.mu.RUnlock()
	if len(cliRoots) == 0 && len(hubRoots) == 0 {
		return nil
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAccessDenied, err)
	}
	abs = filepath.Clean(abs)

	var candidate string
	if followLeaf {
		resolved, err := resolvePathWithExistingAncestor(abs)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrAccessDenied, err)
		}
		candidate = resolved
	} else {
		parent := filepath.Dir(abs)
		resolvedParent, err := resolvePathWithExistingAncestor(parent)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrAccessDenied, err)
		}
		candidate = filepath.Join(resolvedParent, filepath.Base(abs))
	}

	style := LocalPathStyle()
	if len(cliRoots) > 0 && !pathWithinAny(style, cliRoots, candidate) {
		return fmt.Errorf("%w: path %q is outside allowed roots", ErrAccessDenied, target)
	}
	if len(hubRoots) > 0 && !pathWithinAny(style, hubRoots, candidate) {
		return fmt.Errorf("%w: path %q is outside hub allowed roots", ErrAccessDenied, target)
	}
	return nil
}

func resolvePathWithExistingAncestor(absPath string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		return filepath.Clean(resolved), nil
	}
	var tail []string
	cur := absPath
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(absPath), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

func (d *LocalDriver) Exec(ctx context.Context, req ExecRequest, sink OutputSink) (ExitStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExitStatus{}, interruptedErr(ctx)
	}

	workDir, err := d.resolveLocalWorkingDir(req.WorkingDir)
	if err != nil {
		return ExitStatus{}, err
	}
	envSlice := d.buildLocalEnv(req.InheritHostEnv, req.BaseEnv, req.EnvOverlay, req.UnsetEnv)

	var cmd *exec.Cmd
	if len(req.Args) > 0 {
		if strings.TrimSpace(req.Args[0]) == "" {
			return ExitStatus{}, fmt.Errorf("%w: exec args[0] is empty", ErrInvalidConfig)
		}
		cmd = exec.Command(req.Args[0], req.Args[1:]...)
	} else {
		d.mu.RLock()
		cfgShell := d.cfg.ShellPath
		cfgPrefix := d.cfg.CommandPrefix
		d.mu.RUnlock()

		shellPath, prefix := req.shellOptions(cfgShell, cfgPrefix)
		commandStr := prependCommandPrefix(prefix, req.Command)

		shell, err := resolveShell(shellPath, workDir, envSlice)
		if err != nil {
			return ExitStatus{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		if shell.commandOnStdin {
			cmd = exec.Command(shell.path, shell.arguments...)
			cmd.Stdin = strings.NewReader(commandStr + "\n")
		} else {
			cmd = exec.Command(shell.path, append(shell.arguments, commandStr)...)
		}
	}
	cmd.Dir = workDir
	cmd.Env = envSlice

	return runLocalCmdStreaming(ctx, cmd, sink, req.StdoutOnly)
}

// localProcessTree is the platform-owned lifetime handle for a started shell
// and every descendant that remains in its controllable process tree. On a
// normal successful return release must leave background descendants alone;
// terminate is used only for cancellation or execution failure.
type localProcessTree interface {
	terminate() error
	settleTermination() error
	release() error
}

type localPipeEventKind uint8

const (
	localPipeData localPipeEventKind = iota + 1
	localPipeEOF
	localPipeErr
)

type localPipeEvent struct {
	stream int
	kind   localPipeEventKind
	data   []byte
	err    error
}

type localWaitResult struct {
	status ExitStatus
	err    error
}

func runLocalCmdStreaming(ctx context.Context, cmd *exec.Cmd, sink OutputSink, stdoutOnly bool) (ExitStatus, error) {
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return ExitStatus{}, fmt.Errorf("create stdout pipe: %w", err)
	}
	var stderrR, stderrW *os.File
	if stdoutOnly {
		cmd.Stderr = io.Discard
	} else {
		stderrR, stderrW, err = os.Pipe()
		if err != nil {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			return ExitStatus{}, fmt.Errorf("create stderr pipe: %w", err)
		}
		cmd.Stderr = stderrW
	}
	cmd.Stdout = stdoutW

	if err := ctx.Err(); err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		if stderrR != nil {
			_ = stderrR.Close()
			_ = stderrW.Close()
		}
		return ExitStatus{}, interruptedErr(ctx)
	}

	tree, err := startLocalProcess(cmd)
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		if stderrR != nil {
			_ = stderrR.Close()
			_ = stderrW.Close()
		}
		return ExitStatus{}, err
	}
	_ = stdoutW.Close()
	if stderrW != nil {
		_ = stderrW.Close()
	}

	events := make(chan localPipeEvent, 32)
	stopReaders := make(chan struct{})
	var closeOnce sync.Once
	var readersWG sync.WaitGroup
	var lastActivity atomic.Int64
	epoch := time.Now()
	markLocalActivity(&lastActivity, time.Since(epoch))

	if stdoutOnly {
		readersWG.Add(1)
		go pumpLocalPipe(1, stdoutR, events, stopReaders, &readersWG, &lastActivity, epoch)
	} else {
		readersWG.Add(2)
		go pumpLocalPipe(1, stdoutR, events, stopReaders, &readersWG, &lastActivity, epoch)
		go pumpLocalPipe(2, stderrR, events, stopReaders, &readersWG, &lastActivity, epoch)
	}

	waited := make(chan localWaitResult, 1)
	go func() {
		waitErr := cmd.Wait()
		waited <- interpretLocalWait(waitErr, cmd.ProcessState)
	}()

	closeReaders := func() {
		closeOnce.Do(func() {
			close(stopReaders)
			_ = stdoutR.Close()
			if stderrR != nil {
				_ = stderrR.Close()
			}
		})
		readersWG.Wait()
	}

	var (
		status      ExitStatus
		exited      bool
		stdoutDone  bool
		stderrDone  = stdoutOnly
		interrupted error
		sinkErr     error
		waitErr     error
		idleTimer   *time.Timer
		idleTimerC  <-chan time.Time
		ctxDone     = ctx.Done()
	)

	stopIdle := func() {
		if idleTimer == nil {
			idleTimerC = nil
			return
		}
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimerC = nil
	}
	armIdle := func(delay time.Duration) {
		if delay <= 0 {
			delay = time.Nanosecond
		}
		if idleTimer == nil {
			idleTimer = time.NewTimer(delay)
		} else {
			stopIdle()
			idleTimer.Reset(delay)
		}
		idleTimerC = idleTimer.C
	}
	var terminationErr error
	terminated := false
	terminate := func() {
		terminated = true
		terminationErr = errors.Join(terminationErr, tree.terminate())
	}
	observeCancel := func() {
		if ctx.Err() == nil || interrupted != nil || sinkErr != nil {
			return
		}
		interrupted = interruptedErr(ctx)
		ctxDone = nil
		terminate()
	}
	finish := func() (ExitStatus, error) {
		stopIdle()
		observeCancel()
		closeReaders()
		observeCancel()
		if terminated {
			terminationErr = errors.Join(terminationErr, tree.settleTermination())
		}
		cleanupErr := errors.Join(terminationErr, tree.release())
		switch {
		case sinkErr != nil:
			return status, errors.Join(sinkErr, cleanupErr)
		case interrupted != nil:
			return status, errors.Join(interrupted, cleanupErr)
		case waitErr != nil:
			return status, errors.Join(waitErr, cleanupErr)
		default:
			return status, cleanupErr
		}
	}
	handleEvent := func(ev localPipeEvent) {
		switch ev.kind {
		case localPipeData:
			if sinkErr == nil && interrupted == nil {
				if err := callOutputSink(sink, ev.data); err != nil {
					sinkErr = err
					terminate()
				}
			}
			if exited && interrupted == nil && sinkErr == nil && waitErr == nil {
				markLocalActivity(&lastActivity, time.Since(epoch))
				armIdle(localPostExitIdleGrace)
			}
		case localPipeEOF:
			if ev.stream == 1 {
				stdoutDone = true
			} else {
				stderrDone = true
			}
		case localPipeErr:
			if sinkErr == nil && interrupted == nil {
				sinkErr = ev.err
				terminate()
			}
		}
	}

	for {
		if exited && ((stdoutDone && stderrDone) || interrupted != nil || sinkErr != nil || waitErr != nil) {
			return finish()
		}
		select {
		case ev := <-events:
			handleEvent(ev)
		case wr := <-waited:
			exited = true
			status = wr.status
			if interrupted != nil || sinkErr != nil {
				// Re-sweep process group after parent exit to catch forked children.
				terminate()
			}
			if wr.err != nil && interrupted == nil && sinkErr == nil {
				waitErr = wr.err
			}
			if interrupted == nil && sinkErr == nil && waitErr == nil && !(stdoutDone && stderrDone) {
				markLocalActivity(&lastActivity, time.Since(epoch))
				armIdle(localPostExitIdleGrace)
			}
		case <-ctxDone:
			observeCancel()
		case <-idleTimerC:
			draining := true
			for draining {
				select {
				case ev := <-events:
					handleEvent(ev)
				default:
					draining = false
				}
			}
			if (stdoutDone && stderrDone) || interrupted != nil || sinkErr != nil || waitErr != nil {
				return finish()
			}
			quiet := time.Since(epoch) - time.Duration(lastActivity.Load())
			if quiet < localPostExitIdleGrace {
				armIdle(localPostExitIdleGrace - quiet)
				continue
			}
			return finish()
		}
	}
}

func pumpLocalPipe(
	stream int,
	r *os.File,
	events chan<- localPipeEvent,
	stop <-chan struct{},
	wg *sync.WaitGroup,
	lastActivity *atomic.Int64,
	epoch time.Time,
) {
	defer wg.Done()
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			markLocalActivity(lastActivity, time.Since(epoch))
			ev := localPipeEvent{stream: stream, kind: localPipeData, data: append([]byte(nil), buf[:n]...)}
			select {
			case events <- ev:
			case <-stop:
				return
			}
		}
		if err == nil {
			continue
		}
		ev := localPipeEvent{stream: stream, kind: localPipeEOF}
		if !errors.Is(err, io.EOF) {
			select {
			case <-stop:
				return
			default:
				ev.kind = localPipeErr
				ev.err = err
			}
		}
		select {
		case events <- ev:
		case <-stop:
		}
		return
	}
}

func markLocalActivity(target *atomic.Int64, elapsed time.Duration) {
	v := int64(elapsed)
	for {
		cur := target.Load()
		if cur >= v || target.CompareAndSwap(cur, v) {
			return
		}
	}
}

func interpretLocalWait(waitErr error, state *os.ProcessState) localWaitResult {
	status := ExitStatus{}
	if state != nil {
		code := state.ExitCode()
		if code >= 0 {
			status = ExitStatus{Code: code, HasCode: true}
		}
	}
	if waitErr == nil {
		return localWaitResult{status: status}
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return localWaitResult{status: status}
	}
	return localWaitResult{status: status, err: waitErr}
}

func (d *LocalDriver) OpenPTY(ctx context.Context, opts PTYOptions) (PTYSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, interruptedErr(ctx)
	}

	workDir, err := d.resolveLocalWorkingDir(opts.WorkingDir)
	if err != nil {
		return nil, err
	}

	d.mu.RLock()
	cfgShell := d.cfg.ShellPath
	d.mu.RUnlock()

	shellPath := opts.ShellPath
	if shellPath == "" {
		shellPath = cfgShell
	}

	envSlice := d.buildLocalEnv(opts.InheritHostEnv, opts.BaseEnv, opts.EnvOverlay, opts.UnsetEnv)
	if envLookup(envSlice, "TERM", runtime.GOOS == "windows") == "" {
		envSlice = append(envSlice, "TERM=xterm-256color")
	}

	shell, shellArgs, err := resolveLocalPTYShell(shellPath, envSlice)
	if err != nil {
		return nil, err
	}

	return startLocalPTYCommand(shell, shellArgs, workDir, envSlice, opts.Cols, opts.Rows)
}

type localPTYSession struct {
	term      pty.Pty
	cmd       *pty.Cmd
	waitDone  chan struct{}
	waitRes   localWaitResult
	closeOnce sync.Once
	closeErr  error
}

func startLocalPTYCommand(bin string, args []string, workDir string, envSlice []string, cols, rows int) (*localPTYSession, error) {
	term, err := pty.New()
	if err != nil {
		return nil, fmt.Errorf("open PTY: %w", err)
	}
	prepared, err := prepareLocalPTY(term)
	if err != nil {
		_ = term.Close()
		return nil, err
	}
	term = prepared

	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	if err := term.Resize(cols, rows); err != nil {
		_ = term.Close()
		return nil, err
	}

	cmd := term.Command(bin, args...)
	cmd.Dir = workDir
	cmd.Env = envSlice
	err = cmd.Start()
	if err != nil {
		_ = term.Close()
		return nil, fmt.Errorf("start PTY command: %w", err)
	}
	closePTYSlaveAfterStart(term)

	sess := &localPTYSession{
		term:     term,
		cmd:      cmd,
		waitDone: make(chan struct{}),
	}
	go func() {
		waitErr := cmd.Wait()
		sess.waitRes = interpretLocalWait(waitErr, cmd.ProcessState)
		close(sess.waitDone)
	}()
	return sess, nil
}

func (s *localPTYSession) Read(p []byte) (int, error) {
	return s.term.Read(p)
}

func (s *localPTYSession) Write(p []byte) (int, error) {
	return s.term.Write(p)
}

func (s *localPTYSession) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("%w: invalid PTY size %dx%d", ErrInvalidConfig, cols, rows)
	}
	return s.term.Resize(cols, rows)
}

func (s *localPTYSession) Wait() (ExitStatus, error) {
	<-s.waitDone
	return s.waitRes.status, s.waitRes.err
}

func (s *localPTYSession) Close() error {
	s.closeOnce.Do(func() {
		select {
		case <-s.waitDone:
		default:
			terminateLocalPTY(s.term, s.cmd.Process)
		}
		s.closeErr = s.term.Close()
		select {
		case <-s.waitDone:
		case <-time.After(2 * time.Second):
		}
	})
	return s.closeErr
}

type localFileIO struct {
	driver *LocalDriver
}

func (f *localFileIO) resolvePath(path string, followLeaf bool) (string, error) {
	if path == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if err := f.driver.checkPathAllowed(abs, followLeaf); err != nil {
		return "", err
	}
	return abs, nil
}

func (f *localFileIO) Stat(ctx context.Context, path string) (FileInfo, error) {
	if ctx != nil && ctx.Err() != nil {
		return FileInfo{}, interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, true)
	if err != nil {
		return FileInfo{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return FileInfo{}, err
	}
	return fileInfoFromOS(abs, info, ""), nil
}

func (f *localFileIO) Lstat(ctx context.Context, path string) (FileInfo, error) {
	if ctx != nil && ctx.Err() != nil {
		return FileInfo{}, interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, false)
	if err != nil {
		return FileInfo{}, err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return FileInfo{}, err
	}
	target := ""
	if info.Mode()&os.ModeSymlink != 0 {
		target, _ = os.Readlink(abs)
	}
	return fileInfoFromOS(abs, info, target), nil
}

func (f *localFileIO) Readlink(ctx context.Context, path string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, false)
	if err != nil {
		return "", err
	}
	return os.Readlink(abs)
}

func (f *localFileIO) Realpath(ctx context.Context, path string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, true)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	if err := f.driver.checkPathAllowed(resolved, true); err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func (f *localFileIO) ReadDir(ctx context.Context, path string) ([]DirEntry, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, true)
	if err != nil {
		return nil, err
	}
	rawEntries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := make([]DirEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		if ctx != nil && ctx.Err() != nil {
			return nil, interruptedErr(ctx)
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		mode := info.Mode()
		out = append(out, DirEntry{
			Name:      entry.Name(),
			Path:      filepath.Join(abs, entry.Name()),
			Size:      info.Size(),
			Mode:      mode,
			ModTime:   info.ModTime(),
			IsDir:     mode.IsDir(),
			IsSymlink: mode&os.ModeSymlink != 0,
			IsRegular: mode.IsRegular(),
		})
	}
	return out, nil
}

func (f *localFileIO) OpenRead(ctx context.Context, path string) (io.ReadCloser, FileInfo, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, FileInfo{}, interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, true)
	if err != nil {
		return nil, FileInfo{}, err
	}
	file, info, err := openRegularLocalReadFile(abs)
	if err != nil {
		return nil, FileInfo{}, err
	}
	return file, fileInfoFromOS(abs, info, ""), nil
}

func (f *localFileIO) WriteAtomic(ctx context.Context, path string, r io.Reader, perm fs.FileMode, mode WriteMode) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, false)
	if err != nil {
		return err
	}
	if err := f.driver.checkPathAllowed(abs, true); err != nil {
		return err
	}
	if perm == 0 {
		perm = 0o644
	}
	dir := filepath.Dir(abs)
	tmp, err := os.CreateTemp(dir, ".pi-env-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm.Perm()); err != nil {
		return err
	}
	if r != nil {
		buf := make([]byte, 32*1024)
		for {
			if err := ctx.Err(); err != nil {
				return interruptedErr(ctx)
			}
			n, readErr := r.Read(buf)
			if n > 0 {
				if _, writeErr := tmp.Write(buf[:n]); writeErr != nil {
					return writeErr
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if mode == WriteCreate {
		// A hard link publishes the fully written inode iff the name is free.
		return os.Link(tmpPath, abs)
	}
	if err := os.Rename(tmpPath, abs); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (f *localFileIO) MkdirAll(ctx context.Context, path string, perm fs.FileMode) error {
	if ctx != nil && ctx.Err() != nil {
		return interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, true)
	if err != nil {
		return err
	}
	if perm == 0 {
		perm = 0o755
	}
	return os.MkdirAll(abs, perm.Perm())
}

func (f *localFileIO) Remove(ctx context.Context, path string) error {
	if ctx != nil && ctx.Err() != nil {
		return interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, false)
	if err != nil {
		return err
	}
	return os.Remove(abs)
}

func (f *localFileIO) RemoveAll(ctx context.Context, path string) error {
	if ctx != nil && ctx.Err() != nil {
		return interruptedErr(ctx)
	}
	abs, err := f.resolvePath(path, false)
	if err != nil {
		return err
	}
	return os.RemoveAll(abs)
}

func fileInfoFromOS(absPath string, info os.FileInfo, linkTarget string) FileInfo {
	mode := info.Mode()
	return FileInfo{
		Name:      info.Name(),
		Path:      absPath,
		Size:      info.Size(),
		Mode:      mode,
		ModTime:   info.ModTime(),
		IsDir:     mode.IsDir(),
		IsSymlink: mode&os.ModeSymlink != 0,
		IsRegular: mode.IsRegular(),
		Target:    linkTarget,
	}
}

func envLookup(env []string, name string, foldCase bool) string {
	val, _ := environmentValue(env, name, foldCase)
	return val
}

func openRegularLocalReadFile(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	file, err := fileio.OpenRegular(path, info)
	if errors.Is(err, fileio.ErrNotRegular) || errors.Is(err, fs.ErrInvalid) {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegularFile, path)
	}
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, opened, nil
}
