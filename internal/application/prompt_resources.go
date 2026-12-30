package application

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/fileio"
	"github.com/cat3399/pi-go/internal/product"
	"github.com/cat3399/pi-go/internal/resource"
)

type InstructionResourceInfo struct {
	FilePath string `json:"filePath"`
	Scope    string `json:"scope"`
	Source   string `json:"source"`
	Bytes    int    `json:"bytes"`
}

type PromptTemplateInfo struct {
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	ArgumentHint string `json:"argumentHint,omitempty"`
	FilePath     string `json:"filePath"`
	Scope        string `json:"scope"`
	Source       string `json:"source"`
	Editable     bool   `json:"editable"`
}

type SystemPromptFileInfo struct {
	Kind     string `json:"kind"` // "system" | "append"
	Scope    string `json:"scope"`
	FilePath string `json:"filePath"`
	Exists   bool   `json:"exists"`
	Active   bool   `json:"active"`
	Bytes    int    `json:"bytes"`
}

type PromptResourcesSnapshot struct {
	ProjectResourcesLoaded bool                      `json:"projectResourcesLoaded"`
	SystemReplaced         bool                      `json:"systemReplaced"`
	AppendCount            int                       `json:"appendCount"`
	SystemFiles            []SystemPromptFileInfo    `json:"systemFiles"`
	Instructions           []InstructionResourceInfo `json:"instructions"`
	Templates              []PromptTemplateInfo      `json:"templates"`
	Diagnostics            []ResourceDiagnostic      `json:"diagnostics"`
}

type PromptTemplateSaveRequest struct {
	Scope         SkillInstallScope `json:"scope"`
	EnvironmentID string            `json:"environmentId,omitempty"`
	CWD           string            `json:"cwd,omitempty"`
	Name          string            `json:"name"`
	Description   string            `json:"description,omitempty"`
	ArgumentHint  string            `json:"argumentHint,omitempty"`
	Content       string            `json:"content"`
}

type CustomSkillSaveRequest struct {
	Scope                  SkillInstallScope `json:"scope"`
	EnvironmentID          string            `json:"environmentId,omitempty"`
	CWD                    string            `json:"cwd,omitempty"`
	Name                   string            `json:"name"`
	Description            string            `json:"description"`
	DisableModelInvocation bool              `json:"disableModelInvocation,omitempty"`
	Body                   string            `json:"body"`
}

func (s *Service) ListPromptResources(ctx context.Context, envID, cwd string) (PromptResourcesSnapshot, error) {
	ctx = normalizeContext(ctx)
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return PromptResourcesSnapshot{}, err
	}
	snapshot, driver, resolved, style, err := s.loadResourceSnapshot(ctx, normID, cwd)
	if err != nil {
		return PromptResourcesSnapshot{}, err
	}

	systemFiles := s.inspectSystemPromptFiles(ctx, normID, driver, style, resolved, snapshot.Trusted)
	instructions := make([]InstructionResourceInfo, 0, len(snapshot.Instructions))
	for _, inst := range snapshot.Instructions {
		instructions = append(instructions, InstructionResourceInfo{
			FilePath: inst.Path,
			Scope:    string(inst.Scope),
			Source:   inst.Source.Source,
			Bytes:    len(inst.Content),
		})
	}
	templates := make([]PromptTemplateInfo, 0, len(snapshot.Templates))
	for _, tmpl := range snapshot.Templates {
		templates = append(templates, PromptTemplateInfo{
			Name:         tmpl.Name,
			Description:  tmpl.Description,
			ArgumentHint: tmpl.ArgumentHint,
			FilePath:     tmpl.Path,
			Scope:        string(tmpl.Scope),
			Source:       tmpl.Source.Source,
			Editable:     s.isManagedTemplatePath(normID, style, resolved, tmpl.Path),
		})
	}
	diagnostics := make([]ResourceDiagnostic, 0, len(snapshot.Diagnostics))
	for _, diagnostic := range snapshot.Diagnostics {
		mapped := ResourceDiagnostic{Type: diagnostic.Kind, Message: diagnostic.Message, Path: diagnostic.Path}
		if diagnostic.Kind == "collision" {
			mapped.Collision = &ResourceCollision{
				ResourceType: diagnostic.Resource, Name: diagnostic.Name,
				WinnerPath: diagnostic.WinnerPath, LoserPath: diagnostic.LoserPath,
				WinnerSource: diagnostic.WinnerSource.Source, LoserSource: diagnostic.LoserSource.Source,
			}
		}
		diagnostics = append(diagnostics, mapped)
	}
	return PromptResourcesSnapshot{
		ProjectResourcesLoaded: snapshot.Trusted,
		SystemReplaced:         snapshot.BaseSystemPrompt != "",
		AppendCount:            len(snapshot.AppendSystem),
		SystemFiles:            systemFiles,
		Instructions:           instructions,
		Templates:              templates,
		Diagnostics:            diagnostics,
	}, nil
}

