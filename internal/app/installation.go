package app

import (
	"context"
	"fmt"
	"os"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/installation"
	"github.com/cat3399/pi-go/internal/product"
)

// PrepareProduction initializes process-owned filesystem resources before any
// service reads settings, discovers sessions or publishes a project snapshot.
// ResolveProductionPaths remains the separate, read-only path query.
func PrepareProduction(ctx context.Context, config ProductionConfig) (ProductionPaths, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	paths, err := ResolveProductionPaths(config)
	if err != nil {
		return ProductionPaths{}, err
	}
	importLegacy := config.AgentDir == "" && product.EnvironmentValue(config.Environment, product.AgentDirectoryEnvironment) == ""
	localEnv := env.NormalizeID(config.EnvironmentID) == env.LocalID
	hostBaseDir := paths.WorkingDir
	if !localEnv {
		if cwd, wdErr := os.Getwd(); wdErr == nil && cwd != "" {
			hostBaseDir = cwd
		} else {
			hostBaseDir = "."
		}
	}
	if err := installation.InitializeAgent(ctx, paths.AgentDir, hostBaseDir, config.Environment, importLegacy); err != nil {
		return ProductionPaths{}, fmt.Errorf("initialize agent directory: %w", err)
	}
	if localEnv {
		if err := installation.InitializeProject(ctx, paths.WorkingDir); err != nil {
			return ProductionPaths{}, fmt.Errorf("initialize project directory: %w", err)
		}
	}
	return paths, nil
}

// ProductionDocumentation resolves and installs local pi-go docs and knowledge
// files using the same contract for native and external sessions.
func ProductionDocumentation(ctx context.Context, config ProductionConfig, paths ProductionPaths) (product.Documentation, error) {
	return productionDocumentation(ctx, config, paths)
}

func productionDocumentation(ctx context.Context, config ProductionConfig, paths ProductionPaths) (product.Documentation, error) {
	docsDirectory := ""
	if config.DocsDir != "" {
		baseDir := paths.WorkingDir
		if env.NormalizeID(config.EnvironmentID) != env.LocalID {
			if cwd, wdErr := os.Getwd(); wdErr == nil && cwd != "" {
				baseDir = cwd
			} else {
				baseDir = "."
			}
		}
		directory, err := product.ResolvePath(config.DocsDir, baseDir)
		if err != nil {
			return product.Documentation{}, fmt.Errorf("resolve documentation directory: %w", err)
		}
		info, err := os.Stat(directory)
		if err != nil {
			return product.Documentation{}, fmt.Errorf("open documentation directory: %w", err)
		}
		if !info.IsDir() {
			return product.Documentation{}, fmt.Errorf("documentation path is not a directory: %s", directory)
		}
		docsDirectory = directory
	}
	documentation, err := installation.InstallKnowledge(ctx, paths.AgentDir, config.SourceBundles)
	if err != nil {
		return product.Documentation{}, fmt.Errorf("install product documentation: %w", err)
	}
	if docsDirectory != "" {
		documentation.DocsPath = docsDirectory
	}
	return documentation, nil
}
