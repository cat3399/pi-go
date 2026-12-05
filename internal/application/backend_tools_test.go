package application

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cat3399/pi-go/internal/tool"
)

func TestToolActivityFromAgentSamples(t *testing.T) {
	for _, tc := range []struct {
		name, kind, input, output, operation, path, command, query string
	}{
		{"grep", "search", `{"pattern":"MARKER"}`, `{"metadata":{"matches":1,"truncated":false}}`, "search", "", "", "MARKER"},
		{"shell", "execute", `{"command":"wc -l fruit.txt","workdir":"/tmp/demo"}`, `{"metadata":{"exit":0}}`, "execute", "/tmp/demo", "wc -l fruit.txt", ""},
		{"run_command", "execute", `{"CommandLine":"grep -rn MARKER ."}`, `{"exit_code":0}`, "execute", "", "grep -rn MARKER .", ""},
		{"read_file", "read", `{"Path":"fruit.txt","StartLine":1,"EndLine":3}`, "", "read", "fruit.txt", "", ""},
		{"custom", "search", `{"Query":"MARKER","SearchPath":"src"}`, "", "search", "src", "", "MARKER"},
		{"search_web", "other", `{"query":"MCP"}`, "", "web-search", "", "", "MCP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := backendTool{name: tc.name, kind: tc.kind, input: json.RawMessage(tc.input), output: json.RawMessage(tc.output)}
			v := b.activity(nil)
			if v.Operation != tc.operation || v.Path != tc.path || v.Command != tc.command || v.Query != tc.query {
				t.Fatal(v)
			}
			if tc.kind == "execute" && (v.ExitCode == nil || *v.ExitCode != 0) {
				t.Fatal("zero exit code lost")
			}
			if tc.name == "grep" && (v.Matches == nil || *v.Matches != 1) {
				t.Fatal("match count lost")
			}
		})
	}
}

func TestToolActivityKeepsMultiFilePatchesAndOriginalResult(t *testing.T) {
	b := backendTool{kind: "edit", name: "apply_patch", content: json.RawMessage(`[
 {"type":"diff","path":"a","oldText":"before\n","newText":"after\n"},
 {"type":"diff","path":"b","newText":"created"}
 ]`), output: json.RawMessage(`{"metadata":{"files":[{"file":"b","patch":"redundant"}]}}`)}
	_, raw, err := b.result()
	if err != nil {
		t.Fatal(err)
	}
	var details struct {
		Activity tool.Activity
		Output   json.RawMessage
	}
	if err = json.Unmarshal(raw, &details); err != nil {
		t.Fatal(err)
	}
	files := details.Activity.Changes
	if len(files) != 2 || !strings.Contains(files[0].Patch, "-before\n+after") || !strings.Contains(files[1].Patch, "+created") || string(details.Output) != string(b.output) {
		t.Fatalf("details = %s", raw)
	}
	b.content = nil
	if v := b.activity(nil); len(v.Changes) != 1 || v.Changes[0].Patch != "redundant" {
		t.Fatal(v)
	}
}
