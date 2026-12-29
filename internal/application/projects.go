package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/fileio"
	"github.com/cat3399/pi-go/internal/filelock"
)

const (
	projectCatalogVersion  = 1
	maxProjectCatalogBytes = 1 << 20
)

// ProjectInfo is the surface-neutral project directory projection. Removing a
// project only hides this grouping; source files and durable sessions remain
// untouched.
type ProjectInfo struct {
	EnvironmentID string
	Path          string
	Modified      time.Time
	SessionCount  int
}

type storedProject struct {
	EnvironmentID string    `json:"environmentId,omitempty"`
	Path          string    `json:"path"`
	AddedAt       time.Time `json:"addedAt"`
}

type projectCatalogFile struct {
	Version  int             `json:"version"`
	Projects []storedProject `json:"projects,omitempty"`
	Hidden   []string        `json:"hidden,omitempty"`
}

func (s *Service) ListProjects() ([]ProjectInfo, error) {
	sessions, err := s.ListSessions()
	if err != nil {
		return nil, err
	}
	return s.projectsForSessions(sessions)
}

func (s *Service) projectsForSessions(sessions []SessionInfo) ([]ProjectInfo, error) {
	if s == nil {
		return nil, errors.New("application service is unavailable")
	}

	catalog, err := s.readProjectCatalog()
	if err != nil {
		return nil, err
	}
	hidden := make(map[string]struct{}, len(catalog.Hidden))
	for _, raw := range catalog.Hidden {
		hiddenEnv, hiddenPath := decodeHiddenProject(raw)
		if key := s.projectKeyInEnv(hiddenEnv, "", hiddenPath); key != "" {
			hidden[key] = struct{}{}
		}
	}
	projects := make(map[string]ProjectInfo, len(catalog.Projects)+len(sessions))
	for _, stored := range catalog.Projects {
		envID := env.NormalizeID(stored.EnvironmentID)
		key := s.projectKeyInEnv(envID, "", stored.Path)
		if key == "" {
			continue
		}
		if _, removed := hidden[key]; removed {
			continue
		}
		projects[key] = ProjectInfo{EnvironmentID: envID, Path: stored.Path, Modified: stored.AddedAt}
	}
	for _, item := range sessions {
		envID := env.NormalizeID(item.EnvironmentID)
		path, pathErr := s.normalizeProjectPathInEnv(envID, "", item.CWD)
		if pathErr != nil {
			continue
		}
		key := s.projectKeyInEnv(envID, "", path)
		if _, removed := hidden[key]; removed {
			continue
		}
		project := projects[key]
		if project.Path == "" {
			project.EnvironmentID = envID
			project.Path = path
		}
		project.SessionCount++
		if item.Modified.After(project.Modified) {
			project.Modified = item.Modified
		}
		projects[key] = project
	}

	result := make([]ProjectInfo, 0, len(projects))
	for _, project := range projects {
		if project.EnvironmentID == "" {
			project.EnvironmentID = env.LocalID
		}
		result = append(result, project)
	}
	sort.SliceStable(result, func(left, right int) bool {
		if !result[left].Modified.Equal(result[right].Modified) {
			return result[left].Modified.After(result[right].Modified)
		}
		leftPath, rightPath := strings.ToLower(result[left].Path), strings.ToLower(result[right].Path)
		if leftPath != rightPath {
			return leftPath < rightPath
		}
		return result[left].EnvironmentID < result[right].EnvironmentID
	})
	return result, nil
}

