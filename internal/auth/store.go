package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"unicode/utf8"
)

func (s *Store) Read(ctx context.Context, provider string) (Credential, bool, error) {
	if !validProviderID(provider) {
		return Credential{}, false, failure(KindInvalid, "read credential", provider, nil)
	}
	if cause := context.Cause(ctx); cause != nil {
		return Credential{}, false, failure(KindCancelled, "read credential", provider, cause)
	}
	release, err := s.acquireLocal(ctx, "read credential", provider)
	if err != nil {
		return Credential{}, false, err
	}
	defer release()
	root, exists, err := s.readRoot()
	if err != nil || !exists {
		return Credential{}, false, err
	}
	raw, ok := root[provider]
	if !ok {
		return Credential{}, false, nil
	}
	credential, err := parseCredential(raw, provider)
	return credential, err == nil, err
}

func (s *Store) List(ctx context.Context) ([]Info, error) {
	if cause := context.Cause(ctx); cause != nil {
		return nil, failure(KindCancelled, "list credentials", "", cause)
	}
	release, err := s.acquireLocal(ctx, "list credentials", "")
	if err != nil {
		return nil, err
	}
	defer release()
	root, exists, err := s.readRoot()
	if err != nil || !exists {
		return nil, err
	}
	result := make([]Info, 0, len(root))
	for provider, raw := range root {
		credential, err := parseCredential(raw, provider)
		if err != nil {
			return nil, err
		}
		result = append(result, Info{ProviderID: provider, Type: credential.Type})
	}
	sort.Slice(result, func(left, right int) bool { return result[left].ProviderID < result[right].ProviderID })
	return result, nil
}

func (s *Store) SetAPIKey(ctx context.Context, provider, key string, environment map[string]string) error {
	if !validProviderID(provider) || !validAPIKey(key) {
		return failure(KindInvalid, "set credential", provider, nil)
	}
	for name, value := range environment {
		if !validEnvironmentName(name) || !utf8Valid(value) {
			return failure(KindInvalid, "set credential", provider, nil)
		}
	}
	encoded, err := json.Marshal(struct {
		Type string            `json:"type"`
		Key  string            `json:"key"`
		Env  map[string]string `json:"env,omitempty"`
	}{"api_key", key, cloneEnv(environment)})
	if err != nil {
		return failure(KindInvalid, "set credential", provider, err)
	}
	return s.mutate(ctx, "set credential", provider, func(root map[string]json.RawMessage) (bool, error) { root[provider] = encoded; return true, nil })
}

// SetOAuth stores an already validated OpenAI Codex credential. It is used by
// login only; refresh uses ModifyOAuth so the expiry check and rotation share
// the durable lock.
func (s *Store) SetOAuth(ctx context.Context, provider string, credential OAuthCredential) error {
	if !validProviderID(provider) {
		return failure(KindInvalid, "set OAuth credential", provider, nil)
	}
	encoded, err := encodeOAuthCredential(credential, provider)
	if err != nil {
		return err
	}
	return s.mutate(ctx, "set OAuth credential", provider, func(root map[string]json.RawMessage) (bool, error) { root[provider] = encoded; return true, nil })
}

// ModifyOAuth runs fn while holding both auth-store locks. A returned persist
// false keeps the exact current raw record, including future fields. Any fn or
// durable-write error leaves the old credential on disk untouched.
func (s *Store) ModifyOAuth(ctx context.Context, provider string, fn func(OAuthCredential) (next OAuthCredential, persist bool, err error)) (OAuthCredential, bool, error) {
	if !validProviderID(provider) || fn == nil {
		return OAuthCredential{}, false, failure(KindInvalid, "modify OAuth credential", provider, nil)
	}
	releaseLocal, err := s.acquireLocal(ctx, "modify OAuth credential", provider)
	if err != nil {
		return OAuthCredential{}, false, err
	}
	defer releaseLocal()
	if err := os.MkdirAll(lockPathParent(s.path), 0o700); err != nil {
		return OAuthCredential{}, false, failure(KindIO, "modify OAuth credential", provider, err)
	}
	release, err := s.acquireFileLock(ctx)
	if err != nil {
		return OAuthCredential{}, false, err
	}
	defer release()
	root, exists, err := s.readRoot()
	if err != nil {
		return OAuthCredential{}, false, err
	}
	if !exists {
		return OAuthCredential{}, false, nil
	}
	raw, exists := root[provider]
	if !exists {
		return OAuthCredential{}, false, nil
	}
	current, err := parseCredential(raw, provider)
	if err != nil {
		return OAuthCredential{}, false, err
	}
	if current.Type != "oauth" {
		return OAuthCredential{}, false, failure(KindUnsupported, "modify OAuth credential", provider, ErrCredentialType)
	}
	next, persist, err := fn(current.OAuth)
	if err != nil {
		return OAuthCredential{}, false, err
	}
	if !persist {
		return current.OAuth, true, nil
	}
	// A token endpoint may add metadata, but it is not authoritative for
	// unrelated auth.json future fields. Preserve those across rotation.
	next.Extra = mergeOAuthExtra(current.OAuth.Extra, next.Extra)
	encoded, err := encodeOAuthCredential(next, provider)
	if err != nil {
		return OAuthCredential{}, false, err
	}
	root[provider] = encoded
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return OAuthCredential{}, false, failure(KindIO, "modify OAuth credential", provider, err)
	}
	if err := s.atomicWrite(append(data, '\n'), "modify OAuth credential", provider); err != nil {
		return OAuthCredential{}, false, err
	}
	return next, true, nil
}

