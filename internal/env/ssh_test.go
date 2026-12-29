package env

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type testSSHServer struct {
	listener           net.Listener
	hostKey            ssh.Signer
	password           string
	username           string
	homeDir            string
	disableSFTP        atomic.Bool
	sharePGID          atomic.Bool
	customPath         atomic.Value // string
	rejectNextChannels atomic.Int32
	sftpMu             sync.Mutex
	activeSFTPChan     ssh.Channel
	sftpInitHook       func(ssh.Channel) bool
	execMu             sync.Mutex
	execHook           func(ssh.Channel, string) bool
	connsMu            sync.Mutex
	activeConns        []*ssh.ServerConn
	connCount          atomic.Int64
	ptyResized         atomic.Bool
	wg                 sync.WaitGroup
	stopOnce           sync.Once
	closed             chan struct{}
}

func startTestSSHServer(t *testing.T) *testSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh signer: %v", err)
	}
	var pwRaw [12]byte
	if _, err := rand.Read(pwRaw[:]); err != nil {
		t.Fatalf("rand pw: %v", err)
	}
	pw := hex.EncodeToString(pwRaw[:])

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	srv := &testSSHServer{
		listener: ln,
		hostKey:  signer,
		password: pw,
		username: "testuser",
		homeDir:  t.TempDir(),
		closed:   make(chan struct{}),
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == srv.username && string(pass) == srv.password {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	cfg.AddHostKey(signer)

	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.connCount.Add(1)
			srv.wg.Add(1)
			go func(c net.Conn) {
				defer srv.wg.Done()
				srv.handleConn(c, cfg)
			}(conn)
		}
	}()

	t.Cleanup(func() { srv.Close() })
	return srv
}

func (s *testSSHServer) addr() (string, int) {
	host, portStr, _ := net.SplitHostPort(s.listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return host, port
}

func (s *testSSHServer) dropActiveConns() {
	s.connsMu.Lock()
	conns := append([]*ssh.ServerConn(nil), s.activeConns...)
	s.activeConns = nil
	s.connsMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *testSSHServer) Close() {
	s.stopOnce.Do(func() {
		close(s.closed)
		_ = s.listener.Close()
		s.dropActiveConns()
	})
	s.wg.Wait()
}

func (s *testSSHServer) handleConn(nc net.Conn, cfg *ssh.ServerConfig) {
	defer nc.Close()
	sconn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	s.connsMu.Lock()
	s.activeConns = append(s.activeConns, sconn)
	s.connsMu.Unlock()
	defer sconn.Close()

	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	}()

	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}
		if s.rejectNextChannels.Load() > 0 && s.rejectNextChannels.Add(-1) >= 0 {
			_ = newCh.Reject(ssh.ResourceShortage, "MaxSessions exceeded")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleSession(ch, chReqs)
		}()
	}
}

