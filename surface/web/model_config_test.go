package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/surfacewire"
)

func modelConfigurationServer(t *testing.T) *Server {
	t.Helper()
	cwd := t.TempDir()
	service := testService(t, app.ProductionConfig{
		WorkingDir: cwd, AgentDir: filepath.Join(t.TempDir(), "agent"), Environment: []string{},
	}, nil)
	server, err := New(Options{Version: "test", Application: service})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

type modelSyncAPI struct {
	application.API
	calls int
}

func (api *modelSyncAPI) SyncBuiltinModels(context.Context) (application.ModelSyncResult, error) {
	api.calls++
	return application.ModelSyncResult{Published: true, Summary: "preview", FullOutputPath: "/core/tmp/full.log"}, nil
}

func TestModelSyncHTTPContract(t *testing.T) {
	api := &modelSyncAPI{}
	server, err := New(Options{Application: api})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/models/update"
	response := serveModelRequest(t, server, http.MethodPost, path, []byte(`{}`))
	var result map[string]any
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || result["published"] != true || result["summary"] != "preview" || result["fullOutputPath"] != "/core/tmp/full.log" {
		t.Fatalf("sync = %d %s", response.Code, response.Body.String())
	}
	if invalid := serveModelRequest(t, server, http.MethodPost, path, []byte(`{"source":"/tmp/snapshot","target":"/tmp/models.json"}`)); invalid.Code != http.StatusBadRequest || api.calls != 1 {
		t.Fatalf("unexpected sync with client options: %d / %d calls", invalid.Code, api.calls)
	}
}

func TestModelManagementListsDisabledProvidersAndPreservesCustomUpdates(t *testing.T) {
	server := modelConfigurationServer(t)
	for _, request := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/v1/model-providers/custom/config", `{"api":"openai-completions","baseUrl":"http://localhost:1/v1","apiKey":"private-test-key","models":[{"id":"custom-model"}]}`},
		{http.MethodPatch, "/api/v1/model-providers/deepseek", `{"enabled":true,"only":true}`},
		{http.MethodPatch, "/api/v1/model-providers/deepseek", `{"enabled":false}`},
	} {
		response := serveModelRequest(t, server, request.method, request.path, []byte(request.body))
		if response.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", request.path, response.Code, response.Body.String())
		}
	}
	response := serveModelRequest(t, server, http.MethodGet, "/api/v1/model-providers", nil)
	var providers []surfacewire.ModelProviderInfo
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &providers) != nil {
		t.Fatalf("providers = %d %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "private-test-key") {
		t.Fatal("provider list exposed a credential")
	}
	for _, info := range providers {
		if info.Builtin && info.Enabled {
			t.Fatalf("disabled provider = %#v", info)
		}
	}
	models := serveModelRequest(t, server, http.MethodGet, "/api/v1/model-providers/deepseek/models", nil)
	if models.Code != http.StatusOK || !strings.Contains(models.Body.String(), `"contextWindow"`) {
		t.Fatalf("disabled provider models = %d %s", models.Code, models.Body.String())
	}
	available := serveModelRequest(t, server, http.MethodGet, "/api/v1/models", nil)
	if !strings.Contains(available.Body.String(), `"custom-model"`) || strings.Contains(available.Body.String(), `"provider":"deepseek"`) {
		t.Fatalf("selector = %s", available.Body.String())
	}
	invalid := serveModelRequest(t, server, http.MethodPut, "/api/v1/model-providers/custom/config", []byte(`{"models":[{"id":""}]}`))
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid provider = %d %s", invalid.Code, invalid.Body.String())
	}
	removed := serveModelRequest(t, server, http.MethodDelete, "/api/v1/model-providers/custom/config", nil)
	if removed.Code != http.StatusOK {
		t.Fatalf("remove = %d %s", removed.Code, removed.Body.String())
	}
}

func serveModelRequest(t *testing.T, server *Server, method, target string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, bytes.NewReader(body))
	request.Host = "localhost"
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

