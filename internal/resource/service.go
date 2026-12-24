package resource

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
)

type Service struct {
	config         Config
	trust          *TrustStore
	mu             sync.RWMutex
	generation     uint64
	snapshot       *Snapshot
	resolvedEnvID  string
	resolvedStyle  env.PathStyle
	resolvedRemote bool
	beforePublish  func(uint64)
}

// afterDirectoryLstat is a package-private fault seam. It is only set by
// deterministic tests to model a parent-directory replacement in the narrow
// interval between name inspection and descriptor acquisition.
var afterDirectoryLstat func(string)

func New(config Config) (*Service, error) {
	config, err := validateConfig(config)
	if err != nil {
		return nil, err
	}
	trust, err := NewTrustStore(config.AgentDir)
	if err != nil {
		return nil, err
	}
	return &Service{config: config, trust: trust}, nil
}
func (s *Service) Trust() *TrustStore { return s.trust }
func (s *Service) Snapshot() (Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.snapshot == nil {
		return Snapshot{}, ErrUnavailable
	}
	return s.snapshot.clone(), nil
}

// BuildSystemPromptForTools rebuilds the effective prompt from the last
// healthy resource snapshot and the supplied active tool set. Resource
// discovery remains immutable between reloads; changing active tools therefore
// cannot accidentally re-read partially written project files.
func (s *Service) BuildSystemPromptForTools(selectedTools []string) (string, BuildSystemPromptOptions, error) {
	if s == nil {
		return "", BuildSystemPromptOptions{}, ErrUnavailable
	}
	s.mu.RLock()
	if s.snapshot == nil {
		s.mu.RUnlock()
		return "", BuildSystemPromptOptions{}, ErrUnavailable
	}
	snapshot := s.snapshot.clone()
	config := s.config
	resolvedEnvID := s.resolvedEnvID
	resolvedStyle := s.resolvedStyle
	resolvedRemote := s.resolvedRemote
	s.mu.RUnlock()
	if resolvedRemote {
		if config.EnvironmentID == "" {
			config.EnvironmentID = resolvedEnvID
		}
		if config.PathStyle == "" {
			config.PathStyle = resolvedStyle
		}
	}
	if selectedTools == nil {
		config.SelectedTools = nil
	} else {
		config.SelectedTools = append([]string{}, selectedTools...)
	}
	// SystemPrompt is the previously rendered result. BaseSystemPrompt is the
	// actual custom prompt source and must be the only input to a rebuild.
	snapshot.SystemPrompt = ""
	options := buildSystemPromptOptions(config, snapshot)
	prompt := BuildSystemPrompt(options)
	if config.MaxPromptBytes > 0 && int64(len(prompt)) > config.MaxPromptBytes {
		return "", BuildSystemPromptOptions{}, fmt.Errorf("%w: assembled system prompt", ErrTooLarge)
	}
	return prompt, cloneBuildSystemPromptOptions(options), nil
}

// ExpandInput applies the current skill-command and prompt-template snapshot
// in the same order as AgentSession.prompt in the original implementation.
func (s *Service) ExpandInput(text string) (string, error) {
	return s.ExpandInputWithContext(context.Background(), text)
}

// ExpandInputWithContext applies the current skill-command and prompt-template
// snapshot, reading remote project skills through Config.EnvResolver / Config.Env
// when configured.
func (s *Service) ExpandInputWithContext(ctx context.Context, text string) (string, error) {
	if s == nil {
		return "", ErrUnavailable
	}
	s.mu.RLock()
	if s.snapshot == nil {
		s.mu.RUnlock()
		return "", ErrUnavailable
	}
	snapshot := s.snapshot.clone()
	config := s.config
	s.mu.RUnlock()
	var driver env.FileSource
	if needsRemoteSkillDriver(text, snapshot.Skills) {
		if resolved, err := config.resolveDriver(ctx); err == nil {
			driver = resolved
		}
	}
	return ExpandPromptInputWithEnv(ctx, text, snapshot, driver), nil
}

func needsRemoteSkillDriver(text string, skills []Skill) bool {
	if !strings.HasPrefix(text, "/skill:") {
		return false
	}
	name := text[7:]
	if idx := strings.IndexByte(name, ' '); idx >= 0 {
		name = name[:idx]
	}
	for i := range skills {
		if skills[i].Name == name {
			return isRemoteSkill(skills[i])
		}
	}
	return false
}

