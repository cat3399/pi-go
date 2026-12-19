package resource

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
)

func frontmatter(raw string) (map[string]string, string, error) {
	values, body, err := parseFrontmatter(raw)
	if err != nil {
		return nil, "", err
	}
	if err := validateKnownFrontmatterTypes(values); err != nil {
		return nil, "", err
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		if text, ok := value.(string); ok {
			out[key] = text
		}
	}
	return out, body, nil
}

func validateKnownFrontmatterTypes(values map[string]any) error {
	for _, name := range []string{"name", "description", "argument-hint"} {
		if value, exists := values[name]; exists {
			if _, ok := value.(string); !ok {
				return fmt.Errorf("frontmatter field %q must be a string", name)
			}
		}
	}
	if value, exists := values["disable-model-invocation"]; exists {
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("frontmatter field %q must be a boolean", "disable-model-invocation")
		}
	}
	return nil
}

// parseFrontmatter mirrors coding-agent's delimiter/body behavior while
// keeping metadata declarative. Scalar aliases are supported, but YAML merge
// keys are rejected rather than expanded into implicit fields.
func parseFrontmatter(raw string) (map[string]any, string, error) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	if !strings.HasPrefix(normalized, "---") {
		return map[string]any{}, normalized, nil
	}
	end := strings.Index(normalized[3:], "\n---")
	if end < 0 {
		return map[string]any{}, normalized, nil
	}
	end += 3
	yamlText := normalized[4:end]
	body := strings.TrimFunc(normalized[end+4:], isECMAScriptWhitespace)
	if yamlText == "" {
		return map[string]any{}, body, nil
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(yamlText), &document); err != nil {
		return nil, "", err
	}
	if len(document.Content) == 0 {
		return map[string]any{}, body, nil
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, "", fmt.Errorf("frontmatter root must be a mapping")
	}
	value, err := decodeFrontmatterMapping(root, map[*yaml.Node]bool{})
	if err != nil {
		return nil, "", err
	}
	return value, body, nil
}

func decodeFrontmatterMapping(node *yaml.Node, resolving map[*yaml.Node]bool) (map[string]any, error) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("frontmatter mapping is invalid")
	}
	values := make(map[string]any, len(node.Content)/2)
	for index := 0; index+1 < len(node.Content); index += 2 {
		key := node.Content[index]
		if key.Kind == yaml.ScalarNode && key.Tag == "!!merge" {
			return nil, fmt.Errorf("YAML merge keys are not supported in frontmatter")
		}
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" && key.Tag != "" {
			return nil, fmt.Errorf("frontmatter keys must be strings")
		}
		if _, exists := values[key.Value]; exists {
			return nil, fmt.Errorf("duplicate frontmatter field %q", key.Value)
		}
		value, err := decodeFrontmatterValue(node.Content[index+1], resolving)
		if err != nil {
			return nil, fmt.Errorf("frontmatter field %q: %w", key.Value, err)
		}
		values[key.Value] = value
	}
	return values, nil
}

func decodeFrontmatterValue(node *yaml.Node, resolving map[*yaml.Node]bool) (any, error) {
	if node == nil {
		return nil, nil
	}
	if resolving[node] {
		return nil, fmt.Errorf("cyclic YAML alias")
	}
	switch node.Kind {
	case yaml.AliasNode:
		if node.Alias == nil || node.Alias.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("only scalar YAML aliases are supported")
		}
		resolving[node] = true
		value, err := decodeFrontmatterValue(node.Alias, resolving)
		delete(resolving, node)
		return value, err
	case yaml.ScalarNode:
		var value any
		if err := node.Decode(&value); err != nil {
			return nil, err
		}
		return value, nil
	case yaml.SequenceNode:
		values := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := decodeFrontmatterValue(child, resolving)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		return values, nil
	case yaml.MappingNode:
		return decodeFrontmatterMapping(node, resolving)
	default:
		return nil, fmt.Errorf("unsupported YAML node")
	}
}

