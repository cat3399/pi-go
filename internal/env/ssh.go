package env

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	defaultSSHDialTimeout = 15 * time.Second
	defaultSSHKeepalive   = 30 * time.Second
	defaultSSHKillTimeout = 3 * time.Second
)

// SSHDriver connects to a remote host over SSH with a pooled persistent
// *ssh.Client, active Exec/PTY/FileIO refcounting, lazy connect/reconnect,
// PGID-tracked process tree termination on cancel, and pooled SFTP v3 with
// automatic POSIX shell fallback.
type sshDialCall struct {
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	prevStatus Status
	prevError  string
	err        error
}

var errDialAllWaitersCanceled = errors.New("ssh dial canceled by callers")

type SSHDriver struct {
	connectionEpoch
	mu              sync.Mutex
	cfg             Config
	info            Info
	client          *ssh.Client
	dialing         *sshDialCall
	sftp            *sftpClient
	sftpSession     *ssh.Session
	sftpUnsupported bool
	activeOps       int
	lastUsed        time.Time
	keepaliveStop   chan struct{}
	closed          bool
	connectCount    atomic.Int64 // observability for pooling tests

	dialTimeout       time.Duration
	keepaliveInterval time.Duration
	killTimeout       time.Duration
	sshConfigPath     string // optional override (default ~/.ssh/config)
	onStatusChange    func(Info)
}

// NewSSHDriver creates a lazy SSHDriver (performs zero network I/O at construction).
func NewSSHDriver(cfg Config) (*SSHDriver, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Driver != DriverSSH || cfg.SSH == nil {
		return nil, fmt.Errorf("%w: ssh config is required", ErrInvalidConfig)
	}
	cloned := cfg.Clone()
	if strings.TrimSpace(cloned.Name) == "" {
		cloned.Name = cloned.ID
	}
	d := &SSHDriver{
		cfg:               cloned,
		dialTimeout:       defaultSSHDialTimeout,
		keepaliveInterval: defaultSSHKeepalive,
		killTimeout:       defaultSSHKillTimeout,
		info: Info{
			ID:          cloned.ID,
			Name:        cloned.Name,
			Description: cloned.Description,
			Driver:      DriverSSH,
			PathStyle:   PathStylePOSIX,
			DefaultCWD:  cloned.DefaultCWD,
			Status:      StatusReady,
			Capabilities: Capabilities{
				Exec:   true,
				FileIO: true,
				PTY:    true,
				Search: true,
			},
			Config: cloned.Redacted(),
		},
	}
	return d, nil
}

func (d *SSHDriver) ID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.ID
}

func (d *SSHDriver) Kind() DriverKind {
	return DriverSSH
}

func (d *SSHDriver) PathStyle() PathStyle {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.info.PathStyle == "" {
		return PathStylePOSIX
	}
	return d.info.PathStyle
}

// SnapshotInfo returns cached driver metadata with ZERO network I/O.
func (d *SSHDriver) SnapshotInfo() Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.info
	out.Config = d.cfg.Redacted()
	return out
}

// ActiveOps returns the number of currently active Exec, PTY, and FileIO operations.
func (d *SSHDriver) ActiveOps() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.activeOps
}

// EvictIfIdle closes the pooled SSH client if there are NO active operations
// and the connection has been idle for at least idleFor.
func (d *SSHDriver) EvictIfIdle(idleFor time.Duration) bool {
	d.mu.Lock()
	if d.activeOps > 0 || d.client == nil {
		d.mu.Unlock()
		return false
	}
	if idleFor > 0 && time.Since(d.lastUsed) < idleFor {
		d.mu.Unlock()
		return false
	}
	client, sftpCli, sftpSess, stopCh := d.detachLocked()
	d.info.Status = StatusReady
	d.info.LastError = ""
	infoCopy := d.info
	infoCopy.Config = d.cfg.Redacted()
	cb := d.onStatusChange
	d.mu.Unlock()

	closeSSHResources(client, sftpCli, sftpSess, stopCh)
	if cb != nil {
		cb(infoCopy)
	}
	return true
}

func (d *SSHDriver) detachLocked() (*ssh.Client, *sftpClient, *ssh.Session, chan struct{}) {
	client := d.client
	sftpCli := d.sftp
	sftpSess := d.sftpSession
	stopCh := d.keepaliveStop
	d.client = nil
	d.sftp = nil
	d.sftpSession = nil
	d.sftpUnsupported = false
	d.keepaliveStop = nil
	return client, sftpCli, sftpSess, stopCh
}

func closeSSHResources(client *ssh.Client, sftpCli *sftpClient, sftpSess *ssh.Session, stopCh chan struct{}) {
	if stopCh != nil {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
	}
	if sftpCli != nil {
		_ = sftpCli.Close()
	}
	if sftpSess != nil {
		_ = sftpSess.Close()
	}
	if client != nil {
		_ = client.Close()
	}
}

func (d *SSHDriver) effectiveKillTimeout() time.Duration {
	d.mu.Lock()
	t := d.killTimeout
	d.mu.Unlock()
	if t <= 0 {
		return defaultSSHKillTimeout
	}
	return t
}

func (d *SSHDriver) Close() error {
	d.mu.Lock()
	d.closed = true
	dialing := d.dialing
	d.dialing = nil
	client, sftpCli, sftpSess, stopCh := d.detachLocked()
	d.info.Status = StatusReady
	d.mu.Unlock()
	if dialing != nil {
		dialing.cancel()
	}
	closeSSHResources(client, sftpCli, sftpSess, stopCh)
	return nil
}