func (s *Service) inspectSystemPromptFiles(
	ctx context.Context,
	normID string,
	driver env.Driver,
	style env.PathStyle,
	resolved string,
	trusted bool,
) []SystemPromptFileInfo {
	globalSystem := filepath.Join(s.paths.AgentDir, "SYSTEM.md")
	globalAppend := filepath.Join(s.paths.AgentDir, "APPEND_SYSTEM.md")
	var projectSystem, projectAppend string
	if normID == env.LocalID {
		projectSystem = filepath.Join(resolved, product.DirectoryName, "SYSTEM.md")
		projectAppend = filepath.Join(resolved, product.DirectoryName, "APPEND_SYSTEM.md")
	} else {
		base := env.JoinPath(style, resolved, product.DirectoryName)
		projectSystem = env.JoinPath(style, base, "SYSTEM.md")
		projectAppend = env.JoinPath(style, base, "APPEND_SYSTEM.md")
	}

	statLocal := func(p string) (bool, int) {
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() {
			return false, 0
		}
		return true, int(info.Size())
	}
	statProject := func(p string) (bool, int) {
		if normID == env.LocalID {
			return statLocal(p)
		}
		if driver == nil || driver.FileIO() == nil {
			return false, 0
		}
		info, err := driver.FileIO().Stat(ctx, p)
		if err != nil || !info.IsRegular {
			return false, 0
		}
		return true, int(info.Size)
	}

	gSysExists, gSysBytes := statLocal(globalSystem)
	pSysExists, pSysBytes := statProject(projectSystem)
	gAppExists, gAppBytes := statLocal(globalAppend)
	pAppExists, pAppBytes := statProject(projectAppend)

	pSysActive := trusted && pSysExists
	gSysActive := !pSysActive && gSysExists
	pAppActive := trusted && pAppExists
	gAppActive := !pAppActive && gAppExists

	return []SystemPromptFileInfo{
		{Kind: "system", Scope: "project", FilePath: projectSystem, Exists: pSysExists, Active: pSysActive, Bytes: pSysBytes},
		{Kind: "system", Scope: "user", FilePath: globalSystem, Exists: gSysExists, Active: gSysActive, Bytes: gSysBytes},
		{Kind: "append", Scope: "project", FilePath: projectAppend, Exists: pAppExists, Active: pAppActive, Bytes: pAppBytes},
		{Kind: "append", Scope: "user", FilePath: globalAppend, Exists: gAppExists, Active: gAppActive, Bytes: gAppBytes},
	}
}

