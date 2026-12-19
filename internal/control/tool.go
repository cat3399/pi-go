package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/resource"
	"github.com/cat3399/pi-go/internal/tool"
)

// ToolName is the provider-visible built-in name of the in-process pi-go control tool.
const ToolName = "pi-go"

const controlToolDescription = `In-process pi-go control tool for environments, sessions, Core docs, and overflow artifacts.
Examples: ["--help"], ["env", "list"], ["env", "use", "<id>", "<cwd>"], ["session", "context", "new", "--handoff-stdin"], ["artifact", "read", "<ref>"].
Run ["<subcommand>", "--help"] to inspect available options before invoking unfamiliar commands.`

const controlToolSnippet = "Control pi-go environments, session context/history, Core docs, and overflow artifacts"

const controlToolSchema = `{"type":"object","properties":{"args":{"type":"array","items":{"type":"string"},"description":"Control subcommand arguments (e.g. [\"--help\"], [\"env\", \"list\"], [\"session\", \"context\", \"status\"])"},"stdin":{"type":"string","description":"Optional stdin content for commands such as session context new --handoff-stdin or env write"}},"required":["args"],"additionalProperties":false}`

type controlToolInput struct {
	Args  []string `json:"args"`
	Stdin string   `json:"stdin,omitempty"`
}

// NewTool constructs the built-in in-process "pi-go" control tool executor,
// provider schema definition, and resource prompt metadata.
func NewTool(deps Deps) (agent.ToolExecutor, provider.ToolDefinition, resource.Tool) {
	definition, err := provider.NewToolDefinition(ToolName, controlToolDescription, false, []byte(controlToolSchema))
	if err != nil {
		panic(err)
	}
	resTool := resource.Tool{
		Name:    ToolName,
		Snippet: controlToolSnippet,
	}
	return &controlToolExecutor{deps: deps}, definition, resTool
}

type controlToolExecutor struct {
	deps Deps
}

func (e *controlToolExecutor) Name() string { return ToolName }

func (e *controlToolExecutor) Supports(name string) bool {
	return name == ToolName
}

func (e *controlToolExecutor) Execute(
	ctx context.Context,
	_ string,
	arguments []byte,
	report func(agent.ToolUpdate),
) (agent.ToolOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return agent.ToolOutput{Text: "Control command cancelled"}, err
	}
	input, err := decodeControlToolInput(arguments)
	if err != nil {
		return agent.ToolOutput{Text: err.Error()}, err
	}
	var reportFn func(string)
	if report != nil {
		reportFn = func(chunk string) {
			if chunk == "" {
				return
			}
			report(agent.ToolUpdate{Text: chunk})
		}
	}
	output, execErr := executeControl(ctx, e.deps, input.Args, input.Stdin, reportFn, true)
	output = e.truncateControlOutput(output)
	if execErr != nil {
		text := execErr.Error()
		if output != "" {
			text = output + "\n\n" + text
		}
		return agent.ToolOutput{Text: text}, execErr
	}
	return agent.ToolOutput{Text: output}, nil
}

func (e *controlToolExecutor) truncateControlOutput(output string) string {
	maxLines := tool.DefaultMaxOutputLines
	maxBytes := tool.DefaultMaxOutputBytes
	lines := strings.Split(output, "\n")
	if len(lines) <= maxLines && len(output) <= maxBytes {
		return output
	}
	var artifactDir string
	if e.deps.Assets != nil {
		artifactDir = e.deps.Assets.ArtifactDir()
	}
	fullPath, err := tool.WriteCoreArtifact(artifactDir, "pi-control-", []byte(output))
	if err != nil {
		// Fall back to bounded truncation without spill path if artifact store fails.
		if len(output) > maxBytes {
			return truncateUTF8TailBytes(output, maxBytes) + "\n\n[Output truncated]"
		}
		return strings.Join(lines[len(lines)-maxLines:], "\n") + "\n\n[Output truncated]"
	}
	// Keep tail lines fitting within maxLines and maxBytes.
	start := len(lines)
	keptBytes := 0
	for start > 0 && (len(lines)-start) < maxLines {
		next := lines[start-1]
		add := len(next)
		if start < len(lines) {
			add++ // newline
		}
		if keptBytes+add > maxBytes {
			break
		}
		keptBytes += add
		start--
	}
	var shown string
	if start < len(lines) {
		shown = strings.Join(lines[start:], "\n")
	} else {
		shown = truncateUTF8TailBytes(output, maxBytes)
	}
	ref := filepath.Base(fullPath)
	return fmt.Sprintf(
		"%s\n\n[Showing lines %d-%d of %d (%d bytes total). %s]",
		shown, start+1, len(lines), len(lines), len(output), formatCoreArtifactHint(ref),
	)
}

func formatCoreArtifactHint(ref string) string {
	return fmt.Sprintf(
		`Full output archived on Core as %s (read via pi-go tool args ["artifact", "read", %q, "--offset", "1", "--limit", "100"]).`,
		ref,
		ref,
	)
}

func (e *controlToolExecutor) ExecuteNamed(
	ctx context.Context,
	id, name string,
	arguments []byte,
	report func(agent.ToolUpdate),
) (agent.ToolOutput, error) {
	if name != ToolName {
		err := fmt.Errorf("%w: %s", agent.ErrToolNotFound, name)
		return agent.ToolOutput{Text: fmt.Sprintf("Tool %s not found", name)}, err
	}
	return e.Execute(ctx, id, arguments, report)
}

func decodeControlToolInput(raw []byte) (controlToolInput, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return controlToolInput{}, fmt.Errorf("invalid pi-go tool arguments: %w", err)
	}
	if fields == nil {
		return controlToolInput{}, errors.New("invalid pi-go tool arguments: expected JSON object")
	}
	for key := range fields {
		if key != "args" && key != "stdin" {
			return controlToolInput{}, fmt.Errorf("invalid pi-go tool arguments: unexpected property %q", key)
		}
	}
	rawArgs, ok := fields["args"]
	if !ok {
		return controlToolInput{}, errors.New("invalid pi-go tool arguments: args is required")
	}
	var args []string
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return controlToolInput{}, fmt.Errorf("invalid pi-go tool arguments: args must be an array of strings: %w", err)
	}
	if args == nil {
		return controlToolInput{}, errors.New("invalid pi-go tool arguments: args must be an array of strings")
	}
	for i, arg := range args {
		if !utf8.ValidString(arg) || strings.IndexByte(arg, 0) >= 0 {
			return controlToolInput{}, fmt.Errorf("invalid pi-go tool arguments: args[%d] is invalid", i)
		}
	}
	var stdin string
	if rawStdin, ok := fields["stdin"]; ok {
		if err := json.Unmarshal(rawStdin, &stdin); err != nil {
			return controlToolInput{}, fmt.Errorf("invalid pi-go tool arguments: stdin must be a string: %w", err)
		}
		if !utf8.ValidString(stdin) {
			return controlToolInput{}, errors.New("invalid pi-go tool arguments: stdin must be valid UTF-8")
		}
	}
	return controlToolInput{Args: args, Stdin: stdin}, nil
}