func (s *Service) AddProject(ctx context.Context, envID, requested string) (ProjectInfo, error) {
	if s == nil {
		return ProjectInfo{}, errors.New("application service is unavailable")
	}
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return ProjectInfo{}, err
	}
	normEnv, err := validateOptionalEnvID(envID)
	if err != nil {
		return ProjectInfo{}, err
	}
	path, style, err := s.validateCWDInEnv(ctx, normEnv, requested)
	if err != nil {
		return ProjectInfo{}, err
	}
	now := time.Now().UTC()
	storedEnv := normEnv
	if storedEnv == env.LocalID {
		storedEnv = ""
	}

	err = s.editProjectCatalog(ctx, func(catalog *projectCatalogFile) bool {
		key := s.projectKeyInEnv(normEnv, style, path)
		updated := false
		for index := range catalog.Projects {
			if s.projectKeyInEnv(catalog.Projects[index].EnvironmentID, "", catalog.Projects[index].Path) == key {
				catalog.Projects[index] = storedProject{EnvironmentID: storedEnv, Path: path, AddedAt: now}
				updated = true
				break
			}
		}
		if !updated {
			catalog.Projects = append(catalog.Projects, storedProject{EnvironmentID: storedEnv, Path: path, AddedAt: now})
		}
		catalog.Hidden = s.removeHiddenProject(catalog.Hidden, key)
		return true
	})
	if err != nil {
		return ProjectInfo{}, err
	}

	s.events.publish(Event{Value: ProjectCatalogEvent{Change: ProjectAdded, EnvironmentID: normEnv, Path: path}})
	return ProjectInfo{EnvironmentID: normEnv, Path: path, Modified: now}, nil
}

func (s *Service) RemoveProject(ctx context.Context, envID, requested string) error {
	if s == nil {
		return errors.New("application service is unavailable")
	}
	if err := normalizeContext(ctx).Err(); err != nil {
		return err
	}
	normEnv, err := validateOptionalEnvID(envID)
	if err != nil {
		return err
	}
	path, err := s.normalizeProjectPathInEnv(normEnv, "", requested)
	if err != nil {
		return err
	}
	key := s.projectKeyInEnv(normEnv, "", path)

	err = s.editProjectCatalog(ctx, func(catalog *projectCatalogFile) bool {
		projects := catalog.Projects[:0]
		for _, project := range catalog.Projects {
			if s.projectKeyInEnv(project.EnvironmentID, "", project.Path) != key {
				projects = append(projects, project)
			}
		}
		catalog.Projects = projects
		if !s.containsHiddenProject(catalog.Hidden, key) {
			catalog.Hidden = append(catalog.Hidden, encodeHiddenProject(normEnv, path))
		}
		return true
	})
	if err != nil {
		return err
	}

	s.events.publish(Event{Value: ProjectCatalogEvent{Change: ProjectRemoved, EnvironmentID: normEnv, Path: path}})
	return nil
}

// Creating a durable session makes a previously hidden project visible.
func (s *Service) activateProjectInEnv(ctx context.Context, envID string, style env.PathStyle, path string) error {
	key := s.projectKeyInEnv(envID, style, path)
	if key == "" {
		return nil
	}
	return s.editProjectCatalog(ctx, func(catalog *projectCatalogFile) bool {
		before := len(catalog.Hidden)
		catalog.Hidden = s.removeHiddenProject(catalog.Hidden, key)
		return len(catalog.Hidden) != before
	})
}