func canonicalDirOrClean(dir string) string {
	if resolved, err := canonicalExistingPath(dir); err == nil {
		return resolved
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

func (s *Service) isManagedTemplatePath(normID string, style env.PathStyle, cwd, target string) bool {
	if normID == env.LocalID {
		clean := canonicalDirOrClean(target)
		return pathWithin(clean, canonicalDirOrClean(filepath.Join(s.paths.AgentDir, "prompts"))) ||
			pathWithin(clean, canonicalDirOrClean(filepath.Join(cwd, product.DirectoryName, "prompts")))
	}
	if pathWithin(canonicalDirOrClean(target), canonicalDirOrClean(filepath.Join(s.paths.AgentDir, "prompts"))) {
		return true
	}
	projectPrompts := env.JoinPath(style, env.JoinPath(style, cwd, product.DirectoryName), "prompts")
	return env.PathWithin(style, projectPrompts, target)
}

// ReadPromptResource reads any discovered skill, prompt template, instruction
// file, or system prompt override file authorized for (envID, cwd).
func (s *Service) ReadPromptResource(ctx context.Context, envID, cwd, filePath string) (string, error) {
	ctx = normalizeContext(ctx)
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return "", err
	}
	snapshot, driver, resolved, style, err := s.loadResourceSnapshot(ctx, normID, cwd)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return "", os.ErrNotExist
	}

	var localCandidates []string
	var remoteCandidates []string

	addCandidate := func(candidatePath string, isRemote bool) {
		if isRemote {
			remoteCandidates = append(remoteCandidates, candidatePath)
		} else {
			localCandidates = append(localCandidates, candidatePath)
		}
	}

	for _, sk := range snapshot.Skills {
		addCandidate(sk.Path, isRemoteSkillRecord(normID, sk))
	}
	for _, tmpl := range snapshot.Templates {
		isRem := normID != env.LocalID && tmpl.Scope == resource.ScopeProject
		addCandidate(tmpl.Path, isRem)
	}
	for _, inst := range snapshot.Instructions {
		isRem := normID != env.LocalID && inst.Scope == resource.ScopeProject
		addCandidate(inst.Path, isRem)
	}
	for _, sysFile := range s.inspectSystemPromptFiles(ctx, normID, driver, style, resolved, snapshot.Trusted) {
		if sysFile.Exists {
			isRem := normID != env.LocalID && sysFile.Scope == "project"
			addCandidate(sysFile.FilePath, isRem)
		}
	}

	if reqCanon, localErr := canonicalExistingPath(trimmed); localErr == nil {
		for _, cand := range localCandidates {
			if candCanon, err := canonicalExistingPath(cand); err == nil && candCanon == reqCanon {
				data, readErr := os.ReadFile(reqCanon)
				if readErr != nil {
					return "", readErr
				}
				if int64(len(data)) > resource.DefaultMaxFileBytes {
					return "", resource.ErrTooLarge
				}
				return string(data), nil
			}
		}
	}
	if normID != env.LocalID && driver != nil && driver.FileIO() != nil && env.IsAbsPath(style, trimmed) {
		fio := driver.FileIO()
		if reqCanon, remErr := canonicalExistingEnvPath(ctx, fio, style, trimmed); remErr == nil {
			reqKey := env.PathKey(style, reqCanon)
			for _, cand := range remoteCandidates {
				if candCanon, err := canonicalExistingEnvPath(ctx, fio, style, cand); err == nil && env.PathKey(style, candCanon) == reqKey {
					rc, _, openErr := fio.OpenRead(ctx, reqCanon)
					if openErr != nil {
						return "", openErr
					}
					data, readErr := io.ReadAll(io.LimitReader(rc, resource.DefaultMaxFileBytes+1))
					_ = rc.Close()
					if readErr != nil {
						return "", readErr
					}
					if int64(len(data)) > resource.DefaultMaxFileBytes {
						return "", resource.ErrTooLarge
					}
					return string(data), nil
				}
			}
		}
	}
	return "", os.ErrPermission
}

