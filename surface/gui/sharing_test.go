package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/surfacewire"
	"github.com/cat3399/pi-go/surface/web"
	wails "github.com/wailsapp/wails/v3/pkg/application"
	"github.com/zalando/go-keyring"
)

type testVault struct {
	mu      sync.Mutex
	entries map[string]string
	locked  bool
}

func (v *testVault) Set(_, key, value string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.locked {
		return errors.New("locked")
	}
	v.entries[key] = value
	return nil
}
func (v *testVault) Get(_, key string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	value, ok := v.entries[key]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return value, nil
}
func (v *testVault) Delete(_, key string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.entries, key)
	return nil
}

func checkShare(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func shareServer(t *testing.T) (*application.Service, *httptest.Server) {
	t.Helper()
	service, err := application.NewService(application.ServiceOptions{Context: t.Context(), Production: app.ProductionConfig{AgentDir: t.TempDir(), WorkingDir: t.TempDir(), Environment: []string{}}, DisableReaper: true})
	checkShare(t, err)
	server, err := web.New(web.Options{Application: service, Password: "test-only", WorkerWebSocket: service.EnvManager().AcceptWorkerWebSocket})
	checkShare(t, err)
	h := httptest.NewServer(server.Handler())
	t.Cleanup(func() { h.Close(); _ = service.Close(context.Background()) })
	return service, h
}

func startSharing(t *testing.T, dir, home string, v shareVault) *SharingService {
	t.Helper()
	s := newSharingService(dir)
	s.name = "Desktop Lab"
	s.home = home
	s.vault = v
	checkShare(t, s.ServiceStartup(t.Context(), wails.ServiceOptions{}))
	t.Cleanup(func() { _ = s.ServiceShutdown() })
	return s
}

func awaitShare(t *testing.T, s *SharingService, ep, state string) ShareStatus {
	t.Helper()
	var snap SharingSnapshot
	for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var err error
		snap, err = s.Snapshot()
		checkShare(t, err)
		for _, item := range snap.Devices {
			if item.Endpoint == ep && item.State == state {
				return item
			}
		}
	}
	t.Fatalf("expected %s on %s, got %+v", state, ep, snap)
	return ShareStatus{}
}

