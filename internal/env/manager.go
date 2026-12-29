package env

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	defaultIdleTimeout  = 5 * time.Minute
	defaultReapInterval = 30 * time.Second
)

type EventType string

const (
	EventStatusChanged EventType = "status_changed"
	EventConfigSaved   EventType = "config_saved"
	EventConfigDeleted EventType = "config_deleted"
)

type Event struct {
	Type  EventType `json:"type"`
	EnvID string    `json:"envId"`
	Info  Info      `json:"info"`
}

type ManagerOptions struct {
	AgentDir     string
	LocalCWD     string
	IdleTimeout  time.Duration // 0 uses defaultIdleTimeout; <0 disables background idle reaper
	ReapInterval time.Duration // 0 uses defaultReapInterval
}

// Manager owns environment configuration persistence (AgentDir/environments.json),
// the built-in local environment, active Driver instances, idle connection reaping,
// worker pairing token issuance, WebSocket acceptance, and status subscriptions.
type Manager struct {
	mu           sync.RWMutex
	persistMu    sync.Mutex // serializes config mutations + disk I/O; always acquired BEFORE mu
	agentDir     string
	localCWD     string
	configs      map[string]Config
	drivers      map[string]Driver
	epochs       map[string]*atomic.Uint64
	subscribers  map[uint64]func(Event)
	nextSubID    uint64
	closed       bool
	idleTimeout  time.Duration
	reapInterval time.Duration
	reapStop     chan struct{}
	reapDone     chan struct{}
	closeOnce    sync.Once
}

func NewManager(opts ManagerOptions) (*Manager, error) {
	idleTimeout := opts.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = defaultIdleTimeout
	}
	reapInterval := opts.ReapInterval
	if reapInterval == 0 {
		reapInterval = defaultReapInterval
	}

	m := &Manager{
		agentDir:     strings.TrimSpace(opts.AgentDir),
		localCWD:     opts.LocalCWD,
		configs:      make(map[string]Config),
		drivers:      make(map[string]Driver),
		epochs:       make(map[string]*atomic.Uint64),
		subscribers:  make(map[uint64]func(Event)),
		idleTimeout:  idleTimeout,
		reapInterval: reapInterval,
	}

	// Register built-in local environment. Keep runtime localCWD separate from
	// persistable m.configs[LocalID].DefaultCWD so saving an unrelated remote
	// environment never freezes the first launch's LocalCWD in environments.json.
	localCfg := Config{
		ID:     LocalID,
		Name:   "Local",
		Driver: DriverLocal,
	}
	m.configs[LocalID] = localCfg
	localDrv := NewLocalDriver(localCfg)
	localDrv.setFallbackCWD(m.localCWD)
	m.installDriverLocked(LocalID, localDrv, false)

	if m.agentDir != "" {
		loaded, err := loadConfigsLenient(m.agentDir)
		if err != nil {
			return nil, err
		}
		for _, entry := range loaded {
			cfg := entry.cfg
			if cfg.ID == LocalID {
				if entry.err != nil {
					// Never let a corrupted local entry break the built-in local environment.
					continue
				}
				m.configs[LocalID] = cfg
				drv := NewLocalDriver(cfg)
				drv.setFallbackCWD(m.localCWD)
				m.installDriverLocked(LocalID, drv, false)
				continue
			}
			if entry.err != nil {
				if ValidateID(cfg.ID) == nil {
					if _, exists := m.drivers[cfg.ID]; !exists {
						m.configs[cfg.ID] = cfg
						m.drivers[cfg.ID] = newInvalidConfigDriver(cfg, entry.err)
					}
				}
				continue
			}
			drv, buildErr := m.buildDriver(cfg, m.emitStatusChanged)
			if buildErr != nil {
				if ValidateID(cfg.ID) == nil {
					if _, exists := m.drivers[cfg.ID]; !exists {
						m.configs[cfg.ID] = cfg
						m.drivers[cfg.ID] = newInvalidConfigDriver(cfg, buildErr)
					}
				}
				continue
			}
			m.configs[cfg.ID] = cfg
			m.installDriverLocked(cfg.ID, drv, false)
		}
	}

	if m.idleTimeout > 0 && m.reapInterval > 0 {
		m.reapStop = make(chan struct{})
		m.reapDone = make(chan struct{})
		go m.reapLoop()
	}
	return m, nil
}

