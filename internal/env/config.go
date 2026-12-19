package env

import (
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
)

const (
	environmentsFileName = "environments.json"
	environmentsVersion  = 1
)

type environmentsFile struct {
	Version      int      `json:"version"`
	Environments []Config `json:"environments"`
}

// EnvironmentsConfigPath returns the path to environments.json inside agentDir.
func EnvironmentsConfigPath(agentDir string) string {
	return filepath.Join(agentDir, environmentsFileName)
}

// LoadConfigs loads persisted environment configurations from agentDir/environments.json.
// If the file does not exist, it returns nil, nil.
func LoadConfigs(agentDir string) ([]Config, error) {
	if strings.TrimSpace(agentDir) == "" {
		return nil, nil
	}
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
	var file environmentsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	out := make([]Config, 0, len(file.Environments))
	for _, cfg := range file.Environments {
		c := cfg.Clone()
		c.ID = strings.TrimSpace(c.ID)
		clearDerivedSecretFlags(&c)
		if err := c.Validate(); err != nil {
			return nil, fmt.Errorf("invalid environment %q in %s: %w", c.ID, path, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// SaveConfigs atomically writes configs to agentDir/environments.json with 0600 permissions.
func SaveConfigs(agentDir string, configs []Config) error {
	if strings.TrimSpace(agentDir) == "" {
		return nil
	}
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return fmt.Errorf("create agent dir %s: %w", agentDir, err)
	}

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

	target := EnvironmentsConfigPath(agentDir)
	tmp, err := os.CreateTemp(agentDir, ".environments.json.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename config into place: %w", err)
	}
	cleanup = false
	return nil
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
