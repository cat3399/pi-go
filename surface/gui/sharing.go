package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cat3399/pi-go/internal/env"
	wails "github.com/wailsapp/wails/v3/pkg/application"
	"github.com/zalando/go-keyring"
)

type ShareStatus struct {
	ShareConfig
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type shareConnection struct {
	state, message string
}

type SharingSnapshot struct {
	Devices        []ShareStatus `json:"devices"`
	PreferredID    string        `json:"preferredId"`
	DeviceName     string        `json:"deviceName"`
	LoginStart     bool          `json:"loginStart"`
	LoginSupported bool          `json:"loginSupported"`
}

// Worker callbacks publish to their own run, never to a replacement. Stop
// can therefore join a worker under the command lock without a callback cycle.
type shareRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	status atomic.Pointer[shareConnection]
}

type SharingService struct {
	mu         sync.Mutex
	ctx        context.Context
	directory  string
	home, name string
	vault      shareVault
	saved      map[string]savedShare
	runs       map[string]*shareRun
	loadErr    error
	closed     bool
	changed    chan struct{}
}

func newSharingService(directory string) *SharingService {
	name, _ := os.Hostname()
	name = strings.TrimSuffix(name, ".local")
	if name == "" {
		name = "Desktop"
	}
	home, _ := os.UserHomeDir()
	return &SharingService{
		directory: directory, name: name, home: home, vault: systemVault{},
		saved: make(map[string]savedShare), runs: make(map[string]*shareRun),
		changed: make(chan struct{}, 1),
	}
}

func (s *SharingService) ServiceStartup(ctx context.Context, _ wails.ServiceOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = ctx
	s.loadErr = s.load()
	if s.loadErr == nil {
		for _, row := range s.saved {
			if row.AutoStart && row.Resume {
				s.launch(row.ShareConfig)
			}
		}
	}
	s.notify()
	return nil // A failed credential store must not prevent opening the app.
}

func (s *SharingService) ServiceShutdown() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, run := range s.runs {
		run.cancel()
	}
	for ep := range s.runs {
		s.stop(ep)
	}
	return nil
}

func (s *SharingService) notify() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *SharingService) endpoints() []string { return slices.Sorted(maps.Keys(s.saved)) }

func (s *SharingService) Snapshot() (SharingSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return SharingSnapshot{}, s.loadErr
	}
	out := SharingSnapshot{
		Devices:     make([]ShareStatus, 0, len(s.saved)),
		PreferredID: preferredID(s.name), DeviceName: s.name,
		LoginStart:     loginStartEnabled(s.directory),
		LoginSupported: runtime.GOOS == "darwin" || runtime.GOOS == "windows",
	}
	for _, ep := range s.endpoints() {
		status := ShareStatus{ShareConfig: s.saved[ep].ShareConfig, State: "paused"}
		if run := s.runs[ep]; run != nil {
			current := run.status.Load()
			status.State, status.Error = current.state, current.message
		}
		out.Devices = append(out.Devices, status)
	}
	return out, nil
}

var shareHTTP = &http.Client{
	// Worker credentials belong to exactly one server.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       15 * time.Second,
}

func (s *SharingService) launch(c ShareConfig) {
	s.stop(c.Endpoint)
	ctx, cancel := context.WithCancel(s.ctx)
	run := &shareRun{cancel: cancel, done: make(chan struct{})}
	s.runs[c.Endpoint] = run
	update := func(state, message string) {
		run.status.Store(&shareConnection{state, message})
		s.notify()
	}
	update("connecting", "")
	go func() {
		defer close(run.done)
		defer cancel()
		if err := c.validate(); err != nil {
			update("error", err.Error())
			return
		}
		token, err := s.vault.Get(shareKeyring, s.account(c))
		if err != nil || token == "" {
			update("error", "无法读取系统凭据，请解锁凭据库或重新配对")
			return
		}
		url := "ws" + strings.TrimPrefix(c.Endpoint, "http") + "/api/v1/environments/worker-ws"
		err = env.RunWorkerClient(ctx, env.WorkerClientOptions{
			HubURL: url, Token: token, ID: c.ID, Name: c.Name, Description: c.Description,
			DefaultCWD: c.CWD, AllowedRoots: c.Roots, ShellPath: c.ShellPath, HTTPClient: shareHTTP,
			OnConnected: func() { update("online", "") },
			OnDisconnected: func(err error) {
				if ctx.Err() == nil {
					update("reconnecting", "连接中断，正在自动重试")
				}
			},
		})
		if ctx.Err() == nil && err != nil {
			update("error", "服务器拒绝了配对，请检查服务器地址或重新配对")
		}
	}()
}

func (s *SharingService) stop(ep string) {
	if run := s.runs[ep]; run != nil {
		run.cancel()
		<-run.done
		delete(s.runs, ep)
	}
}

