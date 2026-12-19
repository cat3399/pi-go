package application

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

var ErrResourceAccessDenied = errors.New("access denied")

func (s *Service) resourceRoots() ([]string, error) {
	return s.resourceRootsInEnv(env.LocalID, env.LocalPathStyle())
}

func (s *Service) resourceRootsInEnv(envID string, style env.PathStyle) ([]string, error) {
	normID := env.NormalizeID(envID)
	var roots []string
	if normID == env.LocalID {
		roots = []string{s.paths.WorkingDir}
	}
	s.projectMu.Lock()
	projects, err := s.readProjectCatalogLocked()
	s.projectMu.Unlock()
	if err != nil {
		return nil, err
	}
	for _, project := range projects.Projects {
		projEnv := env.NormalizeID(project.EnvironmentID)
		if projEnv != normID || project.Path == "" {
			continue
		}
		key := s.projectKeyInEnv(projEnv, style, project.Path)
		if key != "" && !s.containsHiddenProject(projects.Hidden, key) {
			roots = append(roots, project.Path)
		}
	}
	cwds, err := s.sessionResourceDirectoriesForEnv(normID)
	if err != nil {
		return nil, err
	}
	for _, cwd := range cwds {
		if cwd != "" {
			roots = append(roots, cwd)
		}
	}
	s.allowedRootMu.RLock()
	for root := range s.allowedRoots {
		if env.NormalizeID(root.EnvID) == normID && root.Path != "" {
			roots = append(roots, root.Path)
		}
	}
	s.allowedRootMu.RUnlock()
	if normID == env.LocalID {
		return uniqueCleanPaths(roots), nil
	}
	return uniqueCleanEnvPaths(style, roots), nil
}

func (s *Service) sessionResourceDirectoriesForEnv(envID string) ([]string, error) {
	normID := env.NormalizeID(envID)
	locations, err := s.sessionCatalog.ListDirectories()
	if err != nil {
		return nil, err
	}
	type dirEntry struct {
		envID string
		cwd   string
	}
	byID := make(map[string]dirEntry, len(locations))
	hasDuplicate := false
	for _, location := range locations {
		if _, duplicate := byID[location.ID]; duplicate {
			hasDuplicate = true
			break
		}
		byID[location.ID] = dirEntry{envID: env.NormalizeID(location.EnvironmentID), cwd: location.Cwd}
	}
	if hasDuplicate {
		// Existing discovery resolves duplicate IDs in activity order. Only
		// that exceptional case requires full metadata to preserve its choice.
		sessions, err := s.ListSessions()
		if err != nil {
			return nil, err
		}
		byID = make(map[string]dirEntry, len(sessions))
		for _, info := range sessions {
			byID[info.ID] = dirEntry{envID: env.NormalizeID(info.EnvironmentID), cwd: info.CWD}
		}
	}
	if extSessions, extErr := s.backendSessions(); extErr == nil {
		for _, info := range extSessions {
			byID[info.ID] = dirEntry{envID: env.NormalizeID(info.EnvironmentID), cwd: info.CWD}
		}
	}
	extra := make([]dirEntry, 0)
	appendActiveEnv := func(manager *session.SessionManager, activeEnvID, activeCWD string) {
		activeEnvID = env.NormalizeID(activeEnvID)
		if activeCWD == "" {
			return
		}
		if manager != nil {
			location := manager.Location()
			locEnvID := env.NormalizeID(location.EnvironmentID)
			if activeEnvID == locEnvID && activeCWD == location.Cwd {
				return
			}
			// When OpenSessionManager overrides a stale disk header CWD without
			// an explicit EnvironmentChange entry, ActiveEnvironment falls back
			// to header.WorkingDir(). Do not re-authorize the stale header CWD.
			header := manager.Header()
			if location.Cwd != "" &&
				activeEnvID == env.NormalizeID(header.EnvironmentID()) &&
				activeCWD == header.WorkingDir() &&
				activeCWD != location.Cwd &&
				!sessionHasEnvironmentChange(manager) {
				return
			}
		}
		extra = append(extra, dirEntry{envID: activeEnvID, cwd: activeCWD})
	}
	for _, managed := range s.activeSessions() {
		if managed.session != nil && managed.session.Runtime() != nil {
			if current := managed.session.Runtime().Session(); current != nil {
				manager := current.SessionManager()
				if manager != nil {
					location := manager.Location()
					byID[location.ID] = dirEntry{envID: env.NormalizeID(location.EnvironmentID), cwd: location.Cwd}
				}
				activeEnvID, activeCWD := current.ActiveEnvironment()
				appendActiveEnv(manager, activeEnvID, activeCWD)
				continue
			}
		}
		if manager := managed.manager(); manager != nil {
			location := manager.Location()
			byID[location.ID] = dirEntry{envID: env.NormalizeID(location.EnvironmentID), cwd: location.Cwd}
			activeEnvID, activeCWD, _ := manager.ActiveEnvironment()
			appendActiveEnv(manager, activeEnvID, activeCWD)
		} else if managed.external != nil {
			id, cwd, _ := managed.identity()
			byID[id] = dirEntry{envID: managed.environmentID(), cwd: cwd}
		}
	}
	result := make([]string, 0, len(byID)+len(extra))
	for _, item := range byID {
		if item.envID == normID && item.cwd != "" {
			result = append(result, item.cwd)
		}
	}
	for _, item := range extra {
		if item.envID == normID && item.cwd != "" {
			result = append(result, item.cwd)
		}
	}
	return result, nil
}

