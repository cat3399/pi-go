package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/llm"
	modelcatalog "github.com/cat3399/pi-go/internal/model"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/session"
)

const translationRequestTimeoutMS = uint64(60_000)

// TranslateWithProductionModel executes a one-shot, tool-free, non-persistent
// model completion for display-only translation using the same auth resolver
// and provider adapter graph as normal Agent sessions.
func TranslateWithProductionModel(
	ctx context.Context,
	config ProductionConfig,
	configured modelcatalog.ProviderConfig,
	selected provider.Model,
	systemPrompt string,
	userPrompt string,
) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	paths, err := ResolveProductionPaths(config)
	if err != nil {
		return "", err
	}
	environment := config.Environment
	if environment == nil {
		environment = os.Environ()
	}
	resolver, err := newProductionProviderAuthResolver(paths.AgentDir, environmentMap(environment), config)
	if err != nil {
		return "", err
	}
	resolved, err := resolver.Resolve(ctx, configured, selected, modelcatalog.AuthOverrides{})
	if err != nil {
		return "", err
	}
	if resolved == nil {
		return "", fmt.Errorf("未找到渠道 %q 的可用凭据", configured.ID)
	}
	adapters, err := newProductionProviderAdapters(config)
	if err != nil {
		return "", err
	}
	adapter := adapters[selected.API()]
	if adapter == nil {
		return "", fmt.Errorf("不支持的模型协议: %s", selected.API())
	}
	if validator, ok := adapter.(provider.RouteValidator); ok && !validator.SupportsModel(selected) {
		return "", fmt.Errorf("不支持的模型路由: %s/%s", selected.Provider(), selected.ID())
	}
	message, err := llm.NewUserTextMessage(userPrompt, time.Now())
	if err != nil {
		return "", err
	}
	sessionID, err := session.NewSessionID(time.Now())
	if err != nil {
		return "", err
	}
	estimated := uint64(utf8.RuneCountInString(userPrompt)) * 3
	if estimated < 1024 {
		estimated = 1024
	}
	if limit := selected.MaxTokens(); limit > 0 && estimated > limit {
		estimated = limit
	} else if limit == 0 && estimated > 8192 {
		estimated = 8192
	}
	timeoutMS := translationRequestTimeoutMS
	maxRetries := uint32(0)
	request, err := provider.NewRequestWithOptions(selected, systemPrompt, []llm.ConversationMessage{message}, provider.RequestOptions{
		ThinkingLevel: provider.ThinkingOff,
		Stream: provider.StreamOptions{
			DiagnosticsDir: filepath.Join(paths.AgentDir, "diagnostics", "providers"),
			APIKey:         resolved.APIKey,
			Headers:        resolved.Headers,
			Env:            resolved.Env,
			MaxTokens:      &estimated,
			TimeoutMS:      &timeoutMS,
			MaxRetries:     &maxRetries,
			SessionID:      sessionID,
			CacheRetention: provider.CacheRetentionNone,
		},
	})
	if err != nil {
		return "", err
	}
	terminal, err := provider.Complete(ctx, adapter, request)
	if err != nil {
		return "", err
	}
	if failure, ok := terminal.(llm.AssistantFailureMessage); ok {
		return "", failure.Failure()
	}
	var text strings.Builder
	for _, block := range terminal.Blocks() {
		if content, ok := block.(llm.TextBlock); ok {
			text.WriteString(content.Text())
		}
	}
	return text.String(), nil
}