func (m *Manager) emitStatusChanged(info Info) {
	m.emit(Event{
		Type:  EventStatusChanged,
		EnvID: info.ID,
		Info:  info,
	})
}

func (m *Manager) buildDriver(cfg Config, onStatus func(Info)) (Driver, error) {
	switch cfg.Driver {
	case DriverLocal:
		d := NewLocalDriver(cfg)
		if cfg.ID == LocalID {
			d.setFallbackCWD(m.localCWD)
		}
		return d, nil
	case DriverSSH:
		d, err := NewSSHDriver(cfg)
		if err != nil {
			return nil, err
		}
		d.onStatusChange = onStatus
		return d, nil
	case DriverDocker:
		d, err := NewDockerDriver(cfg)
		if err != nil {
			return nil, err
		}
		d.onStatusChange = onStatus
		return d, nil
	case DriverWorker:
		d, err := NewWorkerDriver(cfg)
		if err != nil {
			return nil, err
		}
		d.onStatusChange = onStatus
		return d, nil
	default:
		return nil, fmt.Errorf("%w: unsupported driver %q", ErrInvalidConfig, cfg.Driver)
	}
}

func (m *Manager) reapLoop() {
	defer close(m.reapDone)
	ticker := time.NewTicker(m.reapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.reapStop:
			return
		case <-ticker.C:
			m.ReapIdle(m.idleTimeout)
		}
	}
}

// ReapIdle evicts idle pooled connections that have zero active operations and
// have been unused for at least idleFor. Returns the count of evicted drivers.
func (m *Manager) ReapIdle(idleFor time.Duration) int {
	m.mu.RLock()
	drivers := make([]Driver, 0, len(m.drivers))
	for _, d := range m.drivers {
		drivers = append(drivers, d)
	}
	m.mu.RUnlock()

	type idleEvictable interface {
		EvictIfIdle(time.Duration) bool
	}
	evicted := 0
	for _, d := range drivers {
		if ev, ok := d.(idleEvictable); ok {
			if ev.EvictIfIdle(idleFor) {
				evicted++
			}
		}
	}
	return evicted
}

// List returns redacted Info snapshots for all environments with ZERO network I/O.
// The built-in local environment is always first, followed by others sorted by ID.
func (m *Manager) List() []Info {
	m.mu.RLock()
	drivers := make([]Driver, 0, len(m.drivers))
	for _, d := range m.drivers {
		drivers = append(drivers, d)
	}
	m.mu.RUnlock()

	infos := make([]Info, 0, len(drivers))
	for _, d := range drivers {
		infos = append(infos, d.SnapshotInfo())
	}
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].ID == LocalID {
			return true
		}
		if infos[j].ID == LocalID {
			return false
		}
		return infos[i].ID < infos[j].ID
	})
	return infos
}

// GetInfo returns the redacted Info snapshot for id with ZERO network I/O.
func (m *Manager) GetInfo(id string) (Info, bool) {
	id = NormalizeID(id)
	m.mu.RLock()
	d, ok := m.drivers[id]
	m.mu.RUnlock()
	if !ok {
		return Info{}, false
	}
	return d.SnapshotInfo(), true
}