// Reload constructs everything off-lock. A failed reload leaves the last
// healthy snapshot observable, while an initial failure has no snapshot.
func (s *Service) Reload(ctx context.Context) error {
	if s == nil {
		return ErrUnavailable
	}
	s.mu.RLock()
	config := s.config
	s.mu.RUnlock()
	return s.reloadWithConfig(ctx, config)
}

// ReloadAdditionalPaths refreshes discovery with the latest effective
// settings.skills/settings.prompts arrays. The candidate config and snapshot
// are published together, so a failed reload retains the last healthy prompt,
// expansion tables, and path set.
func (s *Service) ReloadAdditionalPaths(ctx context.Context, skillPaths, promptPaths []string) error {
	if s == nil {
		return ErrUnavailable
	}
	s.mu.RLock()
	config := s.config
	s.mu.RUnlock()
	config.SkillPaths = append([]string(nil), skillPaths...)
	config.PromptPaths = append([]string(nil), promptPaths...)
	validated, err := validateConfig(config)
	if err != nil {
		return err
	}
	return s.reloadWithConfig(ctx, validated)
}

func (s *Service) reloadWithConfig(ctx context.Context, config Config) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := contextErr(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.generation++
	generation := s.generation
	s.mu.Unlock()
	driver, err := config.resolveDriver(ctx)
	if err != nil {
		return err
	}
	isRemote := isRemoteDriver(driver)
	envID := effectiveConfigEnvID(config, driver)
	pathStyle := effectiveConfigPathStyle(config, driver)
	runCfg := config
	runCfg.Env = driver
	if isRemote {
		runCfg.EnvironmentID = envID
		runCfg.PathStyle = pathStyle
		runCfg.CWD = env.CleanPath(pathStyle, runCfg.CWD)
	}
	decision, err := s.trust.decisionForEnv(ctx, envID, pathStyle, runCfg.CWD)
	if err != nil {
		return err
	}
	admission := decision
	effectiveDecision := decision
	// The original trust resolver treats a project with no trust-requiring
	// resources as trusted even when an old explicit decision is present. Keep
	// the stored decision for final publication validation; it becomes effective
	// again if a gated resource is later added.
	if !hasTrustRequiringProjectResources(ctx, driver, runCfg.CWD, runCfg.HomeDir) {
		effectiveDecision = trustDecision{Trusted: true, Known: true, Root: runCfg.CWD}
	}
	next, err := load(ctx, runCfg, driver, effectiveDecision)
	if err != nil {
		return err
	}
	if s.beforePublish != nil {
		s.beforePublish(generation)
	}
	// confirmDecision holds the trust-store serialization token from the final
	// durable re-read through publication. The service mutex then makes the
	// generation comparison and assignment one indivisible state transition.
	return s.trust.confirmDecisionForEnv(ctx, envID, pathStyle, runCfg.CWD, admission, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if generation != s.generation {
			return ErrStaleReload
		}
		s.config = config
		s.snapshot = &next
		s.resolvedEnvID = envID
		s.resolvedStyle = pathStyle
		s.resolvedRemote = isRemote
		return nil
	})
}

func load(ctx context.Context, c Config, driver env.FileSource, decision trustDecision) (Snapshot, error) {
	trusted := decision.Known && decision.Trusted
	out := Snapshot{Trusted: trusted}
	var err error
	if !c.NoContextFiles {
		out.Instructions, err = loadAllInstructionsForEnv(ctx, c, driver)
		if err != nil {
			return Snapshot{}, err
		}
	}
	out.BaseSystemPrompt, err = discoverSystemPromptForEnv(ctx, c, driver, trusted)
	if err != nil {
		return Snapshot{}, err
	}
	out.AppendSystem, err = discoverAppendSystemPromptsForEnv(ctx, c, driver, trusted)
	if err != nil {
		return Snapshot{}, err
	}
	if !c.NoPromptTemplates || len(c.PromptSources) > 0 || len(c.PromptPaths) > 0 {
		out.Templates, out.Diagnostics = discoverTemplatesForEnv(ctx, c, driver, trusted, out.Diagnostics)
	}
	if !c.NoSkills || len(c.SkillSources) > 0 || len(c.SkillPaths) > 0 {
		out.Skills, out.Diagnostics = discoverSkillsForEnv(ctx, c, driver, trusted, out.Diagnostics)
	}
	out.SystemPrompt, err = assemble(c, out)
	if err != nil {
		return Snapshot{}, err
	}
	return out, nil
}