func (d *SSHDriver) resolveDialParams() (addr, userName string, clientCfg *ssh.ClientConfig, agentCloser io.Closer, err error) {
	d.mu.Lock()
	cfg := d.cfg.Clone()
	sshCfgPath := d.sshConfigPath
	timeout := d.dialTimeout
	d.mu.Unlock()

	sc := cfg.SSH
	homeDir, _ := os.UserHomeDir()
	host := strings.TrimSpace(sc.Host)
	port := sc.Port
	userName = strings.TrimSpace(sc.User)

	var resolved ResolvedSSHConfig
	useSSHConfig := sc.UseSSHConfig == nil || *sc.UseSSHConfig
	if useSSHConfig {
		if sshCfgPath == "" && homeDir != "" {
			sshCfgPath = filepath.Join(homeDir, ".ssh", "config")
		}
		if sshCfgPath != "" {
			resolved = ResolveSSHConfigFile(sshCfgPath, host, homeDir)
		}
	}
	if resolved.HostName != "" {
		host = resolved.HostName
	}
	if port == 0 {
		port = resolved.Port
	}
	if port == 0 {
		port = 22
	}
	if userName == "" {
		userName = resolved.User
	}
	if userName == "" {
		if u, uErr := user.Current(); uErr == nil && u.Username != "" {
			userName = u.Username
		}
	}

	var authMethods []ssh.AuthMethod
	var signers []ssh.Signer

	// 1. SSH agent (SSH_AUTH_SOCK)
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, dialErr := net.DialTimeout("unix", sock, 2*time.Second); dialErr == nil {
			agentCloser = conn
			ag := agent.NewClient(conn)
			authMethods = append(authMethods, ssh.PublicKeysCallback(ag.Signers))
		}
	}

	// 2. Explicit IdentityFile + ~/.ssh/config IdentityFiles + default key files
	var keyPaths []string
	seenKeys := make(map[string]struct{})
	addKey := func(p string) {
		if p == "" {
			return
		}
		expanded := expandLocalTilde(strings.TrimSpace(p), homeDir)
		if _, ok := seenKeys[expanded]; !ok {
			seenKeys[expanded] = struct{}{}
			keyPaths = append(keyPaths, expanded)
		}
	}
	addKey(sc.IdentityFile)
	for _, p := range resolved.IdentityFiles {
		addKey(p)
	}
	if homeDir != "" {
		addKey(filepath.Join(homeDir, ".ssh", "id_ed25519"))
		addKey(filepath.Join(homeDir, ".ssh", "id_ecdsa"))
		addKey(filepath.Join(homeDir, ".ssh", "id_rsa"))
	}
	for _, kp := range keyPaths {
		keyData, readErr := os.ReadFile(kp)
		if readErr != nil {
			continue
		}
		signer, parseErr := ssh.ParsePrivateKey(keyData)
		if parseErr != nil {
			continue
		}
		signers = append(signers, signer)
	}
	if len(signers) > 0 {
		authMethods = append(authMethods, ssh.PublicKeys(signers...))
	}

	// 3. Explicit password + keyboard-interactive fallback
	if sc.Password != "" {
		pw := sc.Password
		authMethods = append(authMethods, ssh.Password(pw))
		authMethods = append(authMethods, ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				answers[i] = pw
			}
			return answers, nil
		}))
	}

	// Host key verification
	var hostKeyCallback ssh.HostKeyCallback
	if sc.InsecureIgnoreHostKey {
		hostKeyCallback = ssh.InsecureIgnoreHostKey()
	} else {
		khPath := expandLocalTilde(strings.TrimSpace(sc.KnownHosts), homeDir)
		if khPath == "" && homeDir != "" {
			khPath = filepath.Join(homeDir, ".ssh", "known_hosts")
		}
		if khPath == "" {
			if agentCloser != nil {
				_ = agentCloser.Close()
			}
			return "", "", nil, nil, fmt.Errorf("%w: known_hosts path unavailable and insecureIgnoreHostKey is false", ErrAccessDenied)
		}
		cb, khErr := knownhosts.New(khPath)
		if khErr != nil {
			if agentCloser != nil {
				_ = agentCloser.Close()
			}
			return "", "", nil, nil, fmt.Errorf("%w: load known_hosts %q: %v (set knownHosts or insecureIgnoreHostKey)", ErrAccessDenied, khPath, khErr)
		}
		hostKeyCallback = cb
	}

	addr = net.JoinHostPort(host, strconv.Itoa(port))
	clientCfg = &ssh.ClientConfig{
		User:            userName,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
		Timeout:         timeout,
	}
	return addr, userName, clientCfg, agentCloser, nil
}

func (d *SSHDriver) dialSSH(ctx context.Context) (*ssh.Client, error) {
	addr, _, clientCfg, agentCloser, err := d.resolveDialParams()
	if err != nil {
		return nil, err
	}
	if agentCloser != nil {
		defer agentCloser.Close()
	}

	dialer := &net.Dialer{Timeout: clientCfg.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", addr, err)
	}

	// Abort handshake if ctx is canceled mid-handshake.
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	if clientCfg.Timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(clientCfg.Timeout))
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, clientCfg)
	close(stopWatch)
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, interruptedErr(ctx)
		}
		return nil, fmt.Errorf("ssh handshake %s: %w", addr, err)
	}
	if clientCfg.Timeout > 0 {
		_ = conn.SetDeadline(time.Time{})
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// acquireClient returns a connected pooled *ssh.Client and increments activeOps.
// Concurrent callers share a single in-flight dial handshake, and caller context
// cancellation restores the pre-dial status instead of poisoning StatusError.
// The returned release function MUST be called exactly once when the operation finishes.
func (d *SSHDriver) acquireClient(ctx context.Context) (*ssh.Client, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, interruptedErr(ctx)
	}

	for {
		d.mu.Lock()
		if err := checkBinding(ctx); err != nil {
			d.mu.Unlock()
			return nil, nil, err
		}
		if d.closed {
			d.mu.Unlock()
			return nil, nil, ErrOffline
		}
		if d.client != nil {
			cli := d.client
			d.activeOps++
			d.lastUsed = time.Now()
			d.mu.Unlock()
			return cli, d.makeRelease(), nil
		}

		call := d.dialing
		var (
			startDial      bool
			dialCtx        context.Context
			connectingInfo Info
			connectingCB   func(Info)
		)
		if call == nil {
			var dialCancel context.CancelFunc
			dialCtx, dialCancel = context.WithCancel(context.Background())
			call = &sshDialCall{
				done:       make(chan struct{}),
				cancel:     dialCancel,
				waiters:    1,
				prevStatus: d.info.Status,
				prevError:  d.info.LastError,
			}
			d.dialing = call
			startDial = true
			if d.info.Status != StatusConnecting {
				d.info.Status = StatusConnecting
				connectingInfo = d.info
				connectingInfo.Config = d.cfg.Redacted()
				connectingCB = d.onStatusChange
			}
		} else {
			call.waiters++
		}
		d.mu.Unlock()

		if connectingCB != nil {
			connectingCB(connectingInfo)
		}
		if startDial {
			go d.runSharedDial(call, dialCtx)
		}

		select {
		case <-ctx.Done():
			d.mu.Lock()
			call.waiters--
			shouldCancel := call.waiters == 0
			var restoreInfo Info
			var restoreCB func(Info)
			if shouldCancel && d.dialing == call {
				d.dialing = nil
				restoreInfo, restoreCB = d.restoreStatusOnDialCancelLocked(call)
			}
			d.mu.Unlock()
			if shouldCancel {
				call.cancel()
			}
			if restoreCB != nil {
				restoreCB(restoreInfo)
			}
			return nil, nil, interruptedErr(ctx)
		case <-call.done:
			d.mu.Lock()
			call.waiters--
			err := call.err
			if ctx.Err() != nil {
				d.mu.Unlock()
				return nil, nil, interruptedErr(ctx)
			}
			if err != nil {
				d.mu.Unlock()
				if errors.Is(err, errDialAllWaitersCanceled) {
					continue
				}
				return nil, nil, err
			}
			if d.closed {
				d.mu.Unlock()
				return nil, nil, ErrOffline
			}
			if err := checkBinding(ctx); err != nil {
				d.mu.Unlock()
				return nil, nil, err
			}
			if d.client != nil {
				cli := d.client
				d.activeOps++
				d.lastUsed = time.Now()
				d.mu.Unlock()
				return cli, d.makeRelease(), nil
			}
			d.mu.Unlock()
		}
	}
}