func assemble(c Config, snapshot Snapshot) (string, error) {
	options := buildSystemPromptOptions(c, snapshot)
	prompt := BuildSystemPrompt(options)
	if c.MaxPromptBytes > 0 && int64(len(prompt)) > c.MaxPromptBytes {
		return "", fmt.Errorf("%w: assembled system prompt", ErrTooLarge)
	}
	return prompt, nil
}

func buildSystemPromptOptions(c Config, snapshot Snapshot) BuildSystemPromptOptions {
	selected := c.SelectedTools
	if selected == nil {
		selected = []string{"read", "bash", "edit", "write"}
	}
	snippets := make(map[string]string, len(c.Tools))
	toolGuidelines := make(map[string][]string, len(c.Tools))
	for _, candidate := range c.Tools {
		snippets[candidate.Name] = candidate.Snippet
		toolGuidelines[candidate.Name] = candidate.PromptGuidelines
	}
	var guidelines []string
	for _, name := range selected {
		guidelines = append(guidelines, toolGuidelines[name]...)
	}
	var custom *string
	basePrompt := snapshot.BaseSystemPrompt
	if basePrompt == "" {
		basePrompt = snapshot.SystemPrompt
	}
	if basePrompt != "" {
		value := basePrompt
		custom = &value
	}
	envID := c.EnvironmentID
	if c.isRemoteEnv() {
		envID = c.effectiveEnvironmentID()
	}
	return BuildSystemPromptOptions{
		CustomPrompt: custom, SelectedTools: selected, ToolSnippets: snippets, PromptGuidelines: guidelines,
		AppendSystemPrompt: strings.Join(snapshot.AppendSystem, "\n\n"), CWD: c.CWD,
		ContextFiles: snapshot.Instructions, Skills: snapshot.Skills,
		ReadmePath: c.ReadmePath, DocsPath: c.DocsPath,
		EnvironmentID: envID, HasControlTool: c.HasControlTool,
	}
}

type BuildSystemPromptOptions struct {
	CustomPrompt       *string
	SelectedTools      []string
	ToolSnippets       map[string]string
	PromptGuidelines   []string
	AppendSystemPrompt string
	CWD                string
	ContextFiles       []Instruction
	Skills             []Skill
	ReadmePath         string
	DocsPath           string
	EnvironmentID      string
	HasControlTool     bool
}

