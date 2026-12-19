package env

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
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
	token, err := mgr.CreatePairingToken("my-worker")
	if err != nil || token == "" {
		t.Fatalf("CreatePairingToken = (%q, %v)", token, err)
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
