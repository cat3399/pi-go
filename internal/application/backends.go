package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/fileio"
)

// BackendSettings belong to the host user. Defaults apply only at creation.
type BackendSettings struct {
	Enabled      bool     `json:"enabled"`
	DefaultModel string   `json:"defaultModel,omitempty"`
	Executable   string   `json:"executable,omitempty"`
	Arguments    []string `json:"arguments,omitempty"`
}

type BackendInfo struct {
	ID, Name, Path, LoginCommand, LoginStatus string
	RemoteDelete                              bool
	Settings                                  BackendSettings
}

type BackendModel struct {
	ID, Name string
	Levels   []string
}

type BackendLogin struct{ ID, Name string }
type BackendProbe struct {
	LoginStatus  string
	Version      string
	LoadSession  bool
	Capabilities acp.Capabilities
	Logins       []BackendLogin
	Models       []BackendModel
	ModelError   string
}

func adapterFor(id string) (acp.Adapter, error) {
	for _, a := range acp.Adapters() {
		if a.ID == id {
			return a, nil
		}
	}
	return acp.Adapter{}, fmt.Errorf("未知的 Agent 后端 %q", id)
}

func (s *Service) backendDir() string { return filepath.Join(s.paths.AgentDir, "external-agents") }
func (s *Service) backendSettings(id string) (BackendSettings, error) {
	if _, err := adapterFor(id); err != nil {
		return BackendSettings{}, err
	}
	var settings BackendSettings
	data, err := os.ReadFile(filepath.Join(s.backendDir(), id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &settings)
	}
	return settings, err
}

func (s *Service) loginStatus(id string) string {
	status, _ := s.backendStatus.Load(id)
	text, _ := status.(string)
	return text
}

func (s *Service) observeLogin(id string, err error) {
	var rpc *acp.RPCError
	if errors.As(err, &rpc) && rpc.Code == -32000 {
		s.backendStatus.Store(id, "required")
	}
}

func (s *Service) ListBackends() ([]BackendInfo, error) {
	result := []BackendInfo{}
	for _, a := range acp.Adapters() {
		settings, err := s.backendSettings(a.ID)
		if err != nil {
			return nil, err
		}
		program, _ := a.Resolve(settings.Executable, settings.Arguments)
		result = append(result, BackendInfo{ID: a.ID, Name: a.Name, Path: program.Path, LoginCommand: a.Login, LoginStatus: s.loginStatus(a.ID), RemoteDelete: a.RemoteDelete, Settings: settings})
	}
	return result, nil
}

func (s *Service) SaveBackend(id string, settings BackendSettings) error {
	a, err := adapterFor(id)
	if err != nil {
		return err
	}
	settings.Executable = strings.TrimSpace(settings.Executable)
	settings.DefaultModel = strings.TrimSpace(settings.DefaultModel)
	if settings.Executable != "" && (!filepath.IsAbs(settings.Executable) || strings.TrimSuffix(strings.ToLower(filepath.Base(settings.Executable)), ".exe") != a.Binary) {
		return fmt.Errorf("请填写 %s 的绝对路径", a.Binary)
	}
	// Extra arguments are passed directly to the registered executable.
	for _, arg := range settings.Arguments {
		if arg == "" || strings.ContainsAny(arg, "\x00\r\n") {
			return errors.New("无效的启动参数")
		}
	}
	if settings.Enabled {
		if _, err := a.Resolve(settings.Executable, settings.Arguments); err != nil {
			return err
		}
	}
	if err := saveBackendJSON(filepath.Join(s.backendDir(), a.ID+".json"), settings); err != nil {
		return err
	}
	s.publishConfiguration("", true, false)
	return nil
}

func saveBackendJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return fileio.WritePrivate(path, data)
}

