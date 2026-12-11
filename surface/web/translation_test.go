package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/translation"
)

type stubHTTPDoer func(*http.Request) (*http.Response, error)

func (fn stubHTTPDoer) Do(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestTranslationHTTPRoundTripAndCache(t *testing.T) {
	var calls atomic.Int32
	agentDir := t.TempDir()
	workDir := t.TempDir()
	service, err := application.NewService(application.ServiceOptions{
		DisableReaper: true,
		Production:    app.ProductionConfig{AgentDir: agentDir, WorkingDir: workDir},
		TranslationHTTP: stubHTTPDoer(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			var payload map[string]string
			_ = json.NewDecoder(req.Body).Decode(&payload)
			reply, _ := json.Marshal(map[string]any{
				"code": 200,
				"data": "译:" + payload["text"],
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(reply)),
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = service.Close(context.Background()) }()

	mux := http.NewServeMux()
	translationRoutes(mux, service)

	// Disabled by default.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/translation/settings", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("GET settings = %d %s", rec.Code, rec.Body.String())
	}

	// Reject translate while disabled.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/translation/translate", strings.NewReader(`{"text":"Hello world"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 while disabled, got %d %s", rec.Code, rec.Body.String())
	}

	// Test unsaved custom DeepLX config.
	draft := `{"settings":{"enabled":true,"targetLang":"zh-CN","mode":"machine","machine":{"provider":"custom"},"providers":{"custom":{"endpoint":"https://deeplx.local/translate","apiKey":"super-secret-value","format":"deeplx"}}},"sample":"Check memory bandwidth"}`
	req = httptest.NewRequest(http.MethodPost, "/api/v1/translation/test", strings.NewReader(draft))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"译:Check memory bandwidth"`) {
		t.Fatalf("POST test = %d %s", rec.Code, rec.Body.String())
	}

	// Save settings and ensure raw API key is masked.
	saveBody := `{"enabled":true,"targetLang":"zh-CN","mode":"machine","machine":{"provider":"custom"},"providers":{"custom":{"endpoint":"https://deeplx.local/translate","apiKey":"super-secret-value","format":"deeplx"}}}`
	req = httptest.NewRequest(http.MethodPut, "/api/v1/translation/settings", strings.NewReader(saveBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "super-secret-value") {
		t.Fatalf("raw API key leaked in response: %s", rec.Body.String())
	}

	// First translate hits upstream; second hits cache.
	before := calls.Load()
	for i, wantCached := range []bool{false, true} {
		req = httptest.NewRequest(http.MethodPost, "/api/v1/translation/translate", strings.NewReader(`{"text":"Line one\n\nLine two"}`))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("translate #%d = %d %s", i, rec.Code, rec.Body.String())
		}
		var result translation.TranslateResult
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatalf("decode translate #%d: %v", i, err)
		}
		if result.Text != "译:Line one\n\nLine two" || result.Cached != wantCached {
			t.Fatalf("translate #%d = %+v, want cached=%v", i, result, wantCached)
		}
	}
	if calls.Load()-before != 1 {
		t.Fatalf("expected 1 upstream call with caching, got %d", calls.Load()-before)
	}
}
