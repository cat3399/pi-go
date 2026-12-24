package tool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
)

const BashToolName = "bash"

type BashOptions struct {
	WorkingDir        string
	Environment       []string
	Env               env.Driver
	EnvResolver       func(ctx context.Context) (env.Driver, error)
	EnvID             string
	Runner            Runner
	ShellPath         string
	CommandPrefix     string
	StandalonePrefix  string
	ArtifactDirectory string
	MaxOutputLines    int
	MaxOutputBytes    int
}

// Bash is the production built-in Bash tool. It owns immutable execution
// configuration but no agent or session state.
type Bash struct {
	workingDir       string
	rawWorkingDir    string
	environment      []string
	hasExplicitEnv   bool
	env              env.Driver
	envResolver      func(ctx context.Context) (env.Driver, error)
	envID            string
	runner           Runner
	shellPath        string
	commandPrefix    string
	standalonePrefix string
	store            artifactFactory
	maxLines         int
	maxBytes         int
}

func NewBash(options BashOptions) (*Bash, error) {
	if options.WorkingDir == "" {
		return nil, fmt.Errorf("%w: working directory is required", ErrInvalidBashOptions)
	}
	if err := validateBashPathOption("working directory", options.WorkingDir); err != nil {
		return nil, err
	}
	if err := validateBashPathOption("shell path", options.ShellPath); err != nil {
		return nil, err
	}
	if !utf8.ValidString(options.CommandPrefix) || strings.IndexByte(options.CommandPrefix, 0) >= 0 {
		return nil, fmt.Errorf("%w: command prefix is invalid", ErrInvalidBashOptions)
	}
	if err := validateBashPathOption("artifact directory", options.ArtifactDirectory); err != nil {
		return nil, err
	}

	if options.EnvResolver == nil && options.Env == nil && env.NormalizeID(options.EnvID) != env.LocalID {
		return nil, fmt.Errorf("%w: missing driver for %q", env.ErrOffline, options.EnvID)
	}
	initialDriver := options.Env
	deferred := initialDriver == nil && options.EnvResolver != nil
	knownRemote := isRemoteEnv(initialDriver) ||
		(deferred && strings.TrimSpace(options.EnvID) != "" && env.NormalizeID(options.EnvID) != env.LocalID)

	var (
		workingDir  string
		shellPath   = options.ShellPath
		environment []string
		err         error
	)

	switch {
	case knownRemote:
		if initialDriver != nil {
			style := initialDriver.PathStyle()
			workingDir = env.CleanPath(style, options.WorkingDir)
			if err := validateBashPathOption("resolved working directory", workingDir); err != nil {
				return nil, err
			}
			// CRITICAL SECURITY INVARIANT: Never snapshot Core's os.Environ() or
			// host options.Environment for remote environments. Validate config
			// overlay vars upfront.
			if _, err := snapshotRemoteBashEnvironment(initialDriver.SnapshotInfo().Config.Env, style == env.PathStyleWindows); err != nil {
				return nil, err
			}
		} else {
			workingDir = options.WorkingDir
		}
	case deferred:
		// Driver will be resolved per execution via EnvResolver. Avoid host-OS
		// filepath.Abs here in case EnvResolver returns a remote driver, while
		// still snapshotting local host env cleanly for local fallback.
		workingDir = options.WorkingDir
		if options.Environment != nil {
			environment, err = snapshotBashEnvironment(options.Environment)
			if err != nil {
				return nil, err
			}
		} else {
			environment, err = snapshotBashEnvironment(os.Environ())
			if err != nil {
				return nil, err
			}
		}
	default:
		workingDir, err = filepath.Abs(options.WorkingDir)
		if err != nil {
			return nil, fmt.Errorf("%w: resolve working directory: %w", ErrInvalidBashOptions, err)
		}
		if err := validateBashPathOption("resolved working directory", workingDir); err != nil {
			return nil, err
		}
		workingDir = filepath.Clean(workingDir)
		if shellPath != "" {
			if !filepath.IsAbs(shellPath) {
				shellPath = filepath.Join(workingDir, shellPath)
			}
			shellPath = filepath.Clean(shellPath)
		}

		rawEnv := options.Environment
		if rawEnv == nil {
			rawEnv = os.Environ()
		}
		environment, err = snapshotBashEnvironment(rawEnv)
		if err != nil {
			return nil, err
		}
		if initialDriver == nil {
			initialDriver = env.NewLocalDriver(env.Config{
				ID:         env.LocalID,
				Driver:     env.DriverLocal,
				DefaultCWD: workingDir,
			})
		}
		if _, err := snapshotLocalConfigBashEnvironment(initialDriver.SnapshotInfo().Config.Env); err != nil {
			return nil, err
		}
	}

	maxLines := options.MaxOutputLines
	if maxLines == 0 {
		maxLines = DefaultMaxOutputLines
	}
	maxBytes := options.MaxOutputBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	store, err := newArtifactStore(options.ArtifactDirectory)
	if err != nil {
		return nil, err
	}
	if _, err := newOutputAccumulator(maxLines, maxBytes, store); err != nil {
		return nil, err
	}

	return &Bash{
		workingDir:       workingDir,
		rawWorkingDir:    options.WorkingDir,
		environment:      environment,
		hasExplicitEnv:   options.Environment != nil,
		env:              initialDriver,
		envResolver:      options.EnvResolver,
		envID:            strings.TrimSpace(options.EnvID),
		runner:           options.Runner,
		shellPath:        shellPath,
		commandPrefix:    options.CommandPrefix,
		standalonePrefix: options.StandalonePrefix,
		store:            store,
		maxLines:         maxLines,
		maxBytes:         maxBytes,
	}, nil
}

