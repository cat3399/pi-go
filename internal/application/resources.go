package application

import (
	"context"
	"errors"
	"fmt"
	"strings"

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

func (s *Service) ProjectTrust(ctx context.Context, cwd string) (ProjectTrustStatus, error) {
	return s.ProjectTrustInEnv(ctx, env.LocalID, cwd)
}

func (s *Service) ProjectTrustInEnv(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return ProjectTrustStatus{}, err
		}
	}
	normID := env.NormalizeID(envID)
	resolved, style, err := s.validateCWDInEnv(ctx, normID, cwd)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	var requires bool
	if normID == env.LocalID {
		if err := installation.InitializeProject(ctx, resolved); err != nil {
			return ProjectTrustStatus{}, err
		}
		requires = resource.HasTrustRequiringProjectResources(resolved)
	} else {
		driver, err := s.envs.Acquire(ctx, normID)
		if err != nil {
			return ProjectTrustStatus{}, err
		}
		requires = resource.HasTrustRequiringProjectResourcesForEnv(ctx, driver, resolved)
	}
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

func (s *Service) TrustProject(ctx context.Context, cwd string) (ProjectTrustStatus, error) {
	return s.TrustProjectInEnv(ctx, env.LocalID, cwd)
}

func (s *Service) TrustProjectInEnv(ctx context.Context, envID, cwd string) (ProjectTrustStatus, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return ProjectTrustStatus{}, err
		}
	}
	normID := env.NormalizeID(envID)
	resolved, style, err := s.validateCWDInEnv(ctx, normID, cwd)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	status, err := s.ProjectTrustInEnv(ctx, normID, resolved)
	if err != nil {
		return ProjectTrustStatus{}, err
	}
	if !status.RequiresTrust {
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
	if err := store.SetForEnv(ctx, normID, style, resolved, true); err != nil {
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
		return ProjectTrustStatus{}, fmt.Errorf("restart sessions after trusting project: %w", disposeErr)
	}
	return ProjectTrustStatus{RequiresTrust: true, Trusted: true}, nil
}

func (s *Service) loadResourceSnapshot(ctx context.Context, cwd string) (resource.Snapshot, error) {
	cwd, err := ValidateCWD(cwd)
	if err != nil {
		return resource.Snapshot{}, err
	}
	if err := installation.InitializeProject(normalizeContext(ctx), cwd); err != nil {
		return resource.Snapshot{}, err
	}
	bootstrap, err := resource.New(resource.Config{CWD: cwd, AgentDir: s.paths.AgentDir})
	if err != nil {
		return resource.Snapshot{}, err
	}
	if err := bootstrap.Reload(normalizeContext(ctx)); err != nil {
		return resource.Snapshot{}, err
	}
	admission, err := bootstrap.Snapshot()
	if err != nil {
		return resource.Snapshot{}, err
	}
	settings, err := modelcatalog.LoadEffectiveSettings(s.paths.AgentDir, cwd, admission.Trusted)
	if err != nil {
		return resource.Snapshot{}, fmt.Errorf("load resource settings: %w", err)
	}
	service, err := resource.New(resource.Config{
		CWD: cwd, AgentDir: s.paths.AgentDir,
		SkillPaths: append([]string(nil), settings.Skills...), PromptPaths: append([]string(nil), settings.Prompts...),
	})
	if err != nil {
		return resource.Snapshot{}, err
	}
	if err := service.Reload(normalizeContext(ctx)); err != nil {
		return resource.Snapshot{}, err
	}
	return service.Snapshot()
}