// Acquire returns a connected/ready Driver for id.
// Returns ErrOffline for a disconnected worker, lazy-connects for ssh/docker,
// and returns ErrNotFound if id does not exist.
func (m *Manager) Acquire(ctx context.Context, id string) (Driver, error) {
	if m == nil {
		return nil, fmt.Errorf("%w: environment manager is nil", ErrOffline)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	m.mu.RLock()
	if err := checkBinding(ctx); err != nil {
		m.mu.RUnlock()
		return nil, err
	}
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrOffline
	}
	d, ok := m.drivers[id]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: environment %q", ErrNotFound, id)
	}

	switch drv := d.(type) {
	case *LocalDriver:
		return drv, nil
	case *WorkerDriver:
		if !drv.isOnline() {
			return nil, fmt.Errorf("%w: worker %q is not connected", ErrOffline, id)
		}
		return drv, nil
	case *SSHDriver:
		if err := drv.ensureConnected(ctx); err != nil {
			return nil, err
		}
		return drv, nil
	case *DockerDriver:
		if err := drv.ensureConnected(ctx); err != nil {
			return nil, err
		}
		return drv, nil
	case *invalidConfigDriver:
		return nil, drv.err
	default:
		return d, nil
	}
}

// SaveConfig creates or updates an environment configuration and persists environments.json.
// Existing secrets (SSH.Password, Worker.TokenHash) are preserved if omitted during an update.
func (m *Manager) SaveConfig(cfg Config) (Info, error) {
	next := cfg.Clone()
	next.ID = strings.TrimSpace(next.ID)
	if next.ID == "" {
		return Info{}, fmt.Errorf("%w: environment id is required", ErrInvalidConfig)
	}
	if next.Driver == "" && next.ID == LocalID {
		next.Driver = DriverLocal
	}
	clearDerivedSecretFlags(&next)
	if err := next.Validate(); err != nil {
		return Info{}, err
	}

	m.persistMu.Lock()
	info, oldToClose, updateWorkerInPlace, err := m.saveConfigUnderPersistMu(next, upsertConfig)
	m.persistMu.Unlock()
	if err != nil {
		return Info{}, err
	}

	m.finishSaveSideEffects(info, oldToClose, updateWorkerInPlace)
	return info, nil
}

// saveConfigUnderPersistMu executes config secret preservation, driver construction,
// cross-process merged disk persistence (WITHOUT holding m.mu), and atomic live state commit.
// Caller MUST hold m.persistMu and MUST NOT hold m.mu.
func (m *Manager) saveConfigUnderPersistMu(next Config, mode configWrite) (Info, Driver, *WorkerDriver, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Info{}, nil, nil, ErrOffline
	}
	existing, existed := m.configs[next.ID]
	existingDrv, hasExistingDrv := m.drivers[next.ID]
	m.mu.RUnlock()

	if existed && mode == registerWorker {
		return Info{}, nil, nil, errWorkerIDTaken
	}
	if existed && mode == upsertConfig {
		preserveSecrets(&next, existing)
	}
	if next.Driver == DriverWorker && next.Worker == nil {
		next.Worker = &WorkerConfig{}
	}

	// Build replacement driver BEFORE writing environments.json so an invalid
	// driver build never leaves disk and live state out of sync.
	var (
		updateWorkerInPlace *WorkerDriver
		newDrv              Driver
	)
	if hasExistingDrv {
		if wd, isWorker := existingDrv.(*WorkerDriver); isWorker && next.Driver == DriverWorker {
			oldToken := ""
			if existing.Worker != nil {
				oldToken = existing.Worker.TokenHash
			}
			newToken := ""
			if next.Worker != nil {
				newToken = next.Worker.TokenHash
			}
			if oldToken != "" && newToken != oldToken {
				// Token rotated: replace driver to disconnect stale client.
				var err error
				newDrv, err = m.buildDriver(next, m.emitStatusChanged)
				if err != nil {
					return Info{}, nil, nil, err
				}
			} else {
				updateWorkerInPlace = wd
			}
		} else {
			var err error
			newDrv, err = m.buildDriver(next, m.emitStatusChanged)
			if err != nil {
				return Info{}, nil, nil, err
			}
		}
	} else {
		var err error
		newDrv, err = m.buildDriver(next, m.emitStatusChanged)
		if err != nil {
			return Info{}, nil, nil, err
		}
	}

	// Persist environments.json via locked read-modify-write WITHOUT holding m.mu
	// so List/GetInfo/Acquire never stall behind disk or file-lock waits.
	var persistErr error
	if next.ID == LocalID && isDefaultLocalConfig(next) {
		persistErr = DeleteConfigOnDisk(m.agentDir, LocalID)
	} else {
		var previousHash string
		if existing.Worker != nil {
			previousHash = existing.Worker.TokenHash
		}
		persistErr = writeConfigOnDisk(m.agentDir, next, mode, previousHash)
	}
	if persistErr != nil {
		if newDrv != nil {
			_ = newDrv.Close()
		}
		return Info{}, nil, nil, persistErr
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		if newDrv != nil {
			_ = newDrv.Close()
		}
		return Info{}, nil, nil, ErrOffline
	}

	var oldToClose Driver
	var info Info
	if updateWorkerInPlace != nil {
		updateWorkerInPlace.updateConfig(next)
		info = updateWorkerInPlace.SnapshotInfo()
	} else {
		if hasExistingDrv {
			oldToClose = existingDrv
		}
		m.installDriverLocked(next.ID, newDrv, !sameEndpoint(existing, next))
		info = newDrv.SnapshotInfo()
	}
	m.configs[next.ID] = next
	m.mu.Unlock()

	return info, oldToClose, updateWorkerInPlace, nil
}