func (b *Bash) resolveDriver(ctx context.Context) (env.Driver, error) {
	return resolveToolDriver(ctx, b.env, b.envResolver, b.envID)
}

// A long-lived tool registry keeps the local settings. A remote call
// must never inherit those options, even when the primary workspace is local.
func (b *Bash) forTarget(ctx context.Context, driver env.Driver) *Bash {
	target, ok := env.TargetFrom(ctx)
	if !ok || b.envResolver == nil || target.EnvironmentID != driver.ID() {
		return b
	}
	copy := *b
	copy.envID = target.EnvironmentID
	copy.workingDir, copy.rawWorkingDir = target.CWD, target.CWD
	if isRemoteEnv(driver) {
		copy.environment, copy.runner = nil, nil
		copy.shellPath, copy.commandPrefix, copy.standalonePrefix = "", "", ""
	}
	return &copy
}

func (b *Bash) WorkingDir() string {
	if b == nil {
		return ""
	}
	return b.workingDir
}

func (b *Bash) Name() string {
	return BashToolName
}

// ExecuteJSON is the boundary used by the future tool dispatcher. It preserves
// invalid provider arguments as the same typed failure shape as execution
// failures, without making Bash own tool-call IDs or transcript state.
func (b *Bash) ExecuteJSON(ctx context.Context, arguments []byte) (BashResult, error) {
	return b.ExecuteJSONWithContext(ctx, arguments, bashExecutionContextFromContext(ctx))
}

func (b *Bash) ExecuteJSONWithContext(ctx context.Context, arguments []byte, execution BashExecutionContext) (BashResult, error) {
	input, err := DecodeBashInput(arguments)
	if err != nil {
		result := BashResult{text: safeErrorText(err)}
		failure := newBashFailure(FailureInvalidInput, result, err)
		return failure.Result(), failure
	}
	return b.ExecuteWithContext(ctx, input, execution)
}

func (b *Bash) Execute(ctx context.Context, input BashInput) (BashResult, error) {
	return b.ExecuteWithContext(ctx, input, bashExecutionContextFromContext(ctx))
}