func (s *Service) SavePromptTemplate(ctx context.Context, request PromptTemplateSaveRequest) (PromptTemplateInfo, error) {
	ctx = normalizeContext(ctx)
	scope := request.Scope
	if scope == "" {
		scope = SkillScopeGlobal
	}
	if scope != SkillScopeGlobal && scope != SkillScopeProject {
		return PromptTemplateInfo{}, fmt.Errorf("%w: scope must be global or project", ErrInvalidSkillRequest)
	}
	name := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(request.Name), ".md"))
	if !skillNamePattern.MatchString(name) {
		return PromptTemplateInfo{}, fmt.Errorf("%w: template name must use lowercase letters, numbers, and hyphens", ErrInvalidSkillRequest)
	}
	if !utf8.ValidString(request.Content) || strings.TrimSpace(request.Content) == "" {
		return PromptTemplateInfo{}, fmt.Errorf("%w: template content is required", ErrInvalidSkillRequest)
	}
	doc := formatTemplateDocument(request.Description, request.ArgumentHint, request.Content)
	if int64(len(doc)) > resource.DefaultMaxFileBytes {
		return PromptTemplateInfo{}, resource.ErrTooLarge
	}

	normID, err := validateOptionalEnvID(request.EnvironmentID)
	if err != nil {
		return PromptTemplateInfo{}, err
	}
	unlock, err := s.lockResources(ctx, normID)
	if err != nil {
		return PromptTemplateInfo{}, err
	}
	defer unlock()

	if scope == SkillScopeGlobal {
		dir := filepath.Join(s.paths.AgentDir, "prompts")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return PromptTemplateInfo{}, err
		}
		target := filepath.Join(dir, name+".md")
		if err := fileio.WriteAtomic(target, doc, 0o600); err != nil {
			return PromptTemplateInfo{}, err
		}
		_ = s.refreshRuntimeAndResources(ctx, "")
		return PromptTemplateInfo{
			Name: name, Description: strings.TrimSpace(request.Description),
			ArgumentHint: strings.TrimSpace(request.ArgumentHint),
			FilePath:     target, Scope: "user", Source: "user", Editable: true,
		}, nil
	}

	snapshot, driver, resolved, style, err := s.loadResourceSnapshot(ctx, normID, request.CWD)
	if err != nil {
		return PromptTemplateInfo{}, err
	}
	if !snapshot.Trusted {
		return PromptTemplateInfo{}, os.ErrPermission
	}
	var target string
	if normID == env.LocalID {
		dir := filepath.Join(resolved, product.DirectoryName, "prompts")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return PromptTemplateInfo{}, err
		}
		target = filepath.Join(dir, name+".md")
		if err := fileio.WriteAtomic(target, doc, 0o600); err != nil {
			return PromptTemplateInfo{}, err
		}
	} else {
		if driver == nil || driver.FileIO() == nil {
			return PromptTemplateInfo{}, env.ErrOffline
		}
		dir := env.JoinPath(style, env.JoinPath(style, resolved, product.DirectoryName), "prompts")
		if err := driver.FileIO().MkdirAll(ctx, dir, 0o700); err != nil {
			return PromptTemplateInfo{}, err
		}
		target = env.JoinPath(style, dir, name+".md")
		if err := driver.FileIO().WriteAtomic(ctx, target, bytes.NewReader(doc), 0o600, env.WriteReplace); err != nil {
			return PromptTemplateInfo{}, err
		}
	}
	_ = s.refreshRuntimeAndResources(ctx, resolved)
	return PromptTemplateInfo{
		Name: name, Description: strings.TrimSpace(request.Description),
		ArgumentHint: strings.TrimSpace(request.ArgumentHint),
		FilePath:     target, Scope: "project", Source: "project", Editable: true,
	}, nil
}

func (s *Service) DeletePromptTemplate(ctx context.Context, envID, cwd, filePath string) error {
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
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return os.ErrNotExist
	}
	if reqCanon, localErr := canonicalExistingPath(trimmed); localErr == nil {
		globalPrompts := canonicalDirOrClean(filepath.Join(s.paths.AgentDir, "prompts"))
		localProjectPrompts := canonicalDirOrClean(filepath.Join(resolved, product.DirectoryName, "prompts"))
		for _, tmpl := range snapshot.Templates {
			if normID != env.LocalID && tmpl.Scope == resource.ScopeProject {
				continue
			}
			candCanon, candErr := canonicalExistingPath(tmpl.Path)
			if candErr != nil || candCanon != reqCanon {
				continue
			}
			isGlobal := pathWithin(reqCanon, globalPrompts)
			isProject := normID == env.LocalID && pathWithin(reqCanon, localProjectPrompts)
			if !isGlobal && !isProject {
				return os.ErrPermission
			}
			trashDir := filepath.Join(s.paths.AgentDir, ".trash", "prompts")
			if err := os.MkdirAll(trashDir, 0o700); err != nil {
				return err
			}
			archived := filepath.Join(trashDir, fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(reqCanon)))
			if err := os.Rename(reqCanon, archived); err != nil {
				return err
			}
			scopeCWD := resolved
			if isGlobal {
				scopeCWD = ""
			}
			_ = s.refreshRuntimeAndResources(ctx, scopeCWD)
			return nil
		}
	}
	if normID != env.LocalID && driver != nil && driver.FileIO() != nil && env.IsAbsPath(style, trimmed) {
		fio := driver.FileIO()
		reqCanon, remErr := canonicalExistingEnvPath(ctx, fio, style, trimmed)
		if remErr != nil {
			return os.ErrNotExist
		}
		reqKey := env.PathKey(style, reqCanon)
		projectPrompts := env.JoinPath(style, env.JoinPath(style, resolved, product.DirectoryName), "prompts")
		for _, tmpl := range snapshot.Templates {
			if tmpl.Scope != resource.ScopeProject {
				continue
			}
			candCanon, candErr := canonicalExistingEnvPath(ctx, fio, style, tmpl.Path)
			if candErr != nil || env.PathKey(style, candCanon) != reqKey {
				continue
			}
			if !env.PathWithin(style, projectPrompts, reqCanon) {
				return os.ErrPermission
			}
			trashDir := env.JoinPath(style, env.JoinPath(style, resolved, product.DirectoryName), ".trash-prompts")
			if err := fio.MkdirAll(ctx, trashDir, 0o700); err != nil {
				return err
			}
			if rc, _, openErr := fio.OpenRead(ctx, reqCanon); openErr == nil {
				data, _ := io.ReadAll(io.LimitReader(rc, resource.DefaultMaxFileBytes))
				_ = rc.Close()
				archived := env.JoinPath(style, trashDir, fmt.Sprintf("%d-%s.md", time.Now().UnixNano(), tmpl.Name))
				_ = fio.WriteAtomic(ctx, archived, bytes.NewReader(data), 0o600, env.WriteReplace)
			}
			if err := fio.Remove(ctx, reqCanon); err != nil {
				return err
			}
			_ = s.refreshRuntimeAndResources(ctx, resolved)
			return nil
		}
	}
	return os.ErrNotExist
}

