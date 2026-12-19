package resource

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
)

const (
	maxRemoteAncestorDepth = 16
	maxRemoteSkillDepth    = 16
)

var trustGatedProjectNames = map[string]struct{}{
	"settings.json":    {},
	"extensions":       {},
	"skills":           {},
	"prompts":          {},
	"themes":           {},
	"SYSTEM.md":        {},
	"APPEND_SYSTEM.md": {},
}

func isRemoteNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, env.ErrNotFound)
}

// HasTrustRequiringProjectResourcesForEnv is the environment-aware counterpart
// to HasTrustRequiringProjectResources. When driver is nil or local it delegates
// to the local filesystem probe; for non-local drivers it probes via
// driver.FileIO() without touching the Core host filesystem. It fails closed
// (returns true) on any transport/I/O/context error other than explicit
// absence (os.ErrNotExist / env.ErrNotFound).
func HasTrustRequiringProjectResourcesForEnv(ctx context.Context, driver env.Driver, cwd string) bool {
	if driver == nil || driver.Kind() == env.DriverLocal {
		return HasTrustRequiringProjectResources(cwd)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := check(ctx); err != nil {
		return true
	}
	if strings.TrimSpace(cwd) == "" {
		return false
	}
	fio := driver.FileIO()
	if fio == nil {
		return true
	}
	style := driver.PathStyle()
	current := env.CleanPath(style, cwd)
	piDir := env.JoinPath(style, current, product.DirectoryName)

	entries, err := fio.ReadDir(ctx, piDir)
	if err == nil {
		for _, entry := range entries {
			if _, gated := trustGatedProjectNames[entry.Name]; gated {
				return true
			}
		}
	} else if errors.Is(err, env.ErrUnsupported) {
		for _, name := range []string{"settings.json", "extensions", "skills", "prompts", "themes", "SYSTEM.md", "APPEND_SYSTEM.md"} {
			if _, statErr := fio.Stat(ctx, env.JoinPath(style, piDir, name)); statErr == nil {
				return true
			} else if !isRemoteNotExist(statErr) {
				return true
			}
		}
	} else if !isRemoteNotExist(err) {
		return true
	}

	userSkillsKey := ""
	if home := strings.TrimSpace(driver.SnapshotInfo().HomeDir); home != "" {
		userSkillsKey = env.PathKey(style, env.JoinPath(style, env.JoinPath(style, home, ".agents"), "skills"))
	}
	dir := current
	for depth := 0; depth < maxRemoteAncestorDepth; depth++ {
		if err := check(ctx); err != nil {
			return true
		}
		candidate := env.JoinPath(style, env.JoinPath(style, dir, ".agents"), "skills")
		if userSkillsKey == "" || env.PathKey(style, candidate) != userSkillsKey {
			if _, statErr := fio.Stat(ctx, candidate); statErr == nil {
				return true
			} else if !isRemoteNotExist(statErr) {
				return true
			}
		}
		parent := env.DirPath(style, dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return false
}

func remoteAncestors(style env.PathStyle, cwd string, maxDepth int) []string {
	var dirs []string
	current := env.CleanPath(style, cwd)
	for depth := 0; depth < maxDepth; depth++ {
		dirs = append(dirs, current)
		parent := env.DirPath(style, current)
		if parent == current {
			break
		}
		current = parent
	}
	for left, right := 0, len(dirs)-1; left < right; left, right = left+1, right-1 {
		dirs[left], dirs[right] = dirs[right], dirs[left]
	}
	return dirs
}

func loadAllInstructionsRemote(ctx context.Context, c Config) ([]Instruction, error) {
	var out []Instruction
	global, err := loadInstructions(ctx, c.AgentDir, ScopeGlobal, c.MaxFileBytes, "")
	if err != nil {
		return nil, err
	}
	out = append(out, global...)

	fio := c.Env.FileIO()
	if fio == nil {
		return out, nil
	}
	style := c.Env.PathStyle()
	envID := c.effectiveEnvironmentID()
	seenRemote := map[string]struct{}{}
	for _, directory := range remoteAncestors(style, c.CWD, maxRemoteAncestorDepth) {
		loaded, loadErr := loadInstructionsRemote(ctx, fio, style, envID, directory, c.MaxFileBytes)
		if loadErr != nil {
			return nil, loadErr
		}
		for _, instruction := range loaded {
			key := env.PathKey(style, instruction.Path)
			if _, dup := seenRemote[key]; dup {
				continue
			}
			seenRemote[key] = struct{}{}
			out = append(out, instruction)
		}
	}
	return out, nil
}

func loadInstructionsRemote(ctx context.Context, fio env.FileIO, style env.PathStyle, envID, dir string, max int64) ([]Instruction, error) {
	if err := check(ctx); err != nil {
		return nil, err
	}
	candidates := []string{"AGENTS.md", "AGENTS.MD", "CLAUDE.md", "CLAUDE.MD"}
	var present map[string]struct{}
	entries, err := fio.ReadDir(ctx, dir)
	if err == nil {
		present = make(map[string]struct{}, len(entries))
		for _, entry := range entries {
			present[entry.Name] = struct{}{}
		}
	} else if !errors.Is(err, env.ErrUnsupported) {
		if ctxErr := check(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, nil
	}
	for _, name := range candidates {
		if present != nil {
			if _, ok := present[name]; !ok {
				continue
			}
		}
		path := env.JoinPath(style, dir, name)
		value, exists, readErr := readRemoteResourceFile(ctx, fio, style, path, max)
		if readErr != nil {
			return nil, readErr
		}
		if exists {
			source := Source{
				Path:    path,
				Source:  envID,
				Scope:   ScopeProject,
				Origin:  OriginTopLevel,
				BaseDir: dir,
			}
			return []Instruction{{Source: source, Content: value}}, nil
		}
	}
	return nil, nil
}

func readRemoteResourceFile(ctx context.Context, fio env.FileIO, style env.PathStyle, path string, max int64) (string, bool, error) {
	if err := check(ctx); err != nil {
		return "", false, err
	}
	rc, info, err := fio.OpenRead(ctx, path)
	if err != nil {
		if ctxErr := check(ctx); ctxErr != nil {
			return "", false, ctxErr
		}
		return "", false, nil
	}
	defer rc.Close()
	if info.IsDir || (!info.IsRegular && info.Mode != 0) {
		return "", false, nil
	}
	if max > 0 && info.Size > max {
		return "", true, fmt.Errorf("%w: %s", ErrTooLarge, env.BasePath(style, path))
	}
	var reader io.Reader = rc
	if max > 0 {
		reader = io.LimitReader(rc, max+1)
	}
	data, readErr := io.ReadAll(reader)
	if readErr != nil {
		if ctxErr := check(ctx); ctxErr != nil {
			return "", false, ctxErr
		}
		return "", false, nil
	}
	if max > 0 && int64(len(data)) > max {
		return "", true, fmt.Errorf("%w: %s", ErrTooLarge, env.BasePath(style, path))
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), true, nil
}

func resolvePromptInputRemote(ctx context.Context, c Config, input string) (string, error) {
	if filepath.IsAbs(input) && resourcePathExists(input) {
		value, exists, err := readResourceFile(ctx, input, c.MaxFileBytes)
		if err != nil {
			return "", err
		}
		if exists {
			return value, nil
		}
	}
	if fio := c.Env.FileIO(); fio != nil {
		style := c.Env.PathStyle()
		remotePath := input
		if !env.IsAbsPath(style, remotePath) {
			remotePath = env.JoinPath(style, c.CWD, remotePath)
		}
		value, exists, err := readRemoteResourceFile(ctx, fio, style, remotePath, c.MaxFileBytes)
		if err != nil {
			return "", err
		}
		if exists {
			return value, nil
		}
	}
	return input, nil
}

func discoverSystemPromptRemote(ctx context.Context, c Config, trusted bool) (string, error) {
	if c.SystemPromptSource != "" {
		return resolvePromptInputRemote(ctx, c, c.SystemPromptSource)
	}
	if trusted && c.Env.FileIO() != nil {
		style := c.Env.PathStyle()
		project := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "SYSTEM.md")
		value, exists, err := readRemoteResourceFile(ctx, c.Env.FileIO(), style, project, c.MaxFileBytes)
		if err != nil {
			return "", err
		}
		if exists {
			return value, nil
		}
	}
	global := filepath.Join(c.AgentDir, "SYSTEM.md")
	if resourcePathExists(global) {
		return resolvePromptInput(ctx, global, c.AgentDir, c.MaxFileBytes)
	}
	return "", nil
}

func discoverAppendSystemPromptsRemote(ctx context.Context, c Config, trusted bool) ([]string, error) {
	if c.AppendSystemPromptSources != nil {
		out := make([]string, 0, len(c.AppendSystemPromptSources))
		for _, source := range c.AppendSystemPromptSources {
			value, err := resolvePromptInputRemote(ctx, c, source)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		return out, nil
	}
	if trusted && c.Env.FileIO() != nil {
		style := c.Env.PathStyle()
		candidate := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "APPEND_SYSTEM.md")
		value, exists, err := readRemoteResourceFile(ctx, c.Env.FileIO(), style, candidate, c.MaxFileBytes)
		if err != nil {
			return nil, err
		}
		if exists {
			return []string{value}, nil
		}
	}
	candidate := filepath.Join(c.AgentDir, "APPEND_SYSTEM.md")
	if resourcePathExists(candidate) {
		value, err := resolvePromptInput(ctx, candidate, c.AgentDir, c.MaxFileBytes)
		if err != nil {
			return nil, err
		}
		return []string{value}, nil
	}
	return nil, nil
}

func discoverTemplatesRemote(ctx context.Context, c Config, trusted bool, diagnostics []Diagnostic) ([]Template, []Diagnostic) {
	var candidates []Template
	if !c.NoPromptTemplates && trusted && c.Env.FileIO() != nil {
		style := c.Env.PathStyle()
		envID := c.effectiveEnvironmentID()
		dir := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "prompts")
		loaded, found := loadTemplatesRemote(ctx, c.Env.FileIO(), style, envID, dir, c.MaxFileBytes)
		candidates = append(candidates, loaded...)
		diagnostics = append(diagnostics, found...)
	}

	var coreRoots []resourceRoot
	rootSet := newCanonicalResourceRootSet()
	if !c.NoPromptTemplates {
		path := filepath.Join(c.AgentDir, "prompts")
		coreRoots = appendResourceRoot(coreRoots, rootSet, resourceRoot{path: path, source: defaultResourceSource(path, ScopeUser)})
	}
	for _, configured := range c.PromptSources {
		source := resolveConfiguredCoreSource(configured, c)
		coreRoots = appendResourceRoot(coreRoots, rootSet, resourceRoot{path: source.Path, source: source, explicit: true})
	}
	for _, rawPath := range c.PromptPaths {
		path := resolveCoreResourcePath(rawPath, c.AgentDir, c.HomeDir)
		source := defaultResourceSource(path, scopeForCorePath(path, c))
		source.BaseDir = resourceBaseDir(path)
		coreRoots = appendResourceRoot(coreRoots, rootSet, resourceRoot{path: path, source: source, explicit: true})
	}
	for _, root := range coreRoots {
		if _, err := os.Stat(root.path); err != nil && root.explicit {
			diagnostics = append(diagnostics, warningDiagnostic("template", sourceAtPath(root.source, root.path), "prompt template path does not exist"))
			continue
		}
		loaded, found := loadTemplatePath(ctx, root.path, root.source, c.MaxFileBytes)
		candidates = append(candidates, loaded...)
		diagnostics = append(diagnostics, found...)
	}

	seen := map[string]Template{}
	out := make([]Template, 0, len(candidates))
	for _, candidate := range candidates {
		if winner, ok := seen[candidate.Name]; ok {
			diagnostics = append(diagnostics, collisionDiagnostic("template", candidate.Name, winner.Source, candidate.Source))
			continue
		}
		seen[candidate.Name] = candidate
		out = append(out, candidate)
	}
	return out, diagnostics
}

func loadTemplatesRemote(ctx context.Context, fio env.FileIO, style env.PathStyle, envID, dir string, max int64) ([]Template, []Diagnostic) {
	if err := check(ctx); err != nil {
		return nil, nil
	}
	entries, err := fio.ReadDir(ctx, dir)
	if err != nil {
		return nil, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	var out []Template
	var diagnostics []Diagnostic
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name, ".md") || entry.IsDir {
			continue
		}
		path := env.JoinPath(style, dir, entry.Name)
		raw, exists, readErr := readRemoteResourceFile(ctx, fio, style, path, max)
		if readErr != nil || !exists {
			continue
		}
		source := Source{Path: path, Source: envID, Scope: ScopeProject, Origin: OriginTopLevel, BaseDir: dir}
		value, found := parseTemplateContent(raw, strings.TrimSuffix(entry.Name, ".md"), source)
		diagnostics = append(diagnostics, found...)
		if value.Name != "" {
			out = append(out, value)
		}
	}
	return out, diagnostics
}

func discoverSkillsRemote(ctx context.Context, c Config, trusted bool, diagnostics []Diagnostic) ([]Skill, []Diagnostic) {
	var candidates []Skill
	style := c.Env.PathStyle()
	envID := c.effectiveEnvironmentID()

	if !c.NoSkills && trusted && c.Env.FileIO() != nil {
		fio := c.Env.FileIO()
		seenRemoteRoots := map[string]struct{}{}
		addRemoteRoot := func(dir string, includeRootFiles bool) {
			key := env.PathKey(style, dir)
			if _, dup := seenRemoteRoots[key]; dup {
				return
			}
			seenRemoteRoots[key] = struct{}{}
			info, err := fio.Stat(ctx, dir)
			if err != nil || !info.IsDir {
				return
			}
			source := Source{Path: dir, Source: envID, Scope: ScopeProject, Origin: OriginTopLevel, BaseDir: dir}
			matcher := &resourceIgnoreMatcher{}
			visited := map[string]struct{}{}
			loaded, found := scanRemoteSkillDirectory(ctx, fio, style, envID, dir, dir, source, includeRootFiles, c.MaxFileBytes, matcher, visited, 0)
			candidates = append(candidates, loaded...)
			diagnostics = append(diagnostics, found...)
		}
		addRemoteRoot(env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "skills"), true)
		for _, dir := range ancestorAgentSkillDirectoriesRemote(ctx, fio, style, c.CWD, c.Env.SnapshotInfo().HomeDir) {
			addRemoteRoot(dir, false)
		}
	}

	// Core global skills and explicit Core skill sources/paths remain on Core disk.
	type coreSkillRoot struct {
		path             string
		source           Source
		includeRootFiles bool
		explicit         bool
	}
	var coreRoots []coreSkillRoot
	rootSet := newCanonicalResourceRootSet()
	appendCoreRoot := func(root coreSkillRoot) {
		if !rootSet.add(root.path) {
			return
		}
		coreRoots = append(coreRoots, root)
	}
	if !c.NoSkills {
		path := filepath.Join(c.AgentDir, "skills")
		appendCoreRoot(coreSkillRoot{path: path, source: defaultResourceSource(path, ScopeUser), includeRootFiles: true})
		path = userAgentSkillsDirectory(c.HomeDir)
		appendCoreRoot(coreSkillRoot{path: path, source: defaultResourceSource(path, ScopeUser)})
	}
	for _, configured := range c.SkillSources {
		source := resolveConfiguredCoreSource(configured, c)
		appendCoreRoot(coreSkillRoot{path: source.Path, source: source, includeRootFiles: true, explicit: true})
	}
	for _, rawPath := range c.SkillPaths {
		path := resolveCoreResourcePath(rawPath, c.AgentDir, c.HomeDir)
		source := defaultResourceSource(path, scopeForCorePath(path, c))
		source.BaseDir = resourceBaseDir(path)
		appendCoreRoot(coreSkillRoot{path: path, source: source, includeRootFiles: true, explicit: true})
	}
	for _, root := range coreRoots {
		if _, err := os.Stat(root.path); err != nil && !root.explicit {
			continue
		}
		loaded, found := loadSkillPath(ctx, root.path, root.source, root.includeRootFiles, c.MaxFileBytes)
		candidates = append(candidates, loaded...)
		diagnostics = append(diagnostics, found...)
	}

	byName := map[string]Skill{}
	realFiles := map[string]struct{}{}
	out := make([]Skill, 0, len(candidates))
	for _, candidate := range candidates {
		var realKey string
		if isRemoteSkill(candidate) {
			realKey = "env:" + candidate.EnvironmentID + ":" + env.PathKey(style, candidate.Path)
		} else {
			realKey = "core:" + canonicalPath(candidate.Path)
		}
		if _, ok := realFiles[realKey]; ok {
			continue
		}
		if winner, ok := byName[candidate.Name]; ok {
			diagnostics = append(diagnostics, collisionDiagnostic("skill", candidate.Name, winner.Source, candidate.Source))
			continue
		}
		byName[candidate.Name] = candidate
		realFiles[realKey] = struct{}{}
		out = append(out, candidate)
	}
	return out, diagnostics
}