func (m *Manager) finishSaveSideEffects(info Info, oldToClose Driver, updateWorkerInPlace *WorkerDriver) {
	if oldToClose != nil {
		_ = oldToClose.Close()
	}
	if updateWorkerInPlace != nil {
		updateWorkerInPlace.pushCurrentConfig()
	}
	m.emit(Event{
		Type:  EventConfigSaved,
		EnvID: info.ID,
		Info:  info,
	})
}

func preserveSecrets(next *Config, existing Config) {
	if next.SSH != nil && next.SSH.Password == "" && existing.SSH != nil && existing.SSH.Password != "" {
		next.SSH.Password = existing.SSH.Password
	}
	if next.Driver == DriverWorker && existing.Worker != nil && existing.Worker.TokenHash != "" {
		if next.Worker == nil {
			next.Worker = &WorkerConfig{}
		}
		if next.Worker.TokenHash == "" {
			next.Worker.TokenHash = existing.Worker.TokenHash
		}
	}
}

func isDefaultLocalConfig(cfg Config) bool {
	return cfg.ID == LocalID &&
		cfg.Driver == DriverLocal &&
		(cfg.Name == "" || cfg.Name == "Local") &&
		cfg.Description == "" &&
		cfg.DefaultCWD == "" &&
		cfg.ShellPath == "" &&
		cfg.CommandPrefix == "" &&
		len(cfg.Env) == 0
}

// DeleteConfig deletes a configured environment. Deleting the built-in local
// environment is forbidden.
func (m *Manager) DeleteConfig(id string) error {
	id = NormalizeID(id)
	if id == LocalID {
		return fmt.Errorf("%w: cannot delete built-in %q environment", ErrInvalidConfig, LocalID)
	}

	m.persistMu.Lock()
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		m.persistMu.Unlock()
		return ErrOffline
	}
	_, ok := m.drivers[id]
	m.mu.RUnlock()
	if !ok {
		m.persistMu.Unlock()
		return fmt.Errorf("%w: environment %q", ErrNotFound, id)
	}

	if err := DeleteConfigOnDisk(m.agentDir, id); err != nil {
		m.persistMu.Unlock()
		return err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.persistMu.Unlock()
		return ErrOffline
	}
	drv, ok := m.drivers[id]
	if !ok {
		m.mu.Unlock()
		m.persistMu.Unlock()
		return fmt.Errorf("%w: environment %q", ErrNotFound, id)
	}
	info := drv.SnapshotInfo()
	if epoch := m.epochs[id]; epoch != nil {
		epoch.Add(1)
	}
	delete(m.epochs, id)
	delete(m.drivers, id)
	delete(m.configs, id)
	m.mu.Unlock()
	m.persistMu.Unlock()

	_ = drv.Close()
	m.emit(Event{
		Type:  EventConfigDeleted,
		EnvID: id,
		Info:  info,
	})
	return nil
}