func (s *Service) SaveCustomSkill(ctx context.Context, request CustomSkillSaveRequest) (SkillInfo, error) {
	ctx = normalizeContext(ctx)
	scope := request.Scope
	if scope == "" {
		scope = SkillScopeGlobal
	}
	if scope != SkillScopeGlobal && scope != SkillScopeProject {
		return SkillInfo{}, fmt.Errorf("%w: scope must be global or project", ErrInvalidSkillRequest)
	}
	name := strings.TrimSpace(request.Name)
	if !skillNamePattern.MatchString(name) {
		return SkillInfo{}, fmt.Errorf("%w: skill name must use lowercase letters, numbers, and hyphens", ErrInvalidSkillRequest)
	}
	description := strings.TrimSpace(request.Description)
	if description == "" || strings.ContainsAny(description, "\r\n") {
		return SkillInfo{}, fmt.Errorf("%w: skill description is required (single line)", ErrInvalidSkillRequest)
	}
	body := strings.TrimSpace(request.Body)
	if body == "" || !utf8.ValidString(body) {
		return SkillInfo{}, fmt.Errorf("%w: skill instructions body is required", ErrInvalidSkillRequest)
	}
	doc := formatSkillDocument(name, description, request.DisableModelInvocation, body)
	if int64(len(doc)) > resource.DefaultMaxFileBytes {
		return SkillInfo{}, resource.ErrTooLarge
	}

	normID, err := validateOptionalEnvID(request.EnvironmentID)
	if err != nil {
		return SkillInfo{}, err
	}
	unlock, err := s.lockResources(ctx, normID)
	if err != nil {
		return SkillInfo{}, err
	}
	defer unlock()

	if scope == SkillScopeGlobal {
		skillDir := filepath.Join(s.paths.AgentDir, "skills", name)
		// If <agentDir>/skills/<name> is an existing symlink (e.g. from skills.sh install), write into its resolved directory.
		if info, lErr := os.Lstat(skillDir); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
			if resolvedTarget, rErr := filepath.EvalSymlinks(skillDir); rErr == nil {
				skillDir = resolvedTarget
			}
		}
		if err := os.MkdirAll(skillDir, 0o700); err != nil {
			return SkillInfo{}, err
		}
		target := filepath.Join(skillDir, "SKILL.md")
		if err := fileio.WriteAtomic(target, doc, 0o600); err != nil {
			return SkillInfo{}, err
		}
		_ = s.refreshRuntimeAndResources(ctx, "")
		return SkillInfo{
			Name: name, Description: description, FilePath: target, BaseDir: skillDir,
			DisableModelInvocation: request.DisableModelInvocation,
			Editable:               true,
			Removable:              true,
			SourceInfo:             SkillSourceInfo{Source: "user", Scope: "user"},
		}, nil
	}

	snapshot, driver, resolved, style, err := s.loadResourceSnapshot(ctx, normID, request.CWD)
	if err != nil {
		return SkillInfo{}, err
	}
	if !snapshot.Trusted {
		return SkillInfo{}, os.ErrPermission
	}
	var target, skillDir string
	if normID == env.LocalID {
		skillDir = filepath.Join(resolved, product.DirectoryName, "skills", name)
		if err := os.MkdirAll(skillDir, 0o700); err != nil {
			return SkillInfo{}, err
		}
		target = filepath.Join(skillDir, "SKILL.md")
		if err := fileio.WriteAtomic(target, doc, 0o600); err != nil {
			return SkillInfo{}, err
		}
	} else {
		if driver == nil || driver.FileIO() == nil {
			return SkillInfo{}, env.ErrOffline
		}
		skillDir = env.JoinPath(style, env.JoinPath(style, env.JoinPath(style, resolved, product.DirectoryName), "skills"), name)
		if err := driver.FileIO().MkdirAll(ctx, skillDir, 0o700); err != nil {
			return SkillInfo{}, err
		}
		target = env.JoinPath(style, skillDir, "SKILL.md")
		if err := driver.FileIO().WriteAtomic(ctx, target, bytes.NewReader(doc), 0o600, env.WriteReplace); err != nil {
			return SkillInfo{}, err
		}
	}
	_ = s.refreshRuntimeAndResources(ctx, resolved)
	return SkillInfo{
		Name: name, Description: description, FilePath: target, BaseDir: skillDir,
		DisableModelInvocation: request.DisableModelInvocation,
		Editable:               true,
		Removable:              true,
		SourceInfo:             SkillSourceInfo{Source: "project", Scope: "project"},
	}, nil
}