func (s *Service) editProjectCatalog(ctx context.Context, edit func(*projectCatalogFile) bool) error {
	ctx = normalizeContext(ctx)
	unlock, err := filelock.Acquire(ctx, filepath.Join(s.paths.AgentDir, "projects.json.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	catalog, err := s.readProjectCatalog()
	if err != nil || !edit(&catalog) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.writeProjectCatalogLocked(catalog)
}

func (s *Service) readProjectCatalog() (projectCatalogFile, error) {
	path := filepath.Join(s.paths.AgentDir, "projects.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return projectCatalogFile{Version: projectCatalogVersion}, nil
	}
	if err != nil {
		return projectCatalogFile{}, err
	}
	if len(data) > maxProjectCatalogBytes {
		return projectCatalogFile{}, fmt.Errorf("projects.json exceeds %d bytes", maxProjectCatalogBytes)
	}
	var catalog projectCatalogFile
	if err := json.Unmarshal(data, &catalog); err != nil {
		return projectCatalogFile{}, fmt.Errorf("decode projects.json: %w", err)
	}
	if catalog.Version != 0 && catalog.Version != projectCatalogVersion {
		return projectCatalogFile{}, fmt.Errorf("unsupported projects.json version %d", catalog.Version)
	}
	catalog.Version = projectCatalogVersion
	catalog.Projects = s.uniqueStoredProjects(catalog.Projects)
	catalog.Hidden = s.uniqueHiddenProjects(catalog.Hidden)
	return catalog, nil
}

func (s *Service) writeProjectCatalogLocked(catalog projectCatalogFile) error {
	catalog.Version = projectCatalogVersion
	catalog.Projects = s.uniqueStoredProjects(catalog.Projects)
	catalog.Hidden = s.uniqueHiddenProjects(catalog.Hidden)
	sort.SliceStable(catalog.Projects, func(left, right int) bool {
		return catalog.Projects[left].AddedAt.After(catalog.Projects[right].AddedAt)
	})
	sort.Slice(catalog.Hidden, func(left, right int) bool {
		return strings.ToLower(catalog.Hidden[left]) < strings.ToLower(catalog.Hidden[right])
	})
	data, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(s.paths.AgentDir, 0o700); err != nil {
		return err
	}
	return fileio.WritePrivate(filepath.Join(s.paths.AgentDir, "projects.json"), data)
}

func encodeHiddenProject(envID, path string) string {
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		return path
	}
	return "env:" + normID + ":" + path
}

func decodeHiddenProject(raw string) (string, string) {
	if strings.HasPrefix(raw, "env:") {
		rest := raw[len("env:"):]
		if idx := strings.IndexByte(rest, ':'); idx > 0 {
			candidateEnv := rest[:idx]
			candidatePath := rest[idx+1:]
			if env.ValidateID(candidateEnv) == nil && candidatePath != "" {
				return env.NormalizeID(candidateEnv), candidatePath
			}
		}
	}
	return env.LocalID, raw
}

func normalizeProjectPath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("project path is required")
	}
	path, err := filepath.Abs(value)
	if err != nil {
		return "", fmt.Errorf("resolve project path: %w", err)
	}
	return filepath.Clean(path), nil
}

func projectPathKey(value string) string {
	path, err := normalizeProjectPath(value)
	if err != nil {
		return ""
	}
	return path
}

func (s *Service) containsHiddenProject(paths []string, key string) bool {
	for _, raw := range paths {
		hiddenEnv, hiddenPath := decodeHiddenProject(raw)
		if s.projectKeyInEnv(hiddenEnv, "", hiddenPath) == key {
			return true
		}
	}
	return false
}

func (s *Service) removeHiddenProject(paths []string, key string) []string {
	result := make([]string, 0, len(paths))
	for _, raw := range paths {
		hiddenEnv, hiddenPath := decodeHiddenProject(raw)
		if s.projectKeyInEnv(hiddenEnv, "", hiddenPath) != key {
			result = append(result, raw)
		}
	}
	return result
}

func (s *Service) uniqueHiddenProjects(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	result := make([]string, 0, len(paths))
	for _, raw := range paths {
		hiddenEnv, hiddenPath := decodeHiddenProject(raw)
		normalized, err := s.normalizeProjectPathInEnv(hiddenEnv, "", hiddenPath)
		if err != nil {
			continue
		}
		key := s.projectKeyInEnv(hiddenEnv, "", normalized)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, encodeHiddenProject(hiddenEnv, normalized))
	}
	return result
}

func (s *Service) uniqueStoredProjects(projects []storedProject) []storedProject {
	seen := make(map[string]int, len(projects))
	result := make([]storedProject, 0, len(projects))
	for _, project := range projects {
		envID := env.NormalizeID(project.EnvironmentID)
		path, err := s.normalizeProjectPathInEnv(envID, "", project.Path)
		if err != nil {
			continue
		}
		storedEnv := envID
		if storedEnv == env.LocalID {
			storedEnv = ""
		}
		key := s.projectKeyInEnv(envID, "", path)
		if index, exists := seen[key]; exists {
			if project.AddedAt.After(result[index].AddedAt) {
				result[index] = storedProject{EnvironmentID: storedEnv, Path: path, AddedAt: project.AddedAt}
			}
			continue
		}
		seen[key] = len(result)
		result = append(result, storedProject{EnvironmentID: storedEnv, Path: path, AddedAt: project.AddedAt})
	}
	return result
}