// BuildSystemPrompt is a behavioral port of coding-agent's system prompt
// builder. Prompt templates deliberately are not injected into this prompt.
func BuildSystemPrompt(options BuildSystemPromptOptions) string {
	promptCWD := strings.ReplaceAll(options.CWD, "\\", "/")
	appendSection := ""
	if options.AppendSystemPrompt != "" {
		appendSection = "\n\n" + options.AppendSystemPrompt
	}
	tools := options.SelectedTools
	if tools == nil {
		tools = []string{"read", "bash", "edit", "write"}
	}
	hasRead := containsString(tools, "read")
	isNonLocal := options.EnvironmentID != "" && env.NormalizeID(options.EnvironmentID) != env.LocalID
	useControlTool := options.HasControlTool || isNonLocal || containsString(tools, "pi-go")
	if options.CustomPrompt != nil && *options.CustomPrompt != "" {
		prompt := *options.CustomPrompt + appendSection + formatContextFiles(options.ContextFiles)
		if hasRead || useControlTool {
			prompt += formatSkillsForPrompt(options.Skills, useControlTool, isNonLocal)
		}
		return prompt + "\nCurrent working directory: " + promptCWD
	}

	visibleTools := make([]string, 0, len(tools))
	for _, name := range tools {
		if snippet := options.ToolSnippets[name]; snippet != "" {
			visibleTools = append(visibleTools, "- "+name+": "+snippet)
		}
	}
	toolsList := "(none)"
	if len(visibleTools) > 0 {
		toolsList = strings.Join(visibleTools, "\n")
	}

	guidelines := make([]string, 0, len(options.PromptGuidelines)+5)
	seen := map[string]struct{}{}
	addGuideline := func(value string) {
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		guidelines = append(guidelines, value)
	}
	if containsString(tools, "bash") {
		if !containsString(tools, "grep") && !containsString(tools, "find") && !containsString(tools, "ls") {
			addGuideline("Use bash for file operations like ls, rg, find")
		}
		if !useControlTool {
			addGuideline(`In bash, "$PI_EXECUTABLE" runs the current pi-go binary. PI_SESSION_ID identifies this session; PI_SESSION_FILE is its JSONL path (unset for in-memory sessions); PI_SESSION_AGENT_DIR is the agent data directory. PI_PROVIDER, PI_MODEL and PI_REASONING_LEVEL give the selected provider, model and reasoning level.`)
			if options.DocsPath != "" {
				addGuideline("To view this or another conversation, see docs/context-management.md.")
			}
		}
	}
	if useControlTool {
		addGuideline(`Use the pi-go control tool for pi-go session, env, docs, skill, and artifact operations (e.g. ["session", ...], ["env", ...], ["docs", ...], ["skill", ...]).`)
		addGuideline(`Run the pi-go control tool with ["--help"] or ["<subcommand>", "--help"] to discover available commands and options.`)
	}
	for _, guideline := range options.PromptGuidelines {
		if normalized := strings.TrimFunc(guideline, isECMAScriptWhitespace); normalized != "" {
			addGuideline(normalized)
		}
	}
	addGuideline("Be concise in your responses")
	addGuideline("Show file paths clearly when working with files")
	for index := range guidelines {
		guidelines[index] = "- " + guidelines[index]
	}

	prompt := fmt.Sprintf(`You are an expert coding assistant operating inside %s, a coding agent harness. You help users by reading files, executing commands, editing code, and writing new files.

Available tools:
%s

In addition to the tools above, you may have access to other custom tools depending on the project.

Guidelines:
%s`, product.Name, toolsList, strings.Join(guidelines, "\n"))
	if !useControlTool && options.DocsPath != "" {
		prompt += formatLocalDocumentationSection(options.ReadmePath, options.DocsPath)
	}
	prompt += appendSection + formatContextFiles(options.ContextFiles)
	if hasRead || useControlTool {
		prompt += formatSkillsForPrompt(options.Skills, useControlTool, isNonLocal)
	}
	return prompt + "\nCurrent working directory: " + promptCWD
}

// BuildExternalSystemPromptOptions describes host awareness appended to an
// external ACP agent without assuming native pi-go tools or JSONL persistence.
type BuildExternalSystemPromptOptions struct {
	Backend            string
	Version            string
	Executable         string
	SessionID          string
	AgentDir           string
	ReadmePath         string
	DocsPath           string
	AppendSystemPrompt string
	HasLiveEndpoint    bool
}