// LoadAppendSystemPrompt reads the effective APPEND_SYSTEM.md for cwd and
// agentDir while enforcing the workspace trust store. It deliberately ignores
// SYSTEM.md and project AGENTS.md for external ACP agents that own their base
// prompt and load workspace instructions themselves.
func LoadAppendSystemPrompt(ctx context.Context, cwd, agentDir string) (string, error) {
	return LoadAppendSystemPromptForEnv(ctx, nil, env.LocalID, cwd, agentDir, nil)
}

// loadAllInstructions is a local-driver convenience wrapper retained for
// internal behavior tests.
func loadAllInstructions(ctx context.Context, cwd, agentDir string, max int64) ([]Instruction, error) {
	return loadAllInstructionsForEnv(ctx, Config{CWD: cwd, AgentDir: agentDir, MaxFileBytes: max}, newDefaultLocalDriver())
}

// loadInstructions is a local-driver convenience wrapper retained for internal
// behavior tests.
func loadInstructions(ctx context.Context, dir string, scope Scope, max int64, _ string) ([]Instruction, error) {
	return loadInstructionsInDirFromFileIO(ctx, newDefaultLocalDriver().FileIO(), env.LocalPathStyle(), "local", scope, dir, max)
}

// loadSkillPath is a local-driver convenience wrapper retained for internal
// behavior tests.
func loadSkillPath(ctx context.Context, path string, source Source, includeRootFiles bool, max int64) ([]Skill, []Diagnostic) {
	return loadSkillPathFromFileIO(ctx, newDefaultLocalDriver().FileIO(), env.LocalPathStyle(), "", path, source, includeRootFiles, true, max, 0)
}

func resourcePathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type resourceRoot struct {
	path     string
	source   Source
	explicit bool
}

func defaultResourceSource(path string, scope Scope) Source {
	return Source{Path: path, Source: "local", Scope: scope, Origin: OriginTopLevel, BaseDir: resourceBaseDir(path)}
}

func resourceBaseDir(path string) string {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return filepath.Clean(path)
	}
	return filepath.Dir(filepath.Clean(path))
}

func resolveConfiguredSource(source Source, c Config) Source {
	source.Path = resolveResourcePath(source.Path, c.CWD, c.HomeDir)
	if source.Source == "" {
		source.Source = "local"
	}
	if source.Scope == "" {
		source.Scope = scopeForPath(source.Path, c)
	}
	if source.Origin == "" {
		source.Origin = OriginTopLevel
	}
	if source.BaseDir == "" {
		source.BaseDir = resourceBaseDir(source.Path)
	} else {
		source.BaseDir = resolveResourcePath(source.BaseDir, c.CWD, c.HomeDir)
	}
	return source
}

type canonicalResourceRootSet struct {
	seen         map[string]struct{}
	canonicalize func(string) string
}

func newCanonicalResourceRootSet() *canonicalResourceRootSet {
	return &canonicalResourceRootSet{seen: map[string]struct{}{}, canonicalize: canonicalPath}
}

func (s *canonicalResourceRootSet) add(path string) bool {
	canonical := s.canonicalize(path)
	if _, exists := s.seen[canonical]; exists {
		return false
	}
	s.seen[canonical] = struct{}{}
	return true
}

func appendResourceRoot(roots []resourceRoot, seen *canonicalResourceRootSet, candidate resourceRoot) []resourceRoot {
	if !seen.add(candidate.path) {
		return roots
	}
	return append(roots, candidate)
}

func optionalStringFrontmatter(values map[string]any, name string) (string, error) {
	value, exists := values[name]
	if !exists {
		return "", nil
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("frontmatter field %q must be a string", name)
	}
	return text, nil
}

func warningDiagnostic(resource string, source Source, message string) Diagnostic {
	return Diagnostic{Kind: "warning", Resource: resource, Path: source.Path, Source: source, Message: message}
}

func collisionDiagnostic(resource, name string, winner, loser Source) Diagnostic {
	return Diagnostic{
		Kind: "collision", Resource: resource, Name: name,
		WinnerPath: winner.Path, LoserPath: loser.Path, Path: loser.Path,
		Source: loser, WinnerSource: winner, LoserSource: loser,
		Message: fmt.Sprintf("name %q collision", name),
	}
}

