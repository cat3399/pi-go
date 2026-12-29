package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
	if v.locked {
		return "", errors.New("locked")
	}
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
	s.store.vault = v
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

func awaitWorkerMetadata(t *testing.T, server *application.Service, want ShareConfig) {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		info, ok := server.GetEnvironment(want.ID)
		if ok && info.Status == env.StatusOnline && info.Name == want.Name && info.Description == want.Description {
			return
		}
	}
	t.Fatal("worker metadata did not converge")
}

func TestDesktopSharesIndependentServersAndSessionRecovery(t *testing.T) {
	a, upstream := shareServer(t)
	// Drop the first socket without stopping the desktop worker, forcing its
	// existing reconnect loop to perform another handshake.
	firstCtx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	var firstSocket sync.Once
	one := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == web.WorkerWebSocketPath {
			firstSocket.Do(func() { r = r.WithContext(firstCtx) })
		}
		upstream.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(one.Close)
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
	checkShare(t, s.PairRegistered(one.URL, first.ID, token))
	other, second, err := b.CreateWorkerPairingToken(t.Context(), env.Config{ID: "manual"})
	checkShare(t, err)
	checkShare(t, s.Pair(two.URL, second.ID, other))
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
	// Display-only changes must keep the current session and its binding.
	binding, err := a.EnvManager().Bind(first.ID)
	checkShare(t, err)
	// An invalid execution edit must leave both the file and live binding intact.
	invalid := device.ShareConfig
	invalid.CWD = filepath.Join(home, "missing")
	if err := s.Update(invalid); err == nil {
		t.Fatal("accepted a missing working directory")
	}
	after, err := os.ReadFile(filepath.Join(dir, "desktop-shares.json"))
	checkShare(t, err)
	if !binding.Valid() || string(after) != string(disk) {
		t.Fatal("rejected changes affected the running worker or persisted settings")
	}
	device.Name = "Renamed"
	device.Description = "Only a label changed"
	checkShare(t, s.Update(device.ShareConfig))
	local := awaitShare(t, s, one.URL, "online")
	info, err = a.TestEnvironment(t.Context(), first.ID)
	checkShare(t, err)
	if !binding.Valid() || local.Name != device.Name || local.Description != device.Description ||
		info.Name != "Desktop Lab" || info.Description != "" {
		t.Fatal("editing labels changed the current handshake or failed to save locally")
	}
	bash(true)
	device.AutoStart = false
	checkShare(t, s.Update(device.ShareConfig))
	bash(true)
	disconnect()
	awaitWorkerMetadata(t, a, device.ShareConfig)
	bash(false)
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
	checkShare(t, s.SetEnabled(two.URL, false))
	checkShare(t, s.SetEnabled(two.URL, true))
	awaitWorkerMetadata(t, b, manual.ShareConfig)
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
	if err := s.PairRegistered(h.URL, info.ID, token); err == nil || !strings.Contains(err.Error(), "无法保存系统凭据") {
		t.Fatalf("expected vault error: %v", err)
	}
	if retained, ok := service.GetEnvironment(info.ID); !ok || retained.Config.HasToken() {
		t.Fatal("failed registration should revoke the credential and retain the environment")
	}
	if err := service.RevokeWorker(t.Context(), token); !errors.Is(err, env.ErrAccessDenied) {
		t.Fatalf("failed registration token still valid: %v", err)
	}
	token, info, err = service.RegisterWorker(t.Context(), "box")
	checkShare(t, err)
	if info.ID != "box-2" {
		t.Fatalf("registration reused the retained ID: %q", info.ID)
	}
	if s.Pair(h.URL, info.ID, token) == nil {
		t.Fatal("manual pairing should also fail while the vault is locked")
	}
	// A pasted token must still be usable after the vault is unlocked.
	v.locked = false
	checkShare(t, s.Pair(h.URL, info.ID, token))
	awaitShare(t, s, h.URL, "online")
	_, _, err = service.RotateWorkerToken(t.Context(), info.ID)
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

func TestDesktopSharingIntentSurvivesCredentialErrors(t *testing.T) {
	server, webServer := shareServer(t)
	dir, home := t.TempDir(), t.TempDir()
	v := &testVault{entries: map[string]string{}}
	s := startSharing(t, dir, home, v)
	token, _, err := server.RegisterWorker(t.Context(), "mac")
	checkShare(t, err)
	checkShare(t, s.Pair(webServer.URL, "mac", token))
	awaitShare(t, s, webServer.URL, "online")
	checkShare(t, s.ServiceShutdown())

	v.locked = true
	s = startSharing(t, dir, home, v)
	broken := awaitShare(t, s, webServer.URL, "error")
	if !broken.Enabled {
		t.Fatal("credential error cleared sharing intent")
	}
	snap, err := s.Snapshot()
	checkShare(t, err)
	if snap.Enabled != 1 || snap.Online != 0 {
		t.Fatalf("tray counts: %+v", snap)
	}
	v.locked = false
	broken.Description = "after retry"
	checkShare(t, s.Update(broken.ShareConfig))
	if current, err := s.Snapshot(); err != nil || current.Devices[0].State != "error" {
		t.Fatal("editing a label implicitly retried a failed worker")
	}
	checkShare(t, s.SetEnabled(webServer.URL, true))
	awaitWorkerMetadata(t, server, broken.ShareConfig)
	checkShare(t, s.SetEnabled(webServer.URL, false))
	if awaitShare(t, s, webServer.URL, "paused").Enabled {
		t.Fatal("pause was not published")
	}
	checkShare(t, s.ServiceShutdown())
	s = startSharing(t, dir, home, v)
	if awaitShare(t, s, webServer.URL, "paused").Enabled {
		t.Fatal("restart silently enabled a paused worker")
	}
	checkShare(t, s.SetEnabled(webServer.URL, true))
	awaitShare(t, s, webServer.URL, "online")
}

func TestDesktopSharingSlowRevocationDoesNotBlockAnotherServer(t *testing.T) {
	a, one := shareServer(t)
	b, two := shareServer(t)
	entered, release := make(chan struct{}), make(chan struct{}, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/environments/worker-revoke" {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		one.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	defer close(release)
	s := startSharing(t, t.TempDir(), t.TempDir(), &testVault{entries: map[string]string{}})
	for _, pair := range []struct {
		svc *application.Service
		url string
	}{{a, proxy.URL}, {b, two.URL}} {
		token, info, err := pair.svc.RegisterWorker(t.Context(), "desktop")
		checkShare(t, err)
		checkShare(t, s.Pair(pair.url, info.ID, token))
		awaitShare(t, s, pair.url, "online")
	}
	done := make(chan error, 1)
	go func() { done <- s.Unpair(proxy.URL, false) }()
	select {
	case <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("no revoke request")
	}
	paused := make(chan error, 1)
	go func() {
		snap, err := s.Snapshot()
		if err == nil && snap.Enabled != 1 {
			err = errors.New("unpair did not stop the first device")
		}
		if err == nil {
			err = s.SetEnabled(two.URL, false)
		}
		paused <- err
	}()
	select {
	case err := <-paused:
		checkShare(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("another server blocked status or pause")
	}
	checkShare(t, s.SetEnabled(two.URL, true))
	awaitShare(t, s, two.URL, "online")
	release <- struct{}{}
	checkShare(t, <-done)
	snap, err := s.Snapshot()
	checkShare(t, err)
	if len(snap.Devices) != 1 || snap.Devices[0].Endpoint != two.URL || snap.Online != 1 {
		t.Fatal(snap)
	}
}
