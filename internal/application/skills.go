package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/fileio"
	"github.com/cat3399/pi-go/internal/product"
	"github.com/cat3399/pi-go/internal/resource"
)

type SkillInstallScope string

const (
	SkillScopeGlobal  SkillInstallScope = "global"
	SkillScopeProject SkillInstallScope = "project"
)

type SkillSourceInfo struct {
	Source string
	Scope  string
}

type SkillInstallInfo struct {
	Package            string
	Scope              SkillInstallScope
	Source             string
	SourceType         string
	SkillsShURL        string
	SkillPath          string
	Ref                string
	VersionHash        string
	CanCheckForUpdates bool
}

type SkillInfo struct {
	Name                   string
	Description            string
	FilePath               string
	BaseDir                string
	DisableModelInvocation bool
	Editable               bool
	Removable              bool
	SourceInfo             SkillSourceInfo
	Install                *SkillInstallInfo
}

type ResourceCollision struct {
	ResourceType string
	Name         string
	WinnerPath   string
	LoserPath    string
	WinnerSource string
	LoserSource  string
}

type ResourceDiagnostic struct {
	Type      string
	Message   string
	Path      string
	Collision *ResourceCollision
}

type SkillsSnapshot struct {
	Skills                 []SkillInfo
	Diagnostics            []ResourceDiagnostic
	ProjectResourcesLoaded bool
}

type skillLockEntry struct {
	Source          string `json:"source,omitempty"`
	SourceType      string `json:"sourceType,omitempty"`
	SkillPath       string `json:"skillPath,omitempty"`
	Ref             string `json:"ref,omitempty"`
	SkillFolderHash string `json:"skillFolderHash,omitempty"`
	ComputedHash    string `json:"computedHash,omitempty"`
}

type skillLockFile struct {
	Version int                       `json:"version,omitempty"`
	Skills  map[string]skillLockEntry `json:"skills"`
}

func (s *Service) ListSkills(ctx context.Context, envID, cwd string) (SkillsSnapshot, error) {
	ctx = normalizeContext(ctx)
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return SkillsSnapshot{}, err
	}
	snapshot, driver, resolved, style, err := s.loadResourceSnapshot(ctx, normID, cwd)
	if err != nil {
		return SkillsSnapshot{}, err
	}
	globalLock := readSkillLock(s.globalSkillLockPath())
	var projectLock map[string]skillLockEntry
	if normID == env.LocalID {
		projectLock = readSkillLock(filepath.Join(resolved, "skills-lock.json"))
	} else if driver != nil && driver.FileIO() != nil {
		projectLock = readSkillLockInEnv(ctx, driver.FileIO(), env.JoinPath(style, resolved, "skills-lock.json"))
	} else {
		projectLock = map[string]skillLockEntry{}
	}
	result := SkillsSnapshot{
		Skills:                 make([]SkillInfo, 0, len(snapshot.Skills)),
		Diagnostics:            make([]ResourceDiagnostic, 0, len(snapshot.Diagnostics)),
		ProjectResourcesLoaded: snapshot.Trusted,
	}
	agentSkillsRoot := canonicalDirOrClean(filepath.Join(s.paths.AgentDir, "skills"))
	localProjectSkillsRoot := ""
	if normID == env.LocalID && resolved != "" {
		localProjectSkillsRoot = canonicalDirOrClean(filepath.Join(resolved, product.DirectoryName, "skills"))
	}
	for _, value := range snapshot.Skills {
		info := SkillInfo{
			Name: value.Name, Description: value.Description, FilePath: value.Path, BaseDir: value.BaseDir,
			DisableModelInvocation: value.DisableModelInvocation,
			SourceInfo:             SkillSourceInfo{Source: value.Source.Source, Scope: string(value.Source.Scope)},
		}
		info.Install = s.skillInstallInfoInEnv(normID, style, resolved, value, globalLock, projectLock)
		managed := info.Install != nil
		if !managed {
			if isRemoteSkillRecord(normID, value) {
				remoteProjRoot := env.JoinPath(style, env.JoinPath(style, resolved, product.DirectoryName), "skills")
				managed = env.PathWithin(style, remoteProjRoot, value.Path)
			} else {
				candCanon, err := canonicalExistingPath(value.Path)
				if err != nil {
					candCanon = filepath.Clean(value.Path)
				}
				_, linkErr := os.Lstat(filepath.Join(s.paths.AgentDir, "skills", value.Name))
				inSharedManaged := linkErr == nil && pathWithin(candCanon, canonicalDirOrClean(s.globalSkillsDirectory()))
				managed = pathWithin(candCanon, agentSkillsRoot) ||
					inSharedManaged ||
					(localProjectSkillsRoot != "" && pathWithin(candCanon, localProjectSkillsRoot))
			}
		}
		info.Removable = managed
		info.Editable = managed && info.Install == nil
		result.Skills = append(result.Skills, info)
	}
	for _, diagnostic := range snapshot.Diagnostics {
		mapped := ResourceDiagnostic{Type: diagnostic.Kind, Message: diagnostic.Message, Path: diagnostic.Path}
		if diagnostic.Kind == "collision" {
			mapped.Collision = &ResourceCollision{
				ResourceType: diagnostic.Resource, Name: diagnostic.Name,
				WinnerPath: diagnostic.WinnerPath, LoserPath: diagnostic.LoserPath,
				WinnerSource: diagnostic.WinnerSource.Source, LoserSource: diagnostic.LoserSource.Source,
			}
		}
		result.Diagnostics = append(result.Diagnostics, mapped)
	}
	return result, nil
}

