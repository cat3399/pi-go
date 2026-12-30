package model

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"

	"github.com/cat3399/pi-go/internal/fileio"
	"github.com/cat3399/pi-go/internal/filelock"
	"github.com/cat3399/pi-go/internal/model/catalog"
)

// ConfigDocument retains unknown fields across edits. Runtime projection and
// the configuration editor read the same JSONC dialect.
type ConfigDocument map[string]json.RawMessage

func ReadConfigDocument(agentDir string) (ConfigDocument, error) {
	return readModelDocument(filepath.Join(agentDir, "models.json"), nil)
}

func readModelDocument(path string, comments *bytes.Buffer) (ConfigDocument, error) {
	data, exists, err := readJSONFile(path, "models.json")
	if err != nil {
		return nil, err
	}
	if !exists {
		return ConfigDocument{"providers": json.RawMessage("{}")}, nil
	}
	root, err := decodeObject(normalizeJSONC(data, comments))
	if err != nil {
		return nil, Diagnostic{"models.json", "root", "must be a JSON object"}
	}
	return root, nil
}

func SetBuiltinEnabled(ctx context.Context, dir, id string, enabled, only bool) error {
	return SetProviderEnabled(ctx, dir, id, enabled, only)
}

func SetProviderEnabled(ctx context.Context, dir, id string, enabled, only bool) error {
	if only && !IsBuiltinProvider(id) {
		return Diagnostic{"models.json", "providers." + id, "exclusive selection applies only to builtin providers"}
	}
	return editProviders(ctx, dir, func(providers map[string]json.RawMessage) error {
		if only {
			for _, p := range builtinProviderRegistrations() {
				config := map[string]json.RawMessage{}
				if raw, ok := providers[p.ID]; ok && (json.Unmarshal(raw, &config) != nil || config == nil) {
					return Diagnostic{"models.json", "providers." + p.ID, "must be an object"}
				}
				config["enabled"], _ = json.Marshal(p.ID == id && enabled)
				providers[p.ID], _ = json.Marshal(config)
			}
			return nil
		}
		if !IsBuiltinProvider(id) {
			if _, ok := providers[id]; !ok {
				return Diagnostic{"models.json", "providers." + id, "unknown custom provider"}
			}
		}
		config := map[string]json.RawMessage{}
		if raw, ok := providers[id]; ok && (json.Unmarshal(raw, &config) != nil || config == nil) {
			return Diagnostic{"models.json", "providers." + id, "must be an object"}
		}
		config["enabled"], _ = json.Marshal(enabled)
		providers[id], _ = json.Marshal(config)
		return nil
	})
}

// SetProviderModelEnabled toggles a single model's selection state within a
// provider while preserving all unrelated provider/model fields.
func SetProviderModelEnabled(ctx context.Context, dir, providerID, modelID string, enabled bool) error {
	if !validID(providerID) || !validValue(modelID) {
		return Diagnostic{"models.json", "providers." + providerID, "invalid provider or model identifier"}
	}
	return editProviders(ctx, dir, func(providers map[string]json.RawMessage) error {
		raw, exists := providers[providerID]
		if !exists && !IsBuiltinProvider(providerID) {
			return Diagnostic{"models.json", "providers." + providerID, "unknown custom provider"}
		}
		config := map[string]json.RawMessage{}
		if exists && (json.Unmarshal(raw, &config) != nil || config == nil) {
			return Diagnostic{"models.json", "providers." + providerID, "must be an object"}
		}
		updatedInline, err := updateInlineModelEnabled(providerID, config, func(id string, current bool) bool {
			if id == modelID {
				return enabled
			}
			return current
		}, modelID)
		if err != nil {
			return err
		}
		if !updatedInline {
			var list []string
			if rawList, ok := config["enabledModels"]; ok {
				if json.Unmarshal(rawList, &list) != nil {
					return Diagnostic{"models.json", "providers." + providerID + ".enabledModels", "must be an array of strings"}
				}
			}
			next := make([]string, 0, len(list)+1)
			found := false
			for _, item := range list {
				if item == modelID {
					found = true
					if enabled {
						next = append(next, item)
					}
					continue
				}
				next = append(next, item)
			}
			if enabled && !found {
				next = append(next, modelID)
			}
			config["enabledModels"], _ = json.Marshal(next)
			clearOverrideEnabledField(config, modelID)
		}
		providers[providerID], _ = json.Marshal(config)
		return nil
	})
}