func sessionHasEnvironmentChange(manager *session.SessionManager) bool {
	if manager == nil {
		return false
	}
	path, err := manager.BranchPath("")
	if err != nil {
		return false
	}
	for i := len(path) - 1; i >= 0; i-- {
		if _, ok := path[i].EnvironmentChange(); ok {
			return true
		}
	}
	return false
}

func (s *Service) allowResourceRoot(root string) {
	s.allowResourceRootInEnv(env.LocalID, env.LocalPathStyle(), root)
}

func (s *Service) allowResourceRootInEnv(envID string, style env.PathStyle, root string) {
	normID := env.NormalizeID(envID)
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return
	}
	var cleaned string
	if normID == env.LocalID {
		resolved, err := filepath.Abs(trimmed)
		if err != nil || resolved == "" {
			return
		}
		cleaned = filepath.Clean(resolved)
	} else {
		if style == "" {
			style = s.envPathStyleNoIO(normID, trimmed)
		}
		cleaned = env.CleanPath(style, trimmed)
		if !env.IsAbsPath(style, cleaned) {
			return
		}
	}
	s.allowedRootMu.Lock()
	s.allowedRoots[env.ProjectKey{EnvID: normID, Path: cleaned}] = struct{}{}
	s.allowedRootMu.Unlock()
}

func (s *Service) authorizeResourcePath(target string, mustExist bool) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" || !filepath.IsAbs(target) {
		return "", ErrResourceAccessDenied
	}
	resolved := filepath.Clean(target)
	roots, err := s.resourceRoots()
	if err != nil {
		return "", err
	}
	allowed := false
	for _, root := range roots {
		if resourcePathWithin(root, resolved) {
			allowed = true
			break
		}
		if realRoot, rootErr := filepath.EvalSymlinks(root); rootErr == nil && resourcePathWithin(realRoot, resolved) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", ErrResourceAccessDenied
	}
	if !mustExist {
		existing := resolved
		for {
			realExisting, evalErr := filepath.EvalSymlinks(existing)
			if evalErr == nil {
				relativeTail, relativeErr := filepath.Rel(existing, resolved)
				if relativeErr != nil || filepath.IsAbs(relativeTail) || relativeTail == ".." || strings.HasPrefix(relativeTail, ".."+string(filepath.Separator)) {
					return "", ErrResourceAccessDenied
				}
				realResolved := filepath.Clean(filepath.Join(realExisting, relativeTail))
				for _, root := range roots {
					realRoot, rootErr := filepath.EvalSymlinks(root)
					if rootErr == nil && resourcePathWithin(realRoot, realResolved) {
						return realResolved, nil
					}
				}
				return "", ErrResourceAccessDenied
			}
			if !errors.Is(evalErr, os.ErrNotExist) {
				return "", evalErr
			}
			parent := filepath.Dir(existing)
			if parent == existing {
				return "", ErrResourceAccessDenied
			}
			existing = parent
		}
	}
	realTarget, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", err
	}
	for _, root := range roots {
		realRoot, rootErr := filepath.EvalSymlinks(root)
		if rootErr == nil && resourcePathWithin(realRoot, realTarget) {
			return realTarget, nil
		}
	}
	return "", ErrResourceAccessDenied
}

