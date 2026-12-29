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
	return editProviders(ctx, dir, func(providers map[string]json.RawMessage) error {
		for _, p := range builtinProviderRegistrations() {
			if !only && p.ID != id {
				continue
			}
			config := map[string]json.RawMessage{}
			if raw, ok := providers[p.ID]; ok && (json.Unmarshal(raw, &config) != nil || config == nil) {
				return Diagnostic{"models.json", "providers." + p.ID, "must be an object"}
			}
			config["enabled"], _ = json.Marshal(p.ID == id && enabled)
			providers[p.ID], _ = json.Marshal(config)
		}
		return nil
	})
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