// SetProviderEnabledModels replaces the complete enabled model ID set for a
// provider while preserving inline model definitions, overrides, and unknown fields.
func SetProviderEnabledModels(ctx context.Context, dir, providerID string, modelIDs []string) error {
	if !validID(providerID) {
		return Diagnostic{"models.json", "providers." + providerID, "invalid provider identifier"}
	}
	allowed := make(map[string]struct{}, len(modelIDs))
	deduped := make([]string, 0, len(modelIDs))
	for _, id := range modelIDs {
		if !validValue(id) {
			return Diagnostic{"models.json", "providers." + providerID + ".enabledModels", "contains invalid model id"}
		}
		if _, seen := allowed[id]; !seen {
			allowed[id] = struct{}{}
			deduped = append(deduped, id)
		}
	}
	return editProviders(ctx, dir, func(providers map[string]json.RawMessage) error {
		raw, exists := providers[providerID]
		if !exists && !IsBuiltinProvider(providerID) {
			return Diagnostic{"models.json", "providers." + providerID, "unknown custom provider"}
		}
		config := map[string]json.RawMessage{}
		if exists && (json.Unmarshal(raw, &config) != nil || config == nil) {
			return Diagnostic{"models.json", "providers." + providerID, "must be an object"}
		}
		inlineIDs, err := setAllInlineModelsEnabled(providerID, config, allowed)
		if err != nil {
			return err
		}
		catalogEnabled := make([]string, 0, len(deduped))
		for _, id := range deduped {
			if _, inline := inlineIDs[id]; !inline {
				catalogEnabled = append(catalogEnabled, id)
			}
		}
		if IsBuiltinProvider(providerID) || len(catalogEnabled) > 0 || config["enabledModels"] != nil {
			config["enabledModels"], _ = json.Marshal(catalogEnabled)
		}
		clearAllOverrideEnabledFields(config)
		providers[providerID], _ = json.Marshal(config)
		return nil
	})
}

type BuiltinProviderPatch struct {
	BaseURL            *string
	Headers            map[string]string
	HeadersSet         bool
	SupportsWebsockets *bool
	ClearWebsockets    bool
}

// PatchBuiltinProvider updates gateway/header/compat overrides on a builtin
// provider without disturbing enabled, enabledModels, models, or modelOverrides.
func PatchBuiltinProvider(ctx context.Context, dir, providerID string, patch BuiltinProviderPatch) error {
	if !IsBuiltinProvider(providerID) {
		return Diagnostic{"models.json", "providers." + providerID, "is not a builtin provider"}
	}
	return editProviders(ctx, dir, func(providers map[string]json.RawMessage) error {
		config := map[string]json.RawMessage{}
		if raw, ok := providers[providerID]; ok && (json.Unmarshal(raw, &config) != nil || config == nil) {
			return Diagnostic{"models.json", "providers." + providerID, "must be an object"}
		}
		if patch.BaseURL != nil {
			if *patch.BaseURL == "" {
				delete(config, "baseUrl")
			} else {
				config["baseUrl"], _ = json.Marshal(*patch.BaseURL)
			}
		}
		if patch.HeadersSet {
			if len(patch.Headers) == 0 {
				delete(config, "headers")
			} else {
				config["headers"], _ = json.Marshal(patch.Headers)
			}
		}
		if patch.ClearWebsockets || patch.SupportsWebsockets != nil {
			compat := map[string]json.RawMessage{}
			if rawCompat, ok := config["compat"]; ok && len(rawCompat) > 0 {
				if json.Unmarshal(rawCompat, &compat) != nil || compat == nil {
					compat = map[string]json.RawMessage{}
				}
			}
			if patch.ClearWebsockets {
				delete(compat, "supportsWebsockets")
			} else if patch.SupportsWebsockets != nil {
				compat["supportsWebsockets"], _ = json.Marshal(*patch.SupportsWebsockets)
			}
			if len(compat) == 0 {
				delete(config, "compat")
			} else {
				config["compat"], _ = json.Marshal(compat)
			}
		}
		if len(config) == 0 {
			delete(providers, providerID)
		} else {
			providers[providerID], _ = json.Marshal(config)
		}
		return nil
	})
}