func (d *SSHDriver) restoreStatusOnDialCancelLocked(call *sshDialCall) (Info, func(Info)) {
	if d.client != nil || d.closed || d.info.Status != StatusConnecting {
		return Info{}, nil
	}
	restoreStatus := call.prevStatus
	restoreErr := call.prevError
	if restoreStatus == "" || restoreStatus == StatusConnecting || restoreStatus == StatusOnline {
		restoreStatus = StatusReady
		restoreErr = ""
	}
	d.info.Status = restoreStatus
	d.info.LastError = restoreErr
	out := d.info
	out.Config = d.cfg.Redacted()
	return out, d.onStatusChange
}

func (d *SSHDriver) runSharedDial(call *sshDialCall, dialCtx context.Context) {
	defer close(call.done)
	defer call.cancel()

	cli, err := d.dialSSH(dialCtx)
	if err != nil {
		d.mu.Lock()
		var infoCopy Info
		var cb func(Info)
		if d.closed {
			call.err = ErrOffline
			if d.dialing == call {
				d.dialing = nil
			}
		} else if d.dialing != call {
			// All waiters already canceled and restored status.
			call.err = errDialAllWaitersCanceled
		} else {
			d.dialing = nil
			if dialCtx.Err() != nil {
				call.err = errDialAllWaitersCanceled
				infoCopy, cb = d.restoreStatusOnDialCancelLocked(call)
			} else {
				call.err = err
				if d.client == nil {
					d.invalidate()
					d.info.Status = StatusError
					d.info.LastError = err.Error()
					infoCopy = d.info
					infoCopy.Config = d.cfg.Redacted()
					cb = d.onStatusChange
				}
			}
		}
		d.mu.Unlock()
		if cb != nil {
			cb(infoCopy)
		}
		return
	}

	d.mu.Lock()
	if d.closed {
		if d.dialing == call {
			d.dialing = nil
		}
		call.err = ErrOffline
		d.mu.Unlock()
		_ = cli.Close()
		return
	}
	if d.dialing != call || dialCtx.Err() != nil {
		var infoCopy Info
		var cb func(Info)
		if d.dialing == call {
			d.dialing = nil
			infoCopy, cb = d.restoreStatusOnDialCancelLocked(call)
		}
		call.err = errDialAllWaitersCanceled
		d.mu.Unlock()
		_ = cli.Close()
		if cb != nil {
			cb(infoCopy)
		}
		return
	}
	d.dialing = nil
	if d.client != nil {
		d.mu.Unlock()
		_ = cli.Close()
		return
	}

	d.client = cli
	d.sftpUnsupported = false
	d.lastUsed = time.Now()
	d.info.Status = StatusOnline
	d.info.LastError = ""
	d.connectCount.Add(1)
	stopCh := make(chan struct{})
	d.keepaliveStop = stopCh
	interval := d.keepaliveInterval
	infoCopy := d.info
	infoCopy.Config = d.cfg.Redacted()
	cb := d.onStatusChange
	d.mu.Unlock()

	// Observe transport death even with no active command. Intentional
	// eviction detaches the client first, so it does not revoke bindings.
	go func() {
		err := cli.Wait()
		if err == nil {
			err = io.EOF
		}
		d.detachClient(cli, fmt.Errorf("ssh disconnected: %w", err))
	}()
	if interval > 0 {
		go d.runKeepalive(cli, stopCh, interval)
	}
	if cb != nil {
		cb(infoCopy)
	}
}

func (d *SSHDriver) makeRelease() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			d.mu.Lock()
			if d.activeOps > 0 {
				d.activeOps--
			}
			d.lastUsed = time.Now()
			d.mu.Unlock()
		})
	}
}

func isSSHOpenChannelError(err error) bool {
	var oce *ssh.OpenChannelError
	return errors.As(err, &oce)
}

// detachClient unconditionally evicts broken from the driver if it is still the
// active pooled client (even when activeOps > 0) and closes broken so stuck
// channel reads/waits unblock immediately.
func (d *SSHDriver) detachClient(broken *ssh.Client, reason error) bool {
	if broken == nil {
		return false
	}
	d.mu.Lock()
	if d.client != broken {
		d.mu.Unlock()
		_ = broken.Close()
		return false
	}
	client, sftpCli, sftpSess, stopCh := d.detachLocked()
	var infoCopy Info
	var cb func(Info)
	if !d.closed {
		if reason != nil {
			d.invalidate()
			d.info.Status = StatusError
			d.info.LastError = reason.Error()
		} else {
			d.info.Status = StatusReady
			d.info.LastError = ""
		}
		infoCopy = d.info
		infoCopy.Config = d.cfg.Redacted()
		cb = d.onStatusChange
	}
	d.mu.Unlock()

	closeSSHResources(client, sftpCli, sftpSess, stopCh)
	if cb != nil {
		cb(infoCopy)
	}
	return true
}