func TestDesktopSharesIndependentServersAndSessionRecovery(t *testing.T) {
	a, one := shareServer(t)
	b, two := shareServer(t)
	dir := t.TempDir()
	home, err := filepath.EvalSymlinks(t.TempDir())
	checkShare(t, err)
	v := &testVault{entries: map[string]string{}}
	s := startSharing(t, dir, home, v)
	snap, err := s.Snapshot()
	checkShare(t, err)
	if snap.PreferredID != "desktop-lab" || len(snap.Devices) != 0 {
		t.Fatal(snap)
	}
	token, first, err := a.RegisterWorker(t.Context(), snap.PreferredID)
	checkShare(t, err)
	checkShare(t, s.Pair(one.URL, first.ID, token, true))
	other, second, err := b.CreateWorkerPairingToken(t.Context(), env.Config{ID: "manual"})
	checkShare(t, err)
	checkShare(t, s.Pair(two.URL, second.ID, other, false))
	device := awaitShare(t, s, one.URL, "online")
	awaitShare(t, s, two.URL, "online")
	info, err := a.TestEnvironment(t.Context(), first.ID)
	checkShare(t, err)
	if info.DefaultCWD != home || info.Name != "Desktop Lab" {
		t.Fatal(info)
	}
	disk, err := os.ReadFile(filepath.Join(dir, "desktop-shares.json"))
	checkShare(t, err)
	snap, err = s.Snapshot()
	checkShare(t, err)
	view, err := json.Marshal(snap)
	checkShare(t, err)
	if strings.Contains(string(disk)+string(view), "piw_") {
		t.Fatal("plaintext worker token in metadata")
	}
	bridge := NewGUIBridge(app.ProductionConfig{}, "", "test")
	bridge.local = a
	session, err := bridge.CreateSession(surfacewire.CreateSessionRequest{EnvironmentID: first.ID, CWD: home})
	checkShare(t, err)
	bash := func(want bool) {
		t.Helper()
		result, err := bridge.Dispatch(session.SessionID, `{"type":"bash","command":"echo pi-share-live"}`)
		if !want {
			if err == nil || !strings.Contains(err.Error(), "env use") {
				t.Fatalf("expected suspended session: %v", err)
			}
			return
		}
		checkShare(t, err)
		body, _ := json.Marshal(result)
		if !strings.Contains(string(body), "pi-share-live") {
			t.Fatalf("missing output: %s", body)
		}
	}
	bash(true)
	device.AutoStart = false
	checkShare(t, s.Update(device.ShareConfig))
	bash(true)
	checkShare(t, s.SetEnabled(one.URL, false))
	awaitShare(t, s, one.URL, "paused")
	if _, err = b.TestEnvironment(t.Context(), second.ID); err != nil {
		t.Fatal(err)
	}
	checkShare(t, s.SetEnabled(one.URL, true))
	awaitShare(t, s, one.URL, "online")
	_, err = a.TestEnvironment(t.Context(), first.ID)
	checkShare(t, err)
	bash(false)
	_, err = bridge.Dispatch(session.SessionID, `{"type":"switch_environment","environmentId":"desktop-lab"}`)
	checkShare(t, err)
	bash(true)
	checkShare(t, s.ServiceShutdown())
	s = startSharing(t, dir, home, v)
	awaitShare(t, s, one.URL, "paused")
	manual := awaitShare(t, s, two.URL, "online")
	manual.CWD = filepath.Join(home, "repo")
	checkShare(t, os.Mkdir(manual.CWD, 0700))
	manual.Name = "Build Box"
	manual.Description = "desktop sharing"
	manual.Roots = []string{manual.CWD}
	checkShare(t, s.Update(manual.ShareConfig))
	awaitShare(t, s, two.URL, "online")
	info, err = b.TestEnvironment(t.Context(), second.ID)
	checkShare(t, err)
	if info.DefaultCWD != manual.CWD || info.Name != manual.Name || info.Description != manual.Description {
		t.Fatal(info)
	}
	d, err := b.EnvManager().Acquire(t.Context(), manual.ID)
	checkShare(t, err)
	if _, err = d.FileIO().Stat(t.Context(), home); !errors.Is(err, env.ErrAccessDenied) {
		t.Fatalf("root constraint: %v", err)
	}
	manual.Description = ""
	checkShare(t, s.Update(manual.ShareConfig))
	awaitShare(t, s, two.URL, "online")
	info, err = b.TestEnvironment(t.Context(), second.ID)
	checkShare(t, err)
	if info.Description != "" {
		t.Fatal("cleared description still advertised")
	}
	checkShare(t, s.Unpair(two.URL, false))
	if err = b.RevokeWorker(t.Context(), other); !errors.Is(err, env.ErrAccessDenied) {
		t.Fatalf("credential still valid: %v", err)
	}
	checkShare(t, s.SetEnabled(one.URL, true))
	awaitShare(t, s, one.URL, "online")
	checkShare(t, s.SetEnabled(one.URL, false))
	checkShare(t, s.ServiceShutdown())
	s = startSharing(t, dir, home, v)
	awaitShare(t, s, one.URL, "paused")
	checkShare(t, s.Unpair(one.URL, false))
	if len(v.entries) != 0 {
		t.Fatal("pairing was not cleared")
	}
}

func TestDesktopShareCredentialFailuresAndLocalRemoval(t *testing.T) {
	service, h := shareServer(t)
	v := &testVault{entries: map[string]string{}, locked: true}
	s := startSharing(t, t.TempDir(), t.TempDir(), v)
	token, info, err := service.RegisterWorker(t.Context(), "box")
	checkShare(t, err)
	if s.Pair(h.URL, info.ID, token, true) == nil {
		t.Fatal("expected vault error")
	}
	if info, _ := service.GetEnvironment(info.ID); info.Config.HasToken() {
		t.Fatal("failed registration left active credential")
	}
	v.locked = false
	token, info, err = service.CreateWorkerPairingToken(t.Context(), env.Config{ID: info.ID})
	checkShare(t, err)
	checkShare(t, s.Pair(h.URL, info.ID, token, false))
	awaitShare(t, s, h.URL, "online")
	_, _, err = service.CreateWorkerPairingToken(t.Context(), env.Config{ID: info.ID})
	checkShare(t, err)
	awaitShare(t, s, h.URL, "error")
	if s.Unpair(h.URL, false) == nil {
		t.Fatal("must report rejected revocation")
	}
	h.Close()
	if s.Unpair(h.URL, false) == nil {
		t.Fatal("server unavailable, expected retryable revocation error")
	}
	awaitShare(t, s, h.URL, "paused")
	checkShare(t, s.Unpair(h.URL, true))
	snap, err := s.Snapshot()
	checkShare(t, err)
	if len(snap.Devices) != 0 || len(v.entries) != 0 {
		t.Fatal("local removal failed")
	}
}