// WriteModelOverride sets or removes (when override is nil) a single entry in
// providers.<providerID>.modelOverrides.<modelID> while preserving all sibling keys.
func WriteModelOverride(ctx context.Context, dir, providerID, modelID string, override json.RawMessage) error {
	if !validID(providerID) || !validValue(modelID) {
		return Diagnostic{"models.json", "providers." + providerID, "invalid provider or model identifier"}
	}
	return editProviders(ctx, dir, func(providers map[string]json.RawMessage) error {
		raw, exists := providers[providerID]
		if !exists && !IsBuiltinProvider(providerID) {
			return Diagnostic{"models.json", "providers." + providerID, "unknown custom provider"}
		}
		config := map[string]json.RawMessage{}
		if exists && (json.Unmarshal(raw, &config) != nil || config == nil) {
			return Diagnostic{"models.json", "providers." + providerID, "must be an object"}
		}
		overrides := map[string]json.RawMessage{}
		if rawOverrides, ok := config["modelOverrides"]; ok && len(rawOverrides) > 0 {
			if json.Unmarshal(rawOverrides, &overrides) != nil || overrides == nil {
				return Diagnostic{"models.json", "providers." + providerID + ".modelOverrides", "must be an object"}
			}
		}
		if len(bytes.TrimSpace(override)) == 0 || bytes.Equal(bytes.TrimSpace(override), []byte("null")) {
			delete(overrides, modelID)
		} else {
			overrides[modelID] = override
		}
		if len(overrides) == 0 {
			delete(config, "modelOverrides")
		} else {
			config["modelOverrides"], _ = json.Marshal(overrides)
		}
		if len(config) == 0 {
			delete(providers, providerID)
		} else {
			providers[providerID], _ = json.Marshal(config)
		}
		return nil
	})
}

func updateInlineModelEnabled(providerID string, config map[string]json.RawMessage, next func(id string, current bool) bool, targetID string) (bool, error) {
	rawModels, ok := config["models"]
	if !ok {
		return false, nil
	}
	var entries []map[string]json.RawMessage
	if json.Unmarshal(rawModels, &entries) != nil || entries == nil {
		return false, Diagnostic{"models.json", "providers." + providerID + ".models", "must be an array"}
	}
	matched := false
	for index, entry := range entries {
		if entry == nil {
			continue
		}
		var id string
		if json.Unmarshal(entry["id"], &id) != nil || id == "" {
			continue
		}
		current := true
		if rawEnabled, present := entry["enabled"]; present {
			_ = json.Unmarshal(rawEnabled, &current)
		}
		desired := next(id, current)
		if id == targetID {
			matched = true
		}
		if desired {
			delete(entry, "enabled")
		} else {
			entry["enabled"] = json.RawMessage("false")
		}
		entries[index] = entry
	}
	if matched {
		config["models"], _ = json.Marshal(entries)
	}
	return matched, nil
}

func setAllInlineModelsEnabled(providerID string, config map[string]json.RawMessage, allowed map[string]struct{}) (map[string]struct{}, error) {
	inlineIDs := map[string]struct{}{}
	rawModels, ok := config["models"]
	if !ok {
		return inlineIDs, nil
	}
	var entries []map[string]json.RawMessage
	if json.Unmarshal(rawModels, &entries) != nil || entries == nil {
		return nil, Diagnostic{"models.json", "providers." + providerID + ".models", "must be an array"}
	}
	for index, entry := range entries {
		if entry == nil {
			continue
		}
		var id string
		if json.Unmarshal(entry["id"], &id) != nil || id == "" {
			continue
		}
		inlineIDs[id] = struct{}{}
		if _, ok := allowed[id]; ok {
			delete(entry, "enabled")
		} else {
			entry["enabled"] = json.RawMessage("false")
		}
		entries[index] = entry
	}
	config["models"], _ = json.Marshal(entries)
	return inlineIDs, nil
}

