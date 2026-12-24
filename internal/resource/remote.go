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

// HasTrustRequiringProjectResourcesForEnv is the unified environment-aware
// trust-admission probe. When driver is nil it falls back to an in-process
// local driver; all workspace probing goes through driver.FileIO(). For
// non-local drivers it fails closed (returns true) on any transport/I/O/context
// error other than explicit absence (os.ErrNotExist / env.ErrNotFound).
func HasTrustRequiringProjectResourcesForEnv(ctx context.Context, driver env.FileSource, cwd string) bool {
	return hasTrustRequiringProjectResources(ctx, driver, cwd, "")
}

func hasTrustRequiringProjectResources(ctx context.Context, driver env.FileSource, cwd, homeOverride string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := check(ctx); err != nil {
		return true
	}
	if strings.TrimSpace(cwd) == "" {
		return false
	}
	if driver == nil {
		driver = newDefaultLocalDriver()
	}
	isRemote := isRemoteDriver(driver)
	fio := driver.FileIO()
	if fio == nil {
		return isRemote
	}
	style := driver.PathStyle()
	if style == "" {
		style = env.LocalPathStyle()
	}
	current := env.CleanPath(style, cwd)
	if !isRemote {
		normalized, err := normalize(cwd)
		if err != nil {
			return false
		}
		current = normalized
	}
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
			} else if isRemote && !isRemoteNotExist(statErr) {
				return true
			} else if !isRemote && check(ctx) != nil {
				return true
			}
		}
	} else if isRemote && !isRemoteNotExist(err) {
		return true
	} else if !isRemote && check(ctx) != nil {
		return true
	}

	home := strings.TrimSpace(driver.SnapshotInfo().HomeDir)
	if !isRemote && strings.TrimSpace(homeOverride) != "" {
		home = strings.TrimSpace(homeOverride)
	}
	userSkillsKey := ""
	if home != "" {
		if !isRemote {
			home = canonicalTrustPath(home)
		}
		userSkillsKey = env.PathKey(style, env.JoinPath(style, env.JoinPath(style, home, ".agents"), "skills"))
	}

	maxDepth := 0
	if isRemote {
		maxDepth = maxRemoteAncestorDepth
	}
	dir := current
	for depth := 0; maxDepth == 0 || depth < maxDepth; depth++ {
		if err := check(ctx); err != nil {
			return true
		}
		candidate := env.JoinPath(style, env.JoinPath(style, dir, ".agents"), "skills")
		if userSkillsKey == "" || env.PathKey(style, candidate) != userSkillsKey {
			if _, statErr := fio.Stat(ctx, candidate); statErr == nil {
				return true
			} else if isRemote && !isRemoteNotExist(statErr) {
				return true
			} else if !isRemote && check(ctx) != nil {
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

func ancestorsForStyle(style env.PathStyle, cwd string, maxDepth int) []string {
	var dirs []string
	current := env.CleanPath(style, cwd)
	for depth := 0; maxDepth <= 0 || depth < maxDepth; depth++ {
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

func canonicalFileIOPath(ctx context.Context, fio env.FileIO, style env.PathStyle, path string) string {
	if fio != nil {
		if realPath, err := fio.Realpath(ctx, path); err == nil && realPath != "" {
			return env.CleanPath(style, realPath)
		}
	}
	return env.CleanPath(style, path)
}

func canonicalFileIOKey(ctx context.Context, fio env.FileIO, style env.PathStyle, path string) string {
	return env.PathKey(style, canonicalFileIOPath(ctx, fio, style, path))
}

func strictDescendantForStyle(style env.PathStyle, path, ancestor string) bool {
	rel, err := env.RelPath(style, ancestor, path)
	if err != nil || rel == "." || rel == ".." || env.IsAbsPath(style, rel) {
		return false
	}
	sep := "/"
	if style == env.PathStyleWindows {
		sep = `\`
	}
	return !strings.HasPrefix(rel, ".."+sep)
}

type gitResourcePaths struct {
	repoDir, commonGitDir string
}

// findGitResourcePathsFromFileIO is the filesystem-only equivalent of pi's
// findGitPaths, driven through env.FileIO so both local and remote linked
// worktrees behave deterministically without invoking git.
func findGitResourcePathsFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, cwd string, maxDepth int) (gitResourcePaths, bool) {
	if fio == nil {
		return gitResourcePaths{}, false
	}
	directory := env.CleanPath(style, cwd)
	for depth := 0; maxDepth <= 0 || depth < maxDepth; depth++ {
		if err := check(ctx); err != nil {
			return gitResourcePaths{}, false
		}
		gitPath := env.JoinPath(style, directory, ".git")
		info, err := fio.Stat(ctx, gitPath)
		if err == nil {
			if info.IsRegular {
				raw, exists, readErr := readFileIO(ctx, fio, style, gitPath, 0)
				if readErr != nil || !exists {
					return gitResourcePaths{}, false
				}
				content := strings.TrimFunc(raw, isECMAScriptWhitespace)
				if !strings.HasPrefix(content, "gitdir: ") {
					return gitResourcePaths{}, false
				}
				gitDir := strings.TrimFunc(content[8:], isECMAScriptWhitespace)
				if !env.IsAbsPath(style, gitDir) {
					gitDir = env.JoinPath(style, directory, gitDir)
				}
				gitDir = env.CleanPath(style, gitDir)
				if _, headErr := fio.Stat(ctx, env.JoinPath(style, gitDir, "HEAD")); headErr != nil {
					return gitResourcePaths{}, false
				}
				commonGitDir := gitDir
				if commonRaw, ok, commonErr := readFileIO(ctx, fio, style, env.JoinPath(style, gitDir, "commondir"), 0); commonErr == nil && ok {
					commonGitDir = strings.TrimFunc(commonRaw, isECMAScriptWhitespace)
					if !env.IsAbsPath(style, commonGitDir) {
						commonGitDir = env.JoinPath(style, gitDir, commonGitDir)
					}
					commonGitDir = env.CleanPath(style, commonGitDir)
				}
				return gitResourcePaths{repoDir: directory, commonGitDir: commonGitDir}, true
			}
			if info.IsDir {
				if _, headErr := fio.Stat(ctx, env.JoinPath(style, gitPath, "HEAD")); headErr != nil {
					return gitResourcePaths{}, false
				}
				return gitResourcePaths{repoDir: directory, commonGitDir: gitPath}, true
			}
			return gitResourcePaths{}, false
		}
		if !isRemoteNotExist(err) {
			return gitResourcePaths{}, false
		}
		parent := env.DirPath(style, directory)
		if parent == directory {
			return gitResourcePaths{}, false
		}
		directory = parent
	}
	return gitResourcePaths{}, false
}

// findShadowedContextFileFromFileIO identifies only the tracked context file
// duplicated by a linked worktree nested under its main checkout. Ordinary
// repositories, sibling worktrees, bare layouts, and submodules return "".
func findShadowedContextFileFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, sourceName, cwd string, max int64, maxDepth int) (string, error) {
	gitPaths, ok := findGitResourcePathsFromFileIO(ctx, fio, style, cwd, maxDepth)
	if !ok {
		return "", nil
	}
	commonGitDir := canonicalFileIOPath(ctx, fio, style, gitPaths.commonGitDir)
	worktreeRoot := canonicalFileIOPath(ctx, fio, style, gitPaths.repoDir)
	mainRepoRoot := env.DirPath(style, commonGitDir)
	if !strictDescendantForStyle(style, worktreeRoot, mainRepoRoot) {
		return "", nil
	}
	if env.PathKey(style, canonicalFileIOPath(ctx, fio, style, env.JoinPath(style, mainRepoRoot, ".git"))) != env.PathKey(style, commonGitDir) {
		return "", nil
	}
	loaded, err := loadInstructionsInDirFromFileIO(ctx, fio, style, sourceName, ScopeProject, worktreeRoot, max)
	if err != nil {
		return "", err
	}
	if len(loaded) == 0 {
		return "", nil
	}
	return env.PathKey(style, env.JoinPath(style, mainRepoRoot, env.BasePath(style, loaded[0].Path))), nil
}

func loadAllInstructionsForEnv(ctx context.Context, c Config, driver env.FileSource) ([]Instruction, error) {
	var out []Instruction
	coreFio := newDefaultLocalDriver().FileIO()
	global, err := loadInstructionsInDirFromFileIO(ctx, coreFio, env.LocalPathStyle(), "local", ScopeGlobal, c.AgentDir, c.MaxFileBytes)
	if err != nil {
		return nil, err
	}
	out = append(out, global...)

	if driver == nil {
		driver = newDefaultLocalDriver()
	}
	fio := driver.FileIO()
	if fio == nil {
		return out, nil
	}
	isRemote := isRemoteDriver(driver)
	style := effectiveConfigPathStyle(c, driver)
	sourceName := "local"
	maxDepth := 0
	if isRemote {
		sourceName = effectiveConfigEnvID(c, driver)
		maxDepth = maxRemoteAncestorDepth
	}
	shadowedKey, err := findShadowedContextFileFromFileIO(ctx, fio, style, sourceName, c.CWD, c.MaxFileBytes, maxDepth)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	if !isRemote {
		for _, instruction := range out {
			seen[env.PathKey(style, instruction.Path)] = struct{}{}
		}
	}
	for _, directory := range ancestorsForStyle(style, c.CWD, maxDepth) {
		loaded, loadErr := loadInstructionsInDirFromFileIO(ctx, fio, style, sourceName, ScopeProject, directory, c.MaxFileBytes)
		if loadErr != nil {
			return nil, loadErr
		}
		for _, instruction := range loaded {
			if shadowedKey != "" && canonicalFileIOKey(ctx, fio, style, instruction.Path) == shadowedKey {
				continue
			}
			key := env.PathKey(style, instruction.Path)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, instruction)
		}
	}
	return out, nil
}

func loadInstructionsInDirFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, sourceName string, scope Scope, dir string, max int64) ([]Instruction, error) {
	if err := check(ctx); err != nil {
		return nil, err
	}
	if fio == nil {
		return nil, nil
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
		value, exists, readErr := readFileIO(ctx, fio, style, path, max)
		if readErr != nil {
			return nil, readErr
		}
		if exists {
			source := Source{
				Path:    path,
				Source:  sourceName,
				Scope:   scope,
				Origin:  OriginTopLevel,
				BaseDir: dir,
			}
			return []Instruction{{Source: source, Content: value}}, nil
		}
	}
	return nil, nil
}

func readFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, path string, max int64) (string, bool, error) {
	if err := check(ctx); err != nil {
		return "", false, err
	}
	if fio == nil {
		return "", false, nil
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

func resolvePromptInputForEnv(ctx context.Context, c Config, driver env.FileSource, input string) (string, error) {
	if isRemoteDriver(driver) && filepath.IsAbs(input) && resourcePathExists(input) {
		coreFio := newDefaultLocalDriver().FileIO()
		value, exists, err := readFileIO(ctx, coreFio, env.LocalPathStyle(), input, c.MaxFileBytes)
		if err != nil {
			return "", err
		}
		if exists {
			return value, nil
		}
	}
	if driver != nil && driver.FileIO() != nil {
		style := effectiveConfigPathStyle(c, driver)
		targetPath := input
		if !env.IsAbsPath(style, targetPath) {
			targetPath = env.JoinPath(style, c.CWD, targetPath)
		}
		value, exists, err := readFileIO(ctx, driver.FileIO(), style, targetPath, c.MaxFileBytes)
		if err != nil {
			return "", err
		}
		if exists {
			return value, nil
		}
	}
	return input, nil
}

func discoverSystemPromptForEnv(ctx context.Context, c Config, driver env.FileSource, trusted bool) (string, error) {
	if c.SystemPromptSource != "" {
		return resolvePromptInputForEnv(ctx, c, driver, c.SystemPromptSource)
	}
	if trusted && driver != nil && driver.FileIO() != nil {
		style := effectiveConfigPathStyle(c, driver)
		project := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "SYSTEM.md")
		value, exists, err := readFileIO(ctx, driver.FileIO(), style, project, c.MaxFileBytes)
		if err != nil {
			return "", err
		}
		if exists {
			return value, nil
		}
	}
	global := filepath.Join(c.AgentDir, "SYSTEM.md")
	coreFio := newDefaultLocalDriver().FileIO()
	value, exists, err := readFileIO(ctx, coreFio, env.LocalPathStyle(), global, c.MaxFileBytes)
	if err != nil {
		return "", err
	}
	if exists {
		return value, nil
	}
	return "", nil
}

func discoverAppendSystemPromptsForEnv(ctx context.Context, c Config, driver env.FileSource, trusted bool) ([]string, error) {
	if c.AppendSystemPromptSources != nil {
		out := make([]string, 0, len(c.AppendSystemPromptSources))
		for _, source := range c.AppendSystemPromptSources {
			value, err := resolvePromptInputForEnv(ctx, c, driver, source)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		return out, nil
	}
	if trusted && driver != nil && driver.FileIO() != nil {
		style := effectiveConfigPathStyle(c, driver)
		candidate := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "APPEND_SYSTEM.md")
		value, exists, err := readFileIO(ctx, driver.FileIO(), style, candidate, c.MaxFileBytes)
		if err != nil {
			return nil, err
		}
		if exists {
			return []string{value}, nil
		}
	}
	candidate := filepath.Join(c.AgentDir, "APPEND_SYSTEM.md")
	coreFio := newDefaultLocalDriver().FileIO()
	value, exists, err := readFileIO(ctx, coreFio, env.LocalPathStyle(), candidate, c.MaxFileBytes)
	if err != nil {
		return nil, err
	}
	if exists {
		return []string{value}, nil
	}
	return nil, nil
}

// LoadAppendSystemPromptForEnv reads the effective APPEND_SYSTEM.md for
// (envID, cwd) via driver.FileIO() and Core agentDir while enforcing the
// workspace trust store. When driver is nil it falls back to an in-process
// local driver; when trust is nil a TrustStore is opened at agentDir.
func LoadAppendSystemPromptForEnv(
	ctx context.Context,
	driver env.FileSource,
	envID, cwd, agentDir string,
	trust *TrustStore,
) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := Config{
		CWD:           cwd,
		AgentDir:      agentDir,
		Env:           driver,
		EnvironmentID: envID,
	}
	if driver != nil {
		cfg.PathStyle = driver.PathStyle()
	}
	validated, err := validateConfig(cfg)
	if err != nil {
		return "", err
	}
	drv, err := validated.resolveDriver(ctx)
	if err != nil {
		return "", err
	}
	effectiveEnvID := effectiveConfigEnvID(validated, drv)
	effectiveStyle := effectiveConfigPathStyle(validated, drv)
	if isRemoteDriver(drv) {
		validated.CWD = env.CleanPath(effectiveStyle, validated.CWD)
	}
	if trust == nil {
		trust, err = NewTrustStore(validated.AgentDir)
		if err != nil {
			return "", err
		}
	}
	trusted, _, err := trust.GetForEnv(ctx, effectiveEnvID, effectiveStyle, validated.CWD)
	if err != nil {
		return "", err
	}
	parts, err := discoverAppendSystemPromptsForEnv(ctx, validated, drv, trusted)
	if err != nil {
		return "", err
	}
	return strings.Join(parts, "\n\n"), nil
}

func discoverTemplatesForEnv(ctx context.Context, c Config, driver env.FileSource, trusted bool, diagnostics []Diagnostic) ([]Template, []Diagnostic) {
	if driver == nil {
		driver = newDefaultLocalDriver()
	}
	isRemote := isRemoteDriver(driver)
	style := effectiveConfigPathStyle(c, driver)
	envID := effectiveConfigEnvID(c, driver)
	coreFio := newDefaultLocalDriver().FileIO()
	coreStyle := env.LocalPathStyle()

	var candidates []Template
	if isRemote {
		if !c.NoPromptTemplates && trusted && driver.FileIO() != nil {
			dir := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "prompts")
			source := Source{Path: dir, Source: envID, Scope: ScopeProject, Origin: OriginTopLevel, BaseDir: dir}
			loaded, found := loadTemplatesFromFileIO(ctx, driver.FileIO(), style, dir, source, c.MaxFileBytes)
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
			loaded, found := loadTemplatePathFromFileIO(ctx, coreFio, coreStyle, root.path, root.source, root.explicit, c.MaxFileBytes)
			candidates = append(candidates, loaded...)
			diagnostics = append(diagnostics, found...)
		}
	} else {
		fio := driver.FileIO()
		var roots []resourceRoot
		rootSet := newCanonicalResourceRootSet()
		if !c.NoPromptTemplates {
			if trusted {
				path := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "prompts")
				roots = appendResourceRoot(roots, rootSet, resourceRoot{path: path, source: defaultResourceSource(path, ScopeProject)})
			}
			path := filepath.Join(c.AgentDir, "prompts")
			roots = appendResourceRoot(roots, rootSet, resourceRoot{path: path, source: defaultResourceSource(path, ScopeUser)})
		}
		for _, configured := range c.PromptSources {
			source := resolveConfiguredSource(configured, c)
			roots = appendResourceRoot(roots, rootSet, resourceRoot{path: source.Path, source: source, explicit: true})
		}
		for _, rawPath := range c.PromptPaths {
			path := resolveResourcePath(rawPath, c.CWD, c.HomeDir)
			source := defaultResourceSource(path, scopeForPath(path, c))
			source.BaseDir = resourceBaseDir(path)
			roots = appendResourceRoot(roots, rootSet, resourceRoot{path: path, source: source, explicit: true})
		}
		for _, root := range roots {
			loaded, found := loadTemplatePathFromFileIO(ctx, fio, style, root.path, root.source, root.explicit, c.MaxFileBytes)
			candidates = append(candidates, loaded...)
			diagnostics = append(diagnostics, found...)
		}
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

func loadTemplatePathFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, path string, source Source, explicit bool, max int64) ([]Template, []Diagnostic) {
	if fio == nil {
		return nil, nil
	}
	info, err := fio.Stat(ctx, path)
	if err != nil {
		if explicit {
			return nil, []Diagnostic{warningDiagnostic("template", sourceAtPathForStyle(source, path, style), "prompt template path does not exist")}
		}
		return nil, nil
	}
	if info.IsDir {
		return loadTemplatesFromFileIO(ctx, fio, style, path, source, max)
	}
	if !info.IsRegular || !strings.HasSuffix(path, ".md") {
		return nil, nil
	}
	value, diagnostics := loadTemplateFileFromFileIO(ctx, fio, style, path, source, max)
	if value.Name == "" {
		return nil, diagnostics
	}
	return []Template{value}, diagnostics
}

func loadTemplatesFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, dir string, source Source, max int64) ([]Template, []Diagnostic) {
	if err := check(ctx); err != nil {
		return nil, nil
	}
	if fio == nil {
		return nil, nil
	}
	if info, err := fio.Stat(ctx, dir); err != nil || !info.IsDir {
		return nil, nil
	}
	if afterDirectoryLstat != nil {
		afterDirectoryLstat(dir)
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
		value, found := loadTemplateFileFromFileIO(ctx, fio, style, path, source, max)
		diagnostics = append(diagnostics, found...)
		if value.Name != "" {
			out = append(out, value)
		}
	}
	return out, diagnostics
}

func loadTemplateFileFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, path string, source Source, max int64) (Template, []Diagnostic) {
	source = sourceAtPathForStyle(source, path, style)
	raw, exists, err := readFileIO(ctx, fio, style, path, max)
	if err != nil || !exists {
		return Template{}, nil
	}
	return parseTemplateContent(raw, strings.TrimSuffix(env.BasePath(style, path), ".md"), source)
}

type skillRootSpec struct {
	path             string
	source           Source
	includeRootFiles bool
	explicit         bool
}

func collectCoreSkillRoots(opts CoreSkillOptions) []skillRootSpec {
	agentDir := strings.TrimSpace(opts.AgentDir)
	if agentDir != "" {
		if abs, err := filepath.Abs(agentDir); err == nil {
			agentDir = filepath.Clean(abs)
		}
	}
	c := Config{AgentDir: agentDir, HomeDir: opts.HomeDir}
	var roots []skillRootSpec
	rootSet := newCanonicalResourceRootSet()
	appendRoot := func(root skillRootSpec) {
		if !rootSet.add(root.path) {
			return
		}
		roots = append(roots, root)
	}
	if !opts.NoDefault {
		if agentDir != "" {
			path := filepath.Join(agentDir, "skills")
			appendRoot(skillRootSpec{path: path, source: defaultResourceSource(path, ScopeUser), includeRootFiles: true})
		}
		if userSkills := userAgentSkillsDirectory(opts.HomeDir); userSkills != "" {
			appendRoot(skillRootSpec{path: userSkills, source: defaultResourceSource(userSkills, ScopeUser)})
		}
	}
	for _, configured := range opts.SkillSources {
		source := resolveConfiguredCoreSource(configured, c)
		appendRoot(skillRootSpec{path: source.Path, source: source, includeRootFiles: true, explicit: true})
	}
	for _, rawPath := range opts.ExtraPaths {
		if strings.TrimSpace(rawPath) == "" {
			continue
		}
		path := resolveCoreResourcePath(rawPath, agentDir, opts.HomeDir)
		source := defaultResourceSource(path, scopeForCorePath(path, c))
		source.BaseDir = resourceBaseDir(path)
		appendRoot(skillRootSpec{path: path, source: source, includeRootFiles: true, explicit: true})
	}
	return roots
}

// DiscoverCoreSkills discovers Core-global skills (from <agentDir>/skills,
// <home>/.agents/skills, and extraPaths such as settings.skills) using the
// package's real skill scanner, YAML frontmatter parser, ignore rules, and
// disable-model-invocation handling.
func DiscoverCoreSkills(agentDir string, extraPaths []string) ([]Skill, []Diagnostic) {
	return DiscoverCoreSkillsWithOptions(context.Background(), CoreSkillOptions{
		AgentDir:   agentDir,
		ExtraPaths: extraPaths,
	})
}

// DiscoverCoreSkillsWithOptions is the full-options counterpart to DiscoverCoreSkills.
func DiscoverCoreSkillsWithOptions(ctx context.Context, opts CoreSkillOptions) ([]Skill, []Diagnostic) {
	if ctx == nil {
		ctx = context.Background()
	}
	coreFio := newDefaultLocalDriver().FileIO()
	coreStyle := env.LocalPathStyle()
	roots := collectCoreSkillRoots(opts)
	var candidates []Skill
	var diagnostics []Diagnostic
	for _, root := range roots {
		loaded, found := loadSkillPathFromFileIO(ctx, coreFio, coreStyle, "", root.path, root.source, root.includeRootFiles, root.explicit, opts.MaxFileBytes, 0)
		candidates = append(candidates, loaded...)
		diagnostics = append(diagnostics, found...)
	}
	return dedupeSkills(ctx, nil, candidates, diagnostics, coreStyle)
}

func discoverSkillsForEnv(ctx context.Context, c Config, driver env.FileSource, trusted bool, diagnostics []Diagnostic) ([]Skill, []Diagnostic) {
	if driver == nil {
		driver = newDefaultLocalDriver()
	}
	isRemote := isRemoteDriver(driver)
	style := effectiveConfigPathStyle(c, driver)
	envID := effectiveConfigEnvID(c, driver)
	coreFio := newDefaultLocalDriver().FileIO()
	coreStyle := env.LocalPathStyle()

	var candidates []Skill
	if isRemote {
		if !c.NoSkills && trusted && driver.FileIO() != nil {
			fio := driver.FileIO()
			seenRemoteRoots := map[string]struct{}{}
			addRemoteRoot := func(dir string, includeRootFiles bool) {
				key := env.PathKey(style, dir)
				if _, dup := seenRemoteRoots[key]; dup {
					return
				}
				seenRemoteRoots[key] = struct{}{}
				source := Source{Path: dir, Source: envID, Scope: ScopeProject, Origin: OriginTopLevel, BaseDir: dir}
				loaded, found := loadSkillPathFromFileIO(ctx, fio, style, envID, dir, source, includeRootFiles, false, c.MaxFileBytes, maxRemoteSkillDepth)
				candidates = append(candidates, loaded...)
				diagnostics = append(diagnostics, found...)
			}
			addRemoteRoot(env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "skills"), true)
			for _, dir := range ancestorAgentSkillDirectoriesFromFileIO(ctx, fio, style, c.CWD, driver.SnapshotInfo().HomeDir, maxRemoteAncestorDepth) {
				addRemoteRoot(dir, false)
			}
		}
		coreRoots := collectCoreSkillRoots(CoreSkillOptions{
			AgentDir:     c.AgentDir,
			HomeDir:      c.HomeDir,
			ExtraPaths:   c.SkillPaths,
			SkillSources: c.SkillSources,
			NoDefault:    c.NoSkills,
			MaxFileBytes: c.MaxFileBytes,
		})
		for _, root := range coreRoots {
			loaded, found := loadSkillPathFromFileIO(ctx, coreFio, coreStyle, "", root.path, root.source, root.includeRootFiles, root.explicit, c.MaxFileBytes, 0)
			candidates = append(candidates, loaded...)
			diagnostics = append(diagnostics, found...)
		}
	} else {
		fio := driver.FileIO()
		var roots []skillRootSpec
		rootSet := newCanonicalResourceRootSet()
		appendRoot := func(root skillRootSpec) {
			if !rootSet.add(root.path) {
				return
			}
			roots = append(roots, root)
		}
		if !c.NoSkills {
			if trusted {
				path := env.JoinPath(style, env.JoinPath(style, c.CWD, product.DirectoryName), "skills")
				appendRoot(skillRootSpec{path: path, source: defaultResourceSource(path, ScopeProject), includeRootFiles: true})
				home := c.HomeDir
				if home == "" {
					home = driver.SnapshotInfo().HomeDir
				}
				for _, directory := range ancestorAgentSkillDirectoriesFromFileIO(ctx, fio, style, c.CWD, home, 0) {
					appendRoot(skillRootSpec{path: directory, source: defaultResourceSource(directory, ScopeProject)})
				}
			}
			path := filepath.Join(c.AgentDir, "skills")
			appendRoot(skillRootSpec{path: path, source: defaultResourceSource(path, ScopeUser), includeRootFiles: true})
			if userSkills := userAgentSkillsDirectory(c.HomeDir); userSkills != "" {
				appendRoot(skillRootSpec{path: userSkills, source: defaultResourceSource(userSkills, ScopeUser)})
			}
		}
		for _, configured := range c.SkillSources {
			source := resolveConfiguredSource(configured, c)
			appendRoot(skillRootSpec{path: source.Path, source: source, includeRootFiles: true, explicit: true})
		}
		for _, rawPath := range c.SkillPaths {
			path := resolveResourcePath(rawPath, c.CWD, c.HomeDir)
			source := defaultResourceSource(path, scopeForPath(path, c))
			source.BaseDir = resourceBaseDir(path)
			appendRoot(skillRootSpec{path: path, source: source, includeRootFiles: true, explicit: true})
		}
		for _, root := range roots {
			loaded, found := loadSkillPathFromFileIO(ctx, fio, style, "", root.path, root.source, root.includeRootFiles, root.explicit, c.MaxFileBytes, 0)
			candidates = append(candidates, loaded...)
			diagnostics = append(diagnostics, found...)
		}
	}

	var remoteFio env.FileIO
	if isRemote {
		remoteFio = driver.FileIO()
	}
	return dedupeSkills(ctx, remoteFio, candidates, diagnostics, style)
}

func dedupeSkills(ctx context.Context, remoteFio env.FileIO, candidates []Skill, diagnostics []Diagnostic, remoteStyle env.PathStyle) ([]Skill, []Diagnostic) {
	byName := map[string]Skill{}
	realFiles := map[string]struct{}{}
	out := make([]Skill, 0, len(candidates))
	for _, candidate := range candidates {
		var realKey string
		if isRemoteSkill(candidate) {
			realKey = "env:" + candidate.EnvironmentID + ":" + canonicalFileIOKey(ctx, remoteFio, remoteStyle, candidate.Path)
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

func ancestorAgentSkillDirectoriesFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, cwd, userHome string, maxDepth int) []string {
	userSkillsKey := ""
	if strings.TrimSpace(userHome) != "" {
		userSkills := env.JoinPath(style, env.JoinPath(style, userHome, ".agents"), "skills")
		userSkillsKey = canonicalFileIOKey(ctx, fio, style, userSkills)
	}
	cleanCWD := env.CleanPath(style, cwd)
	gitRoot := ""
	cur := cleanCWD
	for depth := 0; maxDepth <= 0 || depth < maxDepth; depth++ {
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
	for depth := 0; maxDepth <= 0 || depth < maxDepth; depth++ {
		candidate := env.JoinPath(style, env.JoinPath(style, cur, ".agents"), "skills")
		if userSkillsKey == "" || canonicalFileIOKey(ctx, fio, style, candidate) != userSkillsKey {
			out = append(out, candidate)
		}
		if (gitRoot != "" && env.PathKey(style, cur) == env.PathKey(style, gitRoot)) || env.DirPath(style, cur) == cur {
			break
		}
		cur = env.DirPath(style, cur)
	}
	return out
}

func loadSkillPathFromFileIO(
	ctx context.Context,
	fio env.FileIO,
	style env.PathStyle,
	envID, path string,
	source Source,
	includeRootFiles, explicit bool,
	max int64,
	maxDepth int,
) ([]Skill, []Diagnostic) {
	if fio == nil {
		return nil, nil
	}
	info, err := fio.Stat(ctx, path)
	if err != nil {
		if !explicit {
			return nil, nil
		}
		return nil, []Diagnostic{warningDiagnostic("skill", sourceAtPathForStyle(source, path, style), "skill path does not exist")}
	}
	if info.IsRegular {
		if !strings.HasSuffix(path, ".md") {
			return nil, []Diagnostic{warningDiagnostic("skill", sourceAtPathForStyle(source, path, style), "skill path is not a markdown file")}
		}
		skill, found := loadSkillFileFromFileIO(ctx, fio, style, envID, path, source, max)
		if skill.Name == "" {
			return nil, found
		}
		return []Skill{skill}, found
	}
	if !info.IsDir {
		return nil, nil
	}
	matcher := &resourceIgnoreMatcher{}
	visited := map[string]struct{}{}
	return scanSkillDirectoryFromFileIO(ctx, fio, style, envID, path, path, source, includeRootFiles, max, matcher, visited, 0, maxDepth)
}

func scanSkillDirectoryFromFileIO(
	ctx context.Context,
	fio env.FileIO,
	style env.PathStyle,
	envID, directory, root string,
	source Source,
	includeRootFiles bool,
	max int64,
	matcher *resourceIgnoreMatcher,
	visited map[string]struct{},
	depth, maxDepth int,
) ([]Skill, []Diagnostic) {
	if maxDepth > 0 && depth > maxDepth {
		return nil, nil
	}
	if err := check(ctx); err != nil {
		return nil, []Diagnostic{warningDiagnostic("skill", sourceAtPathForStyle(source, directory, style), err.Error())}
	}
	visitKey := canonicalFileIOKey(ctx, fio, style, directory)
	if _, ok := visited[visitKey]; ok {
		return nil, nil
	}
	visited[visitKey] = struct{}{}

	entries, err := fio.ReadDir(ctx, directory)
	if err != nil {
		return nil, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	entryNames := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		entryNames[entry.Name] = struct{}{}
	}
	relPrefix := relSlashForStyle(style, root, directory)
	if relPrefix == "." {
		relPrefix = ""
	} else if relPrefix != "" {
		relPrefix += "/"
	}
	for _, ignoreName := range []string{".gitignore", ".ignore", ".fdignore"} {
		if _, exists := entryNames[ignoreName]; !exists {
			continue
		}
		if raw, ok, readErr := readFileIO(ctx, fio, style, env.JoinPath(style, directory, ignoreName), max); readErr == nil && ok {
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
		if !isRegular || matcher.ignoredRelative(relSlashForStyle(style, root, path), false) {
			continue
		}
		skill, diagnostics := loadSkillFileFromFileIO(ctx, fio, style, envID, path, source, max)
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
		if matcher.ignoredRelative(relSlashForStyle(style, root, path), isDir) {
			continue
		}
		if isDir {
			loaded, found := scanSkillDirectoryFromFileIO(ctx, fio, style, envID, path, root, source, false, max, matcher, visited, depth+1, maxDepth)
			skills = append(skills, loaded...)
			diagnostics = append(diagnostics, found...)
			continue
		}
		if includeRootFiles && isRegular && strings.HasSuffix(entry.Name, ".md") {
			skill, found := loadSkillFileFromFileIO(ctx, fio, style, envID, path, source, max)
			if skill.Name != "" {
				skills = append(skills, skill)
			}
			diagnostics = append(diagnostics, found...)
		}
	}
	return skills, diagnostics
}

func loadSkillFileFromFileIO(ctx context.Context, fio env.FileIO, style env.PathStyle, envID, path string, source Source, max int64) (Skill, []Diagnostic) {
	source = sourceAtPathForStyle(source, path, style)
	raw, exists, err := readFileIO(ctx, fio, style, path, max)
	if err != nil {
		return Skill{}, []Diagnostic{warningDiagnostic("skill", source, err.Error())}
	}
	if !exists {
		return Skill{}, nil
	}
	baseDir := env.DirPath(style, path)
	return parseSkillContent(raw, env.BasePath(style, baseDir), baseDir, envID, source)
}

func sourceAtPathForStyle(source Source, path string, style env.PathStyle) Source {
	source.Path = path
	if source.Source == "" {
		source.Source = "local"
	}
	if source.Scope == "" {
		source.Scope = ScopeTemporary
	}
	if source.Origin == "" {
		source.Origin = OriginTopLevel
	}
	if source.BaseDir == "" {
		source.BaseDir = env.DirPath(style, path)
	}
	return source
}

func relSlashForStyle(style env.PathStyle, root, target string) string {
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
		if agentDir != "" {
			path = filepath.Join(agentDir, path)
		} else if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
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
	if (c.AgentDir != "" && pathWithin(path, c.AgentDir)) || pathWithin(path, userAgentSkillsDirectory(c.HomeDir)) {
		return ScopeUser
	}
	return ScopeTemporary
}