func (b *Bash) ExecuteWithContext(ctx context.Context, input BashInput, execution BashExecutionContext) (BashResult, error) {
	if b == nil {
		cause := errors.New("bash tool is nil")
		result := BashResult{text: "Bash tool is not configured"}
		failure := newBashFailure(FailureSetup, result, cause)
		return failure.Result(), failure
	}
	if err := input.validate(); err != nil {
		result := BashResult{text: safeErrorText(err)}
		failure := newBashFailure(FailureInvalidInput, result, err)
		return failure.Result(), failure
	}
	if ctx == nil {
		cause := errors.New("context is nil")
		result := BashResult{text: "Command aborted"}
		failure := newBashFailure(FailureCancelled, result, cause)
		return failure.Result(), failure
	}
	if cause := context.Cause(ctx); cause != nil {
		result := BashResult{text: "Command aborted"}
		failure := newBashFailure(FailureCancelled, result, cause)
		return failure.Result(), failure
	}

	driver, err := b.resolveDriver(ctx)
	if err != nil {
		parentCause := context.Cause(ctx)
		if parentCause != nil || isInterruption(err) || errors.Is(err, env.ErrInterrupted) {
			result := BashResult{text: "Command aborted"}
			failure := newBashFailure(FailureCancelled, result, err)
			return failure.Result(), failure
		}
		if errors.Is(err, env.ErrInvalidConfig) || errors.Is(err, env.ErrUnsupported) {
			result := BashResult{text: safeErrorText(err)}
			failure := newBashFailure(FailureSetup, result, err)
			return failure.Result(), failure
		}
		result := BashResult{text: "Command execution failed: " + safeErrorText(err)}
		failure := newBashFailure(FailureRunner, result, err)
		return failure.Result(), failure
	}

	b = b.forTarget(ctx, driver)
	resolved, err := b.resolveExecutionForDriver(driver, cloneBashExecutionContext(execution))
	if err != nil {
		kind := FailureInvalidInput
		if errors.Is(err, ErrInvalidBashOptions) {
			kind = FailureSetup
		}
		result := BashResult{text: safeErrorText(err)}
		failure := newBashFailure(kind, result, err)
		return failure.Result(), failure
	}
	if !resolved.remote {
		if err := validateWorkingDirectory(resolved.workingDir); err != nil {
			result := BashResult{text: safeErrorText(err)}
			failure := newBashFailure(FailureWorkingDirectory, result, err)
			return failure.Result(), failure
		}
	}

	accumulator, err := newOutputAccumulator(b.maxLines, b.maxBytes, b.store)
	if err != nil {
		result := BashResult{text: safeErrorText(err)}
		failure := newBashFailure(FailureSetup, result, err)
		return failure.Result(), failure
	}

	runContext, cancelRun := context.WithCancelCause(ctx)
	var timeoutTimer *time.Timer
	if timeout, ok := input.Timeout(); ok {
		timeoutTimer = time.AfterFunc(timeout, func() {
			cancelRun(ErrCommandTimedOut)
		})
	}

	state := &bashOutputState{
		accepting:   true,
		accumulator: accumulator,
		cancel:      cancelRun,
	}

	var (
		status ExitStatus
		runErr error
	)
	if b.runner != nil {
		command := input.Command()
		if b.commandPrefix != "" {
			command = b.commandPrefix + "\n" + command
		}
		status, runErr = b.runner.Run(
			runContext,
			newRunRequest(command, resolved.workingDir, resolved.mergedEnv),
			state.append,
		)
	} else {
		execReq := env.ExecRequest{
			Command:        input.Command(),
			WorkingDir:     resolved.workingDir,
			ShellPath:      resolved.shellPath,
			CommandPrefix:  b.commandPrefix,
			InheritHostEnv: false,
			BaseEnv:        resolved.baseEnv,
			UnsetEnv:       product.SessionEnvKeys(),
			EnvOverlay:     resolved.envOverlay,
		}
		status, runErr = execOnEnvDriver(runContext, driver, execReq, state.append)
	}
	if timeoutTimer != nil {
		timeoutTimer.Stop()
	}

	snapshot, outputErr := state.settle()
	cancelRun(context.Canceled)
	remote := resolved.remote
	if outputErr != nil {
		// The cause retains the private/incomplete artifact path for trusted
		// diagnostics. Provider-visible text must not advertise an artifact
		// that failed to become complete and usable.
		result := resultFromSnapshotForEnv(snapshot, "", "Could not securely preserve full command output", false, remote)
		failure := newBashFailure(FailureArtifact, result, outputErr)
		return failure.Result(), failure
	}

	parentCause := context.Cause(ctx)
	if parentCause != nil {
		// Match the user-visible cancellation contract through the complete
		// Bash settlement boundary. The tool's own timeout may have fired first,
		// but an observed caller cancellation wins while the runner is settling.
		runErr = errors.Join(newRunInterruptedError(parentCause), runErr)
	}
	if runErr != nil {
		kind, statusText := classifyRunnerFailure(runErr, input, parentCause)
		result := resultFromSnapshotForEnv(snapshot, "", statusText, true, remote)
		if exitCode, ok := status.Code(); ok {
			result.exitCode = exitCode
			result.hasExitCode = true
		}
		failure := newBashFailure(kind, result, runErr)
		return failure.Result(), failure
	}

	exitCode, hasExitCode := status.Code()
	if !hasExitCode {
		cause := errors.New("direct shell terminated without a portable exit code")
		result := resultFromSnapshotForEnv(snapshot, "", "Command terminated without an exit code", true, remote)
		failure := newBashFailure(FailureRunner, result, cause)
		return failure.Result(), failure
	}
	if exitCode != 0 {
		cause := newExitCodeError(exitCode)
		result := resultFromSnapshotForEnv(
			snapshot,
			"(no output)",
			fmt.Sprintf("Command exited with code %d", exitCode),
			true,
			remote,
		)
		result.exitCode = exitCode
		result.hasExitCode = true
		failure := newBashFailure(FailureExitStatus, result, cause)
		return failure.Result(), failure
	}

	result := resultFromSnapshotForEnv(snapshot, "(no output)", "", true, remote)
	result.exitCode = 0
	result.hasExitCode = true
	return result, nil
}