func clearOverrideEnabledField(config map[string]json.RawMessage, modelID string) {
	rawOverrides, ok := config["modelOverrides"]
	if !ok {
		return
	}
	var overrides map[string]map[string]json.RawMessage
	if json.Unmarshal(rawOverrides, &overrides) != nil || overrides == nil {
		return
	}
	entry, exists := overrides[modelID]
	if !exists {
		return
	}
	delete(entry, "enabled")
	if len(entry) == 0 {
		delete(overrides, modelID)
	} else {
		overrides[modelID] = entry
	}
	if len(overrides) == 0 {
		delete(config, "modelOverrides")
	} else {
		config["modelOverrides"], _ = json.Marshal(overrides)
	}
}

func clearAllOverrideEnabledFields(config map[string]json.RawMessage) {
	rawOverrides, ok := config["modelOverrides"]
	if !ok {
		return
	}
	var overrides map[string]map[string]json.RawMessage
	if json.Unmarshal(rawOverrides, &overrides) != nil || overrides == nil {
		return
	}
	for id, entry := range overrides {
		delete(entry, "enabled")
		if len(entry) == 0 {
			delete(overrides, id)
		} else {
			overrides[id] = entry
		}
	}
	if len(overrides) == 0 {
		delete(config, "modelOverrides")
	} else {
		config["modelOverrides"], _ = json.Marshal(overrides)
	}
}

func WriteProvider(ctx context.Context, dir, id string, definition json.RawMessage) error {
	if definition == nil && IsBuiltinProvider(id) {
		return Diagnostic{"models.json", "providers", "cannot remove builtin provider"}
	}
	return editProviders(ctx, dir, func(providers map[string]json.RawMessage) error {
		if definition == nil {
			delete(providers, id)
		} else {
			providers[id] = definition
		}
		return nil
	})
}

func editProviders(ctx context.Context, dir string, edit func(map[string]json.RawMessage) error) error {
	path := filepath.Join(dir, "models.json")
	unlock, err := filelock.Acquire(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	// Reformatting changes key positions. Keep the user's line comments together
	// at the start of the file instead of attaching them to unrelated keys.
	var comments bytes.Buffer
	doc, err := readModelDocument(path, &comments)
	if err != nil {
		return err
	}
	var providers map[string]json.RawMessage
	if json.Unmarshal(doc["providers"], &providers) != nil || providers == nil {
		return Diagnostic{"models.json", "providers", "must be an object"}
	}
	if err := edit(providers); err != nil {
		return err
	}
	doc["providers"], err = json.Marshal(providers)
	if err != nil {
		return Diagnostic{"models.json", "providers", "invalid provider JSON"}
	}
	return saveModelDocument(ctx, path, doc, comments.Bytes())
}

func WriteConfigDocument(ctx context.Context, dir string, doc ConfigDocument) error {
	if doc == nil {
		return Diagnostic{"models.json", "root", "must be an object"}
	}
	if _, ok := doc["providers"]; !ok {
		doc = maps.Clone(doc)
		doc["providers"] = json.RawMessage("{}")
	}
	path := filepath.Join(dir, "models.json")
	unlock, err := filelock.Acquire(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	return saveModelDocument(ctx, path, doc, nil)
}

// Validate the entire proposed snapshot before publishing any of it.
func saveModelDocument(ctx context.Context, path string, doc ConfigDocument, comments []byte) error {
	baseline, _ := loadBuiltinCatalog(filepath.Join(filepath.Dir(path), catalog.Filename), nil)
	configs, err := parseProviders(doc, baseline)
	if err != nil {
		return err
	}
	if _, invalid := validateConfiguredProviders(configs, baseline); len(invalid) > 0 {
		return invalid[slices.Sorted(maps.Keys(invalid))[0]]
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return Diagnostic{"models.json", "root", "invalid JSON"}
	}
	data = append(append(comments, data...), '\n')
	if len(data) > maxFileBytes {
		return Diagnostic{"models.json", "root", "exceeds size limit"}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return fileio.WritePrivate(path, data)
}
