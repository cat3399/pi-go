package env

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/fileio"
	"github.com/cat3399/pi-go/internal/filelock"
)

const (
	environmentsFileName    = "environments.json"
	environmentsVersion     = 1
	environmentsLockTimeout = 10 * time.Second
)

type environmentsFile struct {
	Version      int      `json:"version"`
	Environments []Config `json:"environments"`
}

type rawEnvironmentsFile struct {
	Version      int               `json:"version"`
	Environments []json.RawMessage `json:"environments"`
}

type loadedConfigEntry struct {
	cfg Config
	err error
}

// EnvironmentsConfigPath returns the path to environments.json inside agentDir.
func EnvironmentsConfigPath(agentDir string) string {
	return filepath.Join(agentDir, environmentsFileName)
}

func environmentsLockPath(agentDir string) string {
	return EnvironmentsConfigPath(agentDir) + ".lock"
}

func acquireEnvironmentsLock(agentDir string, createDir bool) (func(), error) {
	if !createDir {
		if _, err := os.Stat(agentDir); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return func() {}, os.ErrNotExist
			}
			return nil, fmt.Errorf("stat agent dir %s: %w", agentDir, err)
		}
	} else {
		if err := os.MkdirAll(agentDir, 0o700); err != nil {
			return nil, fmt.Errorf("create agent dir %s: %w", agentDir, err)
		}
	}
	lockPath := environmentsLockPath(agentDir)
	ctx, cancel := context.WithTimeout(context.Background(), environmentsLockTimeout)
	defer cancel()
	unlock, err := filelock.Acquire(ctx, lockPath)
	if err != nil {
		if !createDir && errors.Is(err, os.ErrPermission) {
			return func() {}, nil
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	return unlock, nil
}

// LoadConfigs loads persisted environment configurations from agentDir/environments.json.
// If the file does not exist, it returns nil, nil.
func LoadConfigs(agentDir string) ([]Config, error) {
	entries, err := loadConfigsLenient(agentDir)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]Config, 0, len(entries))
	for _, entry := range entries {
		if entry.err != nil {
			return nil, entry.err
		}
		out = append(out, entry.cfg)
	}
	return out, nil
}

func loadConfigsLenient(agentDir string) ([]loadedConfigEntry, error) {
	agentDir = strings.TrimSpace(agentDir)
	if agentDir == "" {
		return nil, nil
	}
	unlock, lockErr := acquireEnvironmentsLock(agentDir, false)
	if lockErr != nil {
		if errors.Is(lockErr, os.ErrNotExist) {
			return nil, nil
		}
		return nil, lockErr
	}
	defer unlock()

	path := EnvironmentsConfigPath(agentDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var file rawEnvironmentsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	out := make([]loadedConfigEntry, 0, len(file.Environments))
	for idx, raw := range file.Environments {
		var cfg Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			// Best-effort extraction of basic metadata so NewManager can expose
			// a broken entry with StatusError if it has a valid ID.
			var stub struct {
				ID          string     `json:"id"`
				Name        string     `json:"name"`
				Description string     `json:"description"`
				Driver      DriverKind `json:"driver"`
			}
			_ = json.Unmarshal(raw, &stub)
			out = append(out, loadedConfigEntry{
				cfg: Config{
					ID:          strings.TrimSpace(stub.ID),
					Name:        stub.Name,
					Description: stub.Description,
					Driver:      stub.Driver,
				},
				err: fmt.Errorf("parse environment entry #%d in %s: %w", idx, path, err),
			})
			continue
		}
		c := cfg.Clone()
		c.ID = strings.TrimSpace(c.ID)
		clearDerivedSecretFlags(&c)
		if err := c.Validate(); err != nil {
			out = append(out, loadedConfigEntry{
				cfg: c,
				err: fmt.Errorf("invalid environment %q in %s: %w", c.ID, path, err),
			})
			continue
		}
		out = append(out, loadedConfigEntry{cfg: c})
	}
	return out, nil
}