func (s *Service) UninstallSkill(ctx context.Context, envID, cwd, filePath string) error {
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
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return os.ErrNotExist
	}

	if reqCanon, localErr := canonicalExistingPath(trimmed); localErr == nil {
		agentSkillsRoot := canonicalDirOrClean(filepath.Join(s.paths.AgentDir, "skills"))
		sharedGlobalRoot := canonicalDirOrClean(s.globalSkillsDirectory())
		localProjectRoot := canonicalDirOrClean(filepath.Join(resolved, product.DirectoryName, "skills"))
		for _, sk := range snapshot.Skills {
			if isRemoteSkillRecord(normID, sk) {
				continue
			}
			candCanon, candErr := canonicalExistingPath(sk.Path)
			if candErr != nil || candCanon != reqCanon {
				continue
			}
			skillDir := filepath.Dir(reqCanon)
			linkCandidate := filepath.Join(s.paths.AgentDir, "skills", sk.Name)
			_, linkErr := os.Lstat(linkCandidate)
			_, hasLock := findSkillLockEntry(readSkillLock(s.globalSkillLockPath()), sk.Name)
			isGlobal := pathWithin(skillDir, agentSkillsRoot) ||
				(pathWithin(skillDir, sharedGlobalRoot) && (linkErr == nil || hasLock))
			isProject := normID == env.LocalID && pathWithin(skillDir, localProjectRoot)
			if !isGlobal && !isProject {
				return os.ErrPermission
			}
			if normID != env.LocalID && isGlobal {
				unlockLocal, lockErr := s.lockResources(ctx, env.LocalID)
				if lockErr != nil {
					return lockErr
				}
				defer unlockLocal()
			}
			trashRoot := filepath.Join(s.paths.AgentDir, ".trash", "skills")
			if err := os.MkdirAll(trashRoot, 0o700); err != nil {
				return err
			}
			archived := filepath.Join(trashRoot, fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(skillDir)))
			// Remove symlink in <agentDir>/skills/<name> if it points to sharedGlobalRoot/<name>.
			if info, lErr := os.Lstat(linkCandidate); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
				if target, evalErr := filepath.EvalSymlinks(linkCandidate); evalErr != nil || cleanPathKey(target) == cleanPathKey(skillDir) {
					_ = os.Rename(linkCandidate, archived+"-link")
				}
			}
			if _, statErr := os.Lstat(skillDir); statErr == nil {
				if err := os.Rename(skillDir, archived); err != nil {
					return err
				}
			}
			if isGlobal {
				lockPath := s.globalSkillLockPath()
				entries := readSkillLock(lockPath)
				if len(entries) > 0 {
					delete(entries, sk.Name)
					_ = writeSkillLock(lockPath, entries, 3)
				}
				_ = s.refreshRuntimeAndResources(ctx, "")
			} else {
				lockPath := filepath.Join(resolved, "skills-lock.json")
				entries := readSkillLock(lockPath)
				if len(entries) > 0 {
					delete(entries, sk.Name)
					_ = writeSkillLock(lockPath, entries, 1)
				}
				_ = s.refreshRuntimeAndResources(ctx, resolved)
			}
			return nil
		}
	}

	if normID != env.LocalID && driver != nil && driver.FileIO() != nil && env.IsAbsPath(style, trimmed) {
		fio := driver.FileIO()
		reqCanon, remErr := canonicalExistingEnvPath(ctx, fio, style, trimmed)
		if remErr != nil {
			return os.ErrNotExist
		}
		reqKey := env.PathKey(style, reqCanon)
		projectRoot := env.JoinPath(style, env.JoinPath(style, resolved, product.DirectoryName), "skills")
		for _, sk := range snapshot.Skills {
			if !isRemoteSkillRecord(normID, sk) {
				continue
			}
			candCanon, candErr := canonicalExistingEnvPath(ctx, fio, style, sk.Path)
			if candErr != nil || env.PathKey(style, candCanon) != reqKey {
				continue
			}
			skillDir := env.DirPath(style, reqCanon)
			if !env.PathWithin(style, projectRoot, skillDir) {
				return os.ErrPermission
			}
			trashRoot := env.JoinPath(style, env.JoinPath(style, resolved, product.DirectoryName), ".trash-skills")
			if err := fio.MkdirAll(ctx, trashRoot, 0o700); err != nil {
				return err
			}
			if rc, _, openErr := fio.OpenRead(ctx, reqCanon); openErr == nil {
				data, _ := io.ReadAll(io.LimitReader(rc, resource.DefaultMaxFileBytes))
				_ = rc.Close()
				archived := env.JoinPath(style, trashRoot, fmt.Sprintf("%d-%s-SKILL.md", time.Now().UnixNano(), sk.Name))
				_ = fio.WriteAtomic(ctx, archived, bytes.NewReader(data), 0o600, env.WriteReplace)
			}
			if err := fio.RemoveAll(ctx, skillDir); err != nil {
				return err
			}
			_ = s.refreshRuntimeAndResources(ctx, resolved)
			return nil
		}
	}
	return os.ErrNotExist
}

