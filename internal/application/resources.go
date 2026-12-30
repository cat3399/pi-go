package application

import (
	"context"
	"errors"
	"fmt"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/installation"
	modelcatalog "github.com/cat3399/pi-go/internal/model"
	"github.com/cat3399/pi-go/internal/resource"
)

var (
	ErrProjectTrustNotRequired = errors.New("project has no resources that require trust")
	ErrProjectBusy             = errors.New("project has an active busy session")
)

type ProjectTrustStatus struct {
	RequiresTrust bool
	Trusted       bool
}

// File, trust and skill mutations in one environment may touch the same
// paths. A slow remote operation must not block a different environment.
func (s *Service) lockResources(ctx context.Context, envID string) (func(), error) {
	done := make(chan struct{})
	for {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		active, loaded := s.resourceWrites.LoadOrStore(envID, done)
		if !loaded {
			return func() { s.resourceWrites.Delete(envID); close(done) }, nil
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-active.(chan struct{}):
		}
	}
}

func (s *Service) ProjectTrust(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error) {
	ctx = normalizeContext(ctx)
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	resolved, style, err := s.validateCWDInEnv(ctx, normID, cwd)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	driver, err := s.acquireEnvDriver(ctx, normID)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	if normID == env.LocalID {
		if err := installation.InitializeProject(ctx, resolved); err != nil {
			return ProjectTrustStatus{}, err
		}
	}
	requires := resource.HasTrustRequiringProjectResourcesForEnv(ctx, driver, resolved)
	if !requires {
		return ProjectTrustStatus{Trusted: true}, nil
	}
	store, err := resource.NewTrustStore(s.paths.AgentDir)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	trusted, _, err := store.GetForEnv(ctx, normID, style, resolved)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	return ProjectTrustStatus{RequiresTrust: true, Trusted: trusted}, nil
}

func (s *Service) TrustProject(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error) {
	return s.setProjectTrust(ctx, envID, cwd, true)
}

func (s *Service) UntrustProject(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error) {
	return s.setProjectTrust(ctx, envID, cwd, false)
}

func (s *Service) setProjectTrust(ctx context.Context, envID, cwd string, trusted bool) (ProjectTrustStatus, error) {
	ctx = normalizeContext(ctx)
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	resolved, style, err := s.validateCWDInEnv(ctx, normID, cwd)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	unlock, err := s.lockResources(ctx, normID)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	defer unlock()
	status, err := s.ProjectTrust(ctx, normID, resolved)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	if trusted && !status.RequiresTrust {
		return ProjectTrustStatus{}, ErrProjectTrustNotRequired
	}

	targetKey := s.projectKeyInEnv(normID, style, resolved)
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	for _, managed := range s.activeSessions() {
		_, managedCWD, _ := managed.identity()
		managedEnv := managed.environmentID()
		if s.projectKeyInEnv(managedEnv, "", managedCWD) == targetKey && managed.busy() {
			return ProjectTrustStatus{}, ErrProjectBusy
		}
	}
	store, err := resource.NewTrustStore(s.paths.AgentDir)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	if err := store.SetForEnv(ctx, normID, style, resolved, trusted); err != nil {
		return ProjectTrustStatus{}, err
	}
	defer s.publishConfiguration(resolved, true, true)

	ids := make(map[string]struct{})
	for _, managed := range s.activeSessions() {
		id, managedCWD, _ := managed.identity()
		managedEnv := managed.environmentID()
		if s.projectKeyInEnv(managedEnv, "", managedCWD) == targetKey {
			ids[id] = struct{}{}
		}
	}
	detached := s.detachSessions(ids)
	var disposeErr error
	for _, managed := range detached {
		id, _, _ := managed.identity()
		disposeErr = errors.Join(disposeErr, managed.dispose(ctx))
		s.events.publish(Event{SessionID: id, Value: SessionCatalogEvent{Change: SessionUpdated}})
	}
	if disposeErr != nil {
		return ProjectTrustStatus{}, fmt.Errorf("restart sessions after updating project trust: %w", disposeErr)
	}
	if !status.RequiresTrust {
		return ProjectTrustStatus{RequiresTrust: false, Trusted: true}, nil
	}
	return ProjectTrustStatus{RequiresTrust: true, Trusted: trusted}, nil
}

func (s *Service) loadResourceSnapshot(ctx context.Context, envID, cwd string) (resource.Snapshot, env.Driver, string, env.PathStyle, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	resolved, style, err := s.validateCWDInEnv(ctx, normID, cwd)
	if err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	driver, err := s.acquireEnvDriver(ctx, normID)
	if err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	if normID == env.LocalID {
		if err := installation.InitializeProject(ctx, resolved); err != nil {
			return resource.Snapshot{}, nil, "", "", err
		}
	}
	envResolver := func(resolveCtx context.Context) (env.FileSource, error) {
		return s.envs.Acquire(resolveCtx, normID)
	}
	bootstrap, err := resource.New(resource.Config{
		CWD:           resolved,
		AgentDir:      s.paths.AgentDir,
		EnvironmentID: normID,
		PathStyle:     style,
		EnvResolver:   envResolver,
	})
	if err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	if err := bootstrap.Reload(ctx); err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	admission, err := bootstrap.Snapshot()
	if err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	settings, err := modelcatalog.LoadEffectiveSettingsForEnv(ctx, s.paths.AgentDir, resolved, admission.Trusted, driver)
	if err != nil {
		return resource.Snapshot{}, nil, "", "", fmt.Errorf("load resource settings: %w", err)
	}
	service, err := resource.New(resource.Config{
		CWD:           resolved,
		AgentDir:      s.paths.AgentDir,
		EnvironmentID: normID,
		PathStyle:     style,
		EnvResolver:   envResolver,
		SkillPaths:    append([]string(nil), settings.Skills...),
		PromptPaths:   append([]string(nil), settings.Prompts...),
	})
	if err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	if err := service.Reload(ctx); err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	snapshot, err := service.Snapshot()
	if err != nil {
		return resource.Snapshot{}, nil, "", "", err
	}
	return snapshot, driver, resolved, style, nil
}