func mergeOAuthExtra(current, next map[string]json.RawMessage) map[string]json.RawMessage {
	if len(current) == 0 && len(next) == 0 {
		return nil
	}
	merged := make(map[string]json.RawMessage, len(current)+len(next))
	for key, value := range current {
		merged[key] = append(json.RawMessage(nil), value...)
	}
	for key, value := range next {
		merged[key] = append(json.RawMessage(nil), value...)
	}
	return merged
}

func (s *Store) Delete(ctx context.Context, provider string) error {
	_, err := s.DeleteIfType(ctx, provider, "")
	return err
}

// DeleteIfType checks and removes the same stored credential under one lock.
func (s *Store) DeleteIfType(ctx context.Context, provider, expected string) (bool, error) {
	if !validProviderID(provider) {
		return false, failure(KindInvalid, "delete credential", provider, nil)
	}
	deleted := false
	err := s.mutate(ctx, "delete credential", provider, func(root map[string]json.RawMessage) (bool, error) {
		raw, ok := root[provider]
		if !ok {
			return false, nil
		}
		if expected != "" {
			current, err := parseCredential(raw, provider)
			if err != nil {
				return false, err
			}
			if current.Type != expected {
				return false, ErrCredentialType
			}
		}
		delete(root, provider)
		deleted = true
		return true, nil
	})
	return deleted && err == nil, err
}

func (s *Store) mutate(ctx context.Context, operation, provider string, change func(map[string]json.RawMessage) (bool, error)) error {
	if cause := context.Cause(ctx); cause != nil {
		return failure(KindCancelled, operation, provider, cause)
	}
	releaseLocal, err := s.acquireLocal(ctx, operation, provider)
	if err != nil {
		return err
	}
	defer releaseLocal()
	if err := os.MkdirAll(lockPathParent(s.path), 0o700); err != nil {
		return failure(KindIO, operation, provider, err)
	}
	release, err := s.acquireFileLock(ctx)
	if err != nil {
		return err
	}
	defer release()
	root, exists, err := s.readRoot()
	if err != nil {
		return err
	}
	if !exists {
		root = make(map[string]json.RawMessage)
	}
	if changed, err := change(root); err != nil || !changed {
		return err
	}
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return failure(KindIO, operation, provider, err)
	}
	encoded = append(encoded, '\n')
	return s.atomicWrite(encoded, operation, provider)
}

func (s *Store) readRoot() (map[string]json.RawMessage, bool, error) {
	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, failure(KindIO, "read auth file", "", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, failure(KindIO, "inspect auth file", "", err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, failure(KindInvalid, "read auth file", "", nil)
	}
	// File-mode admission is intentionally disabled for compatibility with
	// existing pi installations. Atomic writes still publish mode 0600.
	if info.Size() > s.maxFileBytes {
		return nil, false, failure(KindInvalid, "read auth file", "", nil)
	}
	data, err := io.ReadAll(io.LimitReader(file, s.maxFileBytes+1))
	if err != nil {
		return nil, false, failure(KindIO, "read auth file", "", err)
	}
	if int64(len(data)) > s.maxFileBytes {
		return nil, false, failure(KindInvalid, "read auth file", "", nil)
	}
	if !utf8.Valid(data) {
		return nil, false, failure(KindMalformed, "parse auth file", "", nil)
	}
	root, err := decodeObject(data)
	if err != nil {
		return nil, false, failure(KindMalformed, "parse auth file", "", err)
	}
	return root, true, nil
}

func (s *Store) atomicWrite(data []byte, operation, provider string) error {
	directory := filepath.Dir(s.path)
	temporary, err := os.CreateTemp(directory, ".auth.json-*")
	if err != nil {
		return failure(KindIO, operation, provider, err)
	}
	temporaryName := temporary.Name()
	completed := false
	defer func() {
		if !completed {
			_ = os.Remove(temporaryName)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return failure(KindPermission, operation, provider, err)
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return failure(KindIO, operation, provider, err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return failure(KindIO, operation, provider, err)
	}
	if err := temporary.Close(); err != nil {
		return failure(KindIO, operation, provider, err)
	}
	if s.beforeRename != nil {
		if err := s.beforeRename(); err != nil {
			return failure(KindIO, operation, provider, err)
		}
	}
	if err := os.Rename(temporaryName, s.path); err != nil {
		return failure(KindIO, operation, provider, err)
	}
	completed = true
	// Best-effort directory sync makes the rename as durable as the filesystem
	// allows. Windows cannot flush a directory handle, so it is ignored there.
	if directoryFile, err := os.Open(directory); err == nil {
		_ = directoryFile.Sync()
		_ = directoryFile.Close()
	}
	return nil
}
