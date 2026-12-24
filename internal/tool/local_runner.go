package tool

import (
	"context"
	"fmt"
	"github.com/cat3399/pi-go/internal/env"
)

type LocalRunnerOptions struct{ ShellPath string }

// LocalRunner preserves the Runner injection contract. LocalDriver owns the
// process tree, capture, cancellation and pipe settlement for every caller.
type LocalRunner struct{ runner *EnvRunner }

func NewLocalRunner(options LocalRunnerOptions) *LocalRunner {
	driver := env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal})
	return &LocalRunner{runner: NewEnvRunner(driver, options.ShellPath, "")}
}
func (r *LocalRunner) Run(ctx context.Context, request RunRequest, sink OutputSink) (ExitStatus, error) {
	if r.runner == nil {
		return NewLocalRunner(LocalRunnerOptions{}).Run(ctx, request, sink)
	}
	return r.runner.Run(ctx, request, sink)
}

func callOutputSink(sink OutputSink, data []byte) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("output sink panicked with %T: %v", recovered, recovered)
		}
	}()
	return sink(data)
}