// BuildExternalSystemPrompt constructs concise append-only instructions so an
// external ACP agent understands its pi-go host, local docs, and session CLI.
func BuildExternalSystemPrompt(options BuildExternalSystemPromptOptions) string {
	var out strings.Builder
	host := product.Name
	if version := strings.TrimSpace(options.Version); version != "" {
		host += " " + version
	}
	backend := strings.TrimSpace(options.Backend)
	if backend != "" {
		fmt.Fprintf(&out, "You are running as an external ACP agent (%s) hosted inside %s.\n", backend, host)
	} else {
		fmt.Fprintf(&out, "You are running as an external ACP agent hosted inside %s.\n", host)
	}
	out.WriteString("Keep using your own native tools and workflows; native pi-go tool names and JSONL persistence do not apply to this session.\n\n")
	out.WriteString("Host environment & CLI:\n")
	if options.Executable != "" {
		fmt.Fprintf(&out, "- PI_EXECUTABLE points to the running pi-go binary (%s).\n", options.Executable)
	} else {
		out.WriteString("- PI_EXECUTABLE points to the running pi-go binary.\n")
	}
	if options.SessionID != "" {
		fmt.Fprintf(&out, "- PI_SESSION_ID identifies this hosted session (%s); PI_BACKEND identifies the active ACP backend; PI_SESSION_AGENT_DIR is the pi-go agent data directory.\n", options.SessionID)
	}
	if options.DocsPath != "" {
		out.WriteString("- PI_DOCS_DIR points to the local pi-go docs directory.\n")
	}
	out.WriteString("- PI_SESSION_FILE is intentionally unset because this external agent owns its conversation transcript.\n")
	out.WriteString("- PI_MODEL and PI_REASONING_LEVEL are intentionally omitted from the subprocess environment because they may change mid-session.\n")
	if options.HasLiveEndpoint {
		out.WriteString("- Run `\"$PI_EXECUTABLE\" session info` (or with `--json`) in your shell to inspect the live host session state, including the currently selected model and thinking level.\n")
		out.WriteString("- Run `\"$PI_EXECUTABLE\" session history read|search|windows` to inspect the current session or pass `--id <session-id>` for another saved session.\n")
	} else {
		out.WriteString("- Pass `--id <session-id>` to `\"$PI_EXECUTABLE\" session history read|search|windows` to inspect another saved session.\n")
	}
	out.WriteString("- Run `\"$PI_EXECUTABLE\" session list` to discover saved native and external pi-go sessions.\n")
	out.WriteString("- Run `\"$PI_EXECUTABLE\" env --help` (e.g. `env list|info|exec|read|write|edit|ls|grep|find|cp`) to discover and operate on execution environments connected to pi-go.\n")
	out.WriteString("- Native `pi-go session context status|new|compact` window-handoff commands apply only to native pi-go sessions, not external ACP sessions.")
	if options.DocsPath != "" {
		out.WriteString(formatLocalDocumentationSection(options.ReadmePath, options.DocsPath))
	}
	if extra := strings.TrimSpace(options.AppendSystemPrompt); extra != "" {
		out.WriteString("\n\n")
		out.WriteString(extra)
	}
	return out.String()
}

func formatLocalDocumentationSection(readmePath, docsPath string) string {
	locations := fmt.Sprintf("- Main documentation: %s\n- Additional docs: %s\n- Resolve docs/... under Additional docs, not the current working directory", readmePath, docsPath)
	root := filepath.Dir(readmePath)
	if readmePath == filepath.Join(root, "README.md") && docsPath == filepath.Join(root, "docs") {
		locations = fmt.Sprintf("- Documentation root: %s\n- Resolve README.md and docs/... under this root, not the current working directory", root)
	}
	return fmt.Sprintf(`

Local documentation for the references above and for questions about pi-go itself:
%s
- When asked about: usage and sessions (docs/usage.md), configuration and environment variables (docs/configuration.md), providers and authentication (docs/providers.md), models (docs/models.md), tools, skills, and prompt templates (docs/tools.md), interfaces (docs/SURFACES.md, docs/gui.md, docs/mobile.md), building and releasing (docs/RELEASING.md)
- When working on pi-go topics, read the docs and follow .md cross-references before implementing
- Always read pi-go .md files completely and follow links to related docs`, locations)
}

