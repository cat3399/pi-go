package env

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/filelock"
)

func TestConfigRedactionAndPersistence(t *testing.T) {
	dir := t.TempDir()
	useCfg := true
	pw := "ephemeral-" + t.Name()
	tokHash := HashToken("ephemeral-tok-" + t.Name())

	sshCfg := Config{
		ID:         "ssh-dev",
		Name:       "Dev Box",
		Driver:     DriverSSH,
		DefaultCWD: "/home/dev/work",
		Env:        map[string]string{"FOO": "bar"},
		SSH:        &SSHConfig{Host: "127.0.0.1", Port: 2222, User: "dev", Password: pw, UseSSHConfig: &useCfg},
	}
	workerCfg := Config{
		ID:     "worker-gpu",
		Name:   "GPU Worker",
		Driver: DriverWorker,
		Worker: &WorkerConfig{TokenHash: tokHash, AllowedRoots: []string{"/data"}},
	}

	// Verify Redacted leaves original untouched and strips secrets.
	redSSH := sshCfg.Redacted()
	if redSSH.SSH.Password != "" || !redSSH.SSH.HasPassword || !redSSH.HasPassword() {
		t.Fatalf("expected SSH password redacted with HasPassword=true: %+v", redSSH.SSH)
	}
	if sshCfg.SSH.Password != pw {
		t.Fatalf("Redacted mutated original SSH password")
	}
	redWorker := workerCfg.Redacted()
	if redWorker.Worker.TokenHash != "" || !redWorker.Worker.HasToken || !redWorker.HasToken() {
		t.Fatalf("expected Worker tokenHash redacted with HasToken=true: %+v", redWorker.Worker)
	}
	if workerCfg.Worker.TokenHash != tokHash {
		t.Fatalf("Redacted mutated original Worker tokenHash")
	}

	// Verify SaveConfigs writes 0600 file and LoadConfigs round-trips cleanly.
	if err := SaveConfigs(dir, []Config{workerCfg, sshCfg}); err != nil {
		t.Fatalf("SaveConfigs: %v", err)
	}
	cfgPath := EnvironmentsConfigPath(dir)
	st, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat environments.json: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("environments.json perm = %o, want 0600", st.Mode().Perm())
	}

	loaded, err := LoadConfigs(dir)
	if err != nil {
		t.Fatalf("LoadConfigs: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded %d configs, want 2", len(loaded))
	}
	if loaded[0].ID != "ssh-dev" || loaded[0].SSH.Password != pw {
		t.Fatalf("loaded[0] mismatch: %+v", loaded[0])
	}
	if loaded[1].ID != "worker-gpu" || loaded[1].Worker.TokenHash != tokHash {
		t.Fatalf("loaded[1] mismatch: %+v", loaded[1])
	}
}