func parseTemplateContent(raw, name string, source Source) (Template, []Diagnostic) {
	front, body, err := parseFrontmatter(raw)
	if err != nil {
		return Template{}, []Diagnostic{warningDiagnostic("template", source, err.Error())}
	}
	if err := validateKnownFrontmatterTypes(front); err != nil {
		return Template{}, []Diagnostic{warningDiagnostic("template", source, err.Error())}
	}
	description, err := optionalStringFrontmatter(front, "description")
	if err != nil {
		return Template{}, []Diagnostic{warningDiagnostic("template", source, err.Error())}
	}
	if description == "" {
		for _, line := range strings.Split(body, "\n") {
			if strings.TrimFunc(line, isECMAScriptWhitespace) == "" {
				continue
			}
			description = truncateUTF16(line, 60)
			if utf16Length(line) > 60 {
				description += "..."
			}
			break
		}
	}
	argumentHint, err := optionalStringFrontmatter(front, "argument-hint")
	if err != nil {
		return Template{}, []Diagnostic{warningDiagnostic("template", source, err.Error())}
	}
	return Template{Source: source, Name: name, Description: description, ArgumentHint: argumentHint, Content: body}, nil
}

func parseSkillContent(raw, defaultName, baseDir, envID string, source Source) (Skill, []Diagnostic) {
	front, _, err := parseFrontmatter(raw)
	if err != nil {
		return Skill{}, []Diagnostic{warningDiagnostic("skill", source, err.Error())}
	}
	if err := validateKnownFrontmatterTypes(front); err != nil {
		return Skill{}, []Diagnostic{warningDiagnostic("skill", source, err.Error())}
	}
	description, err := optionalStringFrontmatter(front, "description")
	if err != nil {
		return Skill{}, []Diagnostic{warningDiagnostic("skill", source, err.Error())}
	}
	name, err := optionalStringFrontmatter(front, "name")
	if err != nil {
		return Skill{}, []Diagnostic{warningDiagnostic("skill", source, err.Error())}
	}
	if name == "" {
		name = defaultName
	}
	var diagnostics []Diagnostic
	if description == "" || strings.TrimFunc(description, isECMAScriptWhitespace) == "" {
		diagnostics = append(diagnostics, warningDiagnostic("skill", source, "description is required"))
		return Skill{}, diagnostics
	}
	if utf16Length(description) > 1024 {
		diagnostics = append(diagnostics, warningDiagnostic("skill", source, fmt.Sprintf("description exceeds 1024 characters (%d)", utf16Length(description))))
	}
	for _, message := range validateSkillName(name) {
		diagnostics = append(diagnostics, warningDiagnostic("skill", source, message))
	}
	disable := false
	if value, exists := front["disable-model-invocation"]; exists {
		var ok bool
		disable, ok = value.(bool)
		if !ok {
			return Skill{}, append(diagnostics, warningDiagnostic("skill", source, "frontmatter field \"disable-model-invocation\" must be a boolean"))
		}
	}
	return Skill{Source: source, Name: name, Description: description, BaseDir: baseDir, EnvironmentID: envID, DisableModelInvocation: disable}, diagnostics
}

func validateSkillName(name string) []string {
	var errors []string
	if utf16Length(name) > 64 {
		errors = append(errors, fmt.Sprintf("name exceeds 64 characters (%d)", utf16Length(name)))
	}
	valid := regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(name)
	if !valid {
		errors = append(errors, "name contains invalid characters (must be lowercase a-z, 0-9, hyphens only)")
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		errors = append(errors, "name must not start or end with a hyphen")
	}
	if strings.Contains(name, "--") {
		errors = append(errors, "name must not contain consecutive hyphens")
	}
	return errors
}

func resolveResourcePath(path, cwd, home string) string {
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
		path = filepath.Join(cwd, path)
	}
	return filepath.Clean(path)
}

func scopeForPath(path string, c Config) Scope {
	if pathWithin(path, filepath.Join(c.CWD, product.DirectoryName)) || pathWithin(path, filepath.Join(c.CWD, ".agents")) {
		return ScopeProject
	}
	if pathWithin(path, c.AgentDir) || pathWithin(path, userAgentSkillsDirectory(c.HomeDir)) {
		return ScopeUser
	}
	return ScopeTemporary
}