// SaveConfigs atomically writes configs to agentDir/environments.json with 0600 permissions,
// guarded by a cross-process kernel file lock on environments.json.lock.
func SaveConfigs(agentDir string, configs []Config) error {
	agentDir = strings.TrimSpace(agentDir)
	if agentDir == "" {
		return nil
	}
	unlock, err := acquireEnvironmentsLock(agentDir, true)
	if err != nil {
		return err
	}
	defer unlock()

	cleaned := make([]Config, 0, len(configs))
	for _, cfg := range configs {
		c := cfg.Clone()
		c.ID = strings.TrimSpace(c.ID)
		clearDerivedSecretFlags(&c)
		cleaned = append(cleaned, c)
	}
	sort.Slice(cleaned, func(i, j int) bool {
		return cleaned[i].ID < cleaned[j].ID
	})

	payload, err := json.MarshalIndent(environmentsFile{
		Version:      environmentsVersion,
		Environments: cleaned,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode environments config: %w", err)
	}
	payload = append(payload, '\n')
	return fileio.WritePrivate(EnvironmentsConfigPath(agentDir), payload)
}

type rawConfigRecord struct {
	id  string
	raw json.RawMessage
}

func readRawEnvironmentsLocked(agentDir string) ([]rawConfigRecord, bool, error) {
	path := EnvironmentsConfigPath(agentDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, true, nil
	}
	var file rawEnvironmentsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, true, fmt.Errorf("parse %s: %w", path, err)
	}
	records := make([]rawConfigRecord, 0, len(file.Environments))
	for _, raw := range file.Environments {
		var stub struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &stub)
		id := strings.TrimSpace(stub.ID)
		if ValidateID(id) != nil {
			// Prune unmanageable entries with invalid IDs on rewrite.
			continue
		}
		if id == LocalID {
			var localCfg Config
			if err := json.Unmarshal(raw, &localCfg); err != nil {
				continue
			}
			localCfg.ID = strings.TrimSpace(localCfg.ID)
			clearDerivedSecretFlags(&localCfg)
			if err := localCfg.Validate(); err != nil {
				// Never retain a corrupted override of the built-in local env.
				continue
			}
		}
		records = append(records, rawConfigRecord{
			id:  id,
			raw: append(json.RawMessage(nil), raw...),
		})
	}
	return records, true, nil
}

