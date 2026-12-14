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

func TestSteerModeAndCapabilities(t *testing.T) {
	oc := Adapter{ID: "opencode"}
	ag := Adapter{ID: "antigravity"}

	var ocSteer Hello
	if err := json.Unmarshal([]byte(`{
		"protocolVersion": 1,
		"agentInfo": {"name": "OpenCode", "version": "2.4.2"},
		"agentCapabilities": {"loadSession": true},
		"_meta": {"steering": {"supported": true}}
	}`), &ocSteer); err != nil {
		t.Fatal(err)
	}
	if mode := oc.SteerMode(ocSteer); mode != SteerMethod {
		t.Fatalf("opencode steer mode = %q, want %q", mode, SteerMethod)
	}
	if !oc.Capabilities(ocSteer).Steer {
		t.Fatal("expected opencode Steer capability true")
	}

	var capMetaSteer Hello
	if err := json.Unmarshal([]byte(`{
		"protocolVersion": 1,
		"agentCapabilities": {"loadSession": true, "_meta": {"steering": {"supported": true}}}
	}`), &capMetaSteer); err != nil {
		t.Fatal(err)
	}
	if mode := oc.SteerMode(capMetaSteer); mode != SteerMethod {
		t.Fatalf("agentCapabilities._meta steer mode = %q, want %q", mode, SteerMethod)
	}

	var ocNoSteer Hello
	if err := json.Unmarshal([]byte(`{
		"protocolVersion": 1,
		"agentInfo": {"name": "OpenCode", "version": "2.0.0"},
		"agentCapabilities": {"loadSession": true}
	}`), &ocNoSteer); err != nil {
		t.Fatal(err)
	}
	if mode := oc.SteerMode(ocNoSteer); mode != SteerNone || oc.Capabilities(ocNoSteer).Steer {
		t.Fatalf("expected no steer without _meta, got mode=%q caps=%+v", mode, oc.Capabilities(ocNoSteer))
	}

	for _, tc := range []struct {
		version string
		want    SteerMode
	}{
		{"1.5.29", SteerPrompt},
		{"1.5.0", SteerPrompt},
		{"v1.6.0-beta.1", SteerPrompt},
		{"2.0.0", SteerPrompt},
		{"1.4.9", SteerNone},
		{"0.9.0", SteerNone},
		{"", SteerNone},
		{"dev", SteerNone},
	} {
		var h Hello
		h.ProtocolVersion = 1
		h.AgentInfo.Version = tc.version
		if got := ag.SteerMode(h); got != tc.want {
			t.Fatalf("antigravity version %q: SteerMode = %q, want %q", tc.version, got, tc.want)
		}
		if got := ag.Capabilities(h).Steer; got != (tc.want != SteerNone) {
			t.Fatalf("antigravity version %q: Capabilities.Steer = %v, want %v", tc.version, got, tc.want != SteerNone)
		}
	}

	// Protocol _session/steering takes precedence over prompt-based steer if advertised.
	var agMetaSteer Hello
	if err := json.Unmarshal([]byte(`{
		"protocolVersion": 1,
		"agentInfo": {"name": "antigravity", "version": "1.5.29"},
		"_meta": {"steering": {"supported": true}}
	}`), &agMetaSteer); err != nil {
		t.Fatal(err)
	}
	if got := ag.SteerMode(agMetaSteer); got != SteerMethod {
		t.Fatalf("antigravity with _meta.steering: got %q, want %q", got, SteerMethod)
	}
}

func TestOpenCodeCompactionMetaDecoding(t *testing.T) {
	var u Update
	if err := json.Unmarshal([]byte(`{
		"sessionUpdate": "session_info_update",
		"_meta": {
			"opencode/compaction": {
				"status": "completed",
				"messageId": "msg_123",
				"reason": "manual",
				"tokensBefore": 128000
			}
		}
	}`), &u); err != nil {
		t.Fatal(err)
	}
	meta, ok := u.OpenCodeCompaction()
	if !ok || meta.Status != "completed" || meta.MessageID != "msg_123" || meta.Reason != "manual" || meta.TokensBefore != 128000 {
		t.Fatalf("unexpected OpenCodeCompaction: %+v ok=%v", meta, ok)
	}

	var plain Update
	if err := json.Unmarshal([]byte(`{"sessionUpdate": "session_info_update", "title": "Hello"}`), &plain); err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.OpenCodeCompaction(); ok {
		t.Fatal("expected false without opencode/compaction meta")
	}

	var stdCompaction Update
	if err := json.Unmarshal([]byte(`{
		"sessionUpdate": "compaction_update",
		"compactionId": "msg_cmp_1",
		"status": "completed",
		"summary": [{"type": "text", "text": "## Objective\nDone."}]
	}`), &stdCompaction); err != nil {
		t.Fatal(err)
	}
	if got := DecodeTextContent(stdCompaction.Summary); got != "## Objective\nDone." {
		t.Fatalf("DecodeTextContent array = %q", got)
	}
	if got := DecodeTextContent(json.RawMessage(`"plain text"`)); got != "plain text" {
		t.Fatalf("DecodeTextContent string = %q", got)
	}
	if got := DecodeTextContent(json.RawMessage(`{"type":"text","text":"single block"}`)); got != "single block" {
		t.Fatalf("DecodeTextContent single = %q", got)
	}
}