func (s *Service) authorizeResourcePathInEnv(ctx context.Context, envID, target string, mustExist bool) (env.Driver, string, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	rawEnvID := strings.TrimSpace(envID)
	if rawEnvID != "" {
		if err := env.ValidateID(rawEnvID); err != nil {
			return nil, "", err
		}
	}
	normID := env.NormalizeID(rawEnvID)
	if normID == env.LocalID {
		resolved, err := s.authorizeResourcePath(target, mustExist)
		if err != nil {
			return nil, "", err
		}
		var driver env.Driver
		if s.envs != nil {
			driver, _ = s.envs.Acquire(ctx, env.LocalID)
		}
		return driver, resolved, nil
	}
	if s == nil || s.envs == nil {
		return nil, "", errors.New("environment manager is unavailable")
	}
	driver, err := s.envs.Acquire(ctx, normID)
	if err != nil {
		return nil, "", err
	}
	fio := driver.FileIO()
	if fio == nil {
		return nil, "", env.ErrUnsupported
	}
	style := driver.PathStyle()
	target = strings.TrimSpace(target)
	if target == "" || !env.IsAbsPath(style, target) {
		return nil, "", ErrResourceAccessDenied
	}
	resolved := env.CleanPath(style, target)
	roots, err := s.resourceRootsInEnv(normID, style)
	if err != nil {
		return nil, "", err
	}
	realRoots := make(map[string]string, len(roots))
	resolveRootReal := func(root string) (string, bool) {
		if cached, ok := realRoots[root]; ok {
			return cached, cached != ""
		}
		real, rpErr := fio.Realpath(ctx, root)
		if rpErr != nil {
			realRoots[root] = ""
			return "", false
		}
		real = env.CleanPath(style, real)
		realRoots[root] = real
		return real, true
	}

	allowed := false
	for _, root := range roots {
		if env.PathWithin(style, root, resolved) {
			allowed = true
			break
		}
	}
	if !allowed {
		for _, root := range roots {
			if realRoot, ok := resolveRootReal(root); ok && env.PathWithin(style, realRoot, resolved) {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return nil, "", ErrResourceAccessDenied
	}

	withinAnyRoot := func(candidate string) bool {
		for _, root := range roots {
			if env.PathWithin(style, root, candidate) {
				return true
			}
		}
		for _, root := range roots {
			if realRoot, ok := resolveRootReal(root); ok && env.PathWithin(style, realRoot, candidate) {
				return true
			}
		}
		return false
	}

	if !mustExist {
		existing := resolved
		for {
			realExisting, evalErr := fio.Realpath(ctx, existing)
			if evalErr == nil {
				realExisting = env.CleanPath(style, realExisting)
				relTail, relErr := env.RelPath(style, existing, resolved)
				if relErr != nil || env.IsAbsPath(style, relTail) || relTail == ".." ||
					strings.HasPrefix(relTail, "../") || strings.HasPrefix(relTail, `..\`) {
					return nil, "", ErrResourceAccessDenied
				}
				realResolved := realExisting
				if relTail != "." {
					realResolved = env.JoinPath(style, realExisting, relTail)
				}
				if withinAnyRoot(realResolved) {
					return driver, realResolved, nil
				}
				return nil, "", ErrResourceAccessDenied
			}
			if errors.Is(evalErr, env.ErrUnsupported) {
				return driver, resolved, nil
			}
			if !errors.Is(evalErr, os.ErrNotExist) {
				return nil, "", evalErr
			}
			parent := env.DirPath(style, existing)
			if parent == existing {
				return nil, "", ErrResourceAccessDenied
			}
			existing = parent
		}
	}

	realTarget, err := fio.Realpath(ctx, resolved)
	if errors.Is(err, env.ErrUnsupported) {
		if _, statErr := fio.Stat(ctx, resolved); statErr != nil {
			return nil, "", statErr
		}
		return driver, resolved, nil
	}
	if err != nil {
		return nil, "", err
	}
	realTarget = env.CleanPath(style, realTarget)
	if withinAnyRoot(realTarget) {
		return driver, realTarget, nil
	}
	return nil, "", ErrResourceAccessDenied
}

func resourcePathWithin(root, target string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	return relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func uniqueCleanPaths(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		resolved, err := filepath.Abs(value)
		if err != nil {
			continue
		}
		resolved = filepath.Clean(resolved)
		if _, exists := seen[resolved]; exists {
			continue
		}
		seen[resolved] = struct{}{}
		result = append(result, resolved)
	}
	return result
}

func uniqueCleanEnvPaths(style env.PathStyle, values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		cleaned := env.CleanPath(style, trimmed)
		if !env.IsAbsPath(style, cleaned) {
			continue
		}
		key := env.PathKey(style, cleaned)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, cleaned)
	}
	return result
}