func encodeRawEnvironments(records []rawConfigRecord) ([]byte, error) {
	sort.SliceStable(records, func(i, j int) bool {
		return records[i].id < records[j].id
	})
	raws := make([]json.RawMessage, len(records))
	for i, rec := range records {
		raws[i] = rec.raw
	}
	payload, err := json.MarshalIndent(rawEnvironmentsFile{
		Version:      environmentsVersion,
		Environments: raws,
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode environments config: %w", err)
	}
	return append(payload, '\n'), nil
}

// UpsertConfigOnDisk acquires the cross-process environments file lock, reloads
// the latest on-disk environments.json, applies ONLY cfg's upsert by ID (leaving
// other IDs untouched), and atomically writes the merged file with 0600 mode.
func UpsertConfigOnDisk(agentDir string, cfg Config) error {
	return writeConfigOnDisk(agentDir, cfg, upsertConfig, "")
}

var ErrWorkerIDTaken = errors.New("worker id already registered")

type configWrite uint8

const (
	upsertConfig configWrite = iota
	createWorker
	registerWorker
	rotateWorker
	revokeWorker
)

// Check the disk copy under the same lock as the write. Other processes may
// have registered a device or rotated a token since this manager was opened.
func writeConfigOnDisk(agentDir string, cfg Config, mode configWrite, previousHash string) error {
	agentDir = strings.TrimSpace(agentDir)
	if agentDir == "" {
		return nil
	}
	c := cfg.Clone()
	c.ID = strings.TrimSpace(c.ID)
	clearDerivedSecretFlags(&c)
	if err := c.Validate(); err != nil {
		return err
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode environment %q: %w", c.ID, err)
	}

	unlock, err := acquireEnvironmentsLock(agentDir, true)
	if err != nil {
		return err
	}
	defer unlock()

	records, _, err := readRawEnvironmentsLocked(agentDir)
	if err != nil {
		return err
	}
	merged := make([]rawConfigRecord, 0, len(records)+1)
	found := false
	for _, rec := range records {
		if rec.id == c.ID {
			found = true
			switch mode {
			case createWorker, registerWorker:
				return ErrWorkerIDTaken
			case rotateWorker, revokeWorker:
				var current Config
				if json.Unmarshal(rec.raw, &current) != nil || current.Driver != DriverWorker {
					return ErrAccessDenied
				}
				if current.Worker == nil {
					current.Worker = &WorkerConfig{}
				}
				if current.Worker.TokenHash != previousHash {
					return ErrAccessDenied
				}
				if mode == rotateWorker {
					continue
				}
				current.Worker.TokenHash = ""
				clearDerivedSecretFlags(&current)
				encoded, err = json.Marshal(current)
				if err != nil {
					return err
				}
			}
			continue
		}
		merged = append(merged, rec)
	}
	if (mode == revokeWorker || mode == rotateWorker) && !found {
		return ErrAccessDenied
	}
	merged = append(merged, rawConfigRecord{id: c.ID, raw: encoded})

	payload, err := encodeRawEnvironments(merged)
	if err != nil {
		return err
	}
	return fileio.WritePrivate(EnvironmentsConfigPath(agentDir), payload)
}

// DeleteConfigOnDisk acquires the cross-process environments file lock, reloads
// the latest on-disk environments.json, removes ONLY entries matching id
// (leaving other IDs untouched), and atomically writes the merged file.
func DeleteConfigOnDisk(agentDir, id string) error {
	return deleteConfigOnDisk(agentDir, id, "")
}

func matchesRegistration(c Config, hash string) bool {
	return c.Driver == DriverWorker && c.Worker != nil && c.Worker.TokenHash == hash &&
		c.Name == c.ID && c.Description == "" && c.DefaultCWD == "" && len(c.Worker.AllowedRoots) == 0 &&
		c.ShellPath == "" && c.CommandPrefix == "" && len(c.Env) == 0
}

func deleteConfigOnDisk(agentDir, id, registrationHash string) error {
	agentDir = strings.TrimSpace(agentDir)
	id = strings.TrimSpace(id)
	if agentDir == "" || id == "" {
		return nil
	}
	if _, err := os.Stat(agentDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat agent dir %s: %w", agentDir, err)
	}
	unlock, err := acquireEnvironmentsLock(agentDir, true)
	if err != nil {
		return err
	}
	defer unlock()

	records, exists, err := readRawEnvironmentsLocked(agentDir)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	merged := make([]rawConfigRecord, 0, len(records))
	removed := false
	for _, rec := range records {
		if rec.id == id {
			if registrationHash != "" {
				var current Config
				if json.Unmarshal(rec.raw, &current) != nil || !matchesRegistration(current, registrationHash) {
					return ErrAccessDenied
				}
			}
			removed = true
			continue
		}
		merged = append(merged, rec)
	}
	if !removed {
		return nil
	}

	payload, err := encodeRawEnvironments(merged)
	if err != nil {
		return err
	}
	return fileio.WritePrivate(EnvironmentsConfigPath(agentDir), payload)
}

func clearDerivedSecretFlags(c *Config) {
	if c.SSH != nil {
		c.SSH.HasPassword = false
	}
	if c.Worker != nil {
		c.Worker.HasToken = false
	}
}

// GenerateToken creates a cryptographically random worker pairing token.
func GenerateToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return "piw_" + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// HashToken hashes a plaintext pairing token using SHA-256.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyToken checks whether token matches storedHash in constant time.
func VerifyToken(token, storedHash string) bool {
	if token == "" || storedHash == "" {
		return false
	}
	computed := HashToken(token)
	return subtle.ConstantTimeCompare([]byte(computed), []byte(storedHash)) == 1
}