func ancestorAgentSkillDirectoriesRemote(ctx context.Context, fio env.FileIO, style env.PathStyle, cwd, remoteHome string) []string {
	userSkillsKey := ""
	if strings.TrimSpace(remoteHome) != "" {
		userSkillsKey = env.PathKey(style, env.JoinPath(style, env.JoinPath(style, remoteHome, ".agents"), "skills"))
	}
	cleanCWD := env.CleanPath(style, cwd)
	gitRoot := ""
	cur := cleanCWD
	for depth := 0; depth < maxRemoteAncestorDepth; depth++ {
		if _, err := fio.Stat(ctx, env.JoinPath(style, cur, ".git")); err == nil {
			gitRoot = cur
			break
		}
		parent := env.DirPath(style, cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	var out []string
	cur = cleanCWD
	for depth := 0; depth < maxRemoteAncestorDepth; depth++ {
		candidate := env.JoinPath(style, env.JoinPath(style, cur, ".agents"), "skills")
		if userSkillsKey == "" || env.PathKey(style, candidate) != userSkillsKey {
			out = append(out, candidate)
		}
		if (gitRoot != "" && env.PathKey(style, cur) == env.PathKey(style, gitRoot)) || env.DirPath(style, cur) == cur {
			break
		}
		cur = env.DirPath(style, cur)
	}
	return out
}

func scanRemoteSkillDirectory(
	ctx context.Context,
	fio env.FileIO,
	style env.PathStyle,
	envID, directory, root string,
	source Source,
	includeRootFiles bool,
	max int64,
	matcher *resourceIgnoreMatcher,
	visited map[string]struct{},
	depth int,
) ([]Skill, []Diagnostic) {
	if depth > maxRemoteSkillDepth {
		return nil, nil
	}
	if err := check(ctx); err != nil {
		return nil, []Diagnostic{warningDiagnostic("skill", sourceAtRemotePath(source, directory, style), err.Error())}
	}
	visitKey := env.PathKey(style, directory)
	if realDir, err := fio.Realpath(ctx, directory); err == nil && realDir != "" {
		visitKey = env.PathKey(style, realDir)
	}
	if _, ok := visited[visitKey]; ok {
		return nil, nil
	}
	visited[visitKey] = struct{}{}

	entries, err := fio.ReadDir(ctx, directory)
	if err != nil {
		return nil, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	// Load ignore files only if they appear in the directory listing.
	entryNames := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		entryNames[entry.Name] = struct{}{}
	}
	relPrefix := remoteRelSlash(style, root, directory)
	if relPrefix == "." {
		relPrefix = ""
	} else if relPrefix != "" {
		relPrefix += "/"
	}
	for _, ignoreName := range []string{".gitignore", ".ignore", ".fdignore"} {
		if _, exists := entryNames[ignoreName]; !exists {
			continue
		}
		if raw, ok, readErr := readRemoteResourceFile(ctx, fio, style, env.JoinPath(style, directory, ignoreName), max); readErr == nil && ok {
			matcher.addRulesFromContent(relPrefix, root, []byte(raw))
		}
	}

	for _, entry := range entries {
		if entry.Name != "SKILL.md" {
			continue
		}
		path := env.JoinPath(style, directory, entry.Name)
		isRegular := entry.IsRegular
		if entry.IsSymlink || (!entry.IsDir && !entry.IsRegular && entry.Mode == 0) {
			info, statErr := fio.Stat(ctx, path)
			if statErr != nil {
				continue
			}
			isRegular = info.IsRegular
		}
		if !isRegular || matcher.ignoredRelative(remoteRelSlash(style, root, path), false) {
			continue
		}
		skill, diagnostics := loadRemoteSkillFile(ctx, fio, style, envID, path, source, max)
		if skill.Name == "" {
			return nil, diagnostics
		}
		return []Skill{skill}, diagnostics
	}

	var skills []Skill
	var diagnostics []Diagnostic
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name, ".") || entry.Name == "node_modules" {
			continue
		}
		path := env.JoinPath(style, directory, entry.Name)
		isDir := entry.IsDir
		isRegular := entry.IsRegular
		if entry.IsSymlink || (!isDir && !isRegular && entry.Mode == 0) {
			info, statErr := fio.Stat(ctx, path)
			if statErr != nil {
				continue
			}
			isDir = info.IsDir
			isRegular = info.IsRegular
		}
		if matcher.ignoredRelative(remoteRelSlash(style, root, path), isDir) {
			continue
		}
		if isDir {
			loaded, found := scanRemoteSkillDirectory(ctx, fio, style, envID, path, root, source, false, max, matcher, visited, depth+1)
			skills = append(skills, loaded...)
			diagnostics = append(diagnostics, found...)
			continue
		}
		if includeRootFiles && isRegular && strings.HasSuffix(entry.Name, ".md") {
			skill, found := loadRemoteSkillFile(ctx, fio, style, envID, path, source, max)
			if skill.Name != "" {
				skills = append(skills, skill)
			}
			diagnostics = append(diagnostics, found...)
		}
	}
	return skills, diagnostics
}

