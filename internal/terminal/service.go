package terminal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
)

var strippedSessionEnvironment = map[string]struct{}{
	"PI_EXECUTABLE":        {},
	"PI_SESSION_ID":        {},
	"PI_SESSION_FILE":      {},
	"PI_SESSION_ENDPOINT":  {},
	"PI_SESSION_TOKEN":     {},
	"PI_SESSION_AGENT_DIR": {},
	"PI_ENVIRONMENT_ID":    {},
	"PI_PROVIDER":          {},
	"PI_MODEL":             {},
	"PI_REASONING_LEVEL":   {},
}

// remoteStrippedSessionEnvironment lists Core-host-local paths and loopback
// session credentials that must never be forwarded to a remote environment.
var remoteStrippedSessionEnvironment = map[string]struct{}{
	"PI_EXECUTABLE":        {},
	"PI_SESSION_FILE":      {},
	"PI_SESSION_ENDPOINT":  {},
	"PI_SESSION_TOKEN":     {},
	"PI_SESSION_AGENT_DIR": {},
}

func strippedSessionEnvKeys() []string {
	keys := make([]string, 0, len(strippedSessionEnvironment))
	for k := range strippedSessionEnvironment {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type Service struct {
	mu        sync.Mutex
	options   Options
	terminals map[string]*terminal
	closed    bool
	starting  int
	startup   sync.WaitGroup
}

// New is lazy: it allocates neither a shell nor an artifact until Open.
func New(options Options) *Service {
	if options.Environment != nil {
		options.Environment = append([]string{}, options.Environment...)
	}
	return &Service{options: options, terminals: make(map[string]*terminal)}
}

type span struct {
	start, end int64
	actor      Actor
}

type terminal struct {
	mu          sync.Mutex
	info        Info
	pty         env.PTYSession
	isLocal     bool
	log         *os.File
	buffer      []byte
	base, end   int64
	spans       []span
	actor       Actor
	agentCursor int64
	changed     chan struct{}
	done        chan struct{}
	readDone    chan struct{}
	inputGate   chan struct{}
	agentGate   chan struct{}
	stopOnce    sync.Once
	closeOnce   sync.Once
	closeDone   chan struct{}
}

// ActiveEnvironmentID returns the normalized environment ID currently resolved
// for newly opened terminals, without performing network I/O.
func (s *Service) ActiveEnvironmentID() string {
	if s == nil {
		return env.LocalID
	}
	defaults := Defaults{
		Env:           s.options.Env,
		EnvironmentID: s.options.EnvironmentID,
	}
	if s.options.Resolve != nil {
		if resolved, err := s.options.Resolve(); err == nil {
			defaults = resolved
		}
	}
	if defaults.EnvironmentID != "" {
		return env.NormalizeID(defaults.EnvironmentID)
	}
	if defaults.Env != nil {
		if id := strings.TrimSpace(defaults.Env.ID()); id != "" {
			return env.NormalizeID(id)
		}
		if defaults.Env.Kind() != env.DriverLocal {
			return string(defaults.Env.Kind())
		}
	}
	if s.options.EnvironmentID != "" {
		return env.NormalizeID(s.options.EnvironmentID)
	}
	return env.LocalID
}

// Do projects the stream for a model. View projects the same stream as raw
// bytes for a surface. The actor is selected by the caller, never by tool input.
func (s *Service) Do(ctx context.Context, req Request, actor Actor) (Result, error) {
	return s.execute(ctx, req, actor, false)
}

func (s *Service) View(ctx context.Context, req Request) (Result, error) {
	return s.execute(ctx, req, User, true)
}

func (s *Service) execute(ctx context.Context, req Request, actor Actor, raw bool) (Result, error) {
	if s == nil {
		return Result{}, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, MaxWait)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := validate(req); err != nil {
		return Result{}, err
	}
	if req.Action == List {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return Result{}, ErrClosed
		}
		items := make([]Info, 0, len(s.terminals))
		for _, t := range s.terminals {
			items = append(items, t.snapshot())
		}
		sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
		return Result{Terminals: items}, nil
	}
	var t *terminal
	var err error
	if req.Action == Open {
		t, err = s.open(ctx, req, actor)
	} else {
		s.mu.Lock()
		if s.closed {
			err = ErrClosed
		} else {
			t = s.terminals[req.ID]
			if t == nil {
				err = ErrNotFound
			}
		}
		s.mu.Unlock()
	}
	if err != nil {
		return Result{}, err
	}
	// Serialize the model's implicit cursor. Explicit surface cursors never
	// acquire this gate and remain live while the Agent waits for output.
	if !raw {
		select {
		case t.agentGate <- struct{}{}:
			defer func() { <-t.agentGate }()
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	if req.Action == Close {
		t.stop("")
		select {
		case <-t.done:
		case <-time.After(settleTimeout):
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		info := t.snapshot()
		return Result{Terminal: &info}, nil
	}
	if req.Action == Resize {
		if err := t.pty.Resize(req.Cols, req.Rows); err != nil {
			return Result{}, err
		}
		t.mu.Lock()
		t.info.Cols, t.info.Rows = req.Cols, req.Rows
		t.mu.Unlock()
		info := t.snapshot()
		return Result{Terminal: &info}, nil
	}
	t.mu.Lock()
	after := t.agentCursor
	if raw {
		after = 0
	}
	if req.After != nil {
		after = *req.After
	}
	if req.Action == Run || req.Action == Write || req.Action == Interrupt {
		after = t.end
	}
	t.mu.Unlock()
	input := ""
	switch req.Action {
	case Run:
		input = req.Command + "\n"
	case Write:
		input = req.Input
	case Interrupt:
		input = "\x03"
	}
	if input != "" {
		if err := t.write(ctx, input, actor); err != nil {
			return Result{}, err
		}
	}
	result, err := t.read(ctx, req, after, raw)
	if !raw && err == nil {
		t.mu.Lock()
		t.agentCursor = result.Cursor
		t.mu.Unlock()
	}
	return result, err
}

func validate(req Request) error {
	switch req.Action {
	case Open, Run, Read, Write, Resize, Interrupt, Close, List:
	default:
		return fmt.Errorf("unknown terminal action %q", req.Action)
	}
	if req.Action != List && req.Action != Open && strings.TrimSpace(req.ID) == "" {
		return errors.New("terminal id is required")
	}
	if req.Action == Run && strings.TrimSpace(req.Command) == "" {
		return errors.New("command is required")
	}
	if len(req.Command)+1 > MaxInputBytes || len(req.Input) > MaxInputBytes {
		return fmt.Errorf("terminal input exceeds %d bytes", MaxInputBytes)
	}
	if len(req.Title) > 120 {
		return errors.New("terminal title exceeds 120 bytes")
	}
	if req.Wait != nil && (*req.Wait < 0 || *req.Wait > MaxWait) {
		return fmt.Errorf("wait must be between 0 and %s", MaxWait)
	}
	if req.MaxBytes < 0 || req.MaxBytes > MaxOutputBytes || req.MaxLines < 0 || req.MaxLines > MaxOutputLines {
		return fmt.Errorf("output limits exceed %d bytes / %d lines", MaxOutputBytes, MaxOutputLines)
	}
	if req.After != nil && *req.After < 0 {
		return errors.New("cursor must be nonnegative")
	}
	if req.Mode != "" && req.Mode != "since" && req.Mode != "tail" && req.Mode != "follow" {
		return errors.New("mode must be since, tail, or follow")
	}
	if req.Cols < 0 || req.Cols > 500 || req.Rows < 0 || req.Rows > 300 {
		return errors.New("terminal size exceeds 500 columns / 300 rows")
	}
	if req.Action == Resize && (req.Cols < 2 || req.Rows < 2) {
		return errors.New("terminal size must be at least 2 columns / rows")
	}
	for key, value := range req.Environment {
		if key == "" || strings.Contains(key, "=") || !utf8.ValidString(key) || strings.IndexByte(key, 0) >= 0 {
			return fmt.Errorf("invalid terminal environment key %q", key)
		}
		if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
			return fmt.Errorf("invalid terminal environment value for %q", key)
		}
	}
	return nil
}

func (s *Service) open(ctx context.Context, req Request, actor Actor) (*terminal, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	active := s.starting
	for _, item := range s.terminals {
		if item.snapshot().State == "running" {
			active++
		}
	}
	if active >= maxTerminals {
		s.mu.Unlock()
		return nil, fmt.Errorf("session terminal limit (%d) reached", maxTerminals)
	}
	s.starting++
	s.startup.Add(1)
	s.mu.Unlock()
	type opened struct {
		terminal *terminal
		err      error
	}
	ready := make(chan opened)
	go func() {
		defer s.startup.Done()
		t, err := s.start(ctx, req, actor)
		s.mu.Lock()
		s.starting--
		closed := s.closed
		if err == nil && !closed && ctx.Err() == nil {
			s.pruneLocked()
			s.terminals[t.info.ID] = t
		}
		s.mu.Unlock()
		if closed && err == nil {
			err = ErrClosed
		}
		cleanup := err != nil
		select {
		case ready <- opened{t, err}:
		case <-ctx.Done():
			cleanup = true
		}
		if cleanup && t != nil {
			t.stop("")
			<-t.done
			<-t.readDone
			<-t.closeDone
		}
	}()
	select {
	case result := <-ready:
		return result.terminal, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Retain a bounded set of exited terminals for reopening. Their log files
// remain available at the paths already returned to the caller.
func (s *Service) pruneLocked() {
	for len(s.terminals) >= maxHistory {
		var oldest *terminal
		for _, item := range s.terminals {
			info := item.snapshot()
			if info.State == "exited" && (oldest == nil || info.CreatedAt.Before(oldest.info.CreatedAt)) {
				oldest = item
			}
		}
		if oldest == nil {
			return
		}
		delete(s.terminals, oldest.info.ID)
	}
}

// No partially initialized terminal is published. A canceled startup always
// tears down its handles, even if the OS returns after the caller's deadline.
func (s *Service) start(ctx context.Context, req Request, actor Actor) (*terminal, error) {
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	id := "term_" + hex.EncodeToString(token[:])
	t := &terminal{
		info:      Info{ID: id, Title: req.Title, CreatedAt: time.Now(), State: "running"},
		actor:     actor,
		changed:   make(chan struct{}),
		done:      make(chan struct{}),
		readDone:  make(chan struct{}),
		closeDone: make(chan struct{}),
		inputGate: make(chan struct{}, 1),
		agentGate: make(chan struct{}, 1),
	}

	defaults := Defaults{
		CWD:           s.options.CWD,
		Shell:         s.options.Shell,
		Environment:   s.options.Environment,
		Env:           s.options.Env,
		EnvironmentID: s.options.EnvironmentID,
	}
	if s.options.Resolve != nil {
		var err error
		defaults, err = s.options.Resolve()
		if err != nil {
			return nil, err
		}
	}

	targetEnvID := defaults.EnvironmentID
	if targetEnvID == "" && defaults.Env != nil {
		targetEnvID = defaults.Env.ID()
	}
	if targetEnvID == "" {
		targetEnvID = s.options.EnvironmentID
	}
	targetEnvID = env.NormalizeID(targetEnvID)

	var driver env.Driver
	if s.options.ResolveDriver != nil {
		var err error
		driver, err = s.options.ResolveDriver(ctx, targetEnvID)
		if err != nil {
			return nil, err
		}
		if driver == nil {
			return nil, fmt.Errorf("%w: resolved environment driver is nil", env.ErrInvalidConfig)
		}
	} else if defaults.Env != nil {
		driver = defaults.Env
	} else {
		driver = env.NewLocalDriver(env.Config{
			ID:         targetEnvID,
			Driver:     env.DriverLocal,
			DefaultCWD: defaults.CWD,
			ShellPath:  defaults.Shell,
		})
	}

	remote := driver.Kind() != env.DriverLocal
	style := driver.PathStyle()
	info := driver.SnapshotInfo()
	foldCase := (remote && style == env.PathStyleWindows) || (!remote && runtime.GOOS == "windows")

	baseCWD := defaults.CWD
	if baseCWD == "" {
		baseCWD = info.DefaultCWD
	}
	cwd := baseCWD
	if req.CWD != "" {
		resolvedCWD, err := env.ResolveEnvPath(ctx, driver, baseCWD, req.CWD)
		if err != nil {
			return nil, fmt.Errorf("resolve terminal working directory: %w", err)
		}
		cwd = resolvedCWD
	} else if cwd != "" {
		if cwd == "~" || strings.HasPrefix(cwd, "~/") || (style == env.PathStyleWindows && strings.HasPrefix(cwd, `~\`)) {
			resolvedCWD, err := env.ResolveEnvPath(ctx, driver, "", cwd)
			if err != nil {
				return nil, fmt.Errorf("resolve terminal working directory: %w", err)
			}
			cwd = resolvedCWD
		} else {
			cwd = env.CleanPath(style, cwd)
		}
	}

	shell := defaults.Shell
	if shell == "" {
		shell = info.Config.ShellPath
	}
	if !remote {
		resolvedShell, err := resolveLocalTerminalShell(shell, defaults.Environment)
		if err != nil {
			return nil, err
		}
		shell = resolvedShell
	}

	cols, rows := req.Cols, req.Rows
	if cols == 0 {
		cols = 100
	}
	if rows == 0 {
		rows = 30
	}

	log, err := s.createLogFile(id)
	if err != nil {
		return nil, err
	}

	ptyOpts := env.PTYOptions{
		WorkingDir: cwd,
		ShellPath:  shell,
		UnsetEnv:   strippedSessionEnvKeys(),
		Cols:       cols,
		Rows:       rows,
	}
	if remote {
		// CRITICAL SECURITY INVARIANT: Never forward Core's os.Environ() or
		// defaults.Environment to a remote environment PTY.
		ptyOpts.InheritHostEnv = false
		ptyOpts.BaseEnv = nil
		ptyOpts.EnvOverlay = buildRemoteEnvironment(info.Config.Env, req.Environment, foldCase)
	} else {
		if defaults.Environment != nil {
			ptyOpts.InheritHostEnv = false
			ptyOpts.BaseEnv = append([]string{}, defaults.Environment...)
		} else {
			ptyOpts.InheritHostEnv = true
			ptyOpts.BaseEnv = nil
		}
		ptyOpts.EnvOverlay = buildLocalTerminalOverlay(req.Environment, foldCase)
	}

	session, err := driver.OpenPTY(ctx, ptyOpts)
	if err != nil {
		logPath := log.Name()
		_ = log.Close()
		_ = os.Remove(logPath)
		return nil, fmt.Errorf("start terminal: %w", err)
	}

	envID := driver.ID()
	if envID == "" {
		envID = targetEnvID
	}
	t.pty = session
	t.isLocal = !remote
	t.log = log
	t.info.EnvironmentID = env.NormalizeID(envID)
	t.info.CWD, t.info.Shell, t.info.Cols, t.info.Rows, t.info.LogPath = cwd, shell, cols, rows, log.Name()
	if t.info.Title == "" {
		if shell != "" {
			t.info.Title = env.BasePath(style, shell)
		} else if t.info.EnvironmentID != "" {
			t.info.Title = t.info.EnvironmentID
		} else {
			t.info.Title = "terminal"
		}
	}
	go t.pump()
	go t.wait()
	return t, nil
}

func resolveLocalTerminalShell(configured string, baseEnv []string) (string, error) {
	if configured != "" {
		if filepath.IsAbs(configured) {
			return configured, nil
		}
		path, err := exec.LookPath(configured)
		if err != nil {
			return "", err
		}
		return path, nil
	}
	if runtime.GOOS == "windows" {
		if comspec := lookupEnv(baseEnv, "COMSPEC", true); comspec != "" {
			if path, err := exec.LookPath(comspec); err == nil {
				return path, nil
			}
		}
		for _, candidate := range []string{"pwsh.exe", "powershell.exe", "cmd.exe"} {
			if path, err := exec.LookPath(candidate); err == nil {
				return path, nil
			}
		}
		return "", nil
	}
	shell := lookupEnv(baseEnv, "SHELL", false)
	if shell == "" && baseEnv == nil {
		shell = os.Getenv("SHELL")
	}
	if shell != "" {
		if path, err := exec.LookPath(shell); err == nil {
			return path, nil
		}
	}
	for _, candidate := range []string{"/bin/bash", "bash", "/bin/sh", "sh"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path, nil
		}
	}
	return "", errors.New("no interactive shell found")
}

func lookupEnv(entries []string, name string, foldCase bool) string {
	val := ""
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if (foldCase && strings.EqualFold(k, name)) || (!foldCase && k == name) {
			val = v
		}
	}
	return val
}

func buildLocalTerminalOverlay(reqOverlay map[string]string, foldCase bool) []string {
	merged := make(map[string]string, len(reqOverlay)+2)
	canonicalKey := make(map[string]string, len(reqOverlay)+2)
	put := func(key, value string) {
		lookup := key
		if foldCase {
			lookup = strings.ToLower(key)
		}
		canonicalKey[lookup] = key
		merged[lookup] = value
	}
	if len(reqOverlay) > 0 {
		keys := make([]string, 0, len(reqOverlay))
		for k := range reqOverlay {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			put(k, reqOverlay[k])
		}
	}
	termKey := "TERM"
	colorTermKey := "COLORTERM"
	if foldCase {
		termKey = "term"
		colorTermKey = "colorterm"
	}
	if _, ok := merged[termKey]; !ok {
		put("TERM", "xterm-256color")
	}
	if _, ok := merged[colorTermKey]; !ok {
		put("COLORTERM", "truecolor")
	}
	lookups := make([]string, 0, len(merged))
	for lookup := range merged {
		lookups = append(lookups, lookup)
	}
	sort.Strings(lookups)
	result := make([]string, 0, len(lookups))
	for _, lookup := range lookups {
		result = append(result, canonicalKey[lookup]+"="+merged[lookup])
	}
	return result
}

func (s *Service) createLogFile(id string) (*os.File, error) {
	dir := strings.TrimSpace(s.options.ArtifactDir)
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	} else {
		var err error
		dir, err = os.MkdirTemp("", "pi-terminal-")
		if err != nil {
			return nil, err
		}
	}
	return os.OpenFile(filepath.Join(dir, id+".log"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
}

func buildRemoteEnvironment(cfgEnv map[string]string, reqOverlay map[string]string, foldCase bool) []string {
	merged := make(map[string]string, len(cfgEnv)+len(reqOverlay)+2)
	canonicalKey := make(map[string]string, len(cfgEnv)+len(reqOverlay)+2)
	put := func(key, value string) {
		if key == "" || strings.Contains(key, "=") || !utf8.ValidString(key) || strings.IndexByte(key, 0) >= 0 {
			return
		}
		if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
			return
		}
		lookup := key
		if foldCase {
			lookup = strings.ToLower(key)
		}
		canonicalKey[lookup] = key
		merged[lookup] = value
	}
	if len(cfgEnv) > 0 {
		keys := make([]string, 0, len(cfgEnv))
		for k := range cfgEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if isStrippedSessionEnvFold(k, foldCase) || isRemoteStrippedSessionEnv(k, foldCase) {
				continue
			}
			put(k, cfgEnv[k])
		}
	}
	if len(reqOverlay) > 0 {
		keys := make([]string, 0, len(reqOverlay))
		for k := range reqOverlay {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if isRemoteStrippedSessionEnv(k, foldCase) {
				continue
			}
			put(k, reqOverlay[k])
		}
	}
	termKey := "TERM"
	colorTermKey := "COLORTERM"
	if foldCase {
		termKey = "term"
		colorTermKey = "colorterm"
	}
	if _, ok := merged[termKey]; !ok {
		put("TERM", "xterm-256color")
	}
	if _, ok := merged[colorTermKey]; !ok {
		put("COLORTERM", "truecolor")
	}
	lookups := make([]string, 0, len(merged))
	for lookup := range merged {
		lookups = append(lookups, lookup)
	}
	sort.Strings(lookups)
	result := make([]string, 0, len(lookups))
	for _, lookup := range lookups {
		result = append(result, canonicalKey[lookup]+"="+merged[lookup])
	}
	return result
}

func isRemoteStrippedSessionEnv(key string, foldCase bool) bool {
	if _, ok := remoteStrippedSessionEnvironment[key]; ok {
		return true
	}
	if foldCase {
		for name := range remoteStrippedSessionEnvironment {
			if strings.EqualFold(key, name) {
				return true
			}
		}
	}
	return false
}

func buildEnvironment(base []string, overlay map[string]string) []string {
	if base == nil {
		base = os.Environ()
	}
	result := make([]string, 0, len(base)+len(overlay)+2)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (isStrippedSessionEnv(key) || hasEnvKey(overlay, key)) {
			continue
		}
		result = append(result, entry)
	}
	if len(overlay) > 0 {
		keys := make([]string, 0, len(overlay))
		for key := range overlay {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			result = append(result, key+"="+overlay[key])
		}
	}
	return append(result, "TERM=xterm-256color", "COLORTERM=truecolor")
}

func isStrippedSessionEnv(key string) bool {
	return isStrippedSessionEnvFold(key, runtime.GOOS == "windows")
}

func isStrippedSessionEnvFold(key string, foldCase bool) bool {
	if _, ok := strippedSessionEnvironment[key]; ok {
		return true
	}
	if foldCase {
		for name := range strippedSessionEnvironment {
			if strings.EqualFold(key, name) {
				return true
			}
		}
	}
	return false
}

func hasEnvKey(values map[string]string, key string) bool {
	if len(values) == 0 {
		return false
	}
	if _, ok := values[key]; ok {
		return true
	}
	if runtime.GOOS == "windows" {
		for candidate := range values {
			if strings.EqualFold(candidate, key) {
				return true
			}
		}
	}
	return false
}

func (t *terminal) snapshot() Info {
	t.mu.Lock()
	defer t.mu.Unlock()
	info := t.info
	if info.ExitCode != nil {
		code := *info.ExitCode
		info.ExitCode = &code
	}
	return info
}

func (t *terminal) notifyLocked() { close(t.changed); t.changed = make(chan struct{}) }

func (t *terminal) pump() {
	defer close(t.readDone)
	defer t.log.Close()
	buf := make([]byte, 16*1024)
	for {
		n, err := t.pty.Read(buf)
		if n > 0 {
			t.mu.Lock()
			remaining := int64(logBytes) - t.end
			actor := t.actor
			t.mu.Unlock()
			count := min(n, int(remaining))
			written, logErr := t.log.Write(buf[:count])
			if logErr == nil && written != count {
				logErr = io.ErrShortWrite
			}
			t.mu.Lock()
			if written > 0 {
				start := t.end
				if t.buffer == nil {
					t.buffer = make([]byte, bufferBytes)
				}
				position := int(t.end % bufferBytes)
				copied := copy(t.buffer[position:], buf[:written])
				copy(t.buffer, buf[copied:written])
				t.end += int64(written)
				t.base = max(t.base, t.end-bufferBytes)
				if len(t.spans) > 0 && t.spans[len(t.spans)-1].actor == actor {
					t.spans[len(t.spans)-1].end = t.end
				} else {
					t.spans = append(t.spans, span{start, t.end, actor})
				}
				for len(t.spans) > 0 && t.spans[0].end <= t.base {
					t.spans = t.spans[1:]
				}
				if len(t.spans) > maxSpans {
					t.spans = t.spans[len(t.spans)-maxSpans:]
					t.base = t.spans[0].start
				}
				t.notifyLocked()
			}
			t.mu.Unlock()
			if logErr != nil {
				t.stop("terminal log: " + logErr.Error())
				return
			}
			if count < n || t.end >= logBytes {
				t.stop("terminal stopped: 32 MiB output log limit reached")
				return
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, syscall.EIO) {
				t.stop("terminal output: " + err.Error())
			}
			return
		}
	}
}

func (t *terminal) wait() {
	status, err := t.pty.Wait()
	// Unix drains to EOF after closing our slave handle. ConPTY may need Close
	// to flush; run it concurrently with the reader, as required by Windows.
	if runtime.GOOS == "windows" && t.isLocal {
		t.closePTY()
	}
	select {
	case <-t.readDone:
	case <-time.After(settleTimeout):
		t.stop("terminal output drain exceeded its deadline")
		<-t.readDone
	}
	t.closePTY()
	t.mu.Lock()
	t.info.State = "exited"
	if status.HasCode {
		code := status.Code
		t.info.ExitCode = &code
	}
	if err != nil && t.info.ExitCode == nil && t.info.Error == "" {
		t.info.Error = err.Error()
	}
	t.notifyLocked()
	t.mu.Unlock()
	close(t.done)
}

func (t *terminal) closePTY() {
	t.closeOnce.Do(func() {
		go func() {
			if t.pty != nil {
				_ = t.pty.Close()
			}
			close(t.closeDone)
		}()
	})
}

func (t *terminal) stop(reason string) {
	t.stopOnce.Do(func() {
		if reason != "" {
			t.mu.Lock()
			t.info.Error = reason
			t.notifyLocked()
			t.mu.Unlock()
		}
		t.closePTY()
	})
}

func (t *terminal) write(ctx context.Context, input string, actor Actor) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	select {
	case t.inputGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	t.mu.Lock()
	if t.info.State == "exited" {
		t.mu.Unlock()
		<-t.inputGate
		return ErrExited
	}
	t.actor = actor
	t.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(t.pty, input)
		<-t.inputGate
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// A blocked partial write must not arrive later after the caller has
		// retried. Close this terminal instead of leaving a queued command.
		t.stop("terminal stopped: input write timed out")
		return ctx.Err()
	}
}

func (s *Service) HasLive() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.terminals {
		if t.snapshot().State == "running" {
			return true
		}
	}
	return false
}

func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, settleTimeout)
	defer cancel()
	s.mu.Lock()
	s.closed = true
	items := make([]*terminal, 0, len(s.terminals))
	for _, t := range s.terminals {
		items = append(items, t)
	}
	s.mu.Unlock()
	for _, t := range items {
		t.stop("")
	}
	started := make(chan struct{})
	go func() { s.startup.Wait(); close(started) }()
	select {
	case <-started:
	case <-ctx.Done():
		return ctx.Err()
	}
	for _, t := range items {
		for _, done := range []<-chan struct{}{t.done, t.readDone, t.closeDone} {
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}