type bashOutputState struct {
	mu          sync.Mutex
	accepting   bool
	accumulator *outputAccumulator
	cancel      context.CancelCauseFunc
	firstErr    error
}

func (s *bashOutputState) append(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.accepting {
		return nil
	}
	if s.firstErr != nil {
		return s.firstErr
	}
	if err := s.accumulator.append(data); err != nil {
		s.firstErr = err
		s.cancel(err)
		return err
	}
	return nil
}

func (s *bashOutputState) settle() (outputSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accepting = false
	if err := s.accumulator.finish(); err != nil && s.firstErr == nil {
		s.firstErr = err
	}
	if err := s.accumulator.close(); err != nil && s.firstErr == nil {
		s.firstErr = err
	}
	return s.accumulator.snapshot(), s.firstErr
}

func validateWorkingDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("Working directory does not exist: %s\nCannot execute bash commands.", path)
		}
		return fmt.Errorf("Cannot inspect working directory %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("Working directory is not a directory: %s", path)
	}
	return nil
}

func snapshotBashEnvironment(source []string) ([]string, error) {
	snapshot := make([]string, 0, len(source))
	foldCase := runtime.GOOS == "windows"
	for index, entry := range source {
		if !utf8.ValidString(entry) {
			return nil, fmt.Errorf("%w: environment entry %d is not valid UTF-8", ErrInvalidBashOptions, index)
		}
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, fmt.Errorf("%w: environment entry %d contains NUL", ErrInvalidBashOptions, index)
		}
		key, _, ok := env.SplitEnvEntry(entry)
		if !ok || key == "" {
			return nil, fmt.Errorf("%w: environment entry %d is malformed", ErrInvalidBashOptions, index)
		}
		if !product.IsSessionEnv(key, foldCase) {
			snapshot = append(snapshot, entry)
		}
	}
	return snapshot, nil
}

func validateBashPathOption(name, value string) error {
	if value == "" {
		return nil
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %s must be valid UTF-8", ErrInvalidBashOptions, name)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("%w: %s contains NUL", ErrInvalidBashOptions, name)
	}
	return nil
}