func TestManagerLifecycleAndSecretPreservation(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(ManagerOptions{AgentDir: dir, IdleTimeout: -1})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	var eventsMu sync.Mutex
	var events []Event
	unsub := mgr.Subscribe(func(ev Event) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	})
	defer unsub()

	// Built-in local environment exists and cannot be deleted.
	if err := mgr.DeleteConfig(LocalID); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("DeleteConfig(local) = %v, want ErrInvalidConfig", err)
	}
	if _, ok := mgr.GetInfo(""); !ok {
		t.Fatalf("GetInfo(\"\") should resolve to local")
	}

	// Save an SSH config pointing at an unreachable port (tests ZERO network I/O on List/GetInfo).
	initialPW := "pw-initial-" + t.Name()
	info, err := mgr.SaveConfig(Config{
		ID:     "unreachable-ssh",
		Name:   "Unreachable",
		Driver: DriverSSH,
		SSH: &SSHConfig{
			Host:                  "192.0.2.1", // TEST-NET-1
			Port:                  22999,
			User:                  "tester",
			Password:              initialPW,
			InsecureIgnoreHostKey: true,
		},
	})
	if err != nil {
		t.Fatalf("SaveConfig initial: %v", err)
	}
	if info.Config.SSH.Password != "" || !info.Config.SSH.HasPassword {
		t.Fatalf("SaveConfig returned unredacted password: %+v", info.Config.SSH)
	}

	// Update config omitting password -> must preserve existing password!
	info2, err := mgr.SaveConfig(Config{
		ID:          "unreachable-ssh",
		Name:        "Unreachable Updated",
		Description: "still keeps pw",
		Driver:      DriverSSH,
		SSH: &SSHConfig{
			Host:                  "192.0.2.1",
			Port:                  22999,
			User:                  "tester",
			Password:              "", // omitted!
			InsecureIgnoreHostKey: true,
		},
	})
	if err != nil {
		t.Fatalf("SaveConfig update: %v", err)
	}
	if info2.Config.SSH.Password != "" || !info2.Config.SSH.HasPassword {
		t.Fatalf("expected preserved HasPassword=true and redacted Password: %+v", info2.Config.SSH)
	}

	// Verify disk persistence preserved the actual password.
	reloaded, err := LoadConfigs(dir)
	if err != nil {
		t.Fatalf("LoadConfigs after update: %v", err)
	}
	if len(reloaded) != 1 || reloaded[0].SSH.Password != initialPW {
		t.Fatalf("persisted password was not preserved: %+v", reloaded)
	}

	// Verify List() and GetInfo() perform ZERO network I/O (must finish well under 50ms).
	start := time.Now()
	list := mgr.List()
	_, ok := mgr.GetInfo("unreachable-ssh")
	elapsed := time.Since(start)
	if !ok || len(list) != 2 || list[0].ID != LocalID || list[1].ID != "unreachable-ssh" {
		t.Fatalf("List() = %+v", list)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("List/GetInfo took %v, expected zero network I/O", elapsed)
	}
	if list[1].Config.SSH.Password != "" {
		t.Fatalf("List() leaked SSH password")
	}

	// Create pairing token for worker, verify Acquire returns ErrOffline when disconnected.
	token, _, err := mgr.CreateWorker(Config{ID: "my-worker"})
	if err != nil || token == "" {
		t.Fatalf("CreateWorker = (%q, %v)", token, err)
	}
	if _, err := mgr.Acquire(context.Background(), "my-worker"); !errors.Is(err, ErrOffline) {
		t.Fatalf("Acquire offline worker = %v, want ErrOffline", err)
	}
	if _, err := mgr.Acquire(context.Background(), "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Acquire missing = %v, want ErrNotFound", err)
	}

	// Updating worker metadata omitting TokenHash must preserve token hash!
	if _, err := mgr.SaveConfig(Config{
		ID:          "my-worker",
		Name:        "My Worker Renamed",
		Driver:      DriverWorker,
		Description: "renamed",
	}); err != nil {
		t.Fatalf("SaveConfig worker metadata update: %v", err)
	}
	wInfo, ok := mgr.GetInfo("my-worker")
	if !ok || !wInfo.Config.HasToken() || wInfo.Config.Worker.TokenHash != "" {
		t.Fatalf("worker token preservation/redaction failed: %+v", wInfo.Config)
	}

	// Delete worker and SSH configs.
	if err := mgr.DeleteConfig("unreachable-ssh"); err != nil {
		t.Fatalf("DeleteConfig ssh: %v", err)
	}
	if _, ok := mgr.GetInfo("unreachable-ssh"); ok {
		t.Fatalf("deleted env still present")
	}

	eventsMu.Lock()
	defer eventsMu.Unlock()
	if len(events) < 4 {
		t.Fatalf("expected >=4 manager events, got %d", len(events))
	}
}