// Test probes an existing environment by ID via Driver.Ping.
func (m *Manager) Test(ctx context.Context, id string) (Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id = NormalizeID(id)
	m.mu.RLock()
	d, ok := m.drivers[id]
	m.mu.RUnlock()
	if !ok {
		return Info{}, fmt.Errorf("%w: environment %q", ErrNotFound, id)
	}
	return d.Ping(ctx)
}

// TestConfig probes a candidate environment configuration without mutating persisted state.
// If cfg.ID matches an existing config and omits secrets, existing secrets are used for the probe.
func (m *Manager) TestConfig(ctx context.Context, cfg Config) (Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	candidate := cfg.Clone()
	candidate.ID = strings.TrimSpace(candidate.ID)
	if candidate.ID == "" {
		candidate.ID = "test-probe"
	}
	clearDerivedSecretFlags(&candidate)
	if err := candidate.Validate(); err != nil {
		return Info{}, err
	}

	m.mu.RLock()
	existing, hasExisting := m.configs[candidate.ID]
	existingDrv := m.drivers[candidate.ID]
	m.mu.RUnlock()

	if hasExisting {
		preserveSecrets(&candidate, existing)
	}

	if candidate.Driver == DriverWorker {
		if wd, ok := existingDrv.(*WorkerDriver); ok {
			return wd.Ping(ctx)
		}
		return Info{
			ID:     candidate.ID,
			Name:   candidate.Name,
			Driver: DriverWorker,
			Status: StatusOffline,
			Config: candidate.Redacted(),
		}, ErrOffline
	}

	// Build ephemeral driver with onStatus == nil so probing unsaved/edited
	// configs NEVER emits spurious EventStatusChanged onto Manager's live stream.
	tmp, err := m.buildDriver(candidate, nil)
	if err != nil {
		return Info{}, err
	}
	defer tmp.Close()
	return tmp.Ping(ctx)
}

// CreatePairingToken generates a fresh cryptographically random pairing token
// for worker environment id, stores its SHA-256 hash in the config, persists
// environments.json, and returns the plaintext token once.
// If id does not yet exist, a Worker environment configuration is created for it.
func (m *Manager) CreatePairingToken(id string) (string, error) {
	token, _, err := m.SaveAndCreatePairingToken(Config{
		ID:     id,
		Driver: DriverWorker,
	})
	return token, err
}