func classifyRunnerFailure(err error, input BashInput, parentCause error) (FailureKind, string) {
	if parentCause != nil {
		return FailureCancelled, "Command aborted"
	}
	if errors.Is(err, ErrCommandTimedOut) {
		timeout, _ := input.Timeout()
		return FailureTimeout, "Command timed out after " + formatSeconds(timeout) + " seconds"
	}
	if isInterruption(err) {
		return FailureCancelled, "Command aborted"
	}
	var runnerFailure *RunnerFailure
	if errors.As(err, &runnerFailure) {
		switch runnerFailure.Stage() {
		case RunnerFailureSetup:
			return FailureSetup, safeErrorText(runnerFailure.Unwrap())
		case RunnerFailureSpawn:
			return FailureSpawn, safeErrorText(runnerFailure.Unwrap())
		default:
			return FailureRunner, safeErrorText(runnerFailure)
		}
	}
	return FailureRunner, "Command execution failed: " + safeErrorText(err)
}

func resultFromSnapshot(
	snapshot outputSnapshot,
	emptyText string,
	status string,
	allowArtifact bool,
) BashResult {
	return resultFromSnapshotForEnv(snapshot, emptyText, status, allowArtifact, false)
}

func resultFromSnapshotForEnv(
	snapshot outputSnapshot,
	emptyText string,
	status string,
	allowArtifact bool,
	remote bool,
) BashResult {
	path := ""
	if allowArtifact && snapshot.truncation.truncated && snapshot.artifactComplete {
		path = snapshot.fullOutputPath
	}
	text := snapshot.content
	if text == "" {
		text = emptyText
	}
	if snapshot.truncation.truncated && path != "" {
		if remote {
			text = appendStatus(text, remoteTruncationFooter(snapshot, path))
		} else {
			text = appendStatus(text, truncationFooter(snapshot, path))
		}
	}
	if status != "" {
		text = appendStatus(text, status)
	}
	return BashResult{
		text:           text,
		capturedOutput: snapshot.content,
		settled:        true,
		truncation:     snapshot.truncation,
		fullOutputPath: path,
	}
}

func truncationFooter(snapshot outputSnapshot, path string) string {
	return formatTruncationFooter(snapshot, "Full output: "+path)
}

func remoteTruncationFooter(snapshot outputSnapshot, path string) string {
	return formatTruncationFooter(snapshot, remoteCoreArtifactHint(path))
}

func formatTruncationFooter(snapshot outputSnapshot, fullHint string) string {
	truncation := snapshot.truncation
	endLine := truncation.totalLines
	startLine := uint64(1)
	if truncation.outputLines <= endLine {
		startLine = endLine - truncation.outputLines + 1
	}
	if truncation.lastLinePartial {
		return fmt.Sprintf(
			"[Showing last %s of line %d (line is %s). %s]",
			formatByteSize(truncation.outputBytes),
			endLine,
			formatByteSize(snapshot.lastLineBytes),
			fullHint,
		)
	}
	if truncation.truncatedBy == TruncatedByLines {
		return fmt.Sprintf(
			"[Showing lines %d-%d of %d. %s]",
			startLine,
			endLine,
			endLine,
			fullHint,
		)
	}
	return fmt.Sprintf(
		"[Showing lines %d-%d of %d (%s limit). %s]",
		startLine,
		endLine,
		endLine,
		formatByteSize(uint64(truncation.maxBytes)),
		fullHint,
	)
}

func appendStatus(text, status string) string {
	if text == "" {
		return status
	}
	return text + "\n\n" + status
}

func formatByteSize(bytes uint64) string {
	const (
		kib = 1024
		mib = 1024 * 1024
	)
	switch {
	case bytes < kib:
		return strconv.FormatUint(bytes, 10) + "B"
	case bytes < mib:
		return strconv.FormatFloat(float64(bytes)/kib, 'f', 1, 64) + "KB"
	default:
		return strconv.FormatFloat(float64(bytes)/mib, 'f', 1, 64) + "MB"
	}
}
