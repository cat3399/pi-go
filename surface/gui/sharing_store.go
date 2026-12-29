package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cat3399/pi-go/internal/fileio"
	"github.com/zalando/go-keyring"
)

// The settings file never contains credentials. Each credential is scoped
// to the local profile, remote server and assigned device ID.
type shareStore struct {
	directory string
	vault     shareVault
}

type shareVault interface {
	Set(service, user, password string) error
	Get(service, user string) (string, error)
	Delete(service, user string) error
}

type systemVault struct{}

func (systemVault) Set(service, user, password string) error {
	return keyring.Set(service, user, password)
}
func (systemVault) Get(service, user string) (string, error) { return keyring.Get(service, user) }
func (systemVault) Delete(service, user string) error        { return keyring.Delete(service, user) }

const shareKeyring = "pi-go.desktop.worker"

func (s shareStore) account(c ShareConfig) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s.directory+"\x00"+c.Endpoint+"\x00"+c.ID)))
}

func (s shareStore) token(c ShareConfig) (string, error) {
	token, err := s.vault.Get(shareKeyring, s.account(c))
	if err != nil || token == "" {
		return "", errors.New("无法读取系统凭据，请检查凭据库或重新配对")
	}
	return token, nil
}

func (s shareStore) forget(c ShareConfig) error {
	err := s.vault.Delete(shareKeyring, s.account(c))
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

func (s shareStore) remember(c ShareConfig, token string) error {
	if err := s.vault.Set(shareKeyring, s.account(c), token); err != nil {
		return fmt.Errorf("无法保存系统凭据 (%w)", err)
	}
	if value, err := s.token(c); err != nil || value != token {
		return errors.Join(errors.New("无法验证系统凭据，请检查凭据库"), s.forget(c))
	}
	return nil
}

func (s shareStore) load() ([]savedShare, error) {
	b, err := os.ReadFile(filepath.Join(s.directory, "desktop-shares.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []savedShare
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if err := row.checkIdentity(); err != nil {
			return nil, err
		}
		if seen[row.Endpoint] {
			return nil, errors.New("服务器共享配置重复")
		}
		seen[row.Endpoint] = true
	}
	return rows, nil
}

func (s shareStore) save(rows []savedShare) error {
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.directory, 0700); err != nil {
		return err
	}
	return fileio.WritePrivate(filepath.Join(s.directory, "desktop-shares.json"), append(data, '\n'))
}