func formatContextFiles(files []Instruction) string {
	if len(files) == 0 {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n\n<project_context>\n\nProject-specific instructions and guidelines:\n\n")
	for _, file := range files {
		out.WriteString(`<project_instructions path="`)
		out.WriteString(file.Path)
		out.WriteString("\">\n")
		out.WriteString(file.Content)
		out.WriteString("\n</project_instructions>\n\n")
	}
	out.WriteString("</project_context>\n")
	return out.String()
}

func isRemoteSkill(skill Skill) bool {
	id := strings.TrimSpace(skill.EnvironmentID)
	return id != "" && id != "core" && env.NormalizeID(id) != env.LocalID
}

func formatSkillsForPrompt(skills []Skill, useControlTool, isNonLocal bool) string {
	visible := make([]Skill, 0, len(skills))
	for _, skill := range skills {
		if !skill.DisableModelInvocation {
			visible = append(visible, skill)
		}
	}
	if len(visible) == 0 {
		return ""
	}
	if !useControlTool {
		lines := []string{
			"\n\nThe following skills provide specialized instructions for specific tasks.",
			"Use the read tool to load a skill's file when the task matches its description.",
			"When a skill file references a relative path, resolve it against the skill directory (parent of SKILL.md / dirname of the path) and use that absolute path in tool commands.",
			"", "<available_skills>",
		}
		for _, skill := range visible {
			lines = append(lines, "  <skill>", "    <name>"+escape(skill.Name)+"</name>", "    <description>"+escape(skill.Description)+"</description>", "    <location>"+escape(skill.Path)+"</location>", "  </skill>")
		}
		return strings.Join(append(lines, "</available_skills>"), "\n")
	}
	lines := []string{
		"\n\nThe following skills provide specialized instructions for specific tasks.",
		`Use the pi-go control tool (["skill", ...]) to load Core skills, or the read tool for workspace skills in the active environment.`,
		"When a workspace skill file references a relative path, resolve it against the skill directory (parent of SKILL.md / dirname of the path) and use that absolute path in tool commands.",
		"", "<available_skills>",
	}
	for _, skill := range visible {
		lines = append(lines, "  <skill>", "    <name>"+escape(skill.Name)+"</name>", "    <description>"+escape(skill.Description)+"</description>")
		if isRemoteSkill(skill) || (!isNonLocal && skill.Scope == ScopeProject) {
			lines = append(lines, "    <location>"+escape(skill.Path)+"</location>")
		}
		lines = append(lines, "  </skill>")
	}
	return strings.Join(append(lines, "</available_skills>"), "\n")
}

// ExpandSkillCommand ports AgentSession._expandSkillCommand. Skill files are
// read at invocation time so an edited SKILL.md takes effect without a resource
// reload, exactly as in pi. Unknown or unreadable skills pass through unchanged.
func ExpandSkillCommand(text string, skills []Skill) string {
	return ExpandSkillCommandWithEnv(context.Background(), text, skills, nil)
}

// ExpandSkillCommandWithEnv expands explicit /skill:<name> commands, reading
// remote project skills through driver.FileIO() while Core global skills
// continue to be read from Core disk.
func ExpandSkillCommandWithEnv(ctx context.Context, text string, skills []Skill, driver env.Driver) string {
	if !strings.HasPrefix(text, "/skill:") {
		return text
	}
	spaceIndex := strings.IndexByte(text, ' ')
	name := ""
	arguments := ""
	if spaceIndex < 0 {
		name = text[7:]
	} else {
		name = text[7:spaceIndex]
		arguments = strings.TrimFunc(text[spaceIndex+1:], isECMAScriptWhitespace)
	}
	var selected *Skill
	for index := range skills {
		if skills[index].Name == name {
			selected = &skills[index]
			break
		}
	}
	if selected == nil {
		return text
	}
	var (
		data []byte
		err  error
	)
	if isRemoteSkill(*selected) {
		if driver == nil || driver.Kind() == env.DriverLocal || driver.FileIO() == nil {
			return text
		}
		if ctx == nil {
			ctx = context.Background()
		}
		rc, info, openErr := driver.FileIO().OpenRead(ctx, selected.Path)
		if openErr != nil {
			return text
		}
		if info.IsDir || (!info.IsRegular && info.Mode != 0) {
			_ = rc.Close()
			return text
		}
		data, err = io.ReadAll(rc)
		closeErr := rc.Close()
		if err == nil {
			err = closeErr
		}
	} else {
		data, err = os.ReadFile(selected.Path)
	}
	if err != nil {
		return text
	}
	_, body, err := parseFrontmatter(strings.ToValidUTF8(string(data), "�"))
	if err != nil {
		return text
	}
	body = strings.TrimFunc(body, isECMAScriptWhitespace)
	skillBlock := fmt.Sprintf(
		"<skill name=\"%s\" location=\"%s\">\nReferences are relative to %s.\n\n%s\n</skill>",
		selected.Name, selected.Path, selected.BaseDir, body,
	)
	if arguments == "" {
		return skillBlock
	}
	return skillBlock + "\n\n" + arguments
}

// ExpandPromptInput preserves pi's expansion order: explicit skill commands
// are expanded first, then ordinary prompt templates are considered.
func ExpandPromptInput(text string, snapshot Snapshot) string {
	return ExpandTemplate(ExpandSkillCommand(text, snapshot.Skills), snapshot.Templates)
}

// ExpandPromptInputWithEnv is the environment-aware counterpart to
// ExpandPromptInput.
func ExpandPromptInputWithEnv(ctx context.Context, text string, snapshot Snapshot, driver env.Driver) string {
	return ExpandTemplate(ExpandSkillCommandWithEnv(ctx, text, snapshot.Skills, driver), snapshot.Templates)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
func escape(value string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&apos;").Replace(value)
}

func parseArgs(value string) []string {
	var out []string
	var current strings.Builder
	var quote rune
	for _, r := range value {
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		if isECMAScriptWhitespace(r) {
			if current.Len() > 0 {
				out = append(out, current.String())
				current.Reset()
			}
			continue
		}
		current.WriteRune(r)
	}
	if current.Len() > 0 {
		out = append(out, current.String())
	}
	return out
}

// isECMAScriptWhitespace implements the fixed ECMAScript WhiteSpace and
// LineTerminator sets used by upstream JavaScript regexp \s. In particular it
// includes BOM/FEFF and excludes Unicode NEL/U+0085.
func isECMAScriptWhitespace(r rune) bool {
	switch r {
	case '\u0009', '\u000a', '\u000b', '\u000c', '\u000d', '\u0020',
		'\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f',
		'\u3000', '\ufeff':
		return true
	default:
		return r >= '\u2000' && r <= '\u200a'
	}
}

var placeholder = regexp.MustCompile(`\$\{(\d+|ARGUMENTS|@):-([^}]*)\}|\$\{@:(\d+)(?::(\d+))?\}|\$(ARGUMENTS|@|\d+)`)

func substitute(content string, args []string) string {
	all := strings.Join(args, " ")
	return placeholder.ReplaceAllStringFunc(content, func(match string) string {
		parts := placeholder.FindStringSubmatch(match)
		if parts[1] != "" {
			if parts[1] == "@" || parts[1] == "ARGUMENTS" {
				if all != "" {
					return all
				}
			} else {
				n, err := strconv.Atoi(parts[1])
				if err != nil {
					return parts[2]
				}
				if n > 0 && n <= len(args) && args[n-1] != "" {
					return args[n-1]
				}
			}
			return parts[2]
		}
		if parts[3] != "" {
			start, err := strconv.Atoi(parts[3])
			if err != nil {
				return ""
			}
			if start < 1 {
				start = 1
			}
			start--
			if start >= len(args) {
				return ""
			}
			if parts[4] != "" {
				length, err := strconv.Atoi(parts[4])
				if err != nil {
					return ""
				}
				end := start + length
				if end < start { // overflow is never a valid slice.
					return ""
				}
				if end > len(args) {
					end = len(args)
				}
				return strings.Join(args[start:end], " ")
			}
			return strings.Join(args[start:], " ")
		}
		if parts[5] == "@" || parts[5] == "ARGUMENTS" {
			return all
		}
		n, err := strconv.Atoi(parts[5])
		if err != nil {
			return ""
		}
		if n > 0 && n <= len(args) {
			return args[n-1]
		}
		return ""
	})
}