// SaveAndCreatePairingToken atomically creates or updates a worker environment
// configuration with a freshly generated pairing token hash, persists
// environments.json, and returns the plaintext token once alongside the redacted
// Info snapshot.
func (m *Manager) SaveAndCreatePairingToken(cfg Config) (string, Info, error) {
	id := strings.TrimSpace(cfg.ID)
	if err := ValidateID(id); err != nil {
		return "", Info{}, err
	}
	if id == LocalID {
		return "", Info{}, fmt.Errorf("%w: cannot create worker pairing token for %q", ErrInvalidConfig, LocalID)
	}
	if cfg.Driver != "" && cfg.Driver != DriverWorker {
		return "", Info{}, fmt.Errorf("%w: worker pairing token requires %q driver, got %q", ErrInvalidConfig, DriverWorker, cfg.Driver)
	}

	token, err := GenerateToken()
	if err != nil {
		return "", Info{}, err
	}
	tokenHash := HashToken(token)

	m.persistMu.Lock()
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		m.persistMu.Unlock()
		return "", Info{}, ErrOffline
	}
	existing, exists := m.configs[id]
	m.mu.RUnlock()

	var next Config
	if exists {
		if existing.Driver != DriverWorker {
			m.persistMu.Unlock()
			return "", Info{}, fmt.Errorf("%w: environment %q uses driver %q, not worker", ErrInvalidConfig, id, existing.Driver)
		}
		next = existing.Clone()
		mergeWorkerPairingFields(&next, cfg)
		if next.Worker == nil {
			next.Worker = &WorkerConfig{}
		}
		next.Worker.TokenHash = tokenHash
	} else {
		next = cfg.Clone()
		next.ID = id
		next.Driver = DriverWorker
		if strings.TrimSpace(next.Name) == "" {
			next.Name = id
		}
		if next.Worker == nil {
			next.Worker = &WorkerConfig{}
		}
		next.Worker.TokenHash = tokenHash
	}
	clearDerivedSecretFlags(&next)
	if err := next.Validate(); err != nil {
		m.persistMu.Unlock()
		return "", Info{}, err
	}

	info, oldToClose, updateWorkerInPlace, err := m.saveConfigUnderPersistMu(next, upsertConfig)
	m.persistMu.Unlock()
	if err != nil {
		return "", Info{}, err
	}

	m.finishSaveSideEffects(info, oldToClose, updateWorkerInPlace)
	return token, info, nil
}

// RegisterWorker allocates a new identity. Re-pairing an existing identity
// is an explicit, separate operation because it invalidates live sessions.
func (m *Manager) RegisterWorker(preferredID string) (string, Info, error) {
	if err := ValidateID(preferredID); err != nil {
		return "", Info{}, err
	}
	token, err := GenerateToken()
	if err != nil {
		return "", Info{}, err
	}
	next := Config{Driver: DriverWorker, Worker: &WorkerConfig{TokenHash: HashToken(token)}}
	m.persistMu.Lock()
	for n := 1; ; n++ {
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("-%d", n)
		}
		next.ID = preferredID[:min(len(preferredID), 64-len(suffix))] + suffix
		if next.ID == LocalID {
			continue
		}
		next.Name = next.ID
		info, old, update, err := m.saveConfigUnderPersistMu(next, registerWorker)
		if errors.Is(err, errWorkerIDTaken) {
			continue
		}
		m.persistMu.Unlock()
		if err != nil {
			return "", Info{}, err
		}
		m.finishSaveSideEffects(info, old, update)
		return token, info, nil
	}
}

// RevokeWorker invalidates only the caller's own pairing, without granting
// the device permission to delete the server's configuration or history.
func (m *Manager) RevokeWorker(token string) error {
	m.persistMu.Lock()
	id, driver := m.matchWorkerToken(token)
	if driver == nil {
		m.persistMu.Unlock()
		return ErrAccessDenied
	}
	m.mu.RLock()
	next := m.configs[id].Clone()
	m.mu.RUnlock()
	next.Worker.TokenHash = ""
	info, old, update, err := m.saveConfigUnderPersistMu(next, revokeWorker)
	m.persistMu.Unlock()
	if err != nil {
		return err
	}
	m.finishSaveSideEffects(info, old, update)
	return nil
}

func mergeWorkerPairingFields(next *Config, cfg Config) {
	if cfg.Name != "" {
		next.Name = cfg.Name
	}
	if cfg.Description != "" {
		next.Description = cfg.Description
	}
	if cfg.DefaultCWD != "" {
		next.DefaultCWD = cfg.DefaultCWD
	}
	if cfg.ShellPath != "" {
		next.ShellPath = cfg.ShellPath
	}
	if cfg.CommandPrefix != "" {
		next.CommandPrefix = cfg.CommandPrefix
	}
	if cfg.Env != nil {
		next.Env = make(map[string]string, len(cfg.Env))
		for k, v := range cfg.Env {
			next.Env[k] = v
		}
	}
	if next.Worker == nil {
		next.Worker = &WorkerConfig{}
	}
	if cfg.Worker != nil && cfg.Worker.AllowedRoots != nil {
		next.Worker.AllowedRoots = append([]string(nil), cfg.Worker.AllowedRoots...)
	}
}