func isRemoteSkillRecord(normID string, skill resource.Skill) bool {
	if normID == env.LocalID {
		return false
	}
	skillEnv := strings.TrimSpace(skill.EnvironmentID)
	return skillEnv != "" && skillEnv != "core" && env.NormalizeID(skillEnv) != env.LocalID
}

func (s *Service) skillInstallInfo(cwd string, skill resource.Skill, global, project map[string]skillLockEntry) *SkillInstallInfo {
	return s.skillInstallInfoInEnv(env.LocalID, env.LocalPathStyle(), cwd, skill, global, project)
}

func (s *Service) skillInstallInfoInEnv(envID string, style env.PathStyle, cwd string, skill resource.Skill, global, project map[string]skillLockEntry) *SkillInstallInfo {
	var scope SkillInstallScope
	var entries map[string]skillLockEntry
	if isRemoteSkillRecord(envID, skill) {
		projectSkillsDir := env.JoinPath(style, env.JoinPath(style, cwd, product.DirectoryName), "skills")
		if env.PathWithin(style, projectSkillsDir, skill.Path) {
			scope, entries = SkillScopeProject, project
		} else {
			return nil
		}
	} else {
		file := filepath.Clean(skill.Path)
		switch {
		case pathWithin(file, filepath.Join(s.paths.AgentDir, "skills")), pathWithin(file, s.globalSkillsDirectory()):
			scope, entries = SkillScopeGlobal, global
		case envID == env.LocalID && pathWithin(file, filepath.Join(cwd, product.DirectoryName, "skills")):
			scope, entries = SkillScopeProject, project
		default:
			return nil
		}
	}
	entry, ok := findSkillLockEntry(entries, skill.Name)
	if !ok || strings.TrimSpace(entry.Source) == "" {
		return nil
	}
	source := normalizeSkillSource(entry.Source, entry.SourceType)
	if source == "" {
		return nil
	}
	version := entry.ComputedHash
	if scope == SkillScopeGlobal {
		version = entry.SkillFolderHash
	}
	isGitHub := entry.SourceType == "github" && validGitHubSource(source)
	canCheck := isGitHub && entry.SkillPath != "" && version != "" && (scope == SkillScopeGlobal || entry.Ref == "")
	return &SkillInstallInfo{
		Package: source + "@" + skill.Name, Scope: scope, Source: source, SourceType: entry.SourceType,
		SkillsShURL: skillsShSkillURL(s.skillsAPI, source, skill.Name, entry.SourceType),
		SkillPath:   entry.SkillPath, Ref: entry.Ref, VersionHash: version, CanCheckForUpdates: canCheck,
	}
}

