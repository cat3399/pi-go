package translation

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) Do(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestExtractLLMTranslation(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		source string
		want   string
	}{
		{
			name:   "tagged multiline",
			raw:    "<translation>\n第一行摘要\n\n第二段正文，保留 `CUDA graph`。\n</translation>",
			source: "Summary\n\nBody with `CUDA graph`.",
			want:   "第一行摘要\n\n第二段正文，保留 `CUDA graph`。",
		},
		{
			name:   "strips leaked think tags",
			raw:    "<think>Let me translate carefully.</think>\n<translation>初始硬件限制指向 L4 上限。</translation>",
			source: "Initial hardware constraints point to an L4 ceiling.",
			want:   "初始硬件限制指向 L4 上限。",
		},
		{
			name:   "handles stray closing think tag",
			raw:    "internal reasoning without open tag</thought>\n<translation>译文内容</translation>",
			source: "Translated content",
			want:   "译文内容",
		},
		{
			name:   "uses last closing translation tag",
			raw:    "<translation>原文提到 </translation> 标签本身。</translation>",
			source: "Mentions </translation> tag itself.",
			want:   "原文提到 </translation> 标签本身。",
		},
		{
			name:   "unwraps outer markdown fence fallback",
			raw:    "```markdown\n保留格式的正文\n```",
			source: "Formatted body",
			want:   "保留格式的正文",
		},
		{
			name:   "strips fallback label prefix",
			raw:    "译文：仅输出正文",
			source: "Body only",
			want:   "仅输出正文",
		},
		{
			name:   "keeps fence when source is fenced",
			raw:    "```go\n// 注释\n```",
			source: "```go\n// comment\n```",
			want:   "```go\n// 注释\n```",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExtractLLMTranslation(tc.raw, tc.source)
			if err != nil {
				t.Fatalf("ExtractLLMTranslation() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	if _, err := ExtractLLMTranslation("<think>only thought</think>", "hello"); err == nil {
		t.Fatal("expected error for empty translation after stripping think block")
	}
	if _, err := ExtractLLMTranslation("<translation>   </translation>", "hello"); err == nil {
		t.Fatal("expected error for blank translation tag")
	}
}

func TestMergeUpdateMasksAndPreservesAPIKey(t *testing.T) {
	dir := t.TempDir()
	initial, err := MergeUpdate(DefaultSettings(), SettingsUpdate{
		Enabled:    true,
		TargetLang: "zh-CN",
		Mode:       ModeMachine,
		Machine:    MachineSettings{Provider: ProviderDeepL},
		Providers: map[string]MachineConfigUpdate{
			ProviderDeepL: {APIKey: "abcd-secret-key-9999:fx"},
		},
	})
	if err != nil {
		t.Fatalf("MergeUpdate initial: %v", err)
	}
	if err := SaveSettings(dir, initial); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, SettingsFilename))
	if err != nil {
		t.Fatalf("stat settings: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("settings mode = %o, want 0600", info.Mode().Perm())
	}
	loaded, err := LoadSettings(dir)
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	view := Project(loaded)
	deeplView := view.Providers[ProviderDeepL]
	if !deeplView.HasAPIKey || deeplView.APIKeyHint != "abcd…9:fx" {
		t.Fatalf("unexpected view: %+v", deeplView)
	}
	if strings.Contains(deeplView.APIKeyHint, "secret") {
		t.Fatalf("raw key leaked in hint: %q", deeplView.APIKeyHint)
	}

	// Saving again without apiKey preserves stored value.
	updated, err := MergeUpdate(loaded, SettingsUpdate{
		Enabled:    true,
		TargetLang: "ja",
		Mode:       ModeMachine,
		Machine:    MachineSettings{Provider: ProviderDeepL},
		Providers: map[string]MachineConfigUpdate{
			ProviderDeepL: {Endpoint: "https://example.com/v2/translate"},
		},
	})
	if err != nil {
		t.Fatalf("MergeUpdate preserve: %v", err)
	}
	if updated.Providers[ProviderDeepL].APIKey != "abcd-secret-key-9999:fx" {
		t.Fatal("expected stored API key to be preserved")
	}
	if Fingerprint(updated) == Fingerprint(loaded) {
		t.Fatal("expected fingerprint change when target language/endpoint changes")
	}

	// Explicit clear removes the stored key.
	cleared, err := MergeUpdate(updated, SettingsUpdate{
		Enabled:    false,
		TargetLang: "ja",
		Mode:       ModeMachine,
		Machine:    MachineSettings{Provider: ProviderDeepL},
		Providers: map[string]MachineConfigUpdate{
			ProviderDeepL: {ClearAPIKey: true},
		},
	})
	if err != nil {
		t.Fatalf("MergeUpdate clear: %v", err)
	}
	if cleared.Providers[ProviderDeepL].APIKey != "" {
		t.Fatal("expected stored API key to be cleared")
	}
}

func TestMachineProviders(t *testing.T) {
	t.Run("google", func(t *testing.T) {
		tr := Translator{
			Env: map[string]string{"GOOGLE_KEY": "g-key-123"},
			HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != defaultGoogleEndpoint {
					t.Fatalf("unexpected url: %s", req.URL)
				}
				if got := req.Header.Get("X-Goog-Api-Key"); got != "g-key-123" {
					t.Fatalf("unexpected api key header: %q", got)
				}
				return jsonResponse(200, `{"data":{"translations":[{"translatedText":"你好世界"}]}}`), nil
			}),
		}
		cfg := DefaultSettings()
		cfg.Machine.Provider = ProviderGoogle
		cfg.Providers[ProviderGoogle] = MachineConfig{APIKey: "${GOOGLE_KEY}"}
		res, err := tr.Translate(context.Background(), cfg, nil, TranslateRequest{Text: "Hello world"}, false)
		if err != nil || res.Text != "你好世界" {
			t.Fatalf("got (%+v, %v)", res, err)
		}
	})

	t.Run("deepl free endpoint auto selection", func(t *testing.T) {
		tr := Translator{
			HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != defaultDeepLFreeEndpoint {
					t.Fatalf("expected free endpoint, got %s", req.URL)
				}
				if got := req.Header.Get("Authorization"); got != "DeepL-Auth-Key mykey:fx" {
					t.Fatalf("unexpected auth header: %q", got)
				}
				return jsonResponse(200, `{"translations":[{"text":"测试译文"}]}`), nil
			}),
		}
		cfg := DefaultSettings()
		cfg.Machine.Provider = ProviderDeepL
		cfg.Providers[ProviderDeepL] = MachineConfig{APIKey: "mykey:fx"}
		res, err := tr.Translate(context.Background(), cfg, nil, TranslateRequest{Text: "Test translation"}, false)
		if err != nil || res.Text != "测试译文" {
			t.Fatalf("got (%+v, %v)", res, err)
		}
	})

	t.Run("microsoft with region and target query", func(t *testing.T) {
		tr := Translator{
			HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Query().Get("to") != "zh-Hans" || req.URL.Query().Get("api-version") != "3.0" {
					t.Fatalf("unexpected query: %s", req.URL.RawQuery)
				}
				if req.Header.Get("Ocp-Apim-Subscription-Key") != "ms-key" || req.Header.Get("Ocp-Apim-Subscription-Region") != "eastasia" {
					t.Fatalf("unexpected microsoft headers: %+v", req.Header)
				}
				return jsonResponse(200, `[{"translations":[{"text":"微软译文"}]}]`), nil
			}),
		}
		cfg := DefaultSettings()
		cfg.Machine.Provider = ProviderMicrosoft
		cfg.Providers[ProviderMicrosoft] = MachineConfig{APIKey: "ms-key", Region: "eastasia"}
		res, err := tr.Translate(context.Background(), cfg, nil, TranslateRequest{Text: "Microsoft text"}, false)
		if err != nil || res.Text != "微软译文" {
			t.Fatalf("got (%+v, %v)", res, err)
		}
	})

	t.Run("custom deeplx handles success and soft 401", func(t *testing.T) {
		cfg := DefaultSettings()
		cfg.Machine.Provider = ProviderCustom
		cfg.Providers[ProviderCustom] = MachineConfig{
			Endpoint: "https://deeplx.example.com/secret-token/translate",
			APIKey:   "bearer-token",
			Format:   CustomFormatDeepLX,
		}
		okTr := Translator{
			HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Authorization") != "Bearer bearer-token" {
					t.Fatalf("unexpected bearer header: %q", req.Header.Get("Authorization"))
				}
				var body map[string]string
				_ = json.NewDecoder(req.Body).Decode(&body)
				if body["target_lang"] != "ZH" || body["source_lang"] != "auto" {
					t.Fatalf("unexpected deeplx payload: %+v", body)
				}
				return jsonResponse(200, `{"code":200,"data":"自定义译文"}`), nil
			}),
		}
		res, err := okTr.Translate(context.Background(), cfg, nil, TranslateRequest{Text: "Custom text"}, false)
		if err != nil || res.Text != "自定义译文" {
			t.Fatalf("got (%+v, %v)", res, err)
		}

		errTr := Translator{
			HTTP: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(200, `{"code":401,"message":"status code: 401"}`), nil
			}),
		}
		if _, err := errTr.Translate(context.Background(), cfg, nil, TranslateRequest{Text: "Custom text"}, false); err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("expected 401 error, got %v", err)
		}
	})
}