func pathWithin(path, root string) bool {
	if root == "" {
		return false
	}
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func canonicalPath(path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err == nil {
		return filepath.Clean(real)
	}
	absolute, err := filepath.Abs(path)
	if err == nil {
		return filepath.Clean(absolute)
	}
	return filepath.Clean(path)
}

func userAgentSkillsDirectory(home string) string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}

func utf16Length(value string) int { return len(utf16.Encode([]rune(value))) }

func truncateUTF16(value string, limit int) string {
	if limit < 1 {
		return ""
	}
	units := 0
	for offset, r := range value {
		width := 1
		if r > 0xffff {
			width = 2
		}
		if units+width > limit {
			return value[:offset]
		}
		units += width
	}
	return value
}

type resourceIgnoreRule struct {
	base, pattern               string
	negate, directory, basename bool
	match                       func(string) bool
}

type resourceIgnoreMatcher struct{ rules []resourceIgnoreRule }

func (m *resourceIgnoreMatcher) addRulesFromContent(prefix, root string, data []byte) {
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimFunc(raw, isECMAScriptWhitespace)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, `\#`) {
			continue
		}
		line := trimResourceIgnoreTrailingSpaces(raw)
		escapedNegation := strings.HasPrefix(line, `\!`)
		if strings.HasPrefix(line, `\#`) || escapedNegation {
			line = line[1:]
		}
		rule := resourceIgnoreRule{base: root, negate: !escapedNegation && strings.HasPrefix(line, "!")}
		if rule.negate {
			line = line[1:]
		}
		rule.directory = strings.HasSuffix(line, "/")
		line = strings.TrimSuffix(strings.TrimPrefix(line, "/"), "/")
		if line == "" {
			continue
		}
		rule.pattern = prefix + line
		rule.basename = prefix == "" && !strings.Contains(line, "/")
		rule.match = compileResourceGlob(rule.pattern)
		m.rules = append(m.rules, rule)
	}
}

func (m *resourceIgnoreMatcher) ignoredRelative(relative string, directory bool) bool {
	ignored := false
	for _, rule := range m.rules {
		if rule.directory && !directory {
			continue
		}
		candidate := relative
		if rule.basename {
			if idx := strings.LastIndexByte(relative, '/'); idx >= 0 {
				candidate = relative[idx+1:]
			} else {
				candidate = relative
			}
		}
		if rule.match(candidate) {
			ignored = !rule.negate
		}
	}
	return ignored
}

func compileResourceGlob(pattern string) func(string) bool {
	var expression strings.Builder
	expression.WriteByte('^')
	runes := []rune(pattern)
	for index := 0; index < len(runes); index++ {
		switch runes[index] {
		case '*':
			if index+1 < len(runes) && runes[index+1] == '*' {
				index++
				if index+1 < len(runes) && runes[index+1] == '/' {
					index++
					expression.WriteString("(?:.*/)?")
				} else {
					expression.WriteString(".*")
				}
			} else {
				expression.WriteString("[^/]*")
			}
		case '?':
			expression.WriteString("[^/]")
		case '[':
			end := index + 1
			for end < len(runes) && runes[end] != ']' {
				if runes[end] == '\\' && end+1 < len(runes) {
					end++
				}
				end++
			}
			if end == len(runes) || end == index+1 {
				return func(string) bool { return false }
			}
			class := string(runes[index+1 : end])
			if strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^") {
				class = "^" + class[1:]
			}
			expression.WriteByte('[')
			expression.WriteString(class)
			expression.WriteByte(']')
			index = end
		case '\\':
			if index+1 < len(runes) {
				index++
				expression.WriteString(regexp.QuoteMeta(string(runes[index])))
			}
		default:
			expression.WriteString(regexp.QuoteMeta(string(runes[index])))
		}
	}
	expression.WriteByte('$')
	compiled, err := regexp.Compile(expression.String())
	if err != nil {
		return func(string) bool { return false }
	}
	return compiled.MatchString
}

func trimResourceIgnoreTrailingSpaces(line string) string {
	for len(line) > 0 && line[len(line)-1] == ' ' {
		backslashes := 0
		for index := len(line) - 2; index >= 0 && line[index] == '\\'; index-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			break
		}
		line = line[:len(line)-1]
	}
	return line
}

func check(ctx context.Context) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	return nil
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for offset := range value {
		if count == limit {
			return value[:offset]
		}
		count++
	}
	return value
}