func (s *Service) SetSkillModelInvocation(ctx context.Context, envID, cwd, filePath string, disabled bool) error {
	ctx = normalizeContext(ctx)
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return err
	}
	unlock, err := s.lockResources(ctx, normID)
	if err != nil {
		return err
	}
	defer unlock()
	snapshot, driver, resolved, style, err := s.loadResourceSnapshot(ctx, normID, cwd)
	if err != nil {
		return err
	}

	var (
		fio             env.FileIO
		remoteRequested string
		remoteKey       string
		remoteExists    bool
	)
	if normID != env.LocalID && driver != nil && driver.FileIO() != nil {
		fio = driver.FileIO()
		if trimmed := strings.TrimSpace(filePath); trimmed != "" && env.IsAbsPath(style, trimmed) {
			if canonical, canonErr := canonicalExistingEnvPath(ctx, fio, style, trimmed); canonErr == nil {
				remoteRequested = canonical
				remoteKey = env.PathKey(style, canonical)
				remoteExists = true
			}
		}
	}
	localRequested, localErr := canonicalExistingPath(filePath)
	localExists := localErr == nil

	var (
		selected         *resource.Skill
		selectedIsRemote bool
	)
	for index := range snapshot.Skills {
		candidate := snapshot.Skills[index]
		if isRemoteSkillRecord(normID, candidate) {
			if !remoteExists || fio == nil {
				continue
			}
			candPath, candErr := canonicalExistingEnvPath(ctx, fio, style, candidate.Path)
			if candErr == nil && env.PathKey(style, candPath) == remoteKey {
				selected = &snapshot.Skills[index]
				selectedIsRemote = true
				break
			}
			continue
		}
		if !localExists {
			continue
		}
		candPath, candErr := canonicalExistingPath(candidate.Path)
		if candErr == nil && candPath == localRequested {
			selected = &snapshot.Skills[index]
			selectedIsRemote = false
			break
		}
	}
	if selected == nil {
		if localExists || remoteExists {
			return os.ErrPermission
		}
		return os.ErrNotExist
	}
	if selected.DisableModelInvocation == disabled {
		return nil
	}

	if selectedIsRemote {
		info, statErr := fio.Stat(ctx, remoteRequested)
		if statErr != nil || !info.IsRegular {
			return os.ErrNotExist
		}
		rc, _, openErr := fio.OpenRead(ctx, remoteRequested)
		if openErr != nil {
			return openErr
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, resource.DefaultMaxFileBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return readErr
		}
		if int64(len(data)) > resource.DefaultMaxFileBytes || !utf8.Valid(data) {
			return errors.New("skill file is invalid or too large")
		}
		updated, rewriteErr := rewriteSkillInvocation(data, disabled)
		if rewriteErr != nil {
			return rewriteErr
		}
		if bytes.Equal(updated, data) {
			return nil
		}
		perm := info.Mode.Perm()
		if perm == 0 {
			perm = 0o644
		}
		if err := fio.WriteAtomic(ctx, remoteRequested, bytes.NewReader(updated), perm, env.WriteReplace); err != nil {
			return err
		}
		defer s.publishConfiguration(resolved, false, true)
		verified, _, _, _, verifyErr := s.loadResourceSnapshot(ctx, normID, resolved)
		if verifyErr == nil {
			for _, value := range verified.Skills {
				if !isRemoteSkillRecord(normID, value) {
					continue
				}
				candPath, candErr := canonicalExistingEnvPath(ctx, fio, style, value.Path)
				if candErr == nil && env.PathKey(style, candPath) == remoteKey && value.DisableModelInvocation == disabled {
					return nil
				}
			}
			verifyErr = errors.New("updated skill was not discoverable")
		}
		rollbackErr := fio.WriteAtomic(ctx, remoteRequested, bytes.NewReader(data), perm, env.WriteReplace)
		return errors.Join(fmt.Errorf("verify updated skill: %w", verifyErr), rollbackErr)
	}

	// A remote project may select a user skill stored on the core host.
	if normID != env.LocalID {
		unlockLocal, err := s.lockResources(ctx, env.LocalID)
		if err != nil {
			return err
		}
		defer unlockLocal()
	}
	info, err := os.Stat(localRequested)
	if err != nil || !info.Mode().IsRegular() {
		return os.ErrNotExist
	}
	data, err := os.ReadFile(localRequested)
	if err != nil {
		return err
	}
	if int64(len(data)) > resource.DefaultMaxFileBytes || !utf8.Valid(data) {
		return errors.New("skill file is invalid or too large")
	}
	updated, err := rewriteSkillInvocation(data, disabled)
	if err != nil {
		return err
	}
	if bytes.Equal(updated, data) {
		return nil
	}
	if err := fileio.WriteAtomic(localRequested, updated, info.Mode().Perm()); err != nil {
		return err
	}
	scope := resolved
	if selected.Source.Scope == resource.ScopeUser || selected.Source.Scope == resource.ScopeGlobal {
		scope = ""
	}
	defer s.publishConfiguration(scope, false, true)
	verified, _, _, _, verifyErr := s.loadResourceSnapshot(ctx, normID, resolved)
	if verifyErr == nil {
		for _, value := range verified.Skills {
			if isRemoteSkillRecord(normID, value) {
				continue
			}
			candidate, candidateErr := canonicalExistingPath(value.Path)
			if candidateErr == nil && candidate == localRequested && value.DisableModelInvocation == disabled {
				return nil
			}
		}
		verifyErr = errors.New("updated skill was not discoverable")
	}
	rollbackErr := fileio.WriteAtomic(localRequested, data, info.Mode().Perm())
	return errors.Join(fmt.Errorf("verify updated skill: %w", verifyErr), rollbackErr)
}

func canonicalExistingEnvPath(ctx context.Context, fio env.FileIO, style env.PathStyle, path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || !env.IsAbsPath(style, trimmed) {
		return "", os.ErrNotExist
	}
	cleaned := env.CleanPath(style, trimmed)
	resolved, err := fio.Realpath(ctx, cleaned)
	if errors.Is(err, env.ErrUnsupported) {
		if _, statErr := fio.Stat(ctx, cleaned); statErr != nil {
			return "", statErr
		}
		return cleaned, nil
	}
	if err != nil {
		return "", err
	}
	return env.CleanPath(style, resolved), nil
}