// ProbeBackend never opens a conversation or sends a prompt. Account login
// uses the Agent's advertised interactive flow only on explicit request.
func (s *Service) ProbeBackend(ctx context.Context, id, login string) (BackendProbe, error) {
	var probe BackendProbe
	a, err := adapterFor(id)
	if err != nil {
		return probe, err
	}
	settings, err := s.backendSettings(id)
	if err != nil {
		return probe, err
	}
	p, err := a.Resolve(settings.Executable, settings.Arguments)
	if err != nil {
		return probe, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	c, h, err := acp.Connect(ctx, p, s.DefaultCWD(), nil)
	if err != nil {
		return probe, err
	}
	defer c.Close()
	probe.Version = h.AgentInfo.Version
	probe.LoadSession = h.AgentCapabilities.LoadSession
	probe.Capabilities = a.Capabilities(h)
	for _, m := range h.AuthMethods {
		if (m.Type == "" || m.Type == "agent") && a.ID == "antigravity" && strings.HasPrefix(m.ID, "oauth-") {
			probe.Logins = append(probe.Logins, BackendLogin{m.ID, m.Name})
		}
	}
	if login != "" {
		supported := false
		for _, l := range probe.Logins {
			if login == l.ID {
				supported = true
			}
		}
		if !supported {
			return probe, fmt.Errorf("请在主机运行 %s", a.Login)
		}
		if err := c.Call(ctx, "authenticate", map[string]string{"methodId": login}, nil); err != nil {
			s.observeLogin(id, err)
			return probe, err
		}
		s.backendStatus.Store(id, "authenticated")
	}
	probe.LoginStatus = s.loginStatus(id)
	models, err := a.Models(ctx, p, s.DefaultCWD())
	if err != nil {
		probe.ModelError = err.Error()
	}
	for _, m := range models {
		probe.Models = append(probe.Models, BackendModel{m.ID, m.Name, m.Levels})
	}
	return probe, nil
}

// The registered session id is independent of ACP's opaque id. No transcript
// or authentication data is written here.
type backendBinding struct {
	Info                   SessionInfo
	RemoteID, Model, Level string
	Revision               uint64
	Renamed                bool
}

func (s *Service) bindingPath(id string) string {
	return filepath.Join(s.backendDir(), "sessions", id+".json")
}

func (s *Service) runtimePromptPath(id string) string {
	return filepath.Join(s.backendDir(), "runtime", id+".md")
}

func (s *Service) acpScratchDir(envID string, style env.PathStyle, remoteCWD string) string {
	normEnv := env.NormalizeID(envID)
	if style == "" {
		style = s.envPathStyleNoIO(normEnv, remoteCWD)
	}
	return filepath.Join(s.paths.AgentDir, "acp-scratch", env.EncodePathBucket(normEnv, style, remoteCWD))
}

func backendID(id string) bool {
	if !strings.HasPrefix(id, "acp-") || (len(id) < 30 || len(id) > 80) {
		return false
	}
	for _, r := range id[4:] {
		if !(r >= 'A' && r <= 'Z' || r >= '2' && r <= '7') {
			return false
		}
	}
	return true
}

func (s *Service) binding(id string) (backendBinding, error) {
	var b backendBinding
	if !backendID(id) {
		return b, os.ErrNotExist
	}
	data, err := os.ReadFile(s.bindingPath(id))
	if err != nil {
		return b, err
	}
	if err = json.Unmarshal(data, &b); err != nil {
		return b, err
	}
	if b.Info.ID != id || b.RemoteID == "" {
		return b, errors.New("外部对话绑定无效")
	}
	b.Info.EnvironmentID = env.NormalizeID(b.Info.EnvironmentID)
	_, err = adapterFor(b.Info.Backend)
	return b, err
}

func (s *Service) backendSessions() ([]SessionInfo, error) {
	if s.nativeOnly {
		return nil, nil
	}
	dir, err := os.ReadDir(filepath.Join(s.backendDir(), "sessions"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := make([]SessionInfo, 0, len(dir))
	for _, entry := range dir {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !backendID(id) {
			continue
		}
		b, err := s.binding(id)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, b.Info)
	}
	return result, nil
}