func (d *SSHDriver) invalidateClientIfIdle(broken *ssh.Client, reason error) bool {
	d.mu.Lock()
	// The transport observer may have already detached it. Reacquiring
	// will check the binding epoch before any new connection is used.
	if d.client != broken {
		retry := !d.closed
		d.mu.Unlock()
		return retry
	}
	if d.activeOps > 0 {
		d.mu.Unlock()
		return false
	}
	client, sftpCli, sftpSess, stopCh := d.detachLocked()
	if reason != nil {
		d.invalidate()
		d.info.Status = StatusError
		d.info.LastError = reason.Error()
	} else {
		d.info.Status = StatusReady
		d.info.LastError = ""
	}
	infoCopy := d.info
	infoCopy.Config = d.cfg.Redacted()
	cb := d.onStatusChange
	d.mu.Unlock()
	closeSSHResources(client, sftpCli, sftpSess, stopCh)
	if cb != nil {
		cb(infoCopy)
	}
	return true
}

func (d *SSHDriver) runKeepalive(cli *ssh.Client, stopCh <-chan struct{}, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			_, _, err := cli.SendRequest("keepalive@openssh.com", true, nil)
			if err != nil {
				select {
				case <-stopCh:
					return
				default:
				}
				d.mu.Lock()
				if d.client != cli || d.closed {
					d.mu.Unlock()
					return
				}
				// SendRequest only returns non-nil err on transport death; detach
				// immediately even when activeOps > 0 so status transitions honestly
				// to StatusError, stalled ops unblock, and subsequent Acquire/Ping
				// can reconnect cleanly.
				client, sftpCli, sftpSess, sc := d.detachLocked()
				d.invalidate()
				d.info.Status = StatusError
				d.info.LastError = fmt.Sprintf("ssh keepalive: %v", err)
				infoCopy := d.info
				infoCopy.Config = d.cfg.Redacted()
				cb := d.onStatusChange
				d.mu.Unlock()
				closeSSHResources(client, sftpCli, sftpSess, sc)
				if cb != nil {
					cb(infoCopy)
				}
				return
			}
		}
	}
}

// openSession opens an *ssh.Session on the pooled client, reconnecting once
// automatically if the pooled client died before the new operation and no other
// operations are active. Never destroys a healthy client on OpenChannelError.
func (d *SSHDriver) openSession(ctx context.Context) (*ssh.Client, *ssh.Session, func(), error) {
	cli, release, err := d.acquireClient(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	sess, err := cli.NewSession()
	if err == nil {
		return cli, sess, release, nil
	}
	release()
	if isSSHOpenChannelError(err) {
		return nil, nil, nil, fmt.Errorf("ssh new session: %w", err)
	}
	// Pooled connection may be stale; invalidate only when no other ops are active.
	if !d.invalidateClientIfIdle(cli, err) {
		return nil, nil, nil, fmt.Errorf("ssh new session: %w", err)
	}

	cli, release, err = d.acquireClient(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	sess, err = cli.NewSession()
	if err != nil {
		release()
		if !isSSHOpenChannelError(err) {
			d.invalidateClientIfIdle(cli, err)
		}
		return nil, nil, nil, fmt.Errorf("ssh new session: %w", err)
	}
	return cli, sess, release, nil
}

// ensureConnected lazily establishes the pooled connection if not already online.
func (d *SSHDriver) ensureConnected(ctx context.Context) error {
	d.mu.Lock()
	alreadyConnected := d.client != nil && d.info.Status == StatusOnline
	d.mu.Unlock()
	if alreadyConnected {
		return nil
	}
	_, err := d.Ping(ctx)
	return err
}

func (d *SSHDriver) Ping(ctx context.Context) (Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cli, sess, release, err := d.openSession(ctx)
	if err != nil {
		return d.SnapshotInfo(), err
	}
	defer release()
	defer sess.Close()

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(`uname -s; uname -m; printf '%s\n' "$HOME"; pwd`)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		killTimeout := d.effectiveKillTimeout()
		select {
		case <-done:
		case <-time.After(killTimeout):
			d.detachClient(cli, fmt.Errorf("ssh ping cancel timed out waiting for remote session"))
			select {
			case <-done:
			case <-time.After(killTimeout):
			}
		}
		return d.SnapshotInfo(), interruptedErr(ctx)
	case runErr := <-done:
		if runErr != nil {
			var exitErr *ssh.ExitError
			if !errors.As(runErr, &exitErr) {
				d.detachClient(cli, runErr)
				return d.SnapshotInfo(), runErr
			}
		}
	}

	lines := strings.Split(strings.TrimRight(stdout.String(), "\r\n"), "\n")
	d.mu.Lock()
	if len(lines) >= 1 && strings.TrimSpace(lines[0]) != "" {
		osName, style := normalizeOS(lines[0])
		d.info.OS = osName
		d.info.PathStyle = style
	}
	if len(lines) >= 2 && strings.TrimSpace(lines[1]) != "" {
		d.info.Arch = normalizeArch(lines[1])
	}
	if len(lines) >= 3 && strings.TrimSpace(lines[2]) != "" {
		d.info.HomeDir = strings.TrimSpace(lines[2])
	}
	if len(lines) >= 4 && strings.TrimSpace(lines[3]) != "" && d.info.DefaultCWD == "" {
		d.info.DefaultCWD = strings.TrimSpace(lines[3])
	}
	d.info.Status = StatusOnline
	d.info.LastError = ""
	out := d.info
	out.Config = d.cfg.Redacted()
	cb := d.onStatusChange
	d.mu.Unlock()

	if cb != nil {
		cb(out)
	}
	return out, nil
}

func (d *SSHDriver) Exec(ctx context.Context, req ExecRequest, sink OutputSink) (ExitStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExitStatus{}, interruptedErr(ctx)
	}

	d.mu.Lock()
	cfgEnv := d.cfg.Env
	cfgShell := d.cfg.ShellPath
	cfgPrefix := d.cfg.CommandPrefix
	cfgDefaultCWD := d.cfg.DefaultCWD
	d.mu.Unlock()

	token := generatePGIDToken()
	remoteCmd, err := buildSSHExecRemoteCmd(cfgEnv, cfgShell, cfgPrefix, cfgDefaultCWD, req, token)
	if err != nil {
		return ExitStatus{}, err
	}

	cli, sess, release, err := d.openSession(ctx)
	if err != nil {
		return ExitStatus{}, err
	}
	defer release()
	defer sess.Close()

	stdoutPipe, err := sess.StdoutPipe()
	if err != nil {
		return ExitStatus{}, fmt.Errorf("ssh stdout pipe: %w", err)
	}
	stderrPipe, err := sess.StderrPipe()
	if err != nil {
		return ExitStatus{}, fmt.Errorf("ssh stderr pipe: %w", err)
	}

	if err := sess.Start(remoteCmd); err != nil {
		return ExitStatus{}, fmt.Errorf("ssh start: %w", err)
	}

	tracker := newRemoteProcessTracker()
	var sinkMu sync.Mutex
	var sinkErr atomic.Pointer[error]
	cancelSession := make(chan struct{})
	var cancelOnce sync.Once
	triggerCancel := func() {
		cancelOnce.Do(func() { close(cancelSession) })
	}

	safeSink := func(chunk []byte) error {
		sinkMu.Lock()
		defer sinkMu.Unlock()
		if sinkErr.Load() != nil {
			return *sinkErr.Load()
		}
		if err := callOutputSink(sink, chunk); err != nil {
			e := err
			sinkErr.Store(&e)
			triggerCancel()
			return err
		}
		return nil
	}

	var stderrSink OutputSink = safeSink
	if req.StdoutOnly {
		stderrSink = nil
	}
	stderrFilter := newPGIDFilterWriter(token, tracker, stderrSink)

	var streamWG sync.WaitGroup
	streamWG.Add(2)
	go func() {
		defer streamWG.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := stdoutPipe.Read(buf)
			if n > 0 {
				if err := safeSink(append([]byte(nil), buf[:n]...)); err != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()
	go func() {
		defer streamWG.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := stderrPipe.Read(buf)
			if n > 0 {
				if _, err := stderrFilter.Write(buf[:n]); err != nil {
					return
				}
			}
			if rErr != nil {
				_ = stderrFilter.Flush()
				return
			}
		}
	}()

	waitDone := make(chan struct{})
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- sess.Wait()
		close(waitDone)
	}()

	var waitErr error
	var interrupted error
	canceled := false
	killTimeout := d.effectiveKillTimeout()

	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		canceled = true
		interrupted = interruptedErr(ctx)
		target, _ := tracker.wait(defaultMarkerWaitTimeout, waitDone)
		d.killRemoteProcess(cli, sess, target)
		select {
		case waitErr = <-waitCh:
		case <-time.After(killTimeout):
			d.detachClient(cli, fmt.Errorf("ssh exec cancel timed out waiting for remote session"))
		}
	case <-cancelSession:
		canceled = true
		target, _ := tracker.wait(defaultMarkerWaitTimeout, waitDone)
		d.killRemoteProcess(cli, sess, target)
		select {
		case waitErr = <-waitCh:
		case <-time.After(killTimeout):
			d.detachClient(cli, fmt.Errorf("ssh exec cancel timed out waiting for remote session"))
		}
	}

	streamsDone := make(chan struct{})
	go func() {
		streamWG.Wait()
		close(streamsDone)
	}()
	if canceled {
		select {
		case <-streamsDone:
		case <-time.After(killTimeout):
			d.detachClient(cli, fmt.Errorf("ssh exec stream drain timed out after cancellation"))
			select {
			case <-streamsDone:
			case <-time.After(killTimeout):
			}
		}
	} else {
		<-streamsDone
	}

	if se := sinkErr.Load(); se != nil {
		return interpretSSHWait(waitErr), *se
	}
	if interrupted != nil {
		return interpretSSHWait(waitErr), interrupted
	}
	if ctx.Err() != nil {
		return interpretSSHWait(waitErr), interruptedErr(ctx)
	}
	status := interpretSSHWait(waitErr)
	if waitErr != nil && !status.HasCode {
		var exitMissing *ssh.ExitMissingError
		if errors.As(waitErr, &exitMissing) || errors.Is(waitErr, io.EOF) {
			d.detachClient(cli, waitErr)
			return status, fmt.Errorf("%w: SSH connection lost, command result unknown: %v", ErrOffline, waitErr)
		}
		return status, waitErr
	}
	return status, nil
}

