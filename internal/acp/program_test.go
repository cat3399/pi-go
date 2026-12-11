package acp

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCatalogAndSessionOptions(t *testing.T) {
	ag := Adapter{ID: "antigravity"}
	list := ag.parseModels("gemini-model-high\tGemini (High)\ngemini-model-low\tGemini (Low)\nrouter\tRouter\n")
	if len(list) != 2 || list[0].ID != "gemini-model" || list[0].Name != "Gemini" || !reflect.DeepEqual(list[0].Levels, []string{"high", "low"}) {
		t.Fatal(list)
	}
	oc := Adapter{ID: "opencode"}
	list = oc.parseModels("warning: no models\nopencode/my-model\nopencode/my-model\nother/team/model\n")
	if len(list) != 2 || list[0].ID != "opencode/my-model" || list[1].ID != "other/team/model" {
		t.Fatal(list)
	}
	var cfg Config
	err := json.Unmarshal([]byte(`{"configOptions":[{"id":"selector","category":"model","currentValue":"foo/bar","options":[{"group":"group","options":[{"value":"foo/bar","name":"Model"}]}]}]}`), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Option("model")
	if m.ID != "selector" || m.Current() != "foo/bar" || len(m.Choices()) != 1 || m.Choices()[0].Name != "Model" {
		t.Fatal(m)
	}
}

func TestCapabilitiesSystemPromptAndEnv(t *testing.T) {
	var agHello Hello
	if err := json.Unmarshal([]byte(`{
		"protocolVersion": 1,
		"agentCapabilities": {
			"loadSession": true,
			"promptCapabilities": {"image": true, "embeddedContext": true},
			"sessionCapabilities": {"close": {}, "fork": {}, "list": {}, "resume": {}},
			"_meta": {"antigravity": {"systemPrompt": {"append": true}}}
		}
	}`), &agHello); err != nil {
		t.Fatal(err)
	}
	ag := Adapter{ID: "antigravity"}
	caps := ag.Capabilities(agHello)
	if !caps.LoadSession || !caps.Image || !caps.EmbeddedContext || !caps.Close || !caps.Fork || !caps.List || !caps.Resume || !caps.SystemPrompt || caps.Delete {
		t.Fatalf("unexpected antigravity caps: %+v", caps)
	}
	params := map[string]any{"cwd": "/tmp", "mcpServers": []any{}}
	if !ag.ApplySystemPrompt(agHello, params, "host context") {
		t.Fatal("expected antigravity systemPrompt append to apply")
	}
	meta := params["_meta"].(map[string]any)["antigravity"].(map[string]any)["systemPrompt"].(map[string]any)
	if got, ok := meta["append"].(string); !ok || got != "host context" {
		t.Fatalf("expected plain string append, got %#v", meta["append"])
	}

	var stdHello Hello
	if err := json.Unmarshal([]byte(`{
		"protocolVersion": 1,
		"agentCapabilities": {
			"loadSession": true,
			"sessionCapabilities": {"delete": {}, "systemPrompt": {"append": true}}
		}
	}`), &stdHello); err != nil {
		t.Fatal(err)
	}
	stdParams := map[string]any{}
	if !ag.ApplySystemPrompt(stdHello, stdParams, "standard context") {
		t.Fatal("expected standard systemPrompt append to apply")
	}
	sp := stdParams["systemPrompt"].(map[string]any)
	if sp["mode"] != "append" {
		t.Fatalf("unexpected systemPrompt mode: %#v", sp)
	}

	merged, err := MergeOpenCodeInstructions([]string{`OPENCODE_CONFIG_CONTENT={"theme":"dark","instructions":["/a.md"]}`}, "/b.md")
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(merged[len(openCodeConfigEnv)+1:]), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["theme"] != "dark" || !reflect.DeepEqual(decoded["instructions"], []any{"/a.md", "/b.md"}) {
		t.Fatalf("unexpected merged opencode config: %#v", decoded)
	}
	if _, err := MergeOpenCodeInstructions([]string{`OPENCODE_CONFIG_CONTENT={bad`}, "/b.md"); err == nil {
		t.Fatal("expected malformed OPENCODE_CONFIG_CONTENT to error")
	}

	env := mergeEnv([]string{"KEEP=1", "PI_MODEL=stale", "PI_SESSION_ID=old"}, []string{"PI_SESSION_ID=new"}, []string{"PI_MODEL"})
	if !reflect.DeepEqual(env, []string{"KEEP=1", "PI_SESSION_ID=new"}) {
		t.Fatalf("unexpected merged env: %v", env)
	}
}