func TestParseSSHConfig(t *testing.T) {
	sample := `
# Global comment
Host prod-* !prod-bastion
    HostName %h.internal.example
    User deploy
    Port 2222
    IdentityFile ~/.ssh/id_prod

Host prod-bastion
    HostName bastion.example
    User admin
    Port 2200
    IdentityFile "~/.ssh/bastion key"

Host *
    User fallback-user
    Port 22
    IdentityFile ~/.ssh/id_default
`
	home := filepath.Join(string(os.PathSeparator), "Users", "alice")

	// Matches prod-* and NOT prod-bastion, plus inherits fallback IdentityFile from *
	got := ParseSSHConfig(strings.NewReader(sample), "prod-web1", home)
	if got.HostName != "prod-web1.internal.example" {
		t.Errorf("HostName = %q", got.HostName)
	}
	if got.User != "deploy" {
		t.Errorf("User = %q, want deploy (first-match-wins)", got.User)
	}
	if got.Port != 2222 {
		t.Errorf("Port = %d, want 2222", got.Port)
	}
	wantKey1 := filepath.Join(home, ".ssh", "id_prod")
	wantKey2 := filepath.Join(home, ".ssh", "id_default")
	if len(got.IdentityFiles) != 2 || got.IdentityFiles[0] != wantKey1 || got.IdentityFiles[1] != wantKey2 {
		t.Errorf("IdentityFiles = %v, want [%s %s]", got.IdentityFiles, wantKey1, wantKey2)
	}

	// Negated host skips first block and matches prod-bastion
	bastion := ParseSSHConfig(strings.NewReader(sample), "prod-bastion", home)
	if bastion.HostName != "bastion.example" || bastion.User != "admin" || bastion.Port != 2200 {
		t.Errorf("bastion = %+v", bastion)
	}
	if len(bastion.IdentityFiles) < 1 || bastion.IdentityFiles[0] != filepath.Join(home, ".ssh", "bastion key") {
		t.Errorf("bastion IdentityFiles = %v", bastion.IdentityFiles)
	}

	// Unmatched host falls through to Host *
	other := ParseSSHConfig(strings.NewReader(sample), "devbox", home)
	if other.HostName != "" || other.User != "fallback-user" || other.Port != 22 {
		t.Errorf("other = %+v", other)
	}
}

func TestManagerDoesNotFreezeRuntimeLocalCWDInEnvironmentsJSON(t *testing.T) {
	agentDir := t.TempDir()
	launchDirA := t.TempDir()
	launchDirB := t.TempDir()

	mgrA, err := NewManager(ManagerOptions{AgentDir: agentDir, LocalCWD: launchDirA, IdleTimeout: -1})
	if err != nil {
		t.Fatalf("NewManager A: %v", err)
	}
	infoA, ok := mgrA.GetInfo(LocalID)
	if !ok || infoA.DefaultCWD != launchDirA {
		t.Fatalf("mgrA local info = (%+v, %v), want DefaultCWD=%q", infoA, ok, launchDirA)
	}
	if infoA.Config.DefaultCWD != "" {
		t.Fatalf("mgrA local Config.DefaultCWD = %q, want empty (unfrozen)", infoA.Config.DefaultCWD)
	}

	// Save an unrelated remote environment; environments.json MUST NOT record local or launchDirA!
	if _, err := mgrA.SaveConfig(Config{
		ID:     "remote-1",
		Name:   "Remote 1",
		Driver: DriverSSH,
		SSH:    &SSHConfig{Host: "192.0.2.1", Port: 22, User: "dev", InsecureIgnoreHostKey: true},
	}); err != nil {
		t.Fatalf("SaveConfig remote-1: %v", err)
	}
	_ = mgrA.Close()

	persisted, err := LoadConfigs(agentDir)
	if err != nil {
		t.Fatalf("LoadConfigs: %v", err)
	}
	for _, cfg := range persisted {
		if cfg.ID == LocalID {
			t.Fatalf("environments.json unexpectedly froze built-in local config: %+v", cfg)
		}
	}

	// Second launch in launchDirB MUST pick up launchDirB, not launchDirA!
	mgrB, err := NewManager(ManagerOptions{AgentDir: agentDir, LocalCWD: launchDirB, IdleTimeout: -1})
	if err != nil {
		t.Fatalf("NewManager B: %v", err)
	}
	defer mgrB.Close()
	infoB, ok := mgrB.GetInfo(LocalID)
	if !ok || infoB.DefaultCWD != launchDirB {
		t.Fatalf("mgrB local DefaultCWD = %q, want %q (not frozen %q)", infoB.DefaultCWD, launchDirB, launchDirA)
	}
}

func TestManagerStatusModelAndTestConfigIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake docker test")
	}
	agentDir := t.TempDir()
	containerHome := t.TempDir()
	fakeDocker := writeFakeDockerCLI(t, containerHome)

	mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// Verify honest status model for all 4 driver kinds.
	localInfo, ok := mgr.GetInfo(LocalID)
	if !ok || localInfo.Status != StatusOnline {
		t.Fatalf("local status = %q, want online", localInfo.Status)
	}
	sshInfo, err := mgr.SaveConfig(Config{
		ID:     "ssh-status",
		Driver: DriverSSH,
		SSH:    &SSHConfig{Host: "192.0.2.1", Port: 22, User: "u", InsecureIgnoreHostKey: true},
	})
	if err != nil || sshInfo.Status != StatusReady {
		t.Fatalf("SSH initial status = (%q, %v), want ready", sshInfo.Status, err)
	}
	dockerInfo, err := mgr.SaveConfig(Config{
		ID:     "docker-status",
		Driver: DriverDocker,
		Docker: &DockerConfig{Container: "test-container", Binary: fakeDocker},
	})
	if err != nil || dockerInfo.Status != StatusReady {
		t.Fatalf("Docker initial status = (%q, %v), want ready", dockerInfo.Status, err)
	}
	workerInfo, err := mgr.SaveConfig(Config{
		ID:     "worker-status",
		Driver: DriverWorker,
		Worker: &WorkerConfig{},
	})
	if err != nil || workerInfo.Status != StatusOffline {
		t.Fatalf("Worker initial status = (%q, %v), want offline", workerInfo.Status, err)
	}

	// Subscribe AFTER setup: TestConfig MUST emit ZERO events onto Manager's live stream!
	var evMu sync.Mutex
	var events []Event
	unsub := mgr.Subscribe(func(ev Event) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	})
	defer unsub()

	ctx := context.Background()
	// 1. Successful Docker TestConfig using an EXISTING ID.
	okProbe, err := mgr.TestConfig(ctx, Config{
		ID:     "docker-status",
		Driver: DriverDocker,
		Docker: &DockerConfig{Container: "test-container", Binary: fakeDocker},
	})
	if err != nil || okProbe.Status != StatusReady {
		t.Fatalf("TestConfig(good docker) = (%+v, %v)", okProbe, err)
	}
	// 2. Failing Docker TestConfig (missing container) using an EXISTING ID.
	failProbe, err := mgr.TestConfig(ctx, Config{
		ID:     "docker-status",
		Driver: DriverDocker,
		Docker: &DockerConfig{Container: "does-not-exist", Binary: fakeDocker},
	})
	if err == nil || failProbe.Status != StatusError {
		t.Fatalf("TestConfig(bad docker) = (%+v, %v), want error + StatusError", failProbe, err)
	}
	// 3. Failing SSH TestConfig (refused localhost port) using an unsaved ID.
	sshProbeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	_, _ = mgr.TestConfig(sshProbeCtx, Config{
		ID:     "unsaved-ssh-probe",
		Driver: DriverSSH,
		SSH:    &SSHConfig{Host: "127.0.0.1", Port: 1, User: "u", InsecureIgnoreHostKey: true},
	})
	cancel()

	evMu.Lock()
	gotEvents := append([]Event(nil), events...)
	evMu.Unlock()
	if len(gotEvents) != 0 {
		t.Fatalf("TestConfig emitted %d spurious live Manager events: %+v", len(gotEvents), gotEvents)
	}

	// Existing live docker-status MUST still be untouched StatusReady (no LastError)!
	liveDocker, ok := mgr.GetInfo("docker-status")
	if !ok || liveDocker.Status != StatusReady || liveDocker.LastError != "" {
		t.Fatalf("live docker-status corrupted by TestConfig: %+v", liveDocker)
	}
}

