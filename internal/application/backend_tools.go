package application

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/cat3399/pi-go/internal/tool"
)

// ACP kinds are hints. Fine-grained operations and input/result fields vary
// by tool. Translate them here, leaving consumers a single activity format.
func (t *backendTool) activity(changes []tool.FileChange) tool.Activity {
	var input struct {
		Path, FilePath, DirectoryPath, SearchPath, AbsolutePath, TargetFile, Source, Destination, Workdir string
		Query, Pattern, SearchTerm, Command, CommandLine, URL                                             string
		StartLine, EndLine, Offset, Limit                                                                 int
	}
	_ = json.Unmarshal(t.input, &input)
	var locations []struct {
		Path string
		Line int
	}
	_ = json.Unmarshal(t.locations, &locations)
	var output struct {
		ExitCode *int `json:"exit_code"`
		Metadata struct {
			Exit, Matches *int
			Truncated     bool
			Files         []struct{ File, Patch string }
		}
	}
	_ = json.Unmarshal(t.output, &output)
	a := tool.Activity{
		Operation: t.kind, Title: t.title, Input: t.input,
		Path:      cmp.Or(input.Path, input.FilePath, input.DirectoryPath, input.SearchPath, input.AbsolutePath, input.TargetFile, input.Source, input.Workdir),
		StartLine: cmp.Or(input.StartLine, input.Offset), EndLine: input.EndLine, Destination: input.Destination,
		Command: cmp.Or(input.Command, input.CommandLine),
		Query:   cmp.Or(input.Pattern, input.Query, input.SearchTerm), URL: input.URL,
		Matches: output.Metadata.Matches, Truncated: output.Metadata.Truncated, ExitCode: cmp.Or(output.ExitCode, output.Metadata.Exit),
		Changes: changes,
	}
	if len(locations) > 0 {
		a.Path = cmp.Or(a.Path, locations[0].Path)
		a.StartLine = cmp.Or(a.StartLine, locations[0].Line)
	}
	if input.Limit > 0 && a.EndLine == 0 {
		a.StartLine = max(a.StartLine, 1)
		a.EndLine = a.StartLine + input.Limit - 1
	}
	if len(a.Changes) == 0 {
		for _, file := range output.Metadata.Files {
			if file.Patch != "" {
				a.Changes = append(a.Changes, tool.FileChange{Path: file.File, Patch: file.Patch})
			}
		}
	}
	// Prefer a concrete submitted command even if it happens to perform a search.
	switch strings.ToLower(t.name) {
	case "ls", "list_dir", "list_directory":
		a.Operation = "list"
	case "write", "write_file", "write_to_file":
		a.Operation = "write"
	case "edit", "edit_file", "apply_patch", "replace_file_content", "multi_replace_file_content":
		a.Operation = "edit"
	case "grep", "grep_search", "search_files":
		a.Operation = "search"
	case "find", "glob", "find_by_name":
		a.Operation = "find"
	case "websearch", "web_search", "search_web":
		a.Operation = "web-search"
	case "webfetch", "web_fetch", "read_url_content":
		a.Operation = "fetch"
	case "bash", "shell", "run_command":
		a.Operation = "execute"
	case "read", "read_file", "view_file":
		a.Operation = "read"
	}
	if len(a.Changes) > 0 {
		a.Path = cmp.Or(a.Path, a.Changes[0].Path)
		if a.Operation == "" || a.Operation == "other" {
			a.Operation = "edit"
		}
	}
	if a.Operation == "execute" {
		a.Command = cmp.Or(a.Command, a.Title)
	}
	return a
}