func TestCachePersistenceAndLRUEviction(t *testing.T) {
	path := filepath.Join(t.TempDir(), CacheFilename)
	cache := NewCache(path, 2, 1024)
	cache.Put("k1", "v1")
	cache.Put("k2", "v2")
	if got, ok := cache.Get("k1"); !ok || got != "v1" {
		t.Fatalf("expected hit for k1, got (%q, %v)", got, ok)
	}
	// k2 is now least recently used and must be evicted.
	cache.Put("k3", "v3")

	reloaded := NewCache(path, 2, 1024)
	if _, ok := reloaded.Get("k2"); ok {
		t.Fatal("expected k2 to be evicted")
	}
	if got, ok := reloaded.Get("k1"); !ok || got != "v1" {
		t.Fatalf("expected k1 after reload, got (%q, %v)", got, ok)
	}
	if got, ok := reloaded.Get("k3"); !ok || got != "v3" {
		t.Fatalf("expected k3 after reload, got (%q, %v)", got, ok)
	}
}

func TestAlreadyInTargetLanguage(t *testing.T) {
	if !AlreadyInTargetLanguage("先检查内存带宽上限，确认 `CUDA graph` 是否因为 CPU embedding 回退而拆分。", "zh-CN") {
		t.Fatal("expected Chinese technical text to be skipped for zh-CN")
	}
	if AlreadyInTargetLanguage("Initial hardware constraints point to an L4 ceiling with 300 GB/s memory bandwidth.", "zh-CN") {
		t.Fatal("expected English technical text not to be skipped for zh-CN")
	}
	if !AlreadyInTargetLanguage("Initial hardware constraints point to an L4 ceiling with strict limits.", "en") {
		t.Fatal("expected pure English text to be skipped for en")
	}
}