func TestManagerSaveConfigAtomicityAndFaultTolerantStartup(t *testing.T) {
	// 1. SaveConfig atomicity when disk write fails: live state & events stay untouched!
	t.Run("save_config_disk_failure_preserves_live_state", func(t *testing.T) {
		agentDir := t.TempDir()
		mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		initialCfg := Config{
			ID:     "ssh-atomic",
			Name:   "Original Name",
			Driver: DriverSSH,
			SSH:    &SSHConfig{Host: "192.0.2.1", Port: 22, User: "dev", InsecureIgnoreHostKey: true},
		}
		if _, err := mgr.SaveConfig(initialCfg); err != nil {
			t.Fatalf("initial SaveConfig: %v", err)
		}

		var evMu sync.Mutex
		var events []Event
		unsub := mgr.Subscribe(func(ev Event) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		})
		defer unsub()

		// Point manager at an impossible agentDir (path under a regular file) so
		// SaveConfigs deterministically fails even when running as root.
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mgr.mu.Lock()
		origDir := mgr.agentDir
		mgr.agentDir = filepath.Join(blocker, "nested")
		mgr.mu.Unlock()

		updated := initialCfg.Clone()
		updated.Name = "Mutated Name That Must Not Stick"
		if _, err := mgr.SaveConfig(updated); err == nil {
			t.Fatal("expected SaveConfig to fail when disk write fails")
		}

		// Live state MUST still hold the original config & driver!
		live, ok := mgr.GetInfo("ssh-atomic")
		if !ok || live.Name != "Original Name" {
			t.Fatalf("live state mutated after failed disk write: %+v", live)
		}
		if _, ok := mgr.GetInfo("brand-new-failed"); ok {
			t.Fatal("unexpected env registered after failed disk write")
		}
		// New env SaveConfig failure must also not register it!
		if _, err := mgr.SaveConfig(Config{
			ID:     "brand-new-failed",
			Driver: DriverDocker,
			Docker: &DockerConfig{Container: "c1"},
		}); err == nil {
			t.Fatal("expected SaveConfig(brand-new-failed) to fail")
		}
		if _, ok := mgr.GetInfo("brand-new-failed"); ok {
			t.Fatal("brand-new-failed registered despite SaveConfigs error")
		}

		evMu.Lock()
		gotEvents := len(events)
		evMu.Unlock()
		if gotEvents != 0 {
			t.Fatalf("failed SaveConfig emitted %d events, want 0", gotEvents)
		}

		mgr.mu.Lock()
		mgr.agentDir = origDir
		mgr.mu.Unlock()
	})

	// 2. NewManager survives broken/malformed entries in environments.json!
	t.Run("new_manager_survives_bad_persisted_entries", func(t *testing.T) {
		agentDir := t.TempDir()
		rawJSON := `{
  "version": 1,
  "environments": [
    {
      "id": "good-ssh",
      "name": "Good SSH",
      "driver": "ssh",
      "ssh": { "host": "192.0.2.1", "port": 22, "user": "dev", "insecureIgnoreHostKey": true }
    },
    {
      "id": "bad-ssh-no-host",
      "name": "Broken SSH",
      "driver": "ssh",
      "ssh": { "port": 22 }
    },
    {
      "id": "bad-json-port",
      "name": "Bad JSON Port",
      "driver": "ssh",
      "ssh": { "host": "example.com", "port": "not-an-int" }
    },
    {
      "id": "../invalid-id",
      "driver": "ssh",
      "ssh": { "host": "example.com" }
    },
    {
      "id": "local",
      "driver": "ssh",
      "ssh": { "host": "bad-override" }
    },
    {
      "id": "good-docker",
      "name": "Good Docker",
      "driver": "docker",
      "docker": { "container": "dev-box" }
    }
  ]
}
`
		if err := os.WriteFile(EnvironmentsConfigPath(agentDir), []byte(rawJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
		if err != nil {
			t.Fatalf("NewManager crashed on single bad entry: %v", err)
		}
		defer mgr.Close()

		// local MUST remain healthy StatusOnline.
		loc, ok := mgr.GetInfo(LocalID)
		if !ok || loc.Status != StatusOnline || loc.Driver != DriverLocal {
			t.Fatalf("local corrupted: %+v", loc)
		}
		// Valid entries MUST be loaded and ready.
		goodSSH, ok := mgr.GetInfo("good-ssh")
		if !ok || goodSSH.Status != StatusReady {
			t.Fatalf("good-ssh = (%+v, %v), want StatusReady", goodSSH, ok)
		}
		goodDocker, ok := mgr.GetInfo("good-docker")
		if !ok || goodDocker.Status != StatusReady {
			t.Fatalf("good-docker = (%+v, %v), want StatusReady", goodDocker, ok)
		}
		// Valid-ID broken entries MUST be exposed with StatusError + LastError.
		badSSH, ok := mgr.GetInfo("bad-ssh-no-host")
		if !ok || badSSH.Status != StatusError || badSSH.LastError == "" {
			t.Fatalf("bad-ssh-no-host = (%+v, %v), want StatusError + LastError", badSSH, ok)
		}
		badJSON, ok := mgr.GetInfo("bad-json-port")
		if !ok || badJSON.Status != StatusError || badJSON.LastError == "" {
			t.Fatalf("bad-json-port = (%+v, %v), want StatusError + LastError", badJSON, ok)
		}
		// Invalid-ID entry MUST be skipped cleanly.
		if _, ok := mgr.GetInfo("../invalid-id"); ok {
			t.Fatal("invalid ID entry should have been skipped")
		}
		// Acquire on broken entry fails cleanly with error.
		if _, err := mgr.Acquire(context.Background(), "bad-ssh-no-host"); err == nil {
			t.Fatal("expected Acquire on broken config to fail")
		}
		// User can fix broken entry via SaveConfig and delete the other via DeleteConfig.
		fixedInfo, err := mgr.SaveConfig(Config{
			ID:     "bad-ssh-no-host",
			Name:   "Fixed SSH",
			Driver: DriverSSH,
			SSH:    &SSHConfig{Host: "192.0.2.2", Port: 22, User: "dev", InsecureIgnoreHostKey: true},
		})
		if err != nil || fixedInfo.Status != StatusReady || fixedInfo.LastError != "" {
			t.Fatalf("SaveConfig fix = (%+v, %v)", fixedInfo, err)
		}
		if err := mgr.DeleteConfig("bad-json-port"); err != nil {
			t.Fatalf("DeleteConfig(bad-json-port): %v", err)
		}
		// After fixing one and deleting the other, LoadConfigs succeeds cleanly!
		cleanLoaded, err := LoadConfigs(agentDir)
		if err != nil {
			t.Fatalf("LoadConfigs after cleanup: %v", err)
		}
		if len(cleanLoaded) != 3 {
			t.Fatalf("expected 3 valid configs after cleanup, got %d", len(cleanLoaded))
		}
	})

	// 3. Cross-process / concurrent filelock on SaveConfigs & LoadConfigs.
	t.Run("concurrent_save_and_load_configs_locked", func(t *testing.T) {
		agentDir := t.TempDir()
		baseCfg := Config{
			ID:     "docker-lock",
			Driver: DriverDocker,
			Docker: &DockerConfig{Container: "c1"},
		}
		if err := SaveConfigs(agentDir, []Config{baseCfg}); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		errCh := make(chan error, 32)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for i := 0; i < 10; i++ {
					cfg := baseCfg.Clone()
					cfg.Name = "writer-" + string(rune('A'+idx))
					if err := SaveConfigs(agentDir, []Config{cfg}); err != nil {
						errCh <- err
						return
					}
					loaded, err := LoadConfigs(agentDir)
					if err != nil {
						errCh <- err
						return
					}
					if len(loaded) != 1 || loaded[0].ID != "docker-lock" {
						errCh <- errors.New("unexpected loaded config count or ID")
						return
					}
				}
			}(g)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent SaveConfigs/LoadConfigs error: %v", err)
		}
		if _, err := os.Stat(EnvironmentsConfigPath(agentDir) + ".lock"); err != nil {
			t.Fatalf("expected environments.json.lock sidecar: %v", err)
		}
	})
}