// AcceptWorkerWebSocket authenticates a reverse-connecting WorkerClient via
// Bearer token, completes the worker handshake, and serves the multiplexed
// connection until it closes.
func (m *Manager) AcceptWorkerWebSocket(w http.ResponseWriter, r *http.Request) {
	token := extractBearerToken(r)
	if token == "" {
		http.Error(w, "missing authorization token", http.StatusUnauthorized)
		return
	}

	envID, wd := m.matchWorkerToken(token)
	if wd == nil {
		http.Error(w, "invalid worker token", http.StatusUnauthorized)
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(workerWSReadLimit)
	defer ws.Close(websocket.StatusNormalClosure, "closed")

	hsCtx, hsCancel := context.WithTimeout(r.Context(), workerHandshakeTimeout)
	_, raw, err := ws.Read(hsCtx)
	hsCancel()
	if err != nil {
		return
	}
	frame, err := decodeWorkerFrame(raw)
	if err != nil || frame.typ != frameHello {
		_ = writeHandshakeAck(ws, workerHelloAck{OK: false, Error: "expected hello frame"})
		return
	}
	var hello workerHello
	if err := json.Unmarshal(frame.payload, &hello); err != nil {
		_ = writeHandshakeAck(ws, workerHelloAck{OK: false, Error: "invalid hello payload"})
		return
	}
	if hello.ID != "" && hello.ID != envID {
		_ = writeHandshakeAck(ws, workerHelloAck{OK: false, Error: fmt.Sprintf("worker id %q does not match token env %q", hello.ID, envID)})
		return
	}
	hello.ID = envID

	sentRoots := wd.configuredAllowedRoots()
	if err := writeHandshakeAck(ws, workerHelloAck{
		OK:           true,
		EnvID:        envID,
		AllowedRoots: sentRoots,
	}); err != nil {
		return
	}

	wd.attach(r.Context(), ws, hello, sentRoots)
}

func writeHandshakeAck(ws *websocket.Conn, ack workerHelloAck) error {
	payload, err := json.Marshal(ack)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return ws.Write(ctx, websocket.MessageBinary, encodeWorkerFrame(0, frameHelloAck, payload))
}

func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func (m *Manager) matchWorkerToken(token string) (string, *WorkerDriver) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return "", nil
	}
	for id, cfg := range m.configs {
		if cfg.Driver != DriverWorker || cfg.Worker == nil || cfg.Worker.TokenHash == "" {
			continue
		}
		if VerifyToken(token, cfg.Worker.TokenHash) {
			if wd, ok := m.drivers[id].(*WorkerDriver); ok {
				return id, wd
			}
		}
	}
	return "", nil
}

// Subscribe registers a listener for environment status and configuration events.
// Returns an idempotent unsubscribe function.
func (m *Manager) Subscribe(fn func(Event)) func() {
	if fn == nil {
		return func() {}
	}
	m.mu.Lock()
	m.nextSubID++
	id := m.nextSubID
	m.subscribers[id] = fn
	m.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.subscribers, id)
			m.mu.Unlock()
		})
	}
}

func (m *Manager) emit(ev Event) {
	m.mu.RLock()
	if len(m.subscribers) == 0 {
		m.mu.RUnlock()
		return
	}
	subs := make([]func(Event), 0, len(m.subscribers))
	for _, fn := range m.subscribers {
		subs = append(subs, fn)
	}
	m.mu.RUnlock()

	for _, fn := range subs {
		fn(ev)
	}
}