func (d *SSHDriver) killRemoteProcess(cli *ssh.Client, sess *ssh.Session, target remoteProcessTarget) {
	killTimeout := d.effectiveKillTimeout()
	if killCmd := buildProcessKillCommand(target); killCmd != "" && cli != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if ctrlSess, err := cli.NewSession(); err == nil {
				_ = ctrlSess.Run("sh -c " + posixQuote(killCmd))
				_ = ctrlSess.Close()
			}
		}()
		select {
		case <-done:
		case <-time.After(killTimeout):
		}
	}
	if sess != nil {
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
	}
}

func buildSSHExecRemoteCmd(cfgEnv map[string]string, cfgShell, cfgPrefix, cfgDefaultCWD string, req ExecRequest, token string) (string, error) {
	// CRITICAL SECURITY INVARIANT: Ignore req.InheritHostEnv and req.BaseEnv!
	// Only send cfg.Env (minus UnsetEnv) + req.EnvOverlay to the remote host.
	overlay := mergeEnvOverlaysWithUnset(cfgEnv, req.UnsetEnv, req.EnvOverlay, false)
	unsetPrefix := posixUnsetPrefix(req.UnsetEnv, envEntriesToMap(overlay))

	workDir := req.WorkingDir
	if workDir == "" {
		workDir = cfgDefaultCWD
	}

	var (
		fullCmd   string
		shellPath string
	)
	if len(req.Args) > 0 {
		if strings.TrimSpace(req.Args[0]) == "" {
			return "", fmt.Errorf("%w: exec args[0] is empty", ErrInvalidConfig)
		}
		quoted := make([]string, len(req.Args))
		for i, a := range req.Args {
			quoted[i] = posixQuote(a)
		}
		fullCmd = "exec " + strings.Join(quoted, " ")
		shellPath = "sh"
	} else {
		var prefix string
		shellPath, prefix = req.shellOptions(cfgShell, cfgPrefix)
		if shellPath == "" {
			shellPath = "sh"
		}
		fullCmd = prependCommandPrefix(prefix, req.Command)
	}

	script := buildPGIDWrappedCommand(token, workDir, overlay, fullCmd)
	launcher := unsetPrefix + buildIsolatedPOSIXLauncher(shellPath, script)
	return "exec sh -c " + posixQuote(launcher), nil
}