func loadRemoteSkillFile(ctx context.Context, fio env.FileIO, style env.PathStyle, envID, path string, source Source, max int64) (Skill, []Diagnostic) {
	source = sourceAtRemotePath(source, path, style)
	raw, exists, err := readRemoteResourceFile(ctx, fio, style, path, max)
	if err != nil {
		return Skill{}, []Diagnostic{warningDiagnostic("skill", source, err.Error())}
	}
	if !exists {
		return Skill{}, nil
	}
	baseDir := env.DirPath(style, path)
	return parseSkillContent(raw, env.BasePath(style, baseDir), baseDir, envID, source)
}

func sourceAtRemotePath(source Source, path string, style env.PathStyle) Source {
	source.Path = path
	if source.Scope == "" {
		source.Scope = ScopeProject
	}
	if source.Origin == "" {
		source.Origin = OriginTopLevel
	}
	if source.BaseDir == "" {
		source.BaseDir = env.DirPath(style, path)
	}
	return source
}

func remoteRelSlash(style env.PathStyle, root, target string) string {
	rel, err := env.RelPath(style, root, target)
	if err != nil {
		return target
	}
	if style == env.PathStyleWindows {
		return strings.ReplaceAll(rel, `\`, "/")
	}
	return rel
}

func resolveCoreResourcePath(path, agentDir, home string) string {
	path = strings.TrimFunc(path, isECMAScriptWhitespace)
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if path == "~" {
			path = home
		} else {
			path = filepath.Join(home, path[2:])
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(agentDir, path)
	}
	return filepath.Clean(path)
}

func resolveConfiguredCoreSource(source Source, c Config) Source {
	source.Path = resolveCoreResourcePath(source.Path, c.AgentDir, c.HomeDir)
	if source.Source == "" {
		source.Source = "local"
	}
	if source.Scope == "" {
		source.Scope = scopeForCorePath(source.Path, c)
	}
	if source.Origin == "" {
		source.Origin = OriginTopLevel
	}
	if source.BaseDir == "" {
		source.BaseDir = resourceBaseDir(source.Path)
	} else {
		source.BaseDir = resolveCoreResourcePath(source.BaseDir, c.AgentDir, c.HomeDir)
	}
	return source
}

func scopeForCorePath(path string, c Config) Scope {
	if pathWithin(path, c.AgentDir) || pathWithin(path, userAgentSkillsDirectory(c.HomeDir)) {
		return ScopeUser
	}
	return ScopeTemporary
}
