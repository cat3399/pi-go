package tool

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/artifact"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
)

// Each invocation uses either a fixed driver (including explicit one-shot
// commands), or a driver selected by the session. Never synthesize a local
// driver on a failed resolution.
func resolveToolDriver(ctx context.Context, fixed env.Driver, resolver func(context.Context) (env.Driver, error), id string) (env.Driver, error) {
	driver := fixed
	if resolver != nil {
		var err error
		driver, err = resolver(ctx)
		if err != nil {
			return nil, err
		}
		if target, ok := env.TargetFrom(ctx); ok {
			id = target.EnvironmentID
		}
	}
	if driver == nil {
		return nil, fmt.Errorf("%w: missing driver for %q", env.ErrOffline, id)
	}
	if id != "" && id != driver.ID() {
		return nil, fmt.Errorf("%w: requested environment %q, resolved %q", env.ErrInvalidConfig, id, driver.ID())
	}
	return driver, nil
}

func isRemoteEnv(driver env.Driver) bool {
	return driver != nil && driver.Kind() != env.DriverLocal
}

func remoteCoreArtifactHint(path string) string { return artifact.Hint(path, false) }

// EnvRunner adapts an env.Driver's Exec method to tool.Runner.
type EnvRunner struct {
	driver        env.Driver
	shellPath     string
	commandPrefix string
}

// NewEnvRunner creates a tool.Runner backed by driver.Exec.
// For non-local drivers, EnvRunner never inherits or forwards Core's host
// environment: InheritHostEnv is always false and BaseEnv is always nil.
func NewEnvRunner(driver env.Driver, shellPath, commandPrefix string) *EnvRunner {
	return &EnvRunner{
		driver:        driver,
		shellPath:     shellPath,
		commandPrefix: commandPrefix,
	}
}

func (r *EnvRunner) Run(ctx context.Context, request RunRequest, sink OutputSink) (ExitStatus, error) {
	return r.run(ctx, request, sink, true)
}

func (r *EnvRunner) runWithoutPrefix(ctx context.Context, request RunRequest, sink OutputSink) (ExitStatus, error) {
	return r.run(ctx, request, sink, false)
}

func (r *EnvRunner) run(ctx context.Context, request RunRequest, sink OutputSink, applyPrefix bool) (ExitStatus, error) {
	if r == nil || r.driver == nil {
		return UnknownExitStatus(), newRunnerFailure(RunnerFailureSetup, errors.New("env driver is nil"))
	}
	prefix := ""
	if applyPrefix {
		prefix = r.commandPrefix
	}
	execReq := env.ExecRequest{
		Command:       request.Command(),
		WorkingDir:    request.WorkingDir(),
		ShellPath:     r.shellPath,
		CommandPrefix: prefix,
		UnsetEnv:      product.SessionEnvKeys(),
	}

	if isRemoteEnv(r.driver) {
		// CRITICAL SECURITY INVARIANT: Never inherit or pass Core's host
		// os.Environ() to non-local environments. Only explicit session-safe
		// overlay variables are forwarded.
		execReq.InheritHostEnv = false
		execReq.BaseEnv = nil
		execReq.EnvOverlay = filterSafeRemoteEnv(request.Environment(), r.driver.PathStyle() == env.PathStyleWindows)
	} else {
		envEntries := request.Environment()
		if envEntries != nil {
			execReq.InheritHostEnv = false
			execReq.BaseEnv = envEntries
		} else {
			execReq.InheritHostEnv = true
		}
	}
	return execOnEnvDriver(ctx, r.driver, execReq, sink)
}

func execOnEnvDriver(ctx context.Context, driver env.Driver, execReq env.ExecRequest, sink OutputSink) (ExitStatus, error) {
	if driver == nil {
		return UnknownExitStatus(), newRunnerFailure(RunnerFailureSetup, errors.New("env driver is nil"))
	}
	if ctx == nil {
		return UnknownExitStatus(), newRunnerFailure(RunnerFailureSetup, errors.New("context is nil"))
	}
	if sink == nil {
		return UnknownExitStatus(), newRunnerFailure(RunnerFailureSetup, errors.New("output sink is nil"))
	}
	if cause := context.Cause(ctx); cause != nil {
		return UnknownExitStatus(), newRunInterruptedError(cause)
	}

	var (
		sinkMu     sync.Mutex
		accepting  = true
		captureErr error
	)
	envSink := func(chunk []byte) error {
		sinkMu.Lock()
		defer sinkMu.Unlock()
		if !accepting {
			return nil
		}
		if captureErr != nil {
			return captureErr
		}
		if err := callOutputSink(sink, chunk); err != nil {
			captureErr = err
			return err
		}
		return nil
	}

	envStatus, execErr := driver.Exec(ctx, execReq, envSink)

	sinkMu.Lock()
	accepting = false
	recordedCaptureErr := captureErr
	sinkMu.Unlock()

	status := UnknownExitStatus()
	if envStatus.HasCode && envStatus.Code >= 0 {
		if converted, err := NewExitStatus(envStatus.Code); err == nil {
			status = converted
		}
	}

	if recordedCaptureErr != nil {
		return status, newRunnerFailure(RunnerFailureCapture, recordedCaptureErr)
	}
	if cause := context.Cause(ctx); cause != nil {
		return status, newRunInterruptedError(cause)
	}
	if execErr != nil {
		if errors.Is(execErr, env.ErrInterrupted) || isInterruption(execErr) {
			return status, newRunInterruptedError(execErr)
		}
		if errors.Is(execErr, env.ErrInvalidConfig) || errors.Is(execErr, env.ErrUnsupported) {
			return status, newRunnerFailure(RunnerFailureSetup, execErr)
		}
		return status, newRunnerFailure(RunnerFailureSpawn, execErr)
	}
	return status, nil
}

func filterSafeRemoteEnv(entries []string, foldCase bool) []string {
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		key, _, ok := env.SplitEnvEntry(entry)
		if !ok || key == "" {
			continue
		}
		if product.CoreOnlyEnv(key, foldCase) {
			continue
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func snapshotRemoteBashEnvironment(cfgEnv map[string]string, foldCase bool) ([]string, error) {
	return snapshotDriverConfigEnvironment(cfgEnv, foldCase, true)
}

func snapshotLocalConfigBashEnvironment(cfgEnv map[string]string) ([]string, error) {
	return snapshotDriverConfigEnvironment(cfgEnv, runtime.GOOS == "windows", false)
}

func snapshotDriverConfigEnvironment(cfgEnv map[string]string, foldCase bool, remote bool) ([]string, error) {
	if len(cfgEnv) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(cfgEnv))
	for k := range cfgEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	snapshot := make([]string, 0, len(keys))
	for _, key := range keys {
		value := cfgEnv[key]
		if key == "" || strings.Contains(key, "=") || !utf8.ValidString(key) || strings.IndexByte(key, 0) >= 0 {
			return nil, fmt.Errorf("%w: environment key %q is invalid", ErrInvalidBashOptions, key)
		}
		if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
			return nil, fmt.Errorf("%w: environment value for %q is invalid", ErrInvalidBashOptions, key)
		}
		if product.IsSessionEnv(key, foldCase) {
			continue
		}
		if remote && product.CoreOnlyEnv(key, foldCase) {
			continue
		}
		snapshot = append(snapshot, key+"="+value)
	}
	return snapshot, nil
}