func buildSSHPTYStartCmd(workDir, shellPath string, unsetEnv []string, overlay []string) string {
	unsetPrefix := posixUnsetPrefix(unsetEnv, envEntriesToMap(overlay))
	if workDir == "" && shellPath == "" && len(overlay) == 0 && unsetPrefix == "" {
		return ""
	}
	var sb strings.Builder
	if workDir != "" {
		sb.WriteString("cd ")
		sb.WriteString(posixQuote(workDir))
		sb.WriteString(" || exit $?; ")
	}
	if unsetPrefix != "" {
		sb.WriteString(unsetPrefix)
	}
	for _, entry := range overlay {
		if k, v, ok := SplitEnvEntry(entry); ok && isValidPOSIXEnvKey(k) {
			sb.WriteString("export ")
			sb.WriteString(k)
			sb.WriteString("=")
			sb.WriteString(posixQuote(v))
			sb.WriteString("; ")
		}
	}
	if shellPath != "" {
		sb.WriteString("exec ")
		sb.WriteString(posixQuote(shellPath))
	} else {
		sb.WriteString(`exec "${SHELL:-/bin/sh}"`)
	}
	return sb.String()
}

func interpretSSHWait(waitErr error) ExitStatus {
	if waitErr == nil {
		return ExitStatus{Code: 0, HasCode: true}
	}
	var exitErr *ssh.ExitError
	if errors.As(waitErr, &exitErr) {
		return ExitStatus{Code: exitErr.ExitStatus(), HasCode: true}
	}
	return ExitStatus{}
}

func (d *SSHDriver) OpenPTY(ctx context.Context, opts PTYOptions) (PTYSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, interruptedErr(ctx)
	}

	d.mu.Lock()
	cfgEnv := d.cfg.Env
	cfgShell := d.cfg.ShellPath
	cfgDefaultCWD := d.cfg.DefaultCWD
	d.mu.Unlock()

	// CRITICAL SECURITY INVARIANT: Ignore opts.InheritHostEnv and opts.BaseEnv!
	overlay := mergeEnvOverlaysWithUnset(cfgEnv, opts.UnsetEnv, opts.EnvOverlay, false)

	cli, sess, release, err := d.openSession(ctx)
	if err != nil {
		return nil, err
	}
	_ = cli

	cols, rows := opts.Cols, opts.Rows
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		_ = sess.Close()
		release()
		return nil, fmt.Errorf("ssh request pty: %w", err)
	}

	for _, entry := range overlay {
		if k, v, ok := SplitEnvEntry(entry); ok {
			_ = sess.Setenv(k, v) // Best-effort; servers may restrict AcceptEnv.
		}
	}

	stdinPipe, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		release()
		return nil, fmt.Errorf("ssh pty stdin: %w", err)
	}
	stdoutPipe, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		release()
		return nil, fmt.Errorf("ssh pty stdout: %w", err)
	}

	workDir := opts.WorkingDir
	if workDir == "" {
		workDir = cfgDefaultCWD
	}
	shellPath := opts.ShellPath
	if shellPath == "" {
		shellPath = cfgShell
	}

	var startErr error
	startCmd := buildSSHPTYStartCmd(workDir, shellPath, opts.UnsetEnv, overlay)
	if startCmd == "" {
		startErr = sess.Shell()
	} else {
		startErr = sess.Start(startCmd)
	}
	if startErr != nil {
		_ = sess.Close()
		release()
		return nil, fmt.Errorf("ssh start pty: %w", startErr)
	}

	ps := &sshPTYSession{
		sess:     sess,
		stdin:    stdinPipe,
		stdout:   stdoutPipe,
		release:  release,
		waitDone: make(chan struct{}),
	}
	go func() {
		waitErr := sess.Wait()
		ps.waitStatus = interpretSSHWait(waitErr)
		if waitErr != nil && !ps.waitStatus.HasCode {
			var exitMissing *ssh.ExitMissingError
			if !errors.As(waitErr, &exitMissing) {
				ps.waitErr = waitErr
			}
		}
		close(ps.waitDone)
		ps.releaseOnce.Do(ps.release)
	}()
	return ps, nil
}

type sshPTYSession struct {
	sess        *ssh.Session
	stdin       io.WriteCloser
	stdout      io.Reader
	release     func()
	releaseOnce sync.Once
	waitDone    chan struct{}
	waitStatus  ExitStatus
	waitErr     error
	closeOnce   sync.Once
	closeErr    error
}

func (s *sshPTYSession) Read(p []byte) (int, error) {
	return s.stdout.Read(p)
}

func (s *sshPTYSession) Write(p []byte) (int, error) {
	return s.stdin.Write(p)
}

func (s *sshPTYSession) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("%w: invalid PTY size %dx%d", ErrInvalidConfig, cols, rows)
	}
	return s.sess.WindowChange(rows, cols)
}

func (s *sshPTYSession) Wait() (ExitStatus, error) {
	<-s.waitDone
	return s.waitStatus, s.waitErr
}

func (s *sshPTYSession) Close() error {
	s.closeOnce.Do(func() {
		_ = s.stdin.Close()
		_ = s.sess.Signal(ssh.SIGHUP)
		s.closeErr = s.sess.Close()
		select {
		case <-s.waitDone:
		case <-time.After(2 * time.Second):
		}
		s.releaseOnce.Do(s.release)
	})
	return s.closeErr
}

func (d *SSHDriver) FileIO() FileIO {
	return &sshFileIO{
		driver: d,
		fallback: &posixShellFileIO{
			run:        d.runShellFileOp,
			streamRead: d.streamShellFileOp,
		},
	}
}

func (d *SSHDriver) runShellFileOp(ctx context.Context, script string, stdin io.Reader, stdout io.Writer, stderr io.Writer) (ExitStatus, error) {
	cli, sess, release, err := d.openSession(ctx)
	if err != nil {
		return ExitStatus{}, err
	}
	defer release()
	defer sess.Close()

	sess.Stdin = stdin
	sess.Stdout = stdout
	sess.Stderr = stderr

	cmd := "sh -c " + posixQuote(script)
	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmd)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		killTimeout := d.effectiveKillTimeout()
		select {
		case <-done:
		case <-time.After(killTimeout):
			d.detachClient(cli, fmt.Errorf("ssh file op cancel timed out waiting for remote session"))
			select {
			case <-done:
			case <-time.After(killTimeout):
			}
		}
		return ExitStatus{}, interruptedErr(ctx)
	case waitErr := <-done:
		st := interpretSSHWait(waitErr)
		if waitErr != nil && !st.HasCode {
			return st, waitErr
		}
		return st, nil
	}
}

