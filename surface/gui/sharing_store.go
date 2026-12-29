package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/zalando/go-keyring"
)

// These are local permissions and launch preferences, independent of both
// the selected Workbench connection and the embedded Core's environments.
type ShareConfig struct {
	Endpoint    string   `json:"endpoint"`
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	CWD         string   `json:"cwd"`
	Roots       []string `json:"roots,omitempty"`
	ShellPath   string   `json:"shellPath"`
	AutoStart   bool     `json:"autoStart"`
}

type savedShare struct {
	ShareConfig
	Resume bool `json:"resume"`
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

func (s *SharingService) account(c ShareConfig) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s.directory+"\x00"+c.Endpoint+"\x00"+c.ID)))
}

var invalidDeviceID = regexp.MustCompile("[^a-z0-9._-]+")

func preferredID(name string) string {
	id := strings.Trim(invalidDeviceID.ReplaceAllString(strings.ToLower(name), "-"), "._-")
	if id == "" || id == env.LocalID {
		return "desktop"
	}
	return id[:min(len(id), 64)]
}

// Workbench has already canonicalised the server origin. Keep any deployment
// prefix and reject ambiguous addresses before associating them with a secret.
func checkShareIdentity(endpoint, id string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || strings.HasSuffix(endpoint, "/") {
		return errors.New("服务器地址无效")
	}
	if env.ValidateID(id) != nil || id == env.LocalID {
		return errors.New("执行环境 ID 无效")
	}
	return nil
}

func (c ShareConfig) validate() error {
	if err := checkShareIdentity(c.Endpoint, c.ID); err != nil {
		return err
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("请填写设备名称")
	}
	for _, path := range append([]string{c.CWD}, c.Roots...) {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("请填写本机目录的绝对路径 %q", path)
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("无法访问本机目录 %q", path)
		}
	}
	if len(c.Roots) > 0 {
		d := env.NewLocalDriverWithRoots(env.Config{ID: c.ID}, c.Roots)
		defer d.Close()
		if _, err := d.FileIO().Stat(context.Background(), c.CWD); err != nil {
			return errors.New("默认工作目录必须位于允许的根目录内")
		}
	}
	if c.ShellPath != "" {
		fi, err := os.Stat(c.ShellPath)
		if !filepath.IsAbs(c.ShellPath) || err != nil || !fi.Mode().IsRegular() {
			return errors.New("请填写本机 Shell 的可执行文件路径")
		}
	}
	return nil
}

func (s *SharingService) load() error {
	b, err := os.ReadFile(filepath.Join(s.directory, "desktop-shares.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var rows []savedShare
	if err := json.Unmarshal(b, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		if err := checkShareIdentity(row.Endpoint, row.ID); err != nil {
			return err
		}
		if _, ok := s.saved[row.Endpoint]; ok {
			return errors.New("服务器共享配置重复")
		}
		s.saved[row.Endpoint] = row
	}
	return nil
}

func (s *SharingService) persist() error {
	if s.loadErr != nil {
		return s.loadErr
	}
	rows := make([]savedShare, 0, len(s.saved))
	for _, ep := range s.endpoints() {
		rows = append(rows, s.saved[ep])
	}
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Join(s.directory, "desktop-shares.json"), append(data, '\n'))
}

func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	local := env.NewLocalDriver(env.Config{ID: env.LocalID})
	defer local.Close()
	return local.FileIO().WriteAtomic(context.Background(), path, bytes.NewReader(data), 0600)
}
