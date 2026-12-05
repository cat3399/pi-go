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