func (d *SSHDriver) streamShellFileOp(ctx context.Context, script string) (io.ReadCloser, error) {
	cli, sess, release, err := d.openSession(ctx)
	if err != nil {
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		release()
		return nil, err
	}
	if err := sess.Start("sh -c " + posixQuote(script)); err != nil {
		_ = sess.Close()
		release()
		return nil, err
	}
	return &sshStreamReadCloser{
		driver:  d,
		cli:     cli,
		r:       stdout,
		sess:    sess,
		release: release,
	}, nil
}

type sshStreamReadCloser struct {
	driver    *SSHDriver
	cli       *ssh.Client
	r         io.Reader
	sess      *ssh.Session
	release   func()
	closeOnce sync.Once
	closeErr  error
}

func (s *sshStreamReadCloser) Read(p []byte) (int, error) {
	return s.r.Read(p)
}

func (s *sshStreamReadCloser) Close() error {
	s.closeOnce.Do(func() {
		defer s.release()
		_ = s.sess.Signal(ssh.SIGKILL)
		_ = s.sess.Close()
		waitDone := make(chan struct{})
		go func() {
			defer close(waitDone)
			_ = s.sess.Wait()
		}()
		killTimeout := defaultSSHKillTimeout
		if s.driver != nil {
			killTimeout = s.driver.effectiveKillTimeout()
		}
		select {
		case <-waitDone:
		case <-time.After(killTimeout):
			if s.driver != nil {
				s.driver.detachClient(s.cli, fmt.Errorf("ssh stream close timed out waiting for remote session"))
			} else if s.cli != nil {
				_ = s.cli.Close()
			}
			select {
			case <-waitDone:
			case <-time.After(killTimeout):
			}
		}
	})
	return s.closeErr
}

type sshSubsystemRWC struct {
	r    io.Reader
	w    io.WriteCloser
	sess *ssh.Session
}

func (s *sshSubsystemRWC) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *sshSubsystemRWC) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *sshSubsystemRWC) Close() error {
	return errors.Join(s.w.Close(), s.sess.Close())
}

// acquireSFTP returns a pooled *sftpClient and a release callback (tracking activeOps).
// Returns (nil, nil, nil) if SFTP subsystem is unsupported and callers should use shell fallback.
func (d *SSHDriver) acquireSFTP(ctx context.Context) (*sftpClient, func(), error) {
	cli, release, err := d.acquireClient(ctx)
	if err != nil {
		return nil, nil, err
	}

	d.mu.Lock()
	if d.sftpUnsupported {
		d.mu.Unlock()
		release()
		return nil, nil, nil
	}
	if d.sftp != nil && !d.sftp.IsClosed() && d.client == cli {
		sc := d.sftp
		d.mu.Unlock()
		return sc, release, nil
	}
	d.mu.Unlock()

	sess, err := cli.NewSession()
	if err != nil {
		release()
		if isSSHOpenChannelError(err) {
			return nil, nil, fmt.Errorf("ssh sftp session: %w", err)
		}
		if !d.invalidateClientIfIdle(cli, err) {
			return nil, nil, fmt.Errorf("ssh sftp session: %w", err)
		}
		cli, release, err = d.acquireClient(ctx)
		if err != nil {
			return nil, nil, err
		}
		sess, err = cli.NewSession()
		if err != nil {
			release()
			if !isSSHOpenChannelError(err) {
				d.invalidateClientIfIdle(cli, err)
			}
			return nil, nil, fmt.Errorf("ssh sftp session: %w", err)
		}
	}

	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		release()
		return nil, nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		release()
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = sess.Close()
		release()
		return nil, nil, interruptedErr(ctx)
	}
	stopReqWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = sess.Close()
		case <-stopReqWatch:
		}
	}()
	subErr := sess.RequestSubsystem("sftp")
	close(stopReqWatch)
	if subErr != nil {
		_ = sess.Close()
		release()
		if isContextOrInterruptErr(ctx, subErr) {
			return nil, nil, interruptedOrErr(ctx, subErr)
		}
		if isSubsystemRejected(subErr) {
			d.mu.Lock()
			if d.client == cli && !d.closed {
				d.sftpUnsupported = true
			}
			d.mu.Unlock()
			return nil, nil, nil
		}
		return nil, nil, subErr
	}

	sc, err := newSFTPClient(ctx, &sshSubsystemRWC{r: stdout, w: stdin, sess: sess})
	if err != nil {
		_ = sess.Close()
		release()
		if isContextOrInterruptErr(ctx, err) {
			return nil, nil, interruptedOrErr(ctx, err)
		}
		// Only permanently disable SFTP for this connection if the underlying
		// SSH transport is still live and healthy (not on disconnect/cancel).
		alive, canceled := probeSSHClientAlive(ctx, cli)
		if canceled {
			return nil, nil, interruptedErr(ctx)
		}
		if !alive {
			d.invalidateClientIfIdle(cli, err)
			return nil, nil, err
		}
		// Subsystem started on a healthy connection but didn't speak SFTP v3 cleanly; fall back to shell.
		d.mu.Lock()
		if d.client == cli && !d.closed {
			d.sftpUnsupported = true
		}
		d.mu.Unlock()
		return nil, nil, nil
	}

	d.mu.Lock()
	if d.client != cli || d.closed {
		d.mu.Unlock()
		_ = sc.Close()
		release()
		return nil, nil, ErrOffline
	}
	if d.sftp != nil && !d.sftp.IsClosed() {
		existing := d.sftp
		d.mu.Unlock()
		_ = sc.Close()
		return existing, release, nil
	}
	d.sftp = sc
	d.sftpSession = sess
	d.mu.Unlock()
	return sc, release, nil
}

func isContextOrInterruptErr(ctx context.Context, err error) bool {
	return (ctx != nil && ctx.Err() != nil) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrInterrupted)
}

func interruptedOrErr(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return interruptedErr(ctx)
	}
	if errors.Is(err, ErrInterrupted) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrInterrupted, err)
}