func TestCrossProcessConfigMergeLockHygieneAndPairingToken(t *testing.T) {
	// 1. Two Managers sharing agentDir MUST NOT clobber each other's unrelated IDs.
	t.Run("cross_process_merge_upsert_and_delete", func(t *testing.T) {
		agentDir := t.TempDir()
		mgrA, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer mgrA.Close()

		mgrB, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer mgrB.Close()

		if _, err := mgrA.SaveConfig(Config{
			ID:     "env-a",
			Name:   "Env A",
			Driver: DriverDocker,
			Docker: &DockerConfig{Container: "ctr-a"},
		}); err != nil {
			t.Fatalf("mgrA.SaveConfig: %v", err)
		}

		// mgrB never loaded env-a in memory; saving env-b MUST reload & preserve env-a on disk!
		if _, err := mgrB.SaveConfig(Config{
			ID:     "env-b",
			Name:   "Env B",
			Driver: DriverDocker,
			Docker: &DockerConfig{Container: "ctr-b"},
		}); err != nil {
			t.Fatalf("mgrB.SaveConfig: %v", err)
		}

		loaded, err := LoadConfigs(agentDir)
		if err != nil {
			t.Fatalf("LoadConfigs after two-manager saves: %v", err)
		}
		if len(loaded) != 2 || loaded[0].ID != "env-a" || loaded[1].ID != "env-b" {
			t.Fatalf("cross-process merge lost a config: %+v", loaded)
		}

		// Deleting env-b in mgrB MUST preserve env-a on disk!
		if err := mgrB.DeleteConfig("env-b"); err != nil {
			t.Fatalf("mgrB.DeleteConfig: %v", err)
		}
		loaded2, err := LoadConfigs(agentDir)
		if err != nil {
			t.Fatalf("LoadConfigs after delete: %v", err)
		}
		if len(loaded2) != 1 || loaded2[0].ID != "env-a" {
			t.Fatalf("cross-process delete clobbered env-a: %+v", loaded2)
		}
	})

	// 2. Lock hygiene: holding the disk file lock externally stalls SaveConfig's disk I/O,
	// while List() and GetInfo() MUST stay non-blocking (m.mu NOT held during disk I/O).
	t.Run("read_paths_never_block_during_disk_lock_wait", func(t *testing.T) {
		agentDir := t.TempDir()
		mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		unlock, err := filelock.Acquire(context.Background(), environmentsLockPath(agentDir))
		if err != nil {
			t.Fatalf("external filelock.Acquire: %v", err)
		}

		saveDone := make(chan error, 1)
		go func() {
			_, sErr := mgr.SaveConfig(Config{
				ID:     "blocked-save",
				Driver: DriverDocker,
				Docker: &DockerConfig{Container: "ctr-blocked"},
			})
			saveDone <- sErr
		}()

		// Give SaveConfig a moment to reach filelock.Acquire on disk.
		time.Sleep(50 * time.Millisecond)

		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			_ = mgr.List()
			_, _ = mgr.GetInfo(LocalID)
		}()
		select {
		case <-readDone:
		case <-time.After(300 * time.Millisecond):
			unlock()
			t.Fatal("List/GetInfo blocked while SaveConfig waited on environments.json.lock (m.mu held during disk I/O!)")
		}

		// Verify SaveConfig is still waiting on the file lock, then release and confirm completion.
		select {
		case sErr := <-saveDone:
			unlock()
			t.Fatalf("SaveConfig returned prematurely while file lock was held: %v", sErr)
		default:
		}

		unlock()
		select {
		case sErr := <-saveDone:
			if sErr != nil {
				t.Fatalf("SaveConfig after lock release: %v", sErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("SaveConfig did not finish after releasing file lock")
		}
	})

	// 3. Atomic RotateWorkerToken + concurrent race safety.
	t.Run("atomic_save_and_create_pairing_token", func(t *testing.T) {
		agentDir := t.TempDir()
		mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		tok1, info1, err := mgr.CreateWorker(Config{
			ID:          "atomic-worker",
			Name:        "Atomic Worker",
			Description: "initial desc",
			Env:         map[string]string{"W_VAR": "v1"},
			Worker:      &WorkerConfig{AllowedRoots: []string{"/data/a"}},
		})
		if err != nil || tok1 == "" {
			t.Fatalf("CreateWorker = (%q, %+v, %v)", tok1, info1, err)
		}
		if !info1.Config.HasToken() || info1.Config.Worker.TokenHash != "" || info1.Name != "Atomic Worker" {
			t.Fatalf("unexpected info1: %+v", info1)
		}
		if id, wd := mgr.matchWorkerToken(tok1); id != "atomic-worker" || wd == nil {
			t.Fatalf("matchWorkerToken(tok1) = (%q, %v)", id, wd)
		}

		// Rotation changes only the credential.
		tok2, info2, err := mgr.RotateWorkerToken("atomic-worker")
		if err != nil || tok2 == "" || tok2 == tok1 {
			t.Fatalf("RotateWorkerToken = (%q, %+v, %v)", tok2, info2, err)
		}
		if info2.Name != "Atomic Worker" || info2.Description != "initial desc" || info2.Config.Env["W_VAR"] != "v1" || len(info2.Config.Worker.AllowedRoots) != 1 || info2.Config.Worker.AllowedRoots[0] != "/data/a" {
			t.Fatalf("rotate lost preserved worker fields: %+v", info2)
		}
		if id, _ := mgr.matchWorkerToken(tok1); id != "" {
			t.Fatal("old token tok1 should have been invalidated after rotation")
		}
		if id, wd := mgr.matchWorkerToken(tok2); id != "atomic-worker" || wd == nil {
			t.Fatalf("new token tok2 did not match: (%q, %v)", id, wd)
		}

		// Reject local ID and non-worker driver.
		if _, _, err := mgr.RotateWorkerToken(LocalID); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("RotateWorkerToken(local) = %v, want ErrInvalidConfig", err)
		}
		if _, err := mgr.SaveConfig(Config{ID: "not-worker", Driver: DriverDocker, Docker: &DockerConfig{Container: "c1"}}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := mgr.RotateWorkerToken("not-worker"); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("RotateWorkerToken(docker) = %v, want ErrInvalidConfig", err)
		}

		// Concurrent RotateWorkerToken + SaveConfig under -race.
		var wg sync.WaitGroup
		errCh := make(chan error, 16)
		for i := 0; i < 4; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				for j := 0; j < 5; j++ {
					if _, _, err := mgr.RotateWorkerToken("atomic-worker"); err != nil {
						errCh <- err
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				for j := 0; j < 5; j++ {
					if _, err := mgr.SaveConfig(Config{
						ID:          "atomic-worker",
						Name:        "Atomic Worker",
						Description: "concurrent",
						Driver:      DriverWorker,
						Worker:      &WorkerConfig{AllowedRoots: []string{"/data/a"}},
					}); err != nil {
						errCh <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent RotateWorkerToken/SaveConfig error: %v", err)
		}
	})

	// 4. AcceptWorkerWebSocket rejects ?token= query parameter (Authorization: Bearer only).
	t.Run("accept_worker_websocket_rejects_query_token", func(t *testing.T) {
		mgr, err := NewManager(ManagerOptions{AgentDir: t.TempDir(), IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		token, _, err := mgr.CreateWorker(Config{ID: "bearer-only-worker"})
		if err != nil {
			t.Fatal(err)
		}

		// Query string ?token=... MUST be rejected with 401.
		reqQuery := httptest.NewRequest(http.MethodGet, "http://hub.local/ws/worker?token="+token, nil)
		recQuery := httptest.NewRecorder()
		mgr.AcceptWorkerWebSocket(recQuery, reqQuery)
		if recQuery.Code != http.StatusUnauthorized {
			t.Fatalf("query ?token= status = %d, want %d", recQuery.Code, http.StatusUnauthorized)
		}
		if got := extractBearerToken(reqQuery); got != "" {
			t.Fatalf("extractBearerToken accepted query token %q", got)
		}

		// Authorization: Bearer header is extracted properly.
		reqHeader := httptest.NewRequest(http.MethodGet, "http://hub.local/ws/worker", nil)
		reqHeader.Header.Set("Authorization", "Bearer "+token)
		if got := extractBearerToken(reqHeader); got != token {
			t.Fatalf("extractBearerToken(Bearer) = %q, want %q", got, token)
		}
	})
}

func TestOrdinaryEditPreservesCurrentDiskCredential(t *testing.T) {
	dir := t.TempDir()
	open := func() *Manager {
		m, err := NewManager(ManagerOptions{AgentDir: dir, IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		return m
	}
	a := open()
	old, info, err := a.RegisterWorker("desk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.SaveConfig(Config{ID: "ssh-box", Driver: DriverSSH, SSH: &SSHConfig{Host: "example.test", Password: "first"}}); err != nil {
		t.Fatal(err)
	}
	b := open()
	if err := a.RevokeWorker(old); err != nil {
		t.Fatal(err)
	}
	cfg := info.Config
	cfg.Description = "later edit"
	saved, err := b.SaveConfig(cfg)
	if err != nil || saved.Config.HasToken() {
		t.Fatalf("stale credential restored: %v %v", saved.Config.HasToken(), err)
	}
	if id, _ := open().matchWorkerToken(old); id != "" {
		t.Fatal("revoked token restored on disk")
	}
	newToken, _, err := a.RotateWorkerToken(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Worker.TokenHash = HashToken(old)
	if _, err = b.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Manager{b, open()} {
		if id, _ := m.matchWorkerToken(newToken); id != "desk" {
			t.Fatal("ordinary edit replaced the rotated credential")
		}
	}
	if _, err = a.SaveConfig(Config{ID: "ssh-box", Driver: DriverSSH, SSH: &SSHConfig{Host: "example.test", Password: "second"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = b.SaveConfig(Config{ID: "ssh-box", Driver: DriverSSH, SSH: &SSHConfig{Host: "example.test"}}); err != nil {
		t.Fatal(err)
	}
	if b.configs["ssh-box"].SSH.Password != "second" || open().configs["ssh-box"].SSH.Password != "second" {
		t.Fatal("stale ssh credential restored")
	}
}
