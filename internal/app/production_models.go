package app

import (
	"context"
	"fmt"
	"os"

	"github.com/cat3399/pi-go/internal/env"
	modelcatalog "github.com/cat3399/pi-go/internal/model"
)

// OpenProductionModelRuntime builds the same provider, authentication, and
// adapter graph used by production AgentSession construction without creating
// a session. Long-lived application surfaces use it for model discovery and
// configuration views so they never invent a credential-blind catalog beside
// the Agent runtime.
func OpenProductionModelRuntime(
	ctx context.Context,
	config ProductionConfig,
	workingDir string,
	projectTrusted bool,
) (*modelcatalog.Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	config.WorkingDir = workingDir
	paths, err := ResolveProductionPaths(config)
	if err != nil {
		return nil, err
	}
	environment := config.Environment
	if environment == nil {
		environment = os.Environ()
	}
	opts := modelcatalog.Options{AgentDir: paths.AgentDir, WorkingDir: paths.WorkingDir, ProjectTrusted: projectTrusted}
	if id := env.NormalizeID(config.EnvironmentID); id != env.LocalID {
		if config.EnvManager == nil {
			return nil, fmt.Errorf("%w: missing environment manager", env.ErrInvalidConfig)
		}
		info, _ := config.EnvManager.GetInfo(id)
		opts.Env = env.UnavailableFiles{Target: env.Target{EnvironmentID: id, CWD: workingDir, PathStyle: info.PathStyle}, Driver: info.Driver}
		opts.EnvResolver = func(resolveCtx context.Context) (env.Driver, error) { return config.EnvManager.Acquire(resolveCtx, id) }
	}
	runtime, _, err := newProductionModels(ctx, config, environmentMap(environment), opts)
	if err != nil {
		return nil, fmt.Errorf("open production model runtime: %w", err)
	}
	return runtime, nil
}

func newProductionModels(ctx context.Context, config ProductionConfig, ambient map[string]string, opts modelcatalog.Options) (*modelcatalog.Runtime, *productionProviderAuthResolver, error) {
	adapters, err := newProductionProviderAdapters(config)
	if err != nil {
		return nil, nil, err
	}
	authResolver, err := newProductionProviderAuthResolver(opts.AgentDir, ambient, config)
	if err != nil {
		return nil, nil, err
	}
	opts.Adapters, opts.AuthResolver = adapters, authResolver
	catalog, err := modelcatalog.NewRuntimeContext(ctx, opts)
	return catalog, authResolver, err
}