func probeSSHClientAlive(ctx context.Context, cli *ssh.Client) (alive bool, canceled bool) {
	if cli == nil {
		return false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false, true
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := cli.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	select {
	case <-probeCtx.Done():
		if ctx.Err() != nil {
			return false, true
		}
		return false, false
	case err := <-done:
		return err == nil, false
	}
}

func (d *SSHDriver) resetSFTP(broken *sftpClient) {
	d.mu.Lock()
	if d.sftp == broken {
		sftpCli := d.sftp
		sftpSess := d.sftpSession
		d.sftp = nil
		d.sftpSession = nil
		d.mu.Unlock()
		if sftpCli != nil {
			_ = sftpCli.Close()
		}
		if sftpSess != nil {
			_ = sftpSess.Close()
		}
		return
	}
	d.mu.Unlock()
}

type sshFileIO struct {
	driver   *SSHDriver
	fallback *posixShellFileIO
}

func (f *sshFileIO) withSFTP(ctx context.Context, fn func(*sftpClient) error, fb func() error) error {
	sc, release, err := f.driver.acquireSFTP(ctx)
	if err != nil {
		return err
	}
	if sc == nil {
		return fb()
	}
	err = fn(sc)
	release()
	if err == nil || isSFTPProtocolError(err) {
		return err
	}
	// Transport error on SFTP channel: reset and retry once.
	f.driver.resetSFTP(sc)
	sc, release, err = f.driver.acquireSFTP(ctx)
	if err != nil {
		return err
	}
	if sc == nil {
		return fb()
	}
	err = fn(sc)
	release()
	return err
}

func (f *sshFileIO) Stat(ctx context.Context, p string) (FileInfo, error) {
	var res FileInfo
	err := f.withSFTP(ctx,
		func(sc *sftpClient) error {
			var e error
			res, e = sc.Stat(ctx, p)
			return e
		},
		func() error {
			var e error
			res, e = f.fallback.Stat(ctx, p)
			return e
		},
	)
	return res, err
}

func (f *sshFileIO) Lstat(ctx context.Context, p string) (FileInfo, error) {
	var res FileInfo
	err := f.withSFTP(ctx,
		func(sc *sftpClient) error {
			var e error
			res, e = sc.Lstat(ctx, p)
			return e
		},
		func() error {
			var e error
			res, e = f.fallback.Lstat(ctx, p)
			return e
		},
	)
	return res, err
}

func (f *sshFileIO) Readlink(ctx context.Context, p string) (string, error) {
	var res string
	err := f.withSFTP(ctx,
		func(sc *sftpClient) error {
			var e error
			res, e = sc.Readlink(ctx, p)
			return e
		},
		func() error {
			var e error
			res, e = f.fallback.Readlink(ctx, p)
			return e
		},
	)
	return res, err
}

func (f *sshFileIO) Realpath(ctx context.Context, p string) (string, error) {
	var res string
	err := f.withSFTP(ctx,
		func(sc *sftpClient) error {
			var e error
			res, e = sc.Realpath(ctx, p)
			return e
		},
		func() error {
			var e error
			res, e = f.fallback.Realpath(ctx, p)
			return e
		},
	)
	return res, err
}

func (f *sshFileIO) ReadDir(ctx context.Context, p string) ([]DirEntry, error) {
	var res []DirEntry
	err := f.withSFTP(ctx,
		func(sc *sftpClient) error {
			var e error
			res, e = sc.ReadDir(ctx, p)
			return e
		},
		func() error {
			var e error
			res, e = f.fallback.ReadDir(ctx, p)
			return e
		},
	)
	return res, err
}

func (f *sshFileIO) OpenRead(ctx context.Context, p string) (io.ReadCloser, FileInfo, error) {
	sc, release, err := f.driver.acquireSFTP(ctx)
	if err != nil {
		return nil, FileInfo{}, err
	}
	if sc == nil {
		return f.fallback.OpenRead(ctx, p)
	}
	rc, info, err := sc.OpenRead(ctx, p)
	if err != nil {
		release()
		if isSFTPProtocolError(err) {
			return nil, FileInfo{}, err
		}
		// Transport error on SFTP channel: reset and retry once.
		f.driver.resetSFTP(sc)
		sc, release, err = f.driver.acquireSFTP(ctx)
		if err != nil {
			return nil, FileInfo{}, err
		}
		if sc == nil {
			return f.fallback.OpenRead(ctx, p)
		}
		rc, info, err = sc.OpenRead(ctx, p)
		if err != nil {
			release()
			if !isSFTPProtocolError(err) {
				f.driver.resetSFTP(sc)
			}
			return nil, FileInfo{}, err
		}
	}
	if sr, ok := rc.(*sftpFileReader); ok {
		// Hold activeOps refcount until the caller closes the stream!
		sr.onClose = release
		return sr, info, nil
	}
	return &releaseOnCloseReader{ReadCloser: rc, release: release}, info, nil
}

type releaseOnCloseReader struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (r *releaseOnCloseReader) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.release)
	return err
}

func (f *sshFileIO) WriteAtomic(ctx context.Context, p string, r io.Reader, perm fs.FileMode, mode WriteMode) error {
	// Note: io.Reader cannot be replayed on retry, so attempt once cleanly.
	sc, release, err := f.driver.acquireSFTP(ctx)
	if err != nil {
		return err
	}
	if sc == nil {
		return f.fallback.WriteAtomic(ctx, p, r, perm, mode)
	}
	defer release()
	err = sc.WriteAtomic(ctx, p, r, perm, mode)
	if err != nil && !errors.Is(err, fs.ErrExist) && !isSFTPProtocolError(err) {
		f.driver.resetSFTP(sc)
	}
	return err
}

func (f *sshFileIO) MkdirAll(ctx context.Context, p string, perm fs.FileMode) error {
	return f.withSFTP(ctx,
		func(sc *sftpClient) error { return sc.MkdirAll(ctx, p, perm) },
		func() error { return f.fallback.MkdirAll(ctx, p, perm) },
	)
}

func (f *sshFileIO) Remove(ctx context.Context, p string) error {
	return f.withSFTP(ctx,
		func(sc *sftpClient) error { return sc.Remove(ctx, p) },
		func() error { return f.fallback.Remove(ctx, p) },
	)
}

func (f *sshFileIO) RemoveAll(ctx context.Context, p string) error {
	return f.withSFTP(ctx,
		func(sc *sftpClient) error { return sc.RemoveAll(ctx, p) },
		func() error { return f.fallback.RemoveAll(ctx, p) },
	)
}