func (s *SharingService) Pair(endpoint, id, token string, registered bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := checkShareIdentity(endpoint, id); err != nil {
		return err
	}
	if !strings.HasPrefix(token, "piw_") || strings.ContainsAny(token, " \r\n\t") {
		return errors.New("配对令牌无效")
	}
	// Only newly allocated identities may be rolled back on local failure.
	err := s.savePairing(endpoint, id, token)
	if registered && err != nil && s.saved[endpoint].ID != id {
		err = errors.Join(err, revokeShare(s.ctx, endpoint, token))
	}
	return err
}

func (s *SharingService) savePairing(endpoint, id, token string) error {
	if s.closed {
		return context.Canceled
	}
	if s.loadErr != nil {
		return s.loadErr
	}
	if _, exists := s.saved[endpoint]; exists {
		return errors.New("此服务器已经配对，请先解除原有配对")
	}
	c := ShareConfig{Endpoint: endpoint, ID: id, Name: s.name, CWD: s.home, AutoStart: true}
	if err := c.validate(); err != nil {
		return err
	}
	key := s.account(c)
	if err := s.vault.Set(shareKeyring, key, token); err != nil {
		return fmt.Errorf("无法保存到系统凭据库，请先解锁或启用凭据库 (%w)", err)
	}
	if read, err := s.vault.Get(shareKeyring, key); err != nil || read != token {
		_ = s.vault.Delete(shareKeyring, key)
		return errors.New("无法验证系统凭据，请检查凭据库")
	}
	s.saved[endpoint] = savedShare{ShareConfig: c, Resume: true}
	if err := s.persist(); err != nil {
		delete(s.saved, endpoint)
		_ = s.vault.Delete(shareKeyring, key)
		return err
	}
	s.launch(c)
	return nil
}

func (s *SharingService) SetEnabled(endpoint string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return context.Canceled
	}
	row, ok := s.saved[endpoint]
	if !ok {
		return errors.New("尚未配对此服务器")
	}
	if !enabled {
		s.stop(endpoint)
		s.notify()
	}
	old := row
	row.Resume = enabled && row.AutoStart
	s.saved[endpoint] = row
	if err := s.persist(); err != nil {
		s.saved[endpoint] = old
		return err
	}
	if enabled && !s.active(endpoint) {
		s.launch(row.ShareConfig)
	}
	return nil
}

func (s *SharingService) active(ep string) bool {
	run := s.runs[ep]
	return run != nil && run.status.Load().state != "error"
}

func (s *SharingService) Update(c ShareConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return context.Canceled
	}
	old, ok := s.saved[c.Endpoint]
	if !ok || old.ID != c.ID {
		return errors.New("配对已更改，请刷新")
	}
	if err := c.validate(); err != nil {
		return err
	}
	active := s.active(c.Endpoint)
	s.saved[c.Endpoint] = savedShare{ShareConfig: c, Resume: active && c.AutoStart}
	if err := s.persist(); err != nil {
		s.saved[c.Endpoint] = old
		return err
	}
	if old.Name != c.Name || old.CWD != c.CWD || old.Description != c.Description || old.ShellPath != c.ShellPath || !slices.Equal(old.Roots, c.Roots) {
		if active {
			s.launch(c)
		} else {
			s.stop(c.Endpoint)
		}
	}
	s.notify()
	return nil
}

// Unpair always stops execution first. A network failure leaves the credential
// available for retry, unless the user explicitly chooses local removal.
func (s *SharingService) Unpair(endpoint string, localOnly bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return context.Canceled
	}
	row, ok := s.saved[endpoint]
	if !ok {
		return nil
	}
	s.stop(endpoint)
	s.notify()
	row.Resume = false
	s.saved[endpoint] = row
	if err := s.persist(); err != nil {
		return err
	}
	key := s.account(row.ShareConfig)
	if !localOnly {
		token, err := s.vault.Get(shareKeyring, key)
		if err != nil {
			return errors.New("无法读取系统凭据，未撤销服务器授权")
		}
		if err := revokeShare(s.ctx, endpoint, token); err != nil {
			return err
		}
	}
	if err := s.vault.Delete(shareKeyring, key); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("清除系统凭据失败 (%w)", err)
	}
	delete(s.saved, endpoint)
	if err := s.persist(); err != nil {
		s.saved[endpoint] = row
		return err
	}
	return nil
}

func revokeShare(ctx context.Context, endpoint, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/api/v1/environments/worker-revoke", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := shareHTTP.Do(req)
	if err != nil {
		return errors.New("无法连接服务器撤销令牌，请稍后重试")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("服务器未确认撤销令牌 (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func (s *SharingService) ChooseDirectory() (string, error) {
	return wails.Get().Dialog.OpenFile().CanChooseDirectories(true).CanChooseFiles(false).PromptForSingleSelection()
}

func (s *SharingService) SetLoginStart(enabled bool) error {
	if err := setLoginStart(s.directory, enabled); err != nil {
		return err
	}
	s.notify()
	return nil
}
