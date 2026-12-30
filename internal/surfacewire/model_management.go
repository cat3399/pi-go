package surfacewire

import (
	"context"
	"strings"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/provider"
)

type ModelProviderInfo struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	Configured         bool              `json:"configured"`
	Source             string            `json:"source,omitempty"`
	CredentialType     string            `json:"credentialType,omitempty"`
	ModelCount         int               `json:"modelCount"`
	EnabledModelCount  int               `json:"enabledModelCount"`
	SupportsAPIKey     bool              `json:"supportsApiKey"`
	SupportsOAuth      bool              `json:"supportsOAuth"`
	OAuthName          string            `json:"oauthName,omitempty"`
	Builtin            bool              `json:"builtin"`
	Enabled            bool              `json:"enabled"`
	BaseURL            string            `json:"baseUrl,omitempty"`
	DefaultBaseURL     string            `json:"defaultBaseUrl,omitempty"`
	Headers            map[string]string `json:"headers,omitempty"`
	SupportsWebsockets *bool             `json:"supportsWebsockets,omitempty"`
}

type ProviderModelInfo struct {
	ID                   string                             `json:"id"`
	Name                 string                             `json:"name"`
	API                  string                             `json:"api"`
	ContextWindow        uint64                             `json:"contextWindow"`
	MaxTokens            uint64                             `json:"maxTokens"`
	Reasoning            bool                               `json:"reasoning"`
	ImageInput           bool                               `json:"imageInput"`
	Enabled              bool                               `json:"enabled"`
	Custom               bool                               `json:"custom,omitempty"`
	Overridden           bool                               `json:"overridden,omitempty"`
	DefaultThinkingLevel provider.ThinkingLevel             `json:"defaultThinkingLevel,omitempty"`
	ThinkingLevelMap     map[provider.ThinkingLevel]*string `json:"thinkingLevelMap,omitempty"`
	Cost                 provider.CostRates                 `json:"cost"`
}

func ModelProviders(ctx context.Context, api application.API, cwd string) ([]ModelProviderInfo, error) {
	if strings.TrimSpace(cwd) == "" {
		cwd = api.DefaultCWD()
	}
	values, err := api.ListModelProviders(ctx, cwd)
	if err != nil {
		return nil, err
	}
	result := make([]ModelProviderInfo, 0, len(values))
	for _, value := range values {
		result = append(result, ModelProviderInfo{
			ID: value.ID, Name: value.Name, Configured: value.Configured,
			Source: value.Source, CredentialType: value.CredentialType,
			ModelCount: value.ModelCount, EnabledModelCount: value.EnabledModelCount,
			SupportsAPIKey: value.SupportsAPIKey, SupportsOAuth: value.SupportsOAuth, OAuthName: value.OAuthName,
			Builtin: value.Builtin, Enabled: value.Enabled,
			BaseURL: value.BaseURL, DefaultBaseURL: value.DefaultBaseURL,
			Headers: value.Headers, SupportsWebsockets: value.SupportsWebsockets,
		})
	}
	return result, nil
}

func ProviderModels(ctx context.Context, api application.API, cwd, providerID string) ([]ProviderModelInfo, error) {
	if strings.TrimSpace(cwd) == "" {
		cwd = api.DefaultCWD()
	}
	values, err := api.ListProviderModels(ctx, cwd, providerID)
	if err != nil {
		return nil, err
	}
	result := make([]ProviderModelInfo, 0, len(values))
	for _, value := range values {
		result = append(result, ProviderModelInfo{
			ID: value.ID, Name: value.Name, API: value.API,
			ContextWindow: value.ContextWindow, MaxTokens: value.MaxTokens,
			Reasoning: value.Reasoning, ImageInput: value.ImageInput,
			Enabled: value.Enabled, Custom: value.Custom, Overridden: value.Overridden,
			DefaultThinkingLevel: value.DefaultThinkingLevel,
			ThinkingLevelMap:     value.ThinkingLevelMap,
			Cost:                 value.Cost,
		})
	}
	return result, nil
}