func (s *testSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "exec":
			if len(req.Payload) < 4 {
				_ = req.Reply(false, nil)
				return
			}
			cmdLen := binary.BigEndian.Uint32(req.Payload[:4])
			if int(4+cmdLen) > len(req.Payload) {
				_ = req.Reply(false, nil)
				return
			}
			cmdStr := string(req.Payload[4 : 4+cmdLen])
			_ = req.Reply(true, nil)
			s.execMu.Lock()
			eh := s.execHook
			s.execMu.Unlock()
			if eh != nil && eh(ch, cmdStr) {
				return
			}
			go func() {
				defer ch.Close()
				s.runExec(ch, cmdStr)
			}()
			for r := range reqs {
				if r.Type == "window-change" {
					s.ptyResized.Store(true)
				}
				if r.WantReply {
					_ = r.Reply(true, nil)
				}
			}
			return

		case "subsystem":
			if len(req.Payload) < 4 {
				_ = req.Reply(false, nil)
				return
			}
			nameLen := binary.BigEndian.Uint32(req.Payload[:4])
			if int(4+nameLen) > len(req.Payload) {
				_ = req.Reply(false, nil)
				return
			}
			name := string(req.Payload[4 : 4+nameLen])
			if name != "sftp" || s.disableSFTP.Load() {
				_ = req.Reply(false, nil)
				return
			}
			_ = req.Reply(true, nil)
			s.sftpMu.Lock()
			s.activeSFTPChan = ch
			hook := s.sftpInitHook
			s.sftpMu.Unlock()
			if hook != nil && hook(ch) {
				return
			}
			serveTestSFTP(ch)
			return

		case "pty-req":
			_ = req.Reply(true, nil)

		case "window-change":
			s.ptyResized.Store(true)
			if req.WantReply {
				_ = req.Reply(true, nil)
			}

		case "env":
			if req.WantReply {
				_ = req.Reply(true, nil)
			}

		case "shell":
			_ = req.Reply(true, nil)
			// Minimal interactive echo/command shell for PTY test.
			go func() {
				defer ch.Close()
				buf := make([]byte, 1024)
				for {
					n, err := ch.Read(buf)
					if n > 0 {
						line := string(buf[:n])
						_, _ = ch.Write([]byte("PTY_ECHO:" + line))
						if strings.Contains(line, "exit") {
							var exitCode [4]byte
							_, _ = ch.SendRequest("exit-status", false, exitCode[:])
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
			// Keep reading window-change / signal requests until channel closes.
			for r := range reqs {
				if r.Type == "window-change" {
					s.ptyResized.Store(true)
				}
				if r.WantReply {
					_ = r.Reply(true, nil)
				}
			}
			return

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (s *testSSHServer) runExec(ch ssh.Channel, cmdStr string) {
	cmd := exec.Command("/bin/sh", "-c", cmdStr)
	// Clean remote environment: NEVER includes Core host's OPENAI_API_KEY!
	pathVal := "/usr/local/bin:/usr/bin:/bin"
	if v, ok := s.customPath.Load().(string); ok && v != "" {
		pathVal = v
	}
	cmd.Env = []string{
		"PATH=" + pathVal,
		"HOME=" + s.homeDir,
		"REMOTE_NATIVE=from_remote_host",
	}
	cmd.Dir = s.homeDir
	if !s.sharePGID.Load() {
		configureExecProcessGroup(cmd)
	}
	stdinPipe, err := cmd.StdinPipe()
	if err == nil {
		go func() {
			_, _ = io.Copy(stdinPipe, ch)
			_ = stdinPipe.Close()
		}()
	}
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()

	var exitCode uint32
	if err := cmd.Start(); err != nil {
		exitCode = 127
	} else {
		waitErr := cmd.Wait()
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		if waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				exitCode = uint32(ee.ExitCode())
			} else {
				exitCode = 1
			}
		}
	}
	var payload [4]byte
	binary.BigEndian.PutUint32(payload[:], exitCode)
	_, _ = ch.SendRequest("exit-status", false, payload[:])
}

// Minimal pure-Go SFTP v3 test server over an io.ReadWriteCloser for deterministic SSHDriver testing.
func serveTestSFTP(rwc io.ReadWriteCloser) {
	typ, body, err := readSFTPPacket(rwc)
	if err != nil || typ != sshFXPInit {
		return
	}
	_ = body
	// Reply with SSH_FXP_VERSION 3 + posix-rename@openssh.com extension.
	var verEnc sftpEncoder
	verEnc.u32(sftpProtocolVersion)
	verEnc.str(sftpExtPosixRename)
	verEnc.str("1")
	if err := writeTestSFTPPacket(rwc, sshFXPVersion, verEnc.bytes()); err != nil {
		return
	}

	type dirHandle struct {
		path string
		done bool
	}
	files := make(map[string]*os.File)
	dirs := make(map[string]*dirHandle)
	nextHandle := 0
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()

	sendStatus := func(reqID, code uint32, msg string) {
		var e sftpEncoder
		e.u32(reqID)
		e.u32(code)
		e.str(msg)
		e.str("en")
		_ = writeTestSFTPPacket(rwc, sshFXPStatus, e.bytes())
	}
	mapErrCode := func(err error) uint32 {
		switch {
		case err == nil:
			return sshFXOK
		case errors.Is(err, os.ErrNotExist):
			return sshFXNoSuchFile
		case errors.Is(err, os.ErrPermission):
			return sshFXPermissionDenied
		default:
			return sshFXFailure
		}
	}
	encodeOSAttrs := func(e *sftpEncoder, info os.FileInfo) {
		e.u32(sshAttrSize | sshAttrPermissions | sshAttrACModTime)
		e.u64(uint64(info.Size()))
		e.u32(fsModeToPOSIX(info.Mode()))
		mt := uint32(info.ModTime().Unix())
		e.u32(mt)
		e.u32(mt)
	}

	for {
		typ, body, err := readSFTPPacket(rwc)
		if err != nil {
			return
		}
		dec := newSFTPDecoder(body)
		reqID, err := dec.u32()
		if err != nil {
			return
		}

		switch typ {
		case sshFXPStat:
			p, _ := dec.str()
			info, err := os.Stat(p)
			if err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			var e sftpEncoder
			e.u32(reqID)
			encodeOSAttrs(&e, info)
			_ = writeTestSFTPPacket(rwc, sshFXPAttrs, e.bytes())

		case sshFXPLstat:
			p, _ := dec.str()
			info, err := os.Lstat(p)
			if err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			var e sftpEncoder
			e.u32(reqID)
			encodeOSAttrs(&e, info)
			_ = writeTestSFTPPacket(rwc, sshFXPAttrs, e.bytes())

		case sshFXPFstat:
			h, _ := dec.str()
			f := files[h]
			if f == nil {
				sendStatus(reqID, sshFXFailure, "bad handle")
				continue
			}
			info, err := f.Stat()
			if err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			var e sftpEncoder
			e.u32(reqID)
			encodeOSAttrs(&e, info)
			_ = writeTestSFTPPacket(rwc, sshFXPAttrs, e.bytes())

		case sshFXPReadlink:
			p, _ := dec.str()
			target, err := os.Readlink(p)
			if err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			var e sftpEncoder
			e.u32(reqID)
			e.u32(1)
			e.str(target)
			e.str(target)
			e.u32(0)
			_ = writeTestSFTPPacket(rwc, sshFXPName, e.bytes())

		case sshFXPRealpath:
			p, _ := dec.str()
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				resolved, err = filepath.Abs(p)
			}
			if err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			var e sftpEncoder
			e.u32(reqID)
			e.u32(1)
			e.str(resolved)
			e.str(resolved)
			e.u32(0)
			_ = writeTestSFTPPacket(rwc, sshFXPName, e.bytes())

		case sshFXPOpendir:
			p, _ := dec.str()
			info, err := os.Stat(p)
			if err != nil || !info.IsDir() {
				sendStatus(reqID, mapErrCode(err), "not a directory")
				continue
			}
			nextHandle++
			h := fmt.Sprintf("d%d", nextHandle)
			dirs[h] = &dirHandle{path: p}
			var e sftpEncoder
			e.u32(reqID)
			e.str(h)
			_ = writeTestSFTPPacket(rwc, sshFXPHandle, e.bytes())

		case sshFXPReaddir:
			h, _ := dec.str()
			dh := dirs[h]
			if dh == nil {
				sendStatus(reqID, sshFXFailure, "bad dir handle")
				continue
			}
			if dh.done {
				sendStatus(reqID, sshFXEOF, "eof")
				continue
			}
			dh.done = true
			entries, err := os.ReadDir(dh.path)
			if err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			var e sftpEncoder
			e.u32(reqID)
			e.u32(uint32(len(entries)))
			for _, ent := range entries {
				info, _ := ent.Info()
				e.str(ent.Name())
				e.str(ent.Name())
				if info != nil {
					encodeOSAttrs(&e, info)
				} else {
					e.u32(0)
				}
			}
			_ = writeTestSFTPPacket(rwc, sshFXPName, e.bytes())

		case sshFXPOpen:
			p, _ := dec.str()
			pflags, _ := dec.u32()
			attrs, _ := decodeSFTPAttrs(dec)
			osFlags := 0
			switch {
			case pflags&sshFXFRead != 0 && pflags&sshFXFWrite != 0:
				osFlags = os.O_RDWR
			case pflags&sshFXFWrite != 0:
				osFlags = os.O_WRONLY
			default:
				osFlags = os.O_RDONLY
			}
			if pflags&sshFXFCreat != 0 {
				osFlags |= os.O_CREATE
			}
			if pflags&sshFXFTrunc != 0 {
				osFlags |= os.O_TRUNC
			}
			if pflags&sshFXFExcl != 0 {
				osFlags |= os.O_EXCL
			}
			perm := fs.FileMode(0o644)
			if attrs.Flags&sshAttrPermissions != 0 {
				perm = fs.FileMode(attrs.Mode & 0o777)
			}
			f, err := os.OpenFile(p, osFlags, perm)
			if err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			nextHandle++
			h := fmt.Sprintf("f%d", nextHandle)
			files[h] = f
			var e sftpEncoder
			e.u32(reqID)
			e.str(h)
			_ = writeTestSFTPPacket(rwc, sshFXPHandle, e.bytes())

		case sshFXPRead:
			h, _ := dec.str()
			off, _ := dec.u64()
			ln, _ := dec.u32()
			f := files[h]
			if f == nil {
				sendStatus(reqID, sshFXFailure, "bad handle")
				continue
			}
			buf := make([]byte, ln)
			n, err := f.ReadAt(buf, int64(off))
			if n == 0 && errors.Is(err, io.EOF) {
				sendStatus(reqID, sshFXEOF, "eof")
				continue
			}
			if err != nil && !errors.Is(err, io.EOF) {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			var e sftpEncoder
			e.u32(reqID)
			e.bytesVal(buf[:n])
			_ = writeTestSFTPPacket(rwc, sshFXPData, e.bytes())

		case sshFXPWrite:
			h, _ := dec.str()
			off, _ := dec.u64()
			data, _ := dec.bytesVal()
			f := files[h]
			if f == nil {
				sendStatus(reqID, sshFXFailure, "bad handle")
				continue
			}
			if _, err := f.WriteAt(data, int64(off)); err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			sendStatus(reqID, sshFXOK, "ok")

		case sshFXPClose:
			h, _ := dec.str()
			if f, ok := files[h]; ok {
				_ = f.Close()
				delete(files, h)
			}
			delete(dirs, h)
			sendStatus(reqID, sshFXOK, "ok")

		case sshFXPSetstat:
			p, _ := dec.str()
			attrs, _ := decodeSFTPAttrs(dec)
			if attrs.Flags&sshAttrPermissions != 0 {
				if err := os.Chmod(p, fs.FileMode(attrs.Mode&0o777)); err != nil {
					sendStatus(reqID, mapErrCode(err), err.Error())
					continue
				}
			}
			sendStatus(reqID, sshFXOK, "ok")

		case sshFXPMkdir:
			p, _ := dec.str()
			attrs, _ := decodeSFTPAttrs(dec)
			perm := fs.FileMode(0o755)
			if attrs.Flags&sshAttrPermissions != 0 {
				perm = fs.FileMode(attrs.Mode & 0o777)
			}
			if err := os.Mkdir(p, perm); err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			sendStatus(reqID, sshFXOK, "ok")

		case sshFXPRemove:
			p, _ := dec.str()
			if err := os.Remove(p); err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			sendStatus(reqID, sshFXOK, "ok")

		case sshFXPRmdir:
			p, _ := dec.str()
			if err := os.Remove(p); err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			sendStatus(reqID, sshFXOK, "ok")

		case sshFXPRename:
			oldP, _ := dec.str()
			newP, _ := dec.str()
			if _, err := os.Lstat(newP); err == nil {
				sendStatus(reqID, sshFXFailure, "already exists")
				continue
			}
			if err := os.Rename(oldP, newP); err != nil {
				sendStatus(reqID, mapErrCode(err), err.Error())
				continue
			}
			sendStatus(reqID, sshFXOK, "ok")

		case sshFXPExtended:
			ext, _ := dec.str()
			if ext == sftpExtPosixRename {
				oldP, _ := dec.str()
				newP, _ := dec.str()
				if err := os.Rename(oldP, newP); err != nil {
					sendStatus(reqID, mapErrCode(err), err.Error())
					continue
				}
				sendStatus(reqID, sshFXOK, "ok")
			} else {
				sendStatus(reqID, sshFXOpUnsupported, "unsupported ext")
			}

		default:
			sendStatus(reqID, sshFXOpUnsupported, "unsupported")
		}
	}
}

func writeTestSFTPPacket(w io.Writer, typ byte, body []byte) error {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(1+len(body)))
	hdr[4] = typ
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(body) > 0 {
		_, err := w.Write(body)
		return err
	}
	return nil
}

func fsModeToPOSIX(m fs.FileMode) uint32 {
	out := uint32(m.Perm())
	switch {
	case m.IsDir():
		out |= 0o040000
	case m&fs.ModeSymlink != 0:
		out |= 0o120000
	case m&fs.ModeNamedPipe != 0:
		out |= 0o010000
	case m&fs.ModeSocket != 0:
		out |= 0o140000
	case m&fs.ModeCharDevice != 0:
		out |= 0o020000
	case m&fs.ModeDevice != 0:
		out |= 0o060000
	default:
		out |= 0o100000
	}
	return out
}

func TestSSHDriverPoolRefcountSecurityAndSFTP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH test server")
	}
	srv := startTestSSHServer(t)
	host, port := srv.addr()

	// Write a valid known_hosts file for strict host-key verification.
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(net.JoinHostPort(host, strconv.Itoa(port)))}, srv.hostKey.PublicKey())
	if err := os.WriteFile(khPath, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	useCfgFalse := false
	drv, err := NewSSHDriver(Config{
		ID:     "ssh-test",
		Name:   "SSH Test",
		Driver: DriverSSH,
		Env:    map[string]string{"CFG_OVERLAY": "from_cfg"},
		SSH: &SSHConfig{
			Host:         host,
			Port:         port,
			User:         srv.username,
			Password:     srv.password,
			KnownHosts:   khPath,
			UseSSHConfig: &useCfgFalse,
		},
	})
	if err != nil {
		t.Fatalf("NewSSHDriver: %v", err)
	}
	defer drv.Close()

	// SnapshotInfo before connect must do zero network I/O and report StatusReady.
	snap := drv.SnapshotInfo()
	if snap.Status != StatusReady || srv.connCount.Load() != 0 {
		t.Fatalf("expected lazy ready before connect; status=%q conns=%d", snap.Status, srv.connCount.Load())
	}

	ctx := context.Background()

	// 1. Ping probes remote OS/Arch/HomeDir and opens 1 pooled SSH connection.
	info, err := drv.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if info.Status != StatusOnline || info.OS == "" || info.Arch == "" || info.HomeDir != srv.homeDir {
		t.Fatalf("unexpected Ping info: %+v", info)
	}
	if srv.connCount.Load() != 1 {
		t.Fatalf("expected 1 SSH connection after Ping, got %d", srv.connCount.Load())
	}

	// 2. CRITICAL SECURITY INVARIANT: Core's OPENAI_API_KEY and BaseEnv MUST NEVER leak to SSH!
	t.Setenv("OPENAI_API_KEY", "ephemeral-core-secret-never-forward")
	var envOut bytes.Buffer
	status, err := drv.Exec(ctx, ExecRequest{
		Command:        `env`,
		InheritHostEnv: true,
		BaseEnv:        []string{"OPENAI_API_KEY=from-base-env", "ANTHROPIC_API_KEY=base-secret"},
		EnvOverlay:     []string{"REQ_OVERLAY=allowed_value"},
	}, func(b []byte) error {
		envOut.Write(b)
		return nil
	})
	if err != nil || !status.HasCode || status.Code != 0 {
		t.Fatalf("Exec env failed: status=%+v err=%v", status, err)
	}
	envStr := envOut.String()
	if strings.Contains(envStr, "OPENAI_API_KEY") || strings.Contains(envStr, "ANTHROPIC_API_KEY") {
		t.Fatalf("SECURITY VIOLATION: Core host/BaseEnv leaked to SSH remote: %s", envStr)
	}
	if !strings.Contains(envStr, "REMOTE_NATIVE=from_remote_host") {
		t.Fatalf("expected remote native environment preserved: %s", envStr)
	}
	if !strings.Contains(envStr, "CFG_OVERLAY=from_cfg") || !strings.Contains(envStr, "REQ_OVERLAY=allowed_value") {
		t.Fatalf("expected explicit overlays present: %s", envStr)
	}
	// Connection pool must have reused the same SSH connection!
	if srv.connCount.Load() != 1 || drv.connectCount.Load() != 1 {
		t.Fatalf("expected connection pool reuse (1 conn), server=%d driver=%d", srv.connCount.Load(), drv.connectCount.Load())
	}

	// 3. Active Exec refcount prevents idle eviction AND cancel kills remote child process tree!
	pidFile := filepath.Join(srv.homeDir, "remote_child.pid")
	execCtx, cancelExec := context.WithCancel(ctx)
	ready := make(chan struct{})
	var readyOnce sync.Once
	execDone := make(chan error, 1)
	go func() {
		_, runErr := drv.Exec(execCtx, ExecRequest{
			Command: `sleep 60 & echo $! > ` + posixQuote(pidFile) + `; echo RUNNING; wait`,
		}, func(b []byte) error {
			if strings.Contains(string(b), "RUNNING") {
				readyOnce.Do(func() { close(ready) })
			}
			return nil
		})
		execDone <- runErr
	}()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for remote exec")
	}

	if drv.ActiveOps() < 1 {
		t.Fatalf("expected ActiveOps >= 1 during Exec, got %d", drv.ActiveOps())
	}
	// Idle reaper MUST NOT evict while activeOps > 0!
	if drv.EvictIfIdle(0) {
		t.Fatalf("EvictIfIdle evicted an SSH connection while Exec was active!")
	}

	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read remote pidFile: %v", err)
	}
	remoteChildPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || remoteChildPID <= 0 {
		t.Fatalf("invalid remote child PID: %q", string(pidRaw))
	}

	cancelExec()
	select {
	case runErr := <-execDone:
		if !errors.Is(runErr, ErrInterrupted) {
			t.Fatalf("expected ErrInterrupted on cancel, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("remote Exec did not finish after cancel")
	}

	// Verify remote child process was actually killed by PGID kill!
	testWaitPIDGone(t, remoteChildPID)

	// 4. SFTP v3 FileIO operations (still reusing pooled connection!).
	fio := drv.FileIO()
	workDir := filepath.Join(srv.homeDir, "sftp_dir")
	if err := fio.MkdirAll(ctx, filepath.Join(workDir, "nested"), 0o755); err != nil {
		t.Fatalf("SFTP MkdirAll: %v", err)
	}
	fPath := filepath.Join(workDir, "nested", "data.txt")
	payload := strings.Repeat("hello-sftp-", 4000) // > 32 KiB multi-chunk
	if err := fio.WriteAtomic(ctx, fPath, strings.NewReader("initial"), 0o644, WriteReplace); err != nil {
		t.Fatalf("SFTP WriteAtomic initial: %v", err)
	}
	if err := fio.WriteAtomic(ctx, fPath, strings.NewReader("must not replace"), 0o600, WriteCreate); !errors.Is(err, os.ErrExist) {
		t.Fatalf("create over existing target: %v", err)
	}
	if err := fio.WriteAtomic(ctx, fPath, strings.NewReader(payload), 0o640, WriteReplace); err != nil {
		t.Fatalf("SFTP WriteAtomic overwrite: %v", err)
	}
	rc, fi, err := fio.OpenRead(ctx, fPath)
	if err != nil {
		t.Fatalf("SFTP OpenRead: %v", err)
	}
	// While OpenRead is open, ActiveOps must stay > 0 so reaper cannot evict!
	if drv.ActiveOps() < 1 || drv.EvictIfIdle(0) {
		t.Fatalf("expected OpenRead stream to hold ActiveOps refcount")
	}
	gotData, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(gotData) != payload || fi.Size != int64(len(payload)) {
		t.Fatalf("SFTP OpenRead mismatch: len=%d err=%v info=%+v", len(gotData), err, fi)
	}

	entries, err := fio.ReadDir(ctx, filepath.Join(workDir, "nested"))
	if err != nil || len(entries) != 1 || entries[0].Name != "data.txt" || !entries[0].IsRegular {
		t.Fatalf("SFTP ReadDir = (%+v, %v)", entries, err)
	}

	// Symlink + Lstat + Readlink + Realpath
	linkPath := filepath.Join(workDir, "link.txt")
	if err := os.Symlink(fPath, linkPath); err != nil {
		t.Fatal(err)
	}
	ls, err := fio.Lstat(ctx, linkPath)
	if err != nil || !ls.IsSymlink || ls.Target != fPath {
		t.Fatalf("SFTP Lstat = (%+v, %v)", ls, err)
	}
	if rl, err := fio.Readlink(ctx, linkPath); err != nil || rl != fPath {
		t.Fatalf("SFTP Readlink = (%q, %v)", rl, err)
	}
	if rp, err := fio.Realpath(ctx, linkPath); err != nil || !strings.HasSuffix(rp, "data.txt") {
		t.Fatalf("SFTP Realpath = (%q, %v)", rp, err)
	}

	// FIFO rejection via SFTP
	fifoPath := filepath.Join(workDir, "p.fifo")
	if err := testMkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if r, _, err := fio.OpenRead(ctx, fifoPath); !errors.Is(err, ErrNotRegularFile) {
		if r != nil {
			_ = r.Close()
		}
		t.Fatalf("SFTP OpenRead(FIFO) = %v, want ErrNotRegularFile", err)
	}

	if err := fio.RemoveAll(ctx, workDir); err != nil {
		t.Fatalf("SFTP RemoveAll: %v", err)
	}
	if _, err := fio.Stat(ctx, workDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected removed dir not to exist, got %v", err)
	}

	// Still ONLY 1 pooled SSH connection used across everything!
	if srv.connCount.Load() != 1 {
		t.Fatalf("expected still 1 SSH connection after SFTP suite, got %d", srv.connCount.Load())
	}

	// 5. PTY over SSH (drv has Env CFG_OVERLAY so OpenPTY runs via exec with export, not bare sess.Shell())
	ptySess, err := drv.OpenPTY(ctx, PTYOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("SSH OpenPTY: %v", err)
	}
	// Active PTY must prevent eviction!
	if drv.ActiveOps() < 1 || drv.EvictIfIdle(0) {
		t.Fatalf("expected active SSH PTY to block EvictIfIdle")
	}
	if err := ptySess.Resize(120, 40); err != nil {
		t.Fatalf("SSH PTY Resize: %v", err)
	}
	if _, err := ptySess.Write([]byte("echo PTY_OVERLAY:$CFG_OVERLAY\nexit\n")); err != nil {
		t.Fatalf("SSH PTY Write: %v", err)
	}
	ptyOut, _ := io.ReadAll(ptySess)
	_, _ = ptySess.Wait()
	_ = ptySess.Close()
	if !strings.Contains(string(ptyOut), "PTY_OVERLAY:from_cfg") {
		t.Fatalf("SSH PTY output = %q, want PTY_OVERLAY:from_cfg", string(ptyOut))
	}

	// 6. Now ActiveOps == 0 -> idle reaper MUST evict, and subsequent Exec reconnects!
	if drv.ActiveOps() != 0 {
		t.Fatalf("expected ActiveOps == 0, got %d", drv.ActiveOps())
	}
	if !drv.EvictIfIdle(0) {
		t.Fatalf("expected EvictIfIdle(0) to evict idle pooled client")
	}
	if drv.SnapshotInfo().Status != StatusReady {
		t.Fatalf("expected StatusReady after eviction, got %q", drv.SnapshotInfo().Status)
	}
	var reconnOut bytes.Buffer
	st, err := drv.Exec(ctx, ExecRequest{Command: "echo reconnected"}, func(b []byte) error {
		reconnOut.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 || !strings.Contains(reconnOut.String(), "reconnected") {
		t.Fatalf("reconnect Exec failed: st=%+v err=%v out=%q", st, err, reconnOut.String())
	}
	if srv.connCount.Load() != 2 {
		t.Fatalf("expected 2nd SSH connection after eviction+reconnect, got %d", srv.connCount.Load())
	}
}

func TestSSHDriverSFTPFallbackAndStrictHostKeyRejection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH test server")
	}
	srv := startTestSSHServer(t)
	srv.disableSFTP.Store(true)
	host, port := srv.addr()

	// Strict mode without matching known_hosts MUST reject connection.
	useCfgFalse := false
	emptyKH := filepath.Join(t.TempDir(), "empty_known_hosts")
	_ = os.WriteFile(emptyKH, nil, 0o600)
	strictDrv, err := NewSSHDriver(Config{
		ID:     "ssh-strict",
		Driver: DriverSSH,
		SSH: &SSHConfig{
			Host:         host,
			Port:         port,
			User:         srv.username,
			Password:     srv.password,
			KnownHosts:   emptyKH,
			UseSSHConfig: &useCfgFalse,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer strictDrv.Close()
	if _, err := strictDrv.Ping(context.Background()); err == nil {
		t.Fatalf("expected strict known_hosts to reject unknown server key")
	}

	// With InsecureIgnoreHostKey and SFTP disabled, FileIO must automatically fall back to POSIX sh!
	fbDrv, err := NewSSHDriver(Config{
		ID:     "ssh-fallback",
		Driver: DriverSSH,
		SSH: &SSHConfig{
			Host:                  host,
			Port:                  port,
			User:                  srv.username,
			Password:              srv.password,
			InsecureIgnoreHostKey: true,
			UseSSHConfig:          &useCfgFalse,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fbDrv.Close()

	ctx := context.Background()
	fio := fbDrv.FileIO()
	targetDir := filepath.Join(srv.homeDir, "fb_dir")
	if err := fio.MkdirAll(ctx, targetDir, 0o755); err != nil {
		t.Fatalf("fallback MkdirAll: %v", err)
	}
	targetFile := filepath.Join(targetDir, "hello world.txt")
	if err := fio.WriteAtomic(ctx, targetFile, strings.NewReader("fallback-body"), 0o644, WriteReplace); err != nil {
		t.Fatalf("fallback WriteAtomic: %v", err)
	}
	if err := fio.WriteAtomic(ctx, targetFile, strings.NewReader("must not replace"), 0o600, WriteCreate); !errors.Is(err, os.ErrExist) {
		t.Fatalf("create over existing target: %v", err)
	}
	rc, fi, err := fio.OpenRead(ctx, targetFile)
	if err != nil {
		t.Fatalf("fallback OpenRead: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "fallback-body" || !fi.IsRegular || fi.Size != int64(len("fallback-body")) {
		t.Fatalf("fallback OpenRead mismatch: data=%q fi=%+v", string(data), fi)
	}
	entries, err := fio.ReadDir(ctx, targetDir)
	if err != nil || len(entries) != 1 || entries[0].Name != "hello world.txt" {
		t.Fatalf("fallback ReadDir = (%+v, %v)", entries, err)
	}
	if err := fio.RemoveAll(ctx, targetDir); err != nil {
		t.Fatalf("fallback RemoveAll: %v", err)
	}
}

func TestSSHDriverAutoReconnectAndManagerAcquireReapTestConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH test server")
	}
	srv := startTestSSHServer(t)
	host, port := srv.addr()

	agentDir := t.TempDir()
	mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	useCfgFalse := false
	sshCfg := Config{
		ID:     "ssh-mgr",
		Name:   "Managed SSH",
		Driver: DriverSSH,
		SSH: &SSHConfig{
			Host:                  host,
			Port:                  port,
			User:                  srv.username,
			Password:              srv.password,
			InsecureIgnoreHostKey: true,
			UseSSHConfig:          &useCfgFalse,
		},
	}

	// TestConfig probes without mutating manager state!
	testInfo, err := mgr.TestConfig(context.Background(), sshCfg)
	if err != nil {
		t.Fatalf("TestConfig: %v", err)
	}
	if testInfo.Status != StatusOnline || testInfo.Config.SSH.Password != "" {
		t.Fatalf("TestConfig info = %+v", testInfo)
	}
	if _, ok := mgr.GetInfo("ssh-mgr"); ok {
		t.Fatalf("TestConfig must not persist or register config")
	}

	if _, err := mgr.SaveConfig(sshCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	// Manager.Acquire lazy-connects SSH!
	drv, err := mgr.Acquire(context.Background(), "ssh-mgr")
	if err != nil {
		t.Fatalf("Manager.Acquire(ssh-mgr): %v", err)
	}
	sshDrv := drv.(*SSHDriver)

	binding, err := mgr.Bind("ssh-mgr")
	if err != nil {
		t.Fatal(err)
	}
	// Force-close underlying pooled ssh.Client to simulate remote network drop.
	sshDrv.mu.Lock()
	rawClient := sshDrv.client
	sshDrv.mu.Unlock()
	if rawClient == nil {
		t.Fatal("expected pooled client after Acquire")
	}
	_ = rawClient.Close()

	// A stale session must never borrow a reconnected transport.
	if _, err := sshDrv.Exec(binding.Context(context.Background()), ExecRequest{Command: "echo blocked"}, nil); !errors.Is(err, ErrOffline) {
		t.Fatalf("stale selection was accepted: %v", err)
	}
	// A separate connectivity probe can reconnect without resuming the session.
	var out bytes.Buffer
	st, err := sshDrv.Exec(context.Background(), ExecRequest{Command: "echo healed"}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 || !strings.Contains(out.String(), "healed") {
		t.Fatalf("auto-reconnect Exec failed: st=%+v err=%v out=%q", st, err, out.String())
	}

	if binding.Valid() {
		t.Fatal("transport reconnect revived the previous selection")
	}
	fresh, err := mgr.Bind("ssh-mgr")
	if err != nil {
		t.Fatal(err)
	}
	// Manager.ReapIdle evicts idle SSH driver when activeOps == 0.
	if evicted := mgr.ReapIdle(0); evicted != 1 {
		t.Fatalf("Manager.ReapIdle(0) = %d, want 1", evicted)
	}
	if !fresh.Valid() {
		t.Fatal("orderly eviction incorrectly revoked selection")
	}
	// Manager.Test reconnects and probes live status.
	info, err := mgr.Test(context.Background(), "ssh-mgr")
	if err != nil || info.Status != StatusOnline {
		t.Fatalf("Manager.Test = (%+v, %v)", info, err)
	}
}

func makeMinimalPOSIXBinDir(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	for _, tool := range []string{"sh", "ps", "kill", "sleep", "tr", "cat", "sed", "cut", "printf"} {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(binDir, tool))
		}
	}
	return binDir
}

func TestSSHDriverPGIDIsolationAndPIDTreeFallbackWithoutKillingSharedPGID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH PGID isolation test")
	}
	ctx := context.Background()

	// Verify unit-level marker parsing & kill command safety first.
	t.Run("marker_and_kill_command_safety", func(t *testing.T) {
		tracker := newRemoteProcessTracker()
		var out bytes.Buffer
		fw := newPGIDFilterWriter("tok1", tracker, func(b []byte) error {
			out.Write(b)
			return nil
		})
		_, _ = fw.Write([]byte("__PI_PGID_tok1:PGID:12345__\nerr-after\n"))
		_ = fw.Flush()
		target, ok := tracker.get()
		if !ok || !target.isPGID || target.id != 12345 {
			t.Fatalf("PGID tracker = (%+v, %v), want isPGID=true id=12345", target, ok)
		}
		if out.String() != "err-after\n" {
			t.Fatalf("stderr after PGID marker = %q, want err-after\\n", out.String())
		}
		pgidKill := buildProcessKillCommand(target)
		if !strings.Contains(pgidKill, "kill -TERM -12345") {
			t.Fatalf("PGID kill command missing negative PGID: %q", pgidKill)
		}

		trackerPID := newRemoteProcessTracker()
		fwPID := newPGIDFilterWriter("tok2", trackerPID, nil) // StdoutOnly nil sink
		_, _ = fwPID.Write([]byte("__PI_PGID_tok2:PID:54321__\ndiscarded\n"))
		_ = fwPID.Flush()
		pidTarget, ok := trackerPID.get()
		if !ok || pidTarget.isPGID || pidTarget.id != 54321 {
			t.Fatalf("PID tracker = (%+v, %v), want isPGID=false id=54321", pidTarget, ok)
		}
		pidKill := buildProcessKillCommand(pidTarget)
		if strings.Contains(pidKill, "kill -TERM -") || strings.Contains(pidKill, "kill -KILL -") {
			t.Fatalf("PID-only kill command MUST NEVER use negative PGID kill: %s", pidKill)
		}
		if !strings.Contains(pidKill, "ps -e -o pid=,ppid=") {
			t.Fatalf("PID-only kill command missing ps descendant walk: %s", pidKill)
		}

		// Early-cancel wait wakes immediately when marker arrives late or channel finishes.
		lateTracker := newRemoteProcessTracker()
		doneCh := make(chan struct{})
		go func() {
			time.Sleep(25 * time.Millisecond)
			lateTracker.set(remoteProcessTarget{id: 777, isPGID: true})
		}()
		gotLate, ok := lateTracker.wait(250*time.Millisecond, doneCh)
		if !ok || !gotLate.isPGID || gotLate.id != 777 {
			t.Fatalf("late marker wait = (%+v, %v), want (777, true)", gotLate, ok)
		}

		emptyTracker := newRemoteProcessTracker()
		fastDone := make(chan struct{})
		close(fastDone)
		start := time.Now()
		if _, ok := emptyTracker.wait(250*time.Millisecond, fastDone); ok {
			t.Fatal("expected wait on closed done channel without marker to return false")
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("wait on closed done channel took %v, expected immediate wakeup", elapsed)
		}
	})

	// Subtest A: Real sshd behavior (sharePGID=true) WITH setsid/perl/python3 available.
	// Launcher isolates exec into its own PGID; canceling kills the child tree while
	// leaving the test server AND a concurrent SSH channel completely alive!
	t.Run("shared_pgid_isolated_with_setsid_or_perl", func(t *testing.T) {
		srv := startTestSSHServer(t)
		srv.sharePGID.Store(true)
		host, port := srv.addr()
		useCfgFalse := false
		drv, err := NewSSHDriver(Config{
			ID:     "ssh-iso",
			Driver: DriverSSH,
			SSH: &SSHConfig{
				Host:                  host,
				Port:                  port,
				User:                  srv.username,
				Password:              srv.password,
				InsecureIgnoreHostKey: true,
				UseSSHConfig:          &useCfgFalse,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		// Start a concurrent long-lived sibling Exec on the SAME pooled SSH client.
		siblingReady := make(chan struct{})
		var siblingReadyOnce sync.Once
		siblingDone := make(chan error, 1)
		go func() {
			var sibOut bytes.Buffer
			st, sErr := drv.Exec(ctx, ExecRequest{
				Command: `echo SIB_START; sleep 1.2; echo SIB_OK`,
			}, func(b []byte) error {
				sibOut.Write(b)
				if strings.Contains(sibOut.String(), "SIB_START") {
					siblingReadyOnce.Do(func() { close(siblingReady) })
				}
				return nil
			})
			if sErr != nil || !st.HasCode || st.Code != 0 || !strings.Contains(sibOut.String(), "SIB_OK") {
				siblingDone <- fmt.Errorf("sibling failed: st=%+v err=%v out=%q", st, sErr, sibOut.String())
				return
			}
			siblingDone <- nil
		}()
		select {
		case <-siblingReady:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for sibling exec")
		}

		// Start target Exec with a background child, then cancel it.
		pidFile := filepath.Join(srv.homeDir, "iso_child.pid")
		execCtx, cancelExec := context.WithCancel(ctx)
		ready := make(chan struct{})
		var readyOnce sync.Once
		execDone := make(chan error, 1)
		go func() {
			_, rErr := drv.Exec(execCtx, ExecRequest{
				Command: `sleep 60 & echo $! > ` + posixQuote(pidFile) + `; echo ISO_GO; wait`,
			}, func(b []byte) error {
				if strings.Contains(string(b), "ISO_GO") {
					readyOnce.Do(func() { close(ready) })
				}
				return nil
			})
			execDone <- rErr
		}()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for target exec")
		}
		pidRaw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		childPID, _ := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
		cancelExec()
		if rErr := <-execDone; !errors.Is(rErr, ErrInterrupted) {
			t.Fatalf("expected ErrInterrupted, got %v", rErr)
		}
		testWaitPIDGone(t, childPID)

		// Sibling channel on the SAME SSH connection MUST complete cleanly!
		if sErr := <-siblingDone; sErr != nil {
			t.Fatalf("canceling isolated exec disrupted concurrent SSH channel: %v", sErr)
		}
	})

	// Subtest B: Real sshd behavior (sharePGID=true) WITHOUT setsid/perl/python3!
	// Emits PID:$$ and kills ONLY that PID + grandchildren, NEVER negative-PGID-killing
	// the shared process group (sibling in same PGID MUST survive!).
	t.Run("shared_pgid_minimal_host_pid_tree_fallback", func(t *testing.T) {
		srv := startTestSSHServer(t)
		srv.sharePGID.Store(true)
		srv.customPath.Store(makeMinimalPOSIXBinDir(t))
		host, port := srv.addr()
		useCfgFalse := false
		drv, err := NewSSHDriver(Config{
			ID:     "ssh-min",
			Driver: DriverSSH,
			SSH: &SSHConfig{
				Host:                  host,
				Port:                  port,
				User:                  srv.username,
				Password:              srv.password,
				InsecureIgnoreHostKey: true,
				UseSSHConfig:          &useCfgFalse,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		// Start a sibling process in our shared PGID (representing sshd / sibling channel).
		siblingCmd := exec.Command("/bin/sh", "-c", "sleep 30")
		if err := siblingCmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if siblingCmd.Process != nil {
				_ = siblingCmd.Process.Kill()
				_, _ = siblingCmd.Process.Wait()
			}
		}()

		pidFile := filepath.Join(srv.homeDir, "min_grandchild.pid")
		execCtx, cancelExec := context.WithCancel(ctx)
		ready := make(chan struct{})
		var readyOnce sync.Once
		execDone := make(chan error, 1)
		go func() {
			_, rErr := drv.Exec(execCtx, ExecRequest{
				Command: `sh -c 'sleep 60 & echo $! > ` + posixQuote(pidFile) + `; echo MIN_GO; wait'`,
			}, func(b []byte) error {
				if strings.Contains(string(b), "MIN_GO") {
					readyOnce.Do(func() { close(ready) })
				}
				return nil
			})
			execDone <- rErr
		}()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for minimal host exec")
		}
		pidRaw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		grandchildPID, _ := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
		cancelExec()
		if rErr := <-execDone; !errors.Is(rErr, ErrInterrupted) {
			t.Fatalf("expected ErrInterrupted, got %v", rErr)
		}
		testWaitPIDGone(t, grandchildPID)

		// Verify sibling in the shared PGID is STILL ALIVE!
		if err := exec.Command("kill", "-0", strconv.Itoa(siblingCmd.Process.Pid)).Run(); err != nil {
			t.Fatalf("PID-tree fallback killed unrelated process in shared PGID (pid %d)!", siblingCmd.Process.Pid)
		}
	})
}

func TestSSHDriverOpenChannelErrorPreservesPoolAndArgsAndOpenReadRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH test")
	}
	ctx := context.Background()
	srv := startTestSSHServer(t)
	host, port := srv.addr()
	useCfgFalse := false
	drv, err := NewSSHDriver(Config{
		ID:            "ssh-pool-guard",
		Driver:        DriverSSH,
		CommandPrefix: "echo PREFIX_SHOULD_SKIP_FOR_ARGS",
		SSH: &SSHConfig{
			Host:                  host,
			Port:                  port,
			User:                  srv.username,
			Password:              srv.password,
			InsecureIgnoreHostKey: true,
			UseSSHConfig:          &useCfgFalse,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	// Warm up connection pool.
	if _, err := drv.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if srv.connCount.Load() != 1 {
		t.Fatalf("connCount = %d, want 1", srv.connCount.Load())
	}

	// P1-12: OpenChannelError (MaxSessions) MUST NOT invalidate/close the healthy pooled client!
	holdReady := make(chan struct{})
	var holdOnce sync.Once
	holdDone := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		st, e := drv.Exec(ctx, ExecRequest{Command: "echo HOLD_START; sleep 0.4; echo HOLD_END"}, func(b []byte) error {
			out.Write(b)
			if strings.Contains(out.String(), "HOLD_START") {
				holdOnce.Do(func() { close(holdReady) })
			}
			return nil
		})
		if e != nil || !st.HasCode || st.Code != 0 || !strings.Contains(out.String(), "HOLD_END") {
			holdDone <- fmt.Errorf("hold exec failed: st=%+v err=%v out=%q", st, e, out.String())
			return
		}
		holdDone <- nil
	}()
	select {
	case <-holdReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hold exec")
	}

	srv.rejectNextChannels.Store(1)
	_, rejectErr := drv.Exec(ctx, ExecRequest{Command: "echo should_fail"}, nil)
	var oce *ssh.OpenChannelError
	if !errors.As(rejectErr, &oce) {
		t.Fatalf("expected *ssh.OpenChannelError, got %v", rejectErr)
	}
	if err := <-holdDone; err != nil {
		t.Fatalf("OpenChannelError disrupted live concurrent Exec: %v", err)
	}
	// Subsequent Exec MUST still reuse the SAME pooled SSH connection (connCount == 1)!
	var afterOut bytes.Buffer
	st, err := drv.Exec(ctx, ExecRequest{
		Args:       []string{"/bin/sh", "-c", `printf 'SSHARG:%s\n' "$1"; printf 'SSH_STDERR\n' >&2`, "--", `$(echo NOPE); 'a'`},
		StdoutOnly: true,
	}, func(b []byte) error {
		afterOut.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("SSH Exec(Args, StdoutOnly) = (%+v, %v)", st, err)
	}
	if got := strings.TrimSpace(afterOut.String()); got != `SSHARG:$(echo NOPE); 'a'` {
		t.Fatalf("SSH Exec(Args, StdoutOnly) out = %q", got)
	}
	if srv.connCount.Load() != 1 {
		t.Fatalf("pooled SSH connection was unnecessarily re-dialed after OpenChannelError: connCount=%d", srv.connCount.Load())
	}

	// P2-13c: sshFileIO.OpenRead retries once after resetSFTP on SFTP transport drop!
	testFile := filepath.Join(srv.homeDir, "retry_openread.txt")
	if err := os.WriteFile(testFile, []byte("sftp-retry-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	fio := drv.FileIO()
	if _, err := fio.Stat(ctx, testFile); err != nil {
		t.Fatalf("initial SFTP Stat: %v", err)
	}
	// Kill server-side SFTP subsystem channel to force transport error on next SFTP round-trip.
	srv.sftpMu.Lock()
	if srv.activeSFTPChan != nil {
		_ = srv.activeSFTPChan.Close()
	}
	srv.sftpMu.Unlock()
	// Give readLoop a moment to observe EOF or let next roundTrip observe broken channel.
	rc, fi, err := fio.OpenRead(ctx, testFile)
	if err != nil {
		t.Fatalf("sshFileIO.OpenRead did not recover after SFTP channel drop: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "sftp-retry-ok" || fi.Size != int64(len("sftp-retry-ok")) {
		t.Fatalf("OpenRead retry mismatch: data=%q err=%v fi=%+v", string(data), err, fi)
	}

	// P2-13b: OpenPTY with empty workDir, shellPath, and empty overlay takes sess.Shell().
	ptySess, err := drv.OpenPTY(ctx, PTYOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("OpenPTY(empty overlay -> sess.Shell): %v", err)
	}
	if _, err := ptySess.Write([]byte("shell-ping\nexit\n")); err != nil {
		t.Fatal(err)
	}
	ptyOut, _ := io.ReadAll(ptySess)
	_, _ = ptySess.Wait()
	_ = ptySess.Close()
	if !strings.Contains(string(ptyOut), "PTY_ECHO:shell-ping") {
		t.Fatalf("expected sess.Shell() echo handler when overlay/workDir/shellPath all empty, got %q", string(ptyOut))
	}

	// P1-7: posixShellFileIO MkdirAll via SSH shell fallback preserves existing 0700 mode.
	srv.disableSFTP.Store(true)
	fbDrv, err := NewSSHDriver(Config{
		ID:     "ssh-fb-mkdir",
		Driver: DriverSSH,
		SSH: &SSHConfig{
			Host:                  host,
			Port:                  port,
			User:                  srv.username,
			Password:              srv.password,
			InsecureIgnoreHostKey: true,
			UseSSHConfig:          &useCfgFalse,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fbDrv.Close()
	privDir := filepath.Join(srv.homeDir, "keep_0700")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := fbDrv.FileIO().MkdirAll(ctx, privDir, 0o755); err != nil {
		t.Fatalf("SSH shell fallback MkdirAll(existing): %v", err)
	}
	if stInfo, err := os.Stat(privDir); err != nil || stInfo.Mode().Perm() != 0o700 {
		t.Fatalf("SSH shell fallback MkdirAll clobbered existing mode: perm=%04o err=%v", stInfo.Mode().Perm(), err)
	}

	// P2-13d: decodeSFTPNames caps prealloc against dec.remaining()/12 (no OOM on malicious count).
	var badPkt [4]byte
	binary.BigEndian.PutUint32(badPkt[:], 0xFFFFFFFF)
	if _, err := decodeSFTPNames(badPkt[:]); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("decodeSFTPNames(malicious count) = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestSSHDriverKeepaliveFailureStatusEventsAndReconnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH keepalive test")
	}

	makeDriver := func(t *testing.T, srv *testSSHServer) (*SSHDriver, chan Info) {
		t.Helper()
		host, port := srv.addr()
		useCfgFalse := false
		drv, err := NewSSHDriver(Config{
			ID:     "ssh-ka",
			Driver: DriverSSH,
			SSH: &SSHConfig{
				Host:                  host,
				Port:                  port,
				User:                  srv.username,
				Password:              srv.password,
				InsecureIgnoreHostKey: true,
				UseSSHConfig:          &useCfgFalse,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		drv.keepaliveInterval = 25 * time.Millisecond
		events := make(chan Info, 32)
		drv.onStatusChange = func(info Info) {
			select {
			case events <- info:
			default:
			}
		}
		t.Cleanup(func() { _ = drv.Close() })
		return drv, events
	}

	waitForStatus := func(t *testing.T, ch <-chan Info, want Status) Info {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case info := <-ch:
				if info.Status == want {
					return info
				}
			case <-deadline:
				t.Fatalf("timed out waiting for status %q", want)
			}
		}
	}

	t.Run("idle_keepalive_drop_emits_error_and_reconnects", func(t *testing.T) {
		srv := startTestSSHServer(t)
		drv, events := makeDriver(t, srv)
		ctx := context.Background()

		if _, err := drv.Ping(ctx); err != nil {
			t.Fatalf("initial Ping: %v", err)
		}
		waitForStatus(t, events, StatusOnline)
		if drv.ActiveOps() != 0 {
			t.Fatalf("expected ActiveOps == 0, got %d", drv.ActiveOps())
		}

		// Drop server-side connection while idle -> keepalive MUST emit StatusError with LastError!
		srv.dropActiveConns()
		errInfo := waitForStatus(t, events, StatusError)
		if errInfo.LastError == "" {
			t.Fatalf("expected non-empty LastError on keepalive failure: %+v", errInfo)
		}
		if snap := drv.SnapshotInfo(); snap.Status != StatusError || snap.LastError == "" {
			t.Fatalf("SnapshotInfo after keepalive drop = %+v, want StatusError", snap)
		}

		// Next ensureConnected / Ping MUST auto-reconnect cleanly!
		if err := drv.ensureConnected(ctx); err != nil {
			t.Fatalf("ensureConnected after keepalive drop: %v", err)
		}
		if snap := drv.SnapshotInfo(); snap.Status != StatusOnline || snap.LastError != "" {
			t.Fatalf("SnapshotInfo after reconnect = %+v, want StatusOnline with empty LastError", snap)
		}
	})

	t.Run("active_ops_keepalive_drop_emits_error_and_reconnects", func(t *testing.T) {
		srv := startTestSSHServer(t)
		drv, events := makeDriver(t, srv)
		ctx := context.Background()

		testFile := filepath.Join(srv.homeDir, "ka_active.txt")
		if err := os.WriteFile(testFile, []byte("active-op-payload"), 0o600); err != nil {
			t.Fatal(err)
		}

		// OpenRead holds ActiveOps == 1 until caller closes rc!
		rc, _, err := drv.FileIO().OpenRead(ctx, testFile)
		if err != nil {
			t.Fatalf("OpenRead: %v", err)
		}
		waitForStatus(t, events, StatusOnline)
		if drv.ActiveOps() < 1 {
			_ = rc.Close()
			t.Fatalf("expected ActiveOps >= 1 while OpenRead open, got %d", drv.ActiveOps())
		}

		// Drop server-side connection WHILE activeOps > 0!
		// runKeepalive MUST NOT silently exit leaving StatusOnline stale!
		srv.dropActiveConns()
		errInfo := waitForStatus(t, events, StatusError)
		if errInfo.LastError == "" {
			_ = rc.Close()
			t.Fatalf("expected non-empty LastError on active-op keepalive drop: %+v", errInfo)
		}
		if snap := drv.SnapshotInfo(); snap.Status != StatusError {
			_ = rc.Close()
			t.Fatalf("SnapshotInfo = %q, want StatusError", snap.Status)
		}

		// Closing the old handle releases its refcount cleanly.
		_ = rc.Close()
		if drv.ActiveOps() != 0 {
			t.Fatalf("expected ActiveOps == 0 after rc.Close, got %d", drv.ActiveOps())
		}

		// Driver auto-reconnects cleanly on next Ping / Exec.
		info, err := drv.Ping(ctx)
		if err != nil || info.Status != StatusOnline || info.LastError != "" {
			t.Fatalf("Ping after active-op keepalive recovery = (%+v, %v)", info, err)
		}
	})
}

func TestSSHDriverAcquireSFTPDoesNotDisableOnCancelOrDisconnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH SFTP test")
	}

	makeDriver := func(t *testing.T, srv *testSSHServer) *SSHDriver {
		t.Helper()
		host, port := srv.addr()
		useCfgFalse := false
		drv, err := NewSSHDriver(Config{
			ID:     "ssh-sftp-guard",
			Driver: DriverSSH,
			SSH: &SSHConfig{
				Host:                  host,
				Port:                  port,
				User:                  srv.username,
				Password:              srv.password,
				InsecureIgnoreHostKey: true,
				UseSSHConfig:          &useCfgFalse,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = drv.Close() })
		return drv
	}

	t.Run("context_canceled_during_sftp_init_preserves_sftp", func(t *testing.T) {
		srv := startTestSSHServer(t)
		drv := makeDriver(t, srv)
		ctx := context.Background()

		target := filepath.Join(srv.homeDir, "sftp_cancel.txt")
		if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Warm up SSH transport first so cancel happens specifically inside SFTP init!
		if _, err := drv.Ping(ctx); err != nil {
			t.Fatalf("Ping: %v", err)
		}

		entered := make(chan struct{})
		releaseHook := make(chan struct{})
		var enteredOnce sync.Once
		srv.sftpMu.Lock()
		srv.sftpInitHook = func(ch ssh.Channel) bool {
			enteredOnce.Do(func() { close(entered) })
			<-releaseHook
			return true
		}
		srv.sftpMu.Unlock()

		cancelCtx, cancel := context.WithCancel(ctx)
		statErrCh := make(chan error, 1)
		go func() {
			_, err := drv.FileIO().Stat(cancelCtx, target)
			statErrCh <- err
		}()

		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			close(releaseHook)
			t.Fatal("timed out waiting for SFTP init hook")
		}
		cancel()
		close(releaseHook)

		statErr := <-statErrCh
		if !errors.Is(statErr, ErrInterrupted) || !errors.Is(statErr, context.Canceled) {
			t.Fatalf("Stat(canceled) = %v, want ErrInterrupted/context.Canceled", statErr)
		}

		drv.mu.Lock()
		disabled := drv.sftpUnsupported
		drv.mu.Unlock()
		if disabled {
			t.Fatal("acquireSFTP permanently set sftpUnsupported=true on context.Canceled!")
		}

		// Remove hook: subsequent Stat MUST initialize and use SFTP cleanly!
		srv.sftpMu.Lock()
		srv.sftpInitHook = nil
		srv.sftpMu.Unlock()

		fi, err := drv.FileIO().Stat(ctx, target)
		if err != nil || !fi.IsRegular || fi.Size != 2 {
			t.Fatalf("Stat after canceled SFTP init = (%+v, %v)", fi, err)
		}
		drv.mu.Lock()
		hasSFTP := drv.sftp != nil && !drv.sftpUnsupported
		drv.mu.Unlock()
		if !hasSFTP {
			t.Fatal("expected pooled SFTP client active after recovery from canceled init")
		}
	})

	t.Run("context_deadline_exceeded_during_sftp_init_preserves_sftp", func(t *testing.T) {
		srv := startTestSSHServer(t)
		drv := makeDriver(t, srv)
		ctx := context.Background()

		target := filepath.Join(srv.homeDir, "sftp_timeout.txt")
		if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := drv.Ping(ctx); err != nil {
			t.Fatal(err)
		}

		releaseHook := make(chan struct{})
		srv.sftpMu.Lock()
		srv.sftpInitHook = func(ch ssh.Channel) bool {
			<-releaseHook
			return true
		}
		srv.sftpMu.Unlock()

		toCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
		_, statErr := drv.FileIO().Stat(toCtx, target)
		cancel()
		close(releaseHook)

		if !errors.Is(statErr, ErrInterrupted) || !errors.Is(statErr, context.DeadlineExceeded) {
			t.Fatalf("Stat(deadline) = %v, want ErrInterrupted/context.DeadlineExceeded", statErr)
		}
		drv.mu.Lock()
		disabled := drv.sftpUnsupported
		drv.mu.Unlock()
		if disabled {
			t.Fatal("acquireSFTP permanently set sftpUnsupported=true on context.DeadlineExceeded!")
		}
	})

	t.Run("transport_disconnect_during_sftp_init_preserves_sftp", func(t *testing.T) {
		srv := startTestSSHServer(t)
		drv := makeDriver(t, srv)
		ctx := context.Background()

		target := filepath.Join(srv.homeDir, "sftp_drop.txt")
		if err := os.WriteFile(target, []byte("drop-recover"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := drv.Ping(ctx); err != nil {
			t.Fatal(err)
		}

		var once sync.Once
		srv.sftpMu.Lock()
		srv.sftpInitHook = func(ch ssh.Channel) bool {
			handled := false
			once.Do(func() {
				// Kill the entire SSH transport mid-SFTP init!
				srv.dropActiveConns()
				handled = true
			})
			return handled
		}
		srv.sftpMu.Unlock()

		if _, err := drv.FileIO().Stat(ctx, target); err == nil {
			t.Fatal("expected error on transport disconnect mid-SFTP init")
		}
		drv.mu.Lock()
		disabled := drv.sftpUnsupported
		drv.mu.Unlock()
		if disabled {
			t.Fatal("acquireSFTP set sftpUnsupported=true on transport disconnect!")
		}

		// Next Stat reconnects cleanly and uses SFTP!
		fi, err := drv.FileIO().Stat(ctx, target)
		if err != nil || fi.Size != int64(len("drop-recover")) {
			t.Fatalf("Stat after disconnect recovery = (%+v, %v)", fi, err)
		}
		drv.mu.Lock()
		hasSFTP := drv.sftp != nil && !drv.sftpUnsupported
		drv.mu.Unlock()
		if !hasSFTP {
			t.Fatal("expected SFTP active after reconnecting from mid-init transport drop")
		}
	})

	t.Run("broken_sftp_subsystem_on_healthy_conn_falls_back_to_shell", func(t *testing.T) {
		srv := startTestSSHServer(t)
		drv := makeDriver(t, srv)
		ctx := context.Background()

		target := filepath.Join(srv.homeDir, "sftp_broken_subsys.txt")
		if err := os.WriteFile(target, []byte("shell-fallback-ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := drv.Ping(ctx); err != nil {
			t.Fatal(err)
		}

		// Server accepts subsystem "sftp" on a healthy live connection, emits non-SFTP output and closes channel.
		srv.sftpMu.Lock()
		srv.sftpInitHook = func(ch ssh.Channel) bool {
			_, _ = ch.Write([]byte("sftp-server not installed\n"))
			_ = ch.Close()
			return true
		}
		srv.sftpMu.Unlock()

		fi, err := drv.FileIO().Stat(ctx, target)
		if err != nil || fi.Size != int64(len("shell-fallback-ok")) {
			t.Fatalf("Stat via shell fallback = (%+v, %v)", fi, err)
		}
		drv.mu.Lock()
		disabled := drv.sftpUnsupported
		drv.mu.Unlock()
		if !disabled {
			t.Fatal("expected sftpUnsupported=true after broken SFTP subsystem on healthy live connection")
		}
	})
}

func TestSSHUnsetEnvHelpersAndExecution(t *testing.T) {
	// 1. Direct verification of generated SSH Exec & PTY commands.
	cfgEnv := map[string]string{"CFG_DROP": "1", "CFG_KEEP": "2"}
	unsetList := []string{"REMOTE_NATIVE", "CFG_DROP", "REOVERRIDE", "1INVALID", "BAD;id"}
	overlayList := []string{"REOVERRIDE=fresh"}

	execCmd, err := buildSSHExecRemoteCmd(cfgEnv, "", "", "", ExecRequest{
		Command:    "env",
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	}, "tok")
	if err != nil {
		t.Fatalf("buildSSHExecRemoteCmd: %v", err)
	}
	wantPrefix := "unset REMOTE_NATIVE CFG_DROP 2>/dev/null || true; "
	if !strings.Contains(execCmd, wantPrefix) {
		t.Fatalf("buildSSHExecRemoteCmd missing %q:\n%s", wantPrefix, execCmd)
	}
	if strings.Contains(execCmd, "1INVALID") || strings.Contains(execCmd, "BAD;id") || strings.Contains(execCmd, "unset REMOTE_NATIVE CFG_DROP REOVERRIDE") {
		t.Fatalf("buildSSHExecRemoteCmd leaked invalid or overridden key:\n%s", execCmd)
	}

	if bare := buildSSHPTYStartCmd("", "", nil, nil); bare != "" {
		t.Fatalf("expected empty PTY start cmd for sess.Shell fast path, got %q", bare)
	}
	mergedOverlay := mergeEnvOverlaysWithUnset(cfgEnv, unsetList, overlayList, false)
	ptyCmd := buildSSHPTYStartCmd("", "", unsetList, mergedOverlay)
	if !strings.HasPrefix(ptyCmd, wantPrefix) || !strings.Contains(ptyCmd, "export REOVERRIDE='fresh'; ") {
		t.Fatalf("buildSSHPTYStartCmd = %q", ptyCmd)
	}
	if strings.Contains(ptyCmd, "1INVALID") || strings.Contains(ptyCmd, "BAD;id") {
		t.Fatalf("buildSSHPTYStartCmd leaked invalid key: %q", ptyCmd)
	}

	// 2. End-to-end execution against testSSHServer (which injects REMOTE_NATIVE=from_remote_host).
	if runtime.GOOS == "windows" {
		return
	}
	srv := startTestSSHServer(t)
	host, port := srv.addr()
	useCfg := false
	drv, err := NewSSHDriver(Config{
		ID:     "ssh-unset-e2e",
		Driver: DriverSSH,
		Env:    map[string]string{"CFG_DROP": "from-cfg", "CFG_KEEP": "keep-cfg"},
		SSH: &SSHConfig{
			Host:                  host,
			Port:                  port,
			User:                  srv.username,
			Password:              srv.password,
			InsecureIgnoreHostKey: true,
			UseSSHConfig:          &useCfg,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	ctx := context.Background()
	runCheck := func(req ExecRequest) string {
		t.Helper()
		var out bytes.Buffer
		st, err := drv.Exec(ctx, req, func(b []byte) error {
			out.Write(b)
			return nil
		})
		if err != nil || !st.HasCode || st.Code != 0 {
			t.Fatalf("SSH Exec = (%+v, %v), out=%q", st, err, out.String())
		}
		return out.String()
	}

	// Command mode
	cmdOut := runCheck(ExecRequest{
		Command:    `printf 'N=%s|D=%s|K=%s|R=%s\n' "${REMOTE_NATIVE:-unset}" "${CFG_DROP:-unset}" "${CFG_KEEP:-unset}" "${REOVERRIDE:-unset}"`,
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	if strings.TrimSpace(cmdOut) != "N=unset|D=unset|K=keep-cfg|R=fresh" {
		t.Fatalf("SSH Command UnsetEnv output = %q", cmdOut)
	}

	// Args mode
	argsOut := runCheck(ExecRequest{
		Args:       []string{"sh", "-c", `printf 'N=%s|D=%s|K=%s|R=%s\n' "${REMOTE_NATIVE:-unset}" "${CFG_DROP:-unset}" "${CFG_KEEP:-unset}" "${REOVERRIDE:-unset}"`},
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	if strings.TrimSpace(argsOut) != "N=unset|D=unset|K=keep-cfg|R=fresh" {
		t.Fatalf("SSH Args UnsetEnv output = %q", argsOut)
	}

	// OpenPTY mode
	ptySess, err := drv.OpenPTY(ctx, PTYOptions{
		ShellPath:  "/bin/sh",
		Cols:       80,
		Rows:       24,
		UnsetEnv:   unsetList,
		EnvOverlay: overlayList,
	})
	if err != nil {
		t.Fatalf("SSH OpenPTY: %v", err)
	}
	defer ptySess.Close()

	var ptyBuf bytes.Buffer
	var ptyMu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, rErr := ptySess.Read(tmp)
			if n > 0 {
				ptyMu.Lock()
				ptyBuf.Write(tmp[:n])
				ptyMu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()
	_, _ = ptySess.Write([]byte(`printf 'SPTY:%s|%s|%s|%s\n' "${REMOTE_NATIVE:-unset}" "${CFG_DROP:-unset}" "${CFG_KEEP:-unset}" "${REOVERRIDE:-unset}"` + "\nexit 0\n"))
	_, _ = ptySess.Wait()
	_ = ptySess.Close()
	<-readDone
	ptyMu.Lock()
	ptyOut := ptyBuf.String()
	ptyMu.Unlock()
	if !strings.Contains(ptyOut, "SPTY:unset|unset|keep-cfg|fresh") {
		t.Fatalf("SSH OpenPTY UnsetEnv output = %q", ptyOut)
	}
}

func TestSSHDialCoalescingAndCancelStatusPreservation(t *testing.T) {
	// 1. Caller canceling a slow dial MUST restore StatusReady instead of poisoning
	// the driver with StatusError("env: interrupted: context canceled").
	t.Run("cancel_during_dial_restores_status_ready", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		accepted := make(chan struct{}, 1)
		releasePeer := make(chan struct{})
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				select {
				case accepted <- struct{}{}:
				default:
				}
				go func(c net.Conn) {
					defer c.Close()
					<-releasePeer
				}(conn)
			}
		}()
		defer close(releasePeer)

		host, portStr, _ := net.SplitHostPort(ln.Addr().String())
		port, _ := strconv.Atoi(portStr)
		useCfg := false
		drv, err := NewSSHDriver(Config{
			ID:     "ssh-cancel-dial",
			Driver: DriverSSH,
			SSH: &SSHConfig{
				Host:                  host,
				Port:                  port,
				User:                  "tester",
				Password:              "pw",
				InsecureIgnoreHostKey: true,
				UseSSHConfig:          &useCfg,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		dialCtx, dialCancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, pErr := drv.Ping(dialCtx)
			errCh <- pErr
		}()

		select {
		case <-accepted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SSH TCP accept")
		}
		dialCancel()

		select {
		case pErr := <-errCh:
			if !errors.Is(pErr, ErrInterrupted) {
				t.Fatalf("canceled dial Ping err = %v, want ErrInterrupted", pErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("canceled dial Ping did not return promptly")
		}

		info := drv.SnapshotInfo()
		if info.Status != StatusReady || info.LastError != "" {
			t.Fatalf("canceled dial poisoned driver status: %+v (want StatusReady with empty LastError)", info)
		}
	})

	// 2. Concurrent callers on an idle/unconnected SSHDriver MUST coalesce into a
	// single SSH dial handshake.
	t.Run("coalesces_concurrent_dials", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX testSSHServer test")
		}
		srv := startTestSSHServer(t)
		host, port := srv.addr()
		useCfg := false
		drv, err := NewSSHDriver(Config{
			ID:     "ssh-coalesce",
			Driver: DriverSSH,
			SSH: &SSHConfig{
				Host:                  host,
				Port:                  port,
				User:                  srv.username,
				Password:              srv.password,
				InsecureIgnoreHostKey: true,
				UseSSHConfig:          &useCfg,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		const callers = 8
		startGate := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				_, pErr := drv.Ping(context.Background())
				errCh <- pErr
			}()
		}
		close(startGate)
		wg.Wait()
		close(errCh)

		for pErr := range errCh {
			if pErr != nil {
				t.Fatalf("concurrent Ping failed: %v", pErr)
			}
		}
		if got := drv.connectCount.Load(); got != 1 {
			t.Fatalf("drv.connectCount = %d, want 1 (dials were not coalesced)", got)
		}
		if got := srv.connCount.Load(); got != 1 {
			t.Fatalf("srv.connCount = %d, want 1 (dials were not coalesced)", got)
		}
	})
}

func TestSSHPingDetachAndBoundedCancelWaits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX testSSHServer test")
	}

	makeDrv := func(t *testing.T, srv *testSSHServer) *SSHDriver {
		t.Helper()
		host, port := srv.addr()
		useCfg := false
		drv, err := NewSSHDriver(Config{
			ID:     "ssh-bound",
			Driver: DriverSSH,
			SSH: &SSHConfig{
				Host:                  host,
				Port:                  port,
				User:                  srv.username,
				Password:              srv.password,
				InsecureIgnoreHostKey: true,
				UseSSHConfig:          &useCfg,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		drv.killTimeout = 120 * time.Millisecond
		t.Cleanup(func() { _ = drv.Close() })
		return drv
	}

	// 1. Ping non-exit transport error MUST detach the dead pooled client so
	// subsequent calls reconnect cleanly instead of reusing a dead client.
	t.Run("ping_detaches_dead_client_on_transport_error", func(t *testing.T) {
		srv := startTestSSHServer(t)
		drv := makeDrv(t, srv)
		ctx := context.Background()

		if _, err := drv.Ping(ctx); err != nil {
			t.Fatalf("initial Ping: %v", err)
		}
		var dropOnce sync.Once
		srv.execMu.Lock()
		srv.execHook = func(ch ssh.Channel, _ string) bool {
			dropped := false
			dropOnce.Do(func() {
				// Abruptly close transport mid-Ping without exit-status.
				srv.dropActiveConns()
				dropped = true
			})
			return dropped
		}
		srv.execMu.Unlock()

		info, err := drv.Ping(ctx)
		if err == nil {
			t.Fatal("expected transport error from Ping after abrupt drop")
		}
		if info.Status != StatusError {
			t.Fatalf("Ping failure status = %s, want StatusError", info.Status)
		}
		drv.mu.Lock()
		cachedClient := drv.client
		drv.mu.Unlock()
		if cachedClient != nil {
			t.Fatal("dead pooled SSH client remained cached after Ping transport error")
		}
		if drv.ActiveOps() != 0 {
			t.Fatalf("ActiveOps = %d after failed Ping, want 0", drv.ActiveOps())
		}

		// Subsequent Ping reconnects cleanly.
		info2, err := drv.Ping(ctx)
		if err != nil || info2.Status != StatusOnline {
			t.Fatalf("recovery Ping = (%+v, %v)", info2, err)
		}
	})

	// 2. Hung remote sessions MUST NOT hang Exec cancel, Ping cancel, runShellFileOp
	// cancel, or sshStreamReadCloser.Close, and MUST NEVER leak activeOps.
	t.Run("bounded_waits_unblock_and_never_leak_activeOps", func(t *testing.T) {
		srv := startTestSSHServer(t)
		srv.disableSFTP.Store(true)
		drv := makeDrv(t, srv)

		// Helper that installs a hung exec hook (accepts exec, ignores signals/close
		// until release is closed).
		installHang := func(matchSubstr string) (started chan struct{}, release func()) {
			started = make(chan struct{}, 4)
			relCh := make(chan struct{})
			var relOnce sync.Once
			srv.execMu.Lock()
			srv.execHook = func(ch ssh.Channel, cmdStr string) bool {
				if matchSubstr != "" && !strings.Contains(cmdStr, matchSubstr) {
					return false
				}
				select {
				case started <- struct{}{}:
				default:
				}
				// Hold the channel open without sending EOF or exit-status until release.
				select {
				case <-relCh:
				case <-srv.closed:
				}
				return true
			}
			srv.execMu.Unlock()
			return started, func() {
				relOnce.Do(func() {
					srv.execMu.Lock()
					srv.execHook = nil
					srv.execMu.Unlock()
					close(relCh)
				})
			}
		}

		// 2a. Exec cancel with hung remote stdout/stderr
		started, rel := installHang("HUNG_EXEC")
		execCtx, execCancel := context.WithCancel(context.Background())
		execDone := make(chan error, 1)
		go func() {
			_, e := drv.Exec(execCtx, ExecRequest{Command: "echo HUNG_EXEC"}, nil)
			execDone <- e
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for hung Exec start")
		}
		execCancel()
		select {
		case e := <-execDone:
			if !errors.Is(e, ErrInterrupted) {
				t.Fatalf("hung Exec cancel err = %v, want ErrInterrupted", e)
			}
		case <-time.After(2 * time.Second):
			rel()
			t.Fatal("hung Exec did not unblock within bounded cancel timeout")
		}
		rel()
		if ops := drv.ActiveOps(); ops != 0 {
			t.Fatalf("ActiveOps after hung Exec cancel = %d, want 0", ops)
		}

		// 2b. Ping cancel with hung remote session
		started, rel = installHang("uname -s")
		pingCtx, pingCancel := context.WithCancel(context.Background())
		pingDone := make(chan error, 1)
		go func() {
			_, e := drv.Ping(pingCtx)
			pingDone <- e
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for hung Ping start")
		}
		pingCancel()
		select {
		case e := <-pingDone:
			if !errors.Is(e, ErrInterrupted) {
				t.Fatalf("hung Ping cancel err = %v, want ErrInterrupted", e)
			}
		case <-time.After(2 * time.Second):
			rel()
			t.Fatal("hung Ping did not unblock within bounded cancel timeout")
		}
		rel()
		if ops := drv.ActiveOps(); ops != 0 {
			t.Fatalf("ActiveOps after hung Ping cancel = %d, want 0", ops)
		}

		// 2c. runShellFileOp (Stat via shell fallback) cancel with hung remote session
		started, rel = installHang("follow=")
		statCtx, statCancel := context.WithCancel(context.Background())
		statDone := make(chan error, 1)
		go func() {
			_, e := drv.FileIO().Stat(statCtx, filepath.Join(srv.homeDir, "any.txt"))
			statDone <- e
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for hung Stat start")
		}
		statCancel()
		select {
		case e := <-statDone:
			if !errors.Is(e, ErrInterrupted) {
				t.Fatalf("hung Stat cancel err = %v, want ErrInterrupted", e)
			}
		case <-time.After(2 * time.Second):
			rel()
			t.Fatal("hung runShellFileOp did not unblock within bounded cancel timeout")
		}
		rel()
		if ops := drv.ActiveOps(); ops != 0 {
			t.Fatalf("ActiveOps after hung Stat cancel = %d, want 0", ops)
		}

		// 2d. sshStreamReadCloser.Close() (OpenRead via shell fallback) with hung cat
		streamTarget := filepath.Join(srv.homeDir, "stream_hung.txt")
		if err := os.WriteFile(streamTarget, []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
		started, rel = installHang("exec cat")
		rc, _, err := drv.FileIO().OpenRead(context.Background(), streamTarget)
		if err != nil {
			rel()
			t.Fatalf("OpenRead(shell fallback): %v", err)
		}
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			rel()
			t.Fatal("timed out waiting for hung cat start")
		}
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- rc.Close()
		}()
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			rel()
			t.Fatal("sshStreamReadCloser.Close hung on stuck remote session")
		}
		rel()
		if ops := drv.ActiveOps(); ops != 0 {
			t.Fatalf("ActiveOps after hung stream Close = %d, want 0", ops)
		}
	})
}