func formatSkillDocument(name, description string, disableModelInvocation bool, body string) []byte {
	var buf bytes.Buffer
	buf.WriteString("---\n")
	buf.WriteString("name: " + yamlQuoteSingleLine(name) + "\n")
	buf.WriteString("description: " + yamlQuoteSingleLine(description) + "\n")
	if disableModelInvocation {
		buf.WriteString("disable-model-invocation: true\n")
	}
	buf.WriteString("---\n\n")
	buf.WriteString(strings.TrimSpace(body))
	buf.WriteByte('\n')
	return buf.Bytes()
}

func formatTemplateDocument(description, argumentHint, content string) []byte {
	trimmed := strings.TrimSpace(content)
	// If the user supplied complete YAML frontmatter manually, preserve it.
	if strings.HasPrefix(trimmed, "---\n") || strings.HasPrefix(trimmed, "---\r\n") {
		return append([]byte(trimmed), '\n')
	}
	desc := strings.TrimSpace(description)
	hint := strings.TrimSpace(argumentHint)
	var buf bytes.Buffer
	if desc != "" || hint != "" {
		buf.WriteString("---\n")
		if desc != "" {
			buf.WriteString("description: " + yamlQuoteSingleLine(desc) + "\n")
		}
		if hint != "" {
			buf.WriteString("argument-hint: " + yamlQuoteSingleLine(hint) + "\n")
		}
		buf.WriteString("---\n\n")
	}
	buf.WriteString(trimmed)
	buf.WriteByte('\n')
	return buf.Bytes()
}

func yamlQuoteSingleLine(value string) string {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(value), "\r", " "), "\n", " ")
	if strings.ContainsAny(cleaned, `:#{}[]&*!|>'"%@`+"`") {
		escaped := strings.ReplaceAll(cleaned, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		return `"` + escaped + `"`
	}
	return cleaned
}