func readSkillLockInEnv(ctx context.Context, fio env.FileIO, lockPath string) map[string]skillLockEntry {
	rc, _, err := fio.OpenRead(ctx, lockPath)
	if err != nil {
		return map[string]skillLockEntry{}
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 1<<20))
	if err != nil {
		return map[string]skillLockEntry{}
	}
	var lock skillLockFile
	if json.Unmarshal(data, &lock) != nil || lock.Skills == nil {
		return map[string]skillLockEntry{}
	}
	return lock.Skills
}

func rewriteSkillInvocation(data []byte, disabled bool) ([]byte, error) {
	newline := []byte("\n")
	opening := []byte("---\n")
	if bytes.HasPrefix(data, []byte("---\r\n")) {
		newline, opening = []byte("\r\n"), []byte("---\r\n")
	}
	if !bytes.HasPrefix(data, opening) {
		return nil, errors.New("skill frontmatter is required")
	}
	frontEnd := bytes.Index(data[len(opening):], append(newline, []byte("---")...))
	if frontEnd < 0 {
		return nil, errors.New("skill frontmatter is malformed")
	}
	frontEnd += len(opening) + len(newline)
	front := data[len(opening):frontEnd]
	lines := bytes.SplitAfter(front, newline)
	key := []byte("disable-model-invocation")
	found := -1
	for index, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if colon := bytes.IndexByte(trimmed, ':'); colon >= 0 && bytes.Equal(bytes.TrimSpace(trimmed[:colon]), key) {
			found = index
			break
		}
	}
	if found >= 0 {
		if disabled {
			lines[found] = append(append([]byte{}, key...), append([]byte(": true"), newline...)...)
		} else {
			lines = append(lines[:found], lines[found+1:]...)
		}
	} else if disabled {
		line := append(append([]byte{}, key...), append([]byte(": true"), newline...)...)
		lines = append([][]byte{line}, lines...)
	} else {
		return append([]byte(nil), data...), nil
	}
	result := make([]byte, 0, len(data)+32)
	result = append(result, opening...)
	for _, line := range lines {
		result = append(result, line...)
	}
	result = append(result, data[frontEnd:]...)
	return result, nil
}

func canonicalExistingPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", os.ErrNotExist
	}
	value, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	value, err = filepath.EvalSymlinks(value)
	if err != nil {
		return "", err
	}
	return filepath.Clean(value), nil
}

func pathWithin(path, root string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func readSkillLock(path string) map[string]skillLockEntry {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]skillLockEntry{}
	}
	var lock skillLockFile
	if json.Unmarshal(data, &lock) != nil || lock.Skills == nil {
		return map[string]skillLockEntry{}
	}
	return lock.Skills
}

func findSkillLockEntry(entries map[string]skillLockEntry, name string) (skillLockEntry, bool) {
	if value, ok := entries[name]; ok {
		return value, true
	}
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if strings.EqualFold(key, name) {
			return entries[key], true
		}
	}
	return skillLockEntry{}, false
}

func normalizeSkillSource(source, sourceType string) string {
	source = strings.TrimSuffix(strings.TrimSpace(source), "/")
	if sourceType != "github" {
		return source
	}
	source = strings.TrimPrefix(source, "git+")
	source = strings.TrimPrefix(source, "https://github.com/")
	source = strings.TrimPrefix(source, "http://github.com/")
	source = strings.TrimPrefix(source, "git@github.com:")
	source = strings.TrimSuffix(source, ".git")
	return strings.TrimSuffix(source, "/")
}

func skillsShSkillURL(base, source, name, sourceType string) string {
	if sourceType == "local" || !validGitHubSource(source) {
		return ""
	}
	return strings.TrimRight(base, "/") + "/" + source + "/" + name
}

func (s *Service) globalSkillsDirectory() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(s.paths.AgentDir, "skills")
	}
	return filepath.Join(home, ".agents", "skills")
}

func (s *Service) globalSkillLockPath() string {
	if state := environmentValue(s.production.Environment, "XDG_STATE_HOME"); state != "" {
		return filepath.Join(state, "skills", ".skill-lock.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(s.paths.AgentDir, ".skill-lock.json")
	}
	return filepath.Join(home, ".agents", ".skill-lock.json")
}

func environmentValue(environment []string, key string) string {
	if environment == nil {
		return os.Getenv(key)
	}
	prefix := key + "="
	for index := len(environment) - 1; index >= 0; index-- {
		if strings.HasPrefix(environment[index], prefix) {
			return strings.TrimPrefix(environment[index], prefix)
		}
	}
	return ""
}
