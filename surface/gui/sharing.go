package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/surface/web"
	wails "github.com/wailsapp/wails/v3/pkg/application"
)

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

func (c ShareConfig) checkIdentity() error {
	if (!strings.HasPrefix(c.Endpoint, "http://") && !strings.HasPrefix(c.Endpoint, "https://")) || strings.HasSuffix(c.Endpoint, "/") {
		return errors.New("服务器地址无效")
	}
	if _, err := web.WorkerWebSocketURL(c.Endpoint); err != nil {
		return err
	}
	if env.ValidateID(c.ID) != nil || c.ID == env.LocalID {
		return errors.New("执行环境 ID 无效")
	}
	return nil
}

func (c ShareConfig) executionChanged(old ShareConfig) bool {
	return c.CWD != old.CWD || c.ShellPath != old.ShellPath || !slices.Equal(c.Roots, old.Roots)
}

// Resume records the user's last choice. AutoStart only applies at launch.
// Connection errors never mutate either setting.
type savedShare struct {
	ShareConfig
	Enabled bool `json:"resume"`
}

type ShareStatus struct {
	ShareConfig
	Enabled bool   `json:"enabled"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
}

type SharingSnapshot struct {
	Devices     []ShareStatus `json:"devices"`
	PreferredID string        `json:"preferredId"`
	Enabled     int           `json:"enabled"`
	Online      int           `json:"online"`
}

type deviceShare struct {
	savedShare
	run *shareRun
}

type SharingService struct {
	store      shareStore
	home, name string
	ctx        context.Context
	cancel     context.CancelFunc
	changed    chan struct{}
	// mu protects only memory. Mutations on one endpoint are exclusive,
	// while different endpoints serialize only their shared file commits.
	mu       sync.Mutex
	writeMu  sync.Mutex
	devices  map[string]deviceShare
	busy     map[string]bool
	commands sync.WaitGroup
	loadErr  error
}

var invalidDeviceID = regexp.MustCompile("[^a-z0-9._-]+")

func preferredID(name string) string {
	id := strings.Trim(invalidDeviceID.ReplaceAllString(strings.ToLower(name), "-"), "._-")
	if id == "" || id == env.LocalID {
		return "desktop"
	}
	return id[:min(len(id), 64)]
}

func newSharingService(directory string) *SharingService {
	name, _ := os.Hostname()
	name = strings.TrimSuffix(name, ".local")
	if name == "" {
		name = "Desktop"
	}
	home, _ := os.UserHomeDir()
	return &SharingService{
		store: shareStore{directory, systemVault{}}, name: name, home: home,
		devices: make(map[string]deviceShare), busy: make(map[string]bool), changed: make(chan struct{}, 1),
	}
}

func (s *SharingService) ServiceStartup(ctx context.Context, _ wails.ServiceOptions) error {
	s.ctx, s.cancel = context.WithCancel(ctx)
	rows, err := s.store.load()
	s.loadErr = err
	for _, row := range rows {
		row.Enabled = row.Enabled && row.AutoStart
		s.install(row.Endpoint, row, false)
	}
	s.notify()
	return nil
}

func (s *SharingService) ServiceShutdown() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.commands.Wait()
	for _, d := range s.devices {
		d.run.stop()
	}
	return nil
}

func (s *SharingService) notify() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *SharingService) Snapshot() (SharingSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := SharingSnapshot{Devices: make([]ShareStatus, 0, len(s.devices)), PreferredID: preferredID(s.name)}
	for _, ep := range slices.Sorted(maps.Keys(s.devices)) {
		d := s.devices[ep]
		status := ShareStatus{ShareConfig: d.ShareConfig, Enabled: d.Enabled, State: "paused"}
		if d.Enabled {
			out.Enabled++
			connection := d.run.status.Load()
			status.State, status.Error = connection.state, connection.message
			if status.State == "online" {
				out.Online++
			}
		}
		out.Devices = append(out.Devices, status)
	}
	return out, s.loadErr
}

func (s *SharingService) change(ep string, apply func(deviceShare) error) error {
	s.mu.Lock()
	if err := s.ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	if s.loadErr != nil {
		s.mu.Unlock()
		return s.loadErr
	}
	if s.busy[ep] {
		s.mu.Unlock()
		return errors.New("正在更新此服务器的共享")
	}
	s.busy[ep] = true
	s.commands.Add(1)
	d := s.devices[ep]
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.busy, ep)
		s.mu.Unlock()
		s.commands.Done()
	}()
	return apply(d)
}

// Publish exactly the configuration that reached disk. Do not hold either
// lock while stopping a worker or communicating with a server or keychain.
func (s *SharingService) commit(ep string, next savedShare) error {
	s.writeMu.Lock()
	s.mu.Lock()
	rows := make([]savedShare, 0, len(s.devices)+1)
	for endpoint, device := range s.devices {
		if endpoint != ep {
			rows = append(rows, device.savedShare)
		}
	}
	s.mu.Unlock()
	if next.ID != "" {
		rows = append(rows, next)
	}
	slices.SortFunc(rows, func(a, b savedShare) int { return strings.Compare(a.Endpoint, b.Endpoint) })
	if err := s.store.save(rows); err != nil {
		s.writeMu.Unlock()
		return err
	}
	old := s.install(ep, next, false)
	s.writeMu.Unlock()
	s.notify()
	old.stop()
	return nil
}

// Only changes to execution settings replace a running worker. The next
// handshake reads the current name and description from the saved share.
func (s *SharingService) install(ep string, next savedShare, retry bool) *shareRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.devices[ep]
	if next.ID == "" {
		delete(s.devices, ep)
		return prev.run
	}
	d := deviceShare{savedShare: next}
	if next.Enabled {
		if prev.Enabled && !retry && !next.executionChanged(prev.ShareConfig) {
			d.run = prev.run
			prev.run = nil
		} else {
			d.run = s.startWorker(next.ShareConfig, prev.run)
		}
	}
	s.devices[ep] = d
	return prev.run
}

// PairRegistered owns the newly issued token. A failed manual pairing must
// never revoke a credential that may already be in use elsewhere.
func (s *SharingService) PairRegistered(endpoint, id, token string) error {
	if err := s.Pair(endpoint, id, token); err != nil {
		return errors.Join(err, web.RevokeWorker(s.ctx, endpoint, token))
	}
	return nil
}

func (s *SharingService) Pair(endpoint, id, token string) error {
	c := ShareConfig{Endpoint: endpoint, ID: id, Name: s.name, CWD: s.home, AutoStart: true}
	if err := c.checkIdentity(); err != nil {
		return err
	}
	if !strings.HasPrefix(token, "piw_") || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("配对令牌无效")
	}
	return s.change(endpoint, func(d deviceShare) error {
		if d.ID != "" {
			return errors.New("此服务器已经配对，请先解除原有配对")
		}
		if err := s.store.remember(c, token); err != nil {
			return err
		}
		if err := s.commit(endpoint, savedShare{c, true}); err != nil {
			return errors.Join(err, s.store.forget(c))
		}
		return nil
	})
}

func (s *SharingService) SetEnabled(endpoint string, enabled bool) error {
	return s.change(endpoint, func(d deviceShare) error {
		if d.ID == "" {
			return errors.New("尚未配对此服务器")
		}
		if d.Enabled == enabled {
			if enabled && d.run.status.Load().state == "error" {
				s.install(endpoint, d.savedShare, true).stop()
			}
			return nil
		}
		d.Enabled = enabled
		return s.commit(endpoint, d.savedShare)
	})
}

func (s *SharingService) Update(c ShareConfig) error {
	return s.change(c.Endpoint, func(d deviceShare) error {
		if d.ID == "" || d.ID != c.ID {
			return errors.New("配对已更改，请刷新")
		}
		if strings.TrimSpace(c.Name) == "" {
			return errors.New("请填写设备名称")
		}
		if c.executionChanged(d.ShareConfig) {
			if err := env.ValidateWorkerPaths(s.ctx, c.CWD, c.Roots, c.ShellPath); err != nil {
				return err
			}
		}
		d.ShareConfig = c
		return s.commit(c.Endpoint, d.savedShare)
	})
}

func (s *SharingService) Unpair(endpoint string, localOnly bool) error {
	return s.change(endpoint, func(d deviceShare) error {
		if d.ID == "" {
			return nil
		}
		if d.Enabled {
			d.Enabled = false
			if err := s.commit(endpoint, d.savedShare); err != nil {
				return err
			}
		}
		if !localOnly {
			token, err := s.store.token(d.ShareConfig)
			if err != nil {
				return err
			}
			if err := web.RevokeWorker(s.ctx, endpoint, token); err != nil {
				return err
			}
		}
		if err := s.store.forget(d.ShareConfig); err != nil {
			return err
		}
		return s.commit(endpoint, savedShare{})
	})
}