func TestAPIKeyAndAvailableModelsContract(t *testing.T) {
	server := modelConfigurationServer(t)
	providers := serveModelRequest(t, server, http.MethodGet, "/api/v1/auth/all-providers", nil)
	if providers.Code != http.StatusOK || !strings.Contains(providers.Body.String(), `"id":"deepseek"`) {
		t.Fatalf("providers response = %d %s", providers.Code, providers.Body.String())
	}

	const key = "contract-test-deepseek-key"
	saved := serveModelRequest(t, server, http.MethodPost, "/api/v1/auth/api-key/deepseek", []byte(`{"apiKey":"`+key+`"}`))
	if saved.Code != http.StatusOK || strings.Contains(saved.Body.String(), key) {
		t.Fatalf("save response = %d %s", saved.Code, saved.Body.String())
	}

	// Builtin providers start with an empty enabled model list until explicitly enabled.
	initialModels := serveModelRequest(t, server, http.MethodGet, "/api/v1/models", nil)
	if initialModels.Code != http.StatusOK || !strings.Contains(initialModels.Body.String(), `"modelList":[]`) {
		t.Fatalf("initial models should be empty until enabled = %d %s", initialModels.Code, initialModels.Body.String())
	}
	providerCatalog := serveModelRequest(t, server, http.MethodGet, "/api/v1/model-providers/deepseek/models", nil)
	var dsModels []surfacewire.ProviderModelInfo
	if providerCatalog.Code != http.StatusOK || json.Unmarshal(providerCatalog.Body.Bytes(), &dsModels) != nil || len(dsModels) == 0 {
		t.Fatalf("provider models = %d %s", providerCatalog.Code, providerCatalog.Body.String())
	}
	enableResp := serveModelRequest(t, server, http.MethodPatch, "/api/v1/model-providers/deepseek/models", []byte(`{"modelId":"`+dsModels[0].ID+`","enabled":true}`))
	if enableResp.Code != http.StatusOK {
		t.Fatalf("enable model = %d %s", enableResp.Code, enableResp.Body.String())
	}

	models := serveModelRequest(t, server, http.MethodGet, "/api/v1/models", nil)
	if models.Code != http.StatusOK {
		t.Fatalf("models response = %d %s", models.Code, models.Body.String())
	}
	var modelBody struct {
		ModelList []struct {
			ID           string `json:"id"`
			Provider     string `json:"provider"`
			ProviderName string `json:"providerName"`
		} `json:"modelList"`
	}
	if err := json.Unmarshal(models.Body.Bytes(), &modelBody); err != nil {
		t.Fatal(err)
	}
	if len(modelBody.ModelList) != 1 || modelBody.ModelList[0].ID != dsModels[0].ID {
		t.Fatalf("configured provider enabled models = %+v", modelBody.ModelList)
	}
	for _, candidate := range modelBody.ModelList {
		if candidate.Provider != "deepseek" {
			t.Fatalf("unconfigured model provider returned: %q", candidate.Provider)
		}
		if candidate.ProviderName != "DeepSeek" {
			t.Fatalf("model provider name = %q, want DeepSeek", candidate.ProviderName)
		}
	}

	removed := serveModelRequest(t, server, http.MethodDelete, "/api/v1/auth/api-key/deepseek", nil)
	if removed.Code != http.StatusOK {
		t.Fatalf("delete response = %d %s", removed.Code, removed.Body.String())
	}
	empty := serveModelRequest(t, server, http.MethodGet, "/api/v1/models", nil)
	if empty.Code != http.StatusOK || !strings.Contains(empty.Body.String(), `"modelList":[]`) {
		t.Fatalf("models after delete = %d %s", empty.Code, empty.Body.String())
	}
}

func TestModelPresetLookupHTTPContract(t *testing.T) {
	server := modelConfigurationServer(t)
	response := serveModelRequest(t, server, http.MethodPost, "/api/v1/models-config/presets", []byte(`{"providerId":"gateway","models":[{"id":"gpt-5.4","api":"openai-completions"},{"id":"unknown-alias"}]}`))
	var models []map[string]json.RawMessage
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &models) != nil || len(models) != 2 || string(models[0]["reasoning"]) != "true" || models[0]["thinkingLevelMap"] == nil || len(models[1]) != 1 {
		t.Fatalf("lookup = %d %s", response.Code, response.Body.String())
	}
}

func TestModelsConfigHTTPContract(t *testing.T) {
	server := modelConfigurationServer(t)
	initial := serveModelRequest(t, server, http.MethodGet, "/api/v1/models-config", nil)
	if initial.Code != http.StatusOK || !strings.Contains(initial.Body.String(), `"providers":{}`) {
		t.Fatalf("initial config = %d %s", initial.Code, initial.Body.String())
	}

	config := []byte(`{"providers":{"local":{"api":"openai-completions","baseUrl":"http://127.0.0.1:1/v1","models":[]}},"future":{"keep":true}}`)
	saved := serveModelRequest(t, server, http.MethodPut, "/api/v1/models-config", config)
	if saved.Code != http.StatusOK {
		t.Fatalf("save config = %d %s", saved.Code, saved.Body.String())
	}
	loaded := serveModelRequest(t, server, http.MethodGet, "/api/v1/models-config", nil)
	if loaded.Code != http.StatusOK || !strings.Contains(loaded.Body.String(), `"future":{"keep":true}`) {
		t.Fatalf("loaded config = %d %s", loaded.Code, loaded.Body.String())
	}

	for _, invalid := range []string{`{"providers":[]}`, `{"providers":{"bad":42}}`, `{"providers":{"local":{"api":"openai-completions","models":[]}}}`} {
		bad := serveModelRequest(t, server, http.MethodPut, "/api/v1/models-config", []byte(invalid))
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("invalid config = %d %s", bad.Code, bad.Body.String())
		}
	}
	after := serveModelRequest(t, server, http.MethodGet, "/api/v1/models-config", nil)
	if after.Body.String() != loaded.Body.String() {
		t.Fatal("invalid document replaced the working configuration")
	}
}

func TestDeleteAbsentAPIKeyIsIdempotent(t *testing.T) {
	server := modelConfigurationServer(t)
	response := serveModelRequest(t, server, http.MethodDelete, "/api/v1/auth/api-key/deepseek", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("deleting an absent key must be idempotent: %d %s", response.Code, response.Body.String())
	}
}