// Close stops the background idle reaper and closes all managed drivers.
func (m *Manager) Close() error {
	var closeErr error
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		stopCh := m.reapStop
		doneCh := m.reapDone
		drivers := make([]Driver, 0, len(m.drivers))
		for _, d := range m.drivers {
			drivers = append(drivers, d)
		}
		m.mu.Unlock()

		if stopCh != nil {
			close(stopCh)
			<-doneCh
		}
		for _, d := range drivers {
			if err := d.Close(); err != nil {
				closeErr = errors.Join(closeErr, err)
			}
		}
	})
	return closeErr
}

// invalidConfigDriver exposes a persisted environment config that failed
// validation or driver construction with StatusError + LastError so Hub startup
// remains healthy for local and all other valid environments.
type invalidConfigDriver struct {
	cfg Config
	err error
}

func newInvalidConfigDriver(cfg Config, err error) *invalidConfigDriver {
	cloned := cfg.Clone()
	if strings.TrimSpace(cloned.Name) == "" {
		cloned.Name = cloned.ID
	}
	return &invalidConfigDriver{
		cfg: cloned,
		err: err,
	}
}

func (d *invalidConfigDriver) ID() string           { return d.cfg.ID }
func (d *invalidConfigDriver) Kind() DriverKind     { return d.cfg.Driver }
func (d *invalidConfigDriver) PathStyle() PathStyle { return PathStylePOSIX }
func (d *invalidConfigDriver) Close() error         { return nil }

func (d *invalidConfigDriver) SnapshotInfo() Info {
	errMsg := ""
	if d.err != nil {
		errMsg = d.err.Error()
	}
	return Info{
		ID:          d.cfg.ID,
		Name:        d.cfg.Name,
		Description: d.cfg.Description,
		Driver:      d.cfg.Driver,
		PathStyle:   PathStylePOSIX,
		DefaultCWD:  d.cfg.DefaultCWD,
		Status:      StatusError,
		LastError:   errMsg,
		Config:      d.cfg.Redacted(),
	}
}

func (d *invalidConfigDriver) Exec(context.Context, ExecRequest, OutputSink) (ExitStatus, error) {
	return ExitStatus{}, d.err
}

func (d *invalidConfigDriver) OpenPTY(context.Context, PTYOptions) (PTYSession, error) {
	return nil, d.err
}

func (d *invalidConfigDriver) FileIO() FileIO {
	return invalidConfigFileIO{err: d.err}
}

func (d *invalidConfigDriver) Ping(context.Context) (Info, error) {
	return d.SnapshotInfo(), d.err
}

type invalidConfigFileIO struct {
	err error
}

func (f invalidConfigFileIO) Stat(context.Context, string) (FileInfo, error) {
	return FileInfo{}, f.err
}
func (f invalidConfigFileIO) Lstat(context.Context, string) (FileInfo, error) {
	return FileInfo{}, f.err
}
func (f invalidConfigFileIO) Readlink(context.Context, string) (string, error) { return "", f.err }
func (f invalidConfigFileIO) Realpath(context.Context, string) (string, error) { return "", f.err }
func (f invalidConfigFileIO) ReadDir(context.Context, string) ([]DirEntry, error) {
	return nil, f.err
}
func (f invalidConfigFileIO) OpenRead(context.Context, string) (io.ReadCloser, FileInfo, error) {
	return nil, FileInfo{}, f.err
}
func (f invalidConfigFileIO) WriteAtomic(context.Context, string, io.Reader, fs.FileMode) error {
	return f.err
}
func (f invalidConfigFileIO) MkdirAll(context.Context, string, fs.FileMode) error { return f.err }
func (f invalidConfigFileIO) Remove(context.Context, string) error                { return f.err }
func (f invalidConfigFileIO) RemoveAll(context.Context, string) error             { return f.err }
