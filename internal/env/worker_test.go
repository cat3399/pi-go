package env

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestWorkerEndToEndWebSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}

	agentDir := t.TempDir()
	workerRoot := t.TempDir()
	outsideWorkerDir := t.TempDir()
	outsideSecret := filepath.Join(outsideWorkerDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("forbidden"), 0o600); err != nil {
		t.Fatal(err)
	}
	localDir := t.TempDir()

	mgr, err := NewManager(ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// Subscribe to status events.
	statusCh := make(chan Status, 16)
	unsub := mgr.Subscribe(func(ev Event) {
		if ev.Type == EventStatusChanged && ev.EnvID == "gpu-worker" {
			select {
			case statusCh <- ev.Info.Status:
			default:
			}
		}
	})
	defer unsub()

	// Create pairing token.
	token, _, err := mgr.CreateWorker(Config{ID: "gpu-worker"})
	if err != nil {
		t.Fatalf("CreateWorker: %v", err)
	}

	// Start Hub HTTP/WebSocket server.
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	// 1. Wrong token MUST be rejected immediately with ErrAccessDenied!
	badCtx, badCancel := context.WithTimeout(context.Background(), 3*time.Second)
	badErr := RunWorkerClient(badCtx, WorkerClientOptions{
		HubURL: wsURL,
		Token:  "wrong-token-value",
		ID:     "gpu-worker",
		Once:   true,
	})
	badCancel()
	if !errors.Is(badErr, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied for invalid token, got %v", badErr)
	}

	// Offline worker Acquire returns ErrOffline.
	if _, err := mgr.Acquire(context.Background(), "gpu-worker"); !errors.Is(err, ErrOffline) {
		t.Fatalf("Acquire offline worker = %v, want ErrOffline", err)
	}

	// 2. Start valid WorkerClient confined to workerRoot.
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connectedCh := make(chan struct{}, 1)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- RunWorkerClient(workerCtx, WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           "gpu-worker",
			Name:         "GPU Box",
			DefaultCWD:   workerRoot,
			AllowedRoots: []string{workerRoot},
			Env:          map[string]string{"WORKER_NATIVE": "from_worker"},
			Once:         true,
			OnConnected: func() {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			},
		})
	}()

	select {
	case <-connectedCh:
	case err := <-workerDone:
		t.Fatalf("worker exited unexpectedly before connect: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker connect")
	}

	// Wait for StatusOnline event.
	select {
	case st := <-statusCh:
		if st != StatusOnline {
			t.Fatalf("expected StatusOnline event, got %q", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StatusOnline event")
	}

	ctx := context.Background()
	wDrv, err := mgr.Acquire(ctx, "gpu-worker")
	if err != nil {
		t.Fatalf("Acquire online worker: %v", err)
	}
	lDrv, err := mgr.Acquire(ctx, LocalID)
	if err != nil {
		t.Fatalf("Acquire local: %v", err)
	}

	// 3. Ping over WebSocket.
	pInfo, err := wDrv.Ping(ctx)
	if err != nil {
		t.Fatalf("Worker Ping: %v", err)
	}
	if pInfo.Status != StatusOnline || pInfo.OS != runtime.GOOS || pInfo.Arch != runtime.GOARCH {
		t.Fatalf("unexpected worker Ping info: %+v", pInfo)
	}

	// 4. Exec streaming + SECURITY INVARIANT (BaseEnv / InheritHostEnv NEVER sent over wire!).
	var execOut bytes.Buffer
	st, err := wDrv.Exec(ctx, ExecRequest{
		Command:        `printf 'w:%s:%s:%s\n' "$WORKER_NATIVE" "$REQ_OVER" "${HUB_BASE_SECRET:-unset}"; exit 3`,
		WorkingDir:     workerRoot,
		InheritHostEnv: true,
		BaseEnv:        []string{"HUB_BASE_SECRET=must_not_arrive"},
		EnvOverlay:     []string{"REQ_OVER=yes"},
	}, func(b []byte) error {
		execOut.Write(b)
		return nil
	})
	if err != nil {
		t.Fatalf("Worker Exec: %v", err)
	}
	if !st.HasCode || st.Code != 3 {
		t.Fatalf("Worker Exec status = %+v, want 3", st)
	}
	if got := strings.TrimSpace(execOut.String()); got != "w:from_worker:yes:unset" {
		t.Fatalf("Worker Exec output = %q, want w:from_worker:yes:unset", got)
	}

	// 5. Exec cancel terminates worker's spawned child process tree!
	cancelPIDFile := filepath.Join(workerRoot, "cancel_child.pid")
	execCtx, cancelExec := context.WithCancel(ctx)
	execReady := make(chan struct{})
	var execReadyOnce sync.Once
	execErrCh := make(chan error, 1)
	go func() {
		_, rErr := wDrv.Exec(execCtx, ExecRequest{
			Command:    `sleep 60 & echo $! > ` + posixQuote(cancelPIDFile) + `; echo GO; wait`,
			WorkingDir: workerRoot,
		}, func(b []byte) error {
			if strings.Contains(string(b), "GO") {
				execReadyOnce.Do(func() { close(execReady) })
			}
			return nil
		})
		execErrCh <- rErr
	}()

	select {
	case <-execReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker exec ready")
	}
	pidRaw, err := os.ReadFile(cancelPIDFile)
	if err != nil {
		t.Fatalf("read cancelPIDFile: %v", err)
	}
	cancelChildPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || cancelChildPID <= 0 {
		t.Fatalf("invalid cancelChildPID: %q", string(pidRaw))
	}
	cancelExec()
	select {
	case rErr := <-execErrCh:
		if !errors.Is(rErr, ErrInterrupted) {
			t.Fatalf("expected ErrInterrupted, got %v", rErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Worker Exec did not return on cancel")
	}
	testWaitPIDGone(t, cancelChildPID)

	// 6. FileIO over WebSocket (streaming large write/read, stat, readdir, FIFO rejection, AllowedRoots denial).
	fio := wDrv.FileIO()
	wSub := filepath.Join(workerRoot, "data")
	if err := fio.MkdirAll(ctx, wSub, 0o755); err != nil {
		t.Fatalf("Worker MkdirAll: %v", err)
	}
	bigPayload := bytes.Repeat([]byte("worker-stream-block-0123456789\n"), 5000) // ~155 KiB (>4 chunks)
	wFile := filepath.Join(wSub, "large.bin")
	if err := fio.WriteAtomic(ctx, wFile, bytes.NewReader(bigPayload), 0o640, WriteReplace); err != nil {
		t.Fatalf("Worker WriteAtomic: %v", err)
	}
	if err := fio.WriteAtomic(ctx, wFile, strings.NewReader("must not replace"), 0o600, WriteCreate); !errors.Is(err, os.ErrExist) {
		t.Fatalf("create over existing target: %v", err)
	}
	rc, fi, err := fio.OpenRead(ctx, wFile)
	if err != nil {
		t.Fatalf("Worker OpenRead: %v", err)
	}
	readBack, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(readBack, bigPayload) || fi.Size != int64(len(bigPayload)) {
		t.Fatalf("Worker OpenRead mismatch: len=%d err=%v fi=%+v", len(readBack), err, fi)
	}

	entries, err := fio.ReadDir(ctx, wSub)
	if err != nil || len(entries) != 1 || entries[0].Name != "large.bin" || !entries[0].IsRegular {
		t.Fatalf("Worker ReadDir = (%+v, %v)", entries, err)
	}

	// FIFO rejected with ErrNotRegularFile across the wire!
	wFIFO := filepath.Join(wSub, "fifo.pipe")
	if err := testMkfifo(wFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	if r, _, err := fio.OpenRead(ctx, wFIFO); !errors.Is(err, ErrNotRegularFile) {
		if r != nil {
			_ = r.Close()
		}
		t.Fatalf("Worker OpenRead(FIFO) = %v, want ErrNotRegularFile", err)
	}

	// AllowedRoots violation returns ErrAccessDenied across the wire!
	if _, _, err := fio.OpenRead(ctx, outsideSecret); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("Worker OpenRead(outside) = %v, want ErrAccessDenied", err)
	}

	// 7. PTY over WebSocket.
	ptySess, err := wDrv.OpenPTY(ctx, PTYOptions{
		WorkingDir: workerRoot,
		ShellPath:  "/bin/sh",
		Cols:       80,
		Rows:       24,
		EnvOverlay: []string{"W_PTY=ok"},
	})
	if err != nil {
		t.Fatalf("Worker OpenPTY: %v", err)
	}
	if err := ptySess.Resize(100, 32); err != nil {
		t.Fatalf("Worker PTY Resize: %v", err)
	}
	var ptyBuf bytes.Buffer
	var ptyMu sync.Mutex
	ptyReadDone := make(chan struct{})
	go func() {
		defer close(ptyReadDone)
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
	if _, err := ptySess.Write([]byte("echo WPTY:$W_PTY\nexit 0\n")); err != nil {
		t.Fatalf("Worker PTY Write: %v", err)
	}
	waitCh := make(chan ExitStatus, 1)
	go func() {
		s, _ := ptySess.Wait()
		waitCh <- s
	}()
	select {
	case s := <-waitCh:
		if !s.HasCode || s.Code != 0 {
			t.Fatalf("Worker PTY exit status = %+v", s)
		}
	case <-time.After(5 * time.Second):
		_ = ptySess.Close()
		t.Fatal("Worker PTY Wait timed out")
	}
	_ = ptySess.Close()
	<-ptyReadDone
	ptyMu.Lock()
	ptyOutput := ptyBuf.String()
	ptyMu.Unlock()
	if !strings.Contains(ptyOutput, "WPTY:ok") {
		t.Fatalf("Worker PTY output missing marker: %q", ptyOutput)
	}

	// 8. CopyPath between local and worker in BOTH directions!
	localTree := filepath.Join(localDir, "src_tree")
	if err := os.MkdirAll(filepath.Join(localTree, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localTree, "root.txt"), []byte("from-local-root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localTree, "inner", "deep.bin"), bytes.Repeat([]byte("Z"), 70_000), 0o644); err != nil {
		t.Fatal(err)
	}

	// local -> worker
	workerCopiedTree := filepath.Join(workerRoot, "copied_from_local")
	nUp, err := CopyPath(ctx, lDrv, localTree, wDrv, workerCopiedTree)
	if err != nil {
		t.Fatalf("CopyPath local->worker: %v", err)
	}
	if nUp != int64(len("from-local-root")+70_000) {
		t.Fatalf("CopyPath local->worker bytes = %d", nUp)
	}

	// worker -> local
	localRoundTrip := filepath.Join(localDir, "roundtrip_from_worker")
	nDown, err := CopyPath(ctx, wDrv, workerCopiedTree, lDrv, localRoundTrip)
	if err != nil {
		t.Fatalf("CopyPath worker->local: %v", err)
	}
	if nDown != nUp {
		t.Fatalf("CopyPath worker->local bytes = %d, want %d", nDown, nUp)
	}
	gotRoot, err := os.ReadFile(filepath.Join(localRoundTrip, "root.txt"))
	if err != nil || string(gotRoot) != "from-local-root" {
		t.Fatalf("roundtrip root.txt = (%q, %v)", string(gotRoot), err)
	}
	gotDeep, err := os.ReadFile(filepath.Join(localRoundTrip, "inner", "deep.bin"))
	if err != nil || len(gotDeep) != 70_000 {
		t.Fatalf("roundtrip deep.bin len=%d err=%v", len(gotDeep), err)
	}

	// 9. Disconnect fail-fast cleanup: active remote exec fails with ErrOffline AND worker kills child process!
	discPIDFile := filepath.Join(workerRoot, "disconnect_child.pid")
	discReady := make(chan struct{})
	var discReadyOnce sync.Once
	discExecDone := make(chan error, 1)
	go func() {
		_, rErr := wDrv.Exec(ctx, ExecRequest{
			Command:    `sleep 60 & echo $! > ` + posixQuote(discPIDFile) + `; echo ALIVE; wait`,
			WorkingDir: workerRoot,
		}, func(b []byte) error {
			if strings.Contains(string(b), "ALIVE") {
				discReadyOnce.Do(func() { close(discReady) })
			}
			return nil
		})
		discExecDone <- rErr
	}()

	select {
	case <-discReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for disconnect test exec")
	}
	discPIDBytes, err := os.ReadFile(discPIDFile)
	if err != nil {
		t.Fatalf("read discPIDFile: %v", err)
	}
	discChildPID, err := strconv.Atoi(strings.TrimSpace(string(discPIDBytes)))
	if err != nil || discChildPID <= 0 {
		t.Fatalf("invalid discChildPID: %q", string(discPIDBytes))
	}

	// Disconnect worker!
	cancelWorker()
	<-workerDone

	// Hub Exec MUST fail fast with ErrOffline!
	select {
	case rErr := <-discExecDone:
		if !errors.Is(rErr, ErrOffline) {
			t.Fatalf("expected ErrOffline on worker disconnect, got %v", rErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Hub Exec hung after worker disconnect")
	}

	// StatusOffline event MUST fire and Acquire MUST return ErrOffline!
	select {
	case st := <-statusCh:
		if st != StatusOffline {
			t.Fatalf("expected StatusOffline event after disconnect, got %q", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StatusOffline event")
	}
	if _, err := mgr.Acquire(ctx, "gpu-worker"); !errors.Is(err, ErrOffline) {
		t.Fatalf("Acquire after disconnect = %v, want ErrOffline", err)
	}

	// Worker's spawned child process MUST be killed fail-fast!
	testWaitPIDGone(t, discChildPID)
}

func TestWorkerClientAutoReconnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker reconnect test")
	}
	mgr, err := NewManager(ManagerOptions{AgentDir: t.TempDir(), IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, _, err := mgr.CreateWorker(Config{ID: "reconn-worker"})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	connectedCh := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWorkerClient(ctx, WorkerClientOptions{
			HubURL:         wsURL,
			Token:          token,
			ID:             "reconn-worker",
			ReconnectDelay: 30 * time.Millisecond,
			MaxReconnect:   100 * time.Millisecond,
			OnConnected: func() {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			},
		})
	}()

	// Wait for 1st connection.
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial worker connect")
	}

	// Forcibly drop connection from Hub side.
	mgr.mu.RLock()
	wd := mgr.drivers["reconn-worker"].(*WorkerDriver)
	mgr.mu.RUnlock()
	// The client's handshake ACK precedes publication on the Hub.
	deadlineForDrop := time.Now().Add(5 * time.Second)
	for {
		wc, err := wd.currentConn(ctx)
		if err == nil {
			wc.close()
			break
		}
		if time.Now().After(deadlineForDrop) {
			t.Fatal("Hub never published initial worker connection")
		}
		time.Sleep(time.Millisecond)
	}

	// WorkerClient MUST reconnect automatically!
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker automatic reconnect")
	}

	// Wait briefly until Hub marks it online and verify Exec succeeds.
	deadline := time.Now().Add(3 * time.Second)
	var drv Driver
	for time.Now().Before(deadline) {
		drv, err = mgr.Acquire(context.Background(), "reconn-worker")
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Acquire after reconnect failed: %v", err)
	}
	var out bytes.Buffer
	st, err := drv.Exec(context.Background(), ExecRequest{Command: "echo back_online"}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 || !strings.Contains(out.String(), "back_online") {
		t.Fatalf("Exec after reconnect: st=%+v err=%v out=%q", st, err, out.String())
	}

	cancel()
	<-done
}

func TestWorkerMuxCancelWithManyInFlightFramesNoDeadlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker mux test")
	}
	agentDir := t.TempDir()
	workerRoot := t.TempDir()

	// Create a >4 MiB file (>130 chunks of 32 KiB, well over the 64-frame stream channel buffer!).
	bigFile := filepath.Join(workerRoot, "huge.bin")
	if err := os.WriteFile(bigFile, bytes.Repeat([]byte("A"), 4*1024*1024+128*1024), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, _, err := mgr.CreateWorker(Config{ID: "mux-worker"})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	connectedCh := make(chan struct{}, 1)
	wDone := make(chan error, 1)
	go func() {
		wDone <- RunWorkerClient(wCtx, WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           "mux-worker",
			DefaultCWD:   workerRoot,
			AllowedRoots: []string{workerRoot},
			Once:         true,
			OnConnected:  func() { connectedCh <- struct{}{} },
		})
	}()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("worker failed to connect")
	}

	ctx := context.Background()
	var wDrv Driver
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		wDrv, err = mgr.Acquire(ctx, "mux-worker")
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Acquire mux-worker: %v", err)
	}

	// 1. OpenRead on >4 MiB file (>130 frames), pause briefly so >64 frames fill buffer,
	// verify concurrent Ping STILL succeeds (no head-of-line deadlock!), then close early!
	rc, _, err := wDrv.FileIO().OpenRead(ctx, bigFile)
	if err != nil {
		t.Fatalf("OpenRead huge.bin: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	pingCtx, pingCancel := context.WithTimeout(ctx, 2*time.Second)
	if _, err := wDrv.Ping(pingCtx); err != nil {
		pingCancel()
		_ = rc.Close()
		t.Fatalf("Ping deadlocked while OpenRead had >64 in-flight frames: %v", err)
	}
	pingCancel()
	_ = rc.Close()

	// 2. High-volume streaming Exec (>64 frames) canceled mid-stream while concurrent Ping/Exec run!
	execCtx, cancelExec := context.WithCancel(ctx)
	firstChunk := make(chan struct{})
	var firstOnce sync.Once
	execDone := make(chan error, 1)
	go func() {
		_, rErr := wDrv.Exec(execCtx, ExecRequest{
			// Emit ~5 MiB of continuous output in a loop.
			Command:    `dd if=/dev/zero bs=32768 count=200 2>/dev/null | tr '\0' 'X'`,
			WorkingDir: workerRoot,
		}, func(b []byte) error {
			firstOnce.Do(func() { close(firstChunk) })
			// Slow consumer to intentionally back up >64 frames before cancel!
			time.Sleep(100 * time.Millisecond)
			return nil
		})
		execDone <- rErr
	}()
	select {
	case <-firstChunk:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for streaming exec first chunk")
	}
	cancelExec()
	select {
	case <-execDone:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled streaming Exec hung")
	}

	// Concurrent Ping + direct Args Exec MUST succeed promptly on the same WorkerDriver!
	afterCtx, afterCancel := context.WithTimeout(ctx, 3*time.Second)
	defer afterCancel()
	if _, err := wDrv.Ping(afterCtx); err != nil {
		t.Fatalf("Ping after canceled high-volume Exec failed: %v", err)
	}
	var argOut bytes.Buffer
	st, err := wDrv.Exec(afterCtx, ExecRequest{
		Args:       []string{"/bin/sh", "-c", `printf 'WARG:%s\n' "$1"; printf 'WERR\n' >&2`, "--", `$(echo NOPE); 'ok'`},
		WorkingDir: workerRoot,
		StdoutOnly: true,
	}, func(b []byte) error {
		argOut.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 || strings.TrimSpace(argOut.String()) != `WARG:$(echo NOPE); 'ok'` {
		t.Fatalf("Worker Exec(Args, StdoutOnly) = (st=%+v, err=%v, out=%q)", st, err, argOut.String())
	}

	wCancel()
	<-wDone
}

func TestWorkerHubConfiguredAllowedRootsEnforcedWithoutCLIRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker hub AllowedRoots test")
	}
	agentDir := t.TempDir()
	allowedRoot := t.TempDir()
	outsideRoot := t.TempDir()
	if realAllowed, err := filepath.EvalSymlinks(allowedRoot); err == nil {
		allowedRoot = realAllowed
	}
	if realOutside, err := filepath.EvalSymlinks(outsideRoot); err == nil {
		outsideRoot = realOutside
	}

	insideFile := filepath.Join(allowedRoot, "ok.txt")
	if err := os.WriteFile(insideFile, []byte("inside-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(outsideRoot, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink INSIDE allowedRoot pointing to outsideSecret!
	escapeLink := filepath.Join(allowedRoot, "escape-link")
	if err := os.Symlink(outsideSecret, escapeLink); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(ManagerOptions{AgentDir: agentDir, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, _, err := mgr.CreateWorker(Config{ID: "hub-rooted-worker"})
	if err != nil {
		t.Fatal(err)
	}
	// Configure AllowedRoots ONLY on the Hub (worker CLI will pass NO AllowedRoots!).
	if _, err := mgr.SaveConfig(Config{
		ID:     "hub-rooted-worker",
		Name:   "Hub Rooted Worker",
		Driver: DriverWorker,
		Worker: &WorkerConfig{
			AllowedRoots: []string{allowedRoot},
		},
	}); err != nil {
		t.Fatalf("SaveConfig hub AllowedRoots: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	connectedCh := make(chan struct{}, 1)
	wDone := make(chan error, 1)
	go func() {
		wDone <- RunWorkerClient(wCtx, WorkerClientOptions{
			HubURL: wsURL,
			Token:  token,
			ID:     "hub-rooted-worker",
			// Deliberately NO AllowedRoots passed on worker CLI!
			AllowedRoots: nil,
			Once:         true,
			OnConnected:  func() { connectedCh <- struct{}{} },
		})
	}()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("worker failed to connect")
	}

	ctx := context.Background()
	var wDrv Driver
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		wDrv, err = mgr.Acquire(ctx, "hub-rooted-worker")
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Acquire hub-rooted-worker: %v", err)
	}

	// 1. Inside allowedRoot works.
	rc, _, err := wDrv.FileIO().OpenRead(ctx, insideFile)
	if err != nil {
		t.Fatalf("OpenRead(insideFile): %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "inside-ok" {
		t.Fatalf("insideFile data = %q", string(data))
	}

	// 2. Direct outside path rejected by Hub WorkerDriver AND WorkerClient.
	if _, _, err := wDrv.FileIO().OpenRead(ctx, outsideSecret); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("OpenRead(outsideSecret) = %v, want ErrAccessDenied", err)
	}
	if _, err := wDrv.Exec(ctx, ExecRequest{Command: "pwd", WorkingDir: outsideRoot}, nil); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("Exec(outside WorkingDir) = %v, want ErrAccessDenied", err)
	}

	// 3. Symlink inside allowedRoot escaping to outsideSecret MUST be rejected by WorkerClient
	// (proving Hub sent AllowedRoots in workerHelloAck and WorkerClient applied them onto LocalDriver!).
	if _, _, err := wDrv.FileIO().OpenRead(ctx, escapeLink); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("OpenRead(symlink escape) = %v, want ErrAccessDenied", err)
	}

	// 4. Disjoint CLI + Hub AllowedRoots fails closed (never becomes unrestricted!).
	disjointLocal := NewLocalDriverWithRoots(Config{ID: "disjoint", Driver: DriverLocal}, []string{allowedRoot})
	disjointLocal.setHubAllowedRoots([]string{outsideRoot})
	if _, _, err := disjointLocal.FileIO().OpenRead(ctx, insideFile); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("disjoint roots allowed CLI root: %v, want ErrAccessDenied", err)
	}
	if _, _, err := disjointLocal.FileIO().OpenRead(ctx, outsideSecret); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("disjoint roots allowed Hub root: %v, want ErrAccessDenied", err)
	}

	wCancel()
	<-wDone
}

func TestWorkerClientReadLoopNoDeadlockUnderStalledStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker client mux test")
	}

	// 1. Unit test: workerClientStream.deliverData never blocks and aborts ONLY
	// the overflowing stream when workerStreamMaxOverflowBytes is exceeded.
	t.Run("overflow_aborts_single_stream_without_blocking", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stCtx, stCancel := context.WithCancel(ctx)
		st := &workerClientStream{
			id:     42,
			cancel: stCancel,
			stop:   make(chan struct{}),
			dataCh: make(chan []byte, 4), // never drained!
		}
		var wg sync.WaitGroup
		chunk := bytes.Repeat([]byte("X"), 256*1024)
		stalled := false
		for i := 0; i < 128; i++ {
			if st.deliverData(ctx, chunk, &wg) {
				stalled = true
				break
			}
		}
		if !stalled {
			t.Fatal("expected deliverData to abort stalled stream once overflow limit exceeded")
		}
		if st.stalledError() == nil {
			t.Fatal("expected non-nil stalledError")
		}
		if stCtx.Err() == nil {
			t.Fatal("expected stalled stream context to be canceled")
		}
		wg.Wait()
	})

	// 2. End-to-end WebSocket test: flood >100 frameData chunks into a stalled
	// worker PTY stream whose process ignores stdin; verify concurrent Ping,
	// Exec, AND frameCancel (pty.Close) never deadlock!
	t.Run("e2e_stalled_pty_input_does_not_block_readloop", func(t *testing.T) {
		workerRoot := t.TempDir()
		mgr, err := NewManager(ManagerOptions{AgentDir: t.TempDir(), IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		token, _, err := mgr.CreateWorker(Config{ID: "stall-worker"})
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
		srv := httptest.NewServer(mux)
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

		wCtx, wCancel := context.WithCancel(context.Background())
		defer wCancel()
		connectedCh := make(chan struct{}, 1)
		wDone := make(chan error, 1)
		go func() {
			wDone <- RunWorkerClient(wCtx, WorkerClientOptions{
				HubURL:       wsURL,
				Token:        token,
				ID:           "stall-worker",
				DefaultCWD:   workerRoot,
				AllowedRoots: []string{workerRoot},
				Once:         true,
				OnConnected:  func() { connectedCh <- struct{}{} },
			})
		}()
		select {
		case <-connectedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("worker failed to connect")
		}

		ctx := context.Background()
		var wDrv Driver
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			wDrv, err = mgr.Acquire(ctx, "stall-worker")
			if err == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("Acquire stall-worker: %v", err)
		}

		// Launch a sleep script as PTY shell so nothing reads PTY stdin; kernel
		// PTY input buffer fills immediately and blocks sess.Write on the worker!
		sleepShell := filepath.Join(workerRoot, "ignore-stdin.sh")
		if err := os.WriteFile(sleepShell, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		ptySess, err := wDrv.OpenPTY(ctx, PTYOptions{
			WorkingDir: workerRoot,
			ShellPath:  sleepShell,
			Cols:       80,
			Rows:       24,
		})
		if err != nil {
			t.Fatalf("OpenPTY: %v", err)
		}

		// Send 120 frames (> 64 channel capacity) to the stalled PTY stream.
		// Previously frame #66+ deadlocked WorkerClient.readLoop permanently!
		chunk := bytes.Repeat([]byte("A"), 4096)
		for i := 0; i < 120; i++ {
			if _, err := ptySess.Write(chunk); err != nil {
				t.Fatalf("PTY Write %d failed: %v", i, err)
			}
		}

		// Concurrent Ping and Exec MUST respond promptly (proving readLoop is NOT blocked!).
		pingCtx, pingCancel := context.WithTimeout(ctx, 2*time.Second)
		if _, err := wDrv.Ping(pingCtx); err != nil {
			pingCancel()
			_ = ptySess.Close()
			t.Fatalf("Ping deadlocked while PTY stream was stalled: %v", err)
		}
		pingCancel()

		var execOut bytes.Buffer
		execCtx, execCancel := context.WithTimeout(ctx, 2*time.Second)
		st, err := wDrv.Exec(execCtx, ExecRequest{Command: "echo ALIVE", WorkingDir: workerRoot}, func(b []byte) error {
			execOut.Write(b)
			return nil
		})
		execCancel()
		if err != nil || !st.HasCode || st.Code != 0 || strings.TrimSpace(execOut.String()) != "ALIVE" {
			_ = ptySess.Close()
			t.Fatalf("Exec while PTY stalled = (%+v, %v, %q)", st, err, execOut.String())
		}

		// Closing PTY sends frameCancel -> readLoop MUST receive it and abort the stalled PTY!
		if err := ptySess.Close(); err != nil {
			t.Fatalf("ptySess.Close: %v", err)
		}
		waitDone := make(chan struct{})
		go func() {
			_, _ = ptySess.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
			t.Fatal("stalled PTY did not terminate after Close/frameCancel")
		}

		// Tunnel remains healthy after closing the stalled stream.
		if _, err := wDrv.Ping(ctx); err != nil {
			t.Fatalf("Ping after stalled PTY close: %v", err)
		}

		wCancel()
		<-wDone
	})
}

func TestWorkerLargeReadDirExceedingFrameLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX large ReadDir worker test")
	}

	workerRoot := t.TempDir()
	hugeDir := filepath.Join(workerRoot, "huge_dir")
	if err := os.MkdirAll(hugeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create 9,000 files with ~200-char names so JSON-serialized []DirEntry exceeds
	// workerWSReadLimit (4 MiB) and MUST be chunked across multiple frameData frames.
	const numFiles = 9000
	pad := strings.Repeat("a", 180)
	for i := 0; i < numFiles; i++ {
		name := fmt.Sprintf("f_%05d_%s.txt", i, pad)
		f, err := os.OpenFile(filepath.Join(hugeDir, name), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatalf("create file %d: %v", i, err)
		}
		_ = f.Close()
	}

	mgr, err := NewManager(ManagerOptions{AgentDir: t.TempDir(), IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, _, err := mgr.CreateWorker(Config{ID: "bigdir-worker"})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	connectedCh := make(chan struct{}, 1)
	wDone := make(chan error, 1)
	go func() {
		wDone <- RunWorkerClient(wCtx, WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           "bigdir-worker",
			DefaultCWD:   workerRoot,
			AllowedRoots: []string{workerRoot},
			Once:         true,
			OnConnected:  func() { connectedCh <- struct{}{} },
		})
	}()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("worker failed to connect")
	}

	ctx := context.Background()
	var wDrv Driver
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		wDrv, err = mgr.Acquire(ctx, "bigdir-worker")
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Acquire bigdir-worker: %v", err)
	}

	entries, err := wDrv.FileIO().ReadDir(ctx, hugeDir)
	if err != nil {
		t.Fatalf("ReadDir(>4MiB) failed: %v", err)
	}
	if len(entries) != numFiles {
		t.Fatalf("ReadDir count = %d, want %d", len(entries), numFiles)
	}

	// Confirm the combined JSON payload genuinely exceeds the 4 MiB WebSocket frame limit.
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= workerWSReadLimit {
		t.Fatalf("test sanity check failed: serialized ReadDir = %d bytes, expected > %d", len(raw), workerWSReadLimit)
	}

	// Verify the WebSocket tunnel was NOT killed and still handles subsequent requests!
	if _, err := wDrv.Ping(ctx); err != nil {
		t.Fatalf("Ping after >4MiB ReadDir failed: %v", err)
	}

	wCancel()
	<-wDone
}

func TestWorkerLiveAllowedRootsPushOnSaveConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker live AllowedRoots test")
	}

	dirA := t.TempDir()
	dirB := t.TempDir()
	if realA, err := filepath.EvalSymlinks(dirA); err == nil {
		dirA = realA
	}
	if realB, err := filepath.EvalSymlinks(dirB); err == nil {
		dirB = realB
	}
	fileA := filepath.Join(dirA, "a.txt")
	fileB := filepath.Join(dirB, "b.txt")
	if err := os.WriteFile(fileA, []byte("from-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("from-B"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink inside dirA pointing to dirB/b.txt: ONLY WorkerClient's LocalDriver
	// symlink-aware hubAllowedRoots check can catch this!
	escapeFromA := filepath.Join(dirA, "escape_to_b")
	if err := os.Symlink(fileB, escapeFromA); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(ManagerOptions{AgentDir: t.TempDir(), IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, _, err := mgr.CreateWorker(Config{ID: "live-roots-worker"})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	connectedCh := make(chan struct{}, 4)
	var connectCount atomic.Int32
	wDone := make(chan error, 1)
	go func() {
		wDone <- RunWorkerClient(wCtx, WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           "live-roots-worker",
			AllowedRoots: nil, // No CLI roots; Hub drives roots live.
			Once:         true,
			OnConnected: func() {
				connectCount.Add(1)
				connectedCh <- struct{}{}
			},
		})
	}()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("worker failed to connect")
	}

	ctx := context.Background()
	var wDrv Driver
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		wDrv, err = mgr.Acquire(ctx, "live-roots-worker")
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Acquire live-roots-worker: %v", err)
	}

	readFile := func(p string) (string, error) {
		rc, _, err := wDrv.FileIO().OpenRead(ctx, p)
		if err != nil {
			return "", err
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		return string(b), err
	}

	// Initially unrestricted: both dirA, dirB, and symlink work.
	if s, err := readFile(fileA); err != nil || s != "from-A" {
		t.Fatalf("initial read fileA = (%q, %v)", s, err)
	}
	if s, err := readFile(fileB); err != nil || s != "from-B" {
		t.Fatalf("initial read fileB = (%q, %v)", s, err)
	}
	if s, err := readFile(escapeFromA); err != nil || s != "from-B" {
		t.Fatalf("initial read escapeFromA = (%q, %v)", s, err)
	}

	// 1. Tighten AllowedRoots to [dirA] via SaveConfig WITHOUT reconnecting!
	if _, err := mgr.SaveConfig(Config{
		ID:     "live-roots-worker",
		Name:   "Live Roots Worker",
		Driver: DriverWorker,
		Worker: &WorkerConfig{AllowedRoots: []string{dirA}},
	}); err != nil {
		t.Fatalf("SaveConfig([dirA]): %v", err)
	}
	if s, err := readFile(fileA); err != nil || s != "from-A" {
		t.Fatalf("after [dirA], read fileA = (%q, %v)", s, err)
	}
	if _, err := readFile(fileB); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("after [dirA], read fileB = %v, want ErrAccessDenied", err)
	}
	// Symlink inside dirA pointing to dirB/b.txt MUST be rejected live by WorkerClient!
	if _, err := readFile(escapeFromA); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("after [dirA], read escapeFromA symlink = %v, want ErrAccessDenied (WorkerClient live hubAllowedRoots not updated!)", err)
	}

	// 2. Switch AllowedRoots to [dirB] live WITHOUT reconnecting!
	if _, err := mgr.SaveConfig(Config{
		ID:     "live-roots-worker",
		Name:   "Live Roots Worker",
		Driver: DriverWorker,
		Worker: &WorkerConfig{AllowedRoots: []string{dirB}},
	}); err != nil {
		t.Fatalf("SaveConfig([dirB]): %v", err)
	}
	if s, err := readFile(fileB); err != nil || s != "from-B" {
		t.Fatalf("after [dirB], read fileB = (%q, %v)", s, err)
	}
	if _, err := readFile(fileA); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("after [dirB], read fileA = %v, want ErrAccessDenied", err)
	}

	// 3. Clear AllowedRoots live WITHOUT reconnecting!
	if _, err := mgr.SaveConfig(Config{
		ID:     "live-roots-worker",
		Name:   "Live Roots Worker",
		Driver: DriverWorker,
		Worker: &WorkerConfig{AllowedRoots: nil},
	}); err != nil {
		t.Fatalf("SaveConfig(nil): %v", err)
	}
	if s, err := readFile(escapeFromA); err != nil || s != "from-B" {
		t.Fatalf("after clearing AllowedRoots, read escapeFromA = (%q, %v)", s, err)
	}

	// Verify the worker stayed on the SAME single connection throughout (zero reconnects)!
	if got := connectCount.Load(); got != 1 {
		t.Fatalf("expected single worker connection without reconnect, got %d", got)
	}

	wCancel()
	<-wDone
}

func TestWorkerDriverUnsetEnvEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker UnsetEnv test")
	}

	// Simulate variables present in the worker process's own inherited environment.
	t.Setenv("PI_WORKER_TEST_SECRET", "from-worker-host")
	t.Setenv("PI_WORKER_TEST_OVERRIDE", "from-worker-host-old")

	mgr, err := NewManager(ManagerOptions{AgentDir: t.TempDir(), IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, _, err := mgr.CreateWorker(Config{ID: "unset-worker"})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	connectedCh := make(chan struct{}, 1)
	wDone := make(chan error, 1)
	go func() {
		wDone <- RunWorkerClient(wCtx, WorkerClientOptions{
			HubURL:      wsURL,
			Token:       token,
			ID:          "unset-worker",
			Once:        true,
			OnConnected: func() { connectedCh <- struct{}{} },
		})
	}()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("worker failed to connect")
	}

	ctx := context.Background()
	var wDrv Driver
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		wDrv, err = mgr.Acquire(ctx, "unset-worker")
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Acquire unset-worker: %v", err)
	}

	// 1. Baseline Exec without UnsetEnv sees worker process env.
	var baseOut bytes.Buffer
	st, err := wDrv.Exec(ctx, ExecRequest{
		Command: `printf '%s|%s\n' "${PI_WORKER_TEST_SECRET:-unset}" "${PI_WORKER_TEST_OVERRIDE:-unset}"`,
	}, func(b []byte) error {
		baseOut.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("baseline Exec = (%+v, %v)", st, err)
	}
	if got := strings.TrimSpace(baseOut.String()); got != "from-worker-host|from-worker-host-old" {
		t.Fatalf("baseline Exec env = %q", got)
	}

	// 2. Exec with UnsetEnv strips PI_WORKER_TEST_SECRET and overrides PI_WORKER_TEST_OVERRIDE.
	var unsetOut bytes.Buffer
	st, err = wDrv.Exec(ctx, ExecRequest{
		Command:    `printf '%s|%s\n' "${PI_WORKER_TEST_SECRET:-unset}" "${PI_WORKER_TEST_OVERRIDE:-unset}"`,
		UnsetEnv:   []string{"PI_WORKER_TEST_SECRET", "PI_WORKER_TEST_OVERRIDE"},
		EnvOverlay: []string{"PI_WORKER_TEST_OVERRIDE=from-overlay"},
	}, func(b []byte) error {
		unsetOut.Write(b)
		return nil
	})
	if err != nil || !st.HasCode || st.Code != 0 {
		t.Fatalf("UnsetEnv Exec = (%+v, %v)", st, err)
	}
	if got := strings.TrimSpace(unsetOut.String()); got != "unset|from-overlay" {
		t.Fatalf("UnsetEnv Exec env = %q, want %q", got, "unset|from-overlay")
	}

	// 3. OpenPTY with UnsetEnv strips PI_WORKER_TEST_SECRET and applies EnvOverlay.
	ptySess, err := wDrv.OpenPTY(ctx, PTYOptions{
		ShellPath:  "/bin/sh",
		Cols:       80,
		Rows:       24,
		UnsetEnv:   []string{"PI_WORKER_TEST_SECRET", "PI_WORKER_TEST_OVERRIDE"},
		EnvOverlay: []string{"PI_WORKER_TEST_OVERRIDE=from-pty-overlay"},
	})
	if err != nil {
		t.Fatalf("Worker OpenPTY: %v", err)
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
	_, _ = ptySess.Write([]byte(`printf 'WPTY:%s|%s\n' "${PI_WORKER_TEST_SECRET:-unset}" "${PI_WORKER_TEST_OVERRIDE:-unset}"` + "\nexit 0\n"))
	_, _ = ptySess.Wait()
	_ = ptySess.Close()
	<-readDone
	ptyMu.Lock()
	ptyOut := ptyBuf.String()
	ptyMu.Unlock()
	if !strings.Contains(ptyOut, "WPTY:unset|from-pty-overlay") {
		t.Fatalf("Worker OpenPTY UnsetEnv output = %q", ptyOut)
	}

	wCancel()
	<-wDone
}

func makeTestWSPair(t *testing.T) (serverWS, clientWS *websocket.Conn, cleanup func()) {
	t.Helper()
	serverCh := make(chan *websocket.Conn, 1)
	holdCh := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		serverCh <- ws
		<-holdCh
	}))
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cws, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		close(holdCh)
		srv.Close()
		t.Fatalf("websocket.Dial: %v", err)
	}
	sws := <-serverCh
	return sws, cws, func() {
		_ = cws.CloseNow()
		_ = sws.CloseNow()
		close(holdCh)
		srv.Close()
	}
}

func TestWorkerDriverPingClampsDefaultCWDToHubAllowedRoots(t *testing.T) {
	sws, cws, cleanup := makeTestWSPair(t)
	defer cleanup()

	wd, err := NewWorkerDriver(Config{
		ID:     "clamp-worker",
		Driver: DriverWorker,
		Worker: &WorkerConfig{AllowedRoots: []string{"/allowed/root"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer wd.Close()

	attachCtx, attachCancel := context.WithCancel(context.Background())
	defer attachCancel()
	attachDone := make(chan struct{})
	go func() {
		defer close(attachDone)
		wd.attach(attachCtx, sws, workerHello{
			ID:         "clamp-worker",
			OS:         "linux",
			Arch:       "amd64",
			PathStyle:  PathStylePOSIX,
			DefaultCWD: "/etc/outside-hello",
		}, []string{"/allowed/root"})
	}()

	// Serve two Pings from the client side: #1 reports an out-of-root DefaultCWD,
	// #2 reports a valid in-root DefaultCWD.
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		responses := []workerPong{
			{OS: "linux", Arch: "amd64", PathStyle: PathStylePOSIX, DefaultCWD: "/etc/outside-pong"},
			{OS: "linux", Arch: "amd64", PathStyle: PathStylePOSIX, DefaultCWD: "/allowed/root/sub"},
		}
		for _, pong := range responses {
			_, raw, err := cws.Read(attachCtx)
			if err != nil {
				return
			}
			frame, err := decodeWorkerFrame(raw)
			if err != nil || frame.typ != framePing {
				return
			}
			payload, _ := json.Marshal(pong)
			_ = cws.Write(attachCtx, websocket.MessageBinary, encodeWorkerFrame(frame.streamID, framePong, payload))
		}
	}()

	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if wd.isOnline() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !wd.isOnline() {
		t.Fatal("worker did not attach")
	}
	if got := wd.SnapshotInfo().DefaultCWD; got != "/allowed/root" {
		t.Fatalf("after attach, DefaultCWD = %q, want /allowed/root", got)
	}

	// Ping #1 reports out-of-root path -> MUST stay clamped to /allowed/root!
	info1, err := wd.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping #1: %v", err)
	}
	if info1.DefaultCWD != "/allowed/root" || wd.SnapshotInfo().DefaultCWD != "/allowed/root" {
		t.Fatalf("Ping #1 overwrote clamped DefaultCWD: info=%q snapshot=%q", info1.DefaultCWD, wd.SnapshotInfo().DefaultCWD)
	}

	// Ping #2 reports in-root path -> MUST update cleanly to /allowed/root/sub!
	info2, err := wd.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping #2: %v", err)
	}
	if info2.DefaultCWD != "/allowed/root/sub" {
		t.Fatalf("Ping #2 DefaultCWD = %q, want /allowed/root/sub", info2.DefaultCWD)
	}

	attachCancel()
	_ = cws.CloseNow()
	<-clientDone
	<-attachDone
}

func TestWorkerDriverPushCurrentConfigClosesOnWriteError(t *testing.T) {
	sws, cws, cleanup := makeTestWSPair(t)
	defer cleanup()

	wd, err := NewWorkerDriver(Config{
		ID:     "push-fail-worker",
		Driver: DriverWorker,
		Worker: &WorkerConfig{AllowedRoots: []string{"/tight-root"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer wd.Close()

	wc := newWorkerHubConn(sws)
	wd.mu.Lock()
	wd.conn = wc
	wd.info.Status = StatusOnline
	wd.mu.Unlock()

	// Force underlying WebSocket write failure while wc.done is still open.
	_ = cws.CloseNow()
	_ = sws.CloseNow()
	select {
	case <-wc.done:
		t.Fatal("wc.done should still be open before pushCurrentConfig")
	default:
	}

	wd.pushCurrentConfig()

	select {
	case <-wc.done:
	case <-time.After(2 * time.Second):
		t.Fatal("pushCurrentConfig did not close connection on write error")
	}
}

func TestWorkerDriverAttachSendsConfigUpdateBeforePublishingConn(t *testing.T) {
	// 1. When sentRoots != current Hub AllowedRoots, attach MUST write
	// frameConfigUpdate strictly BEFORE publishing d.conn = wc (so any Ping/frameReq
	// issued once wd.isOnline() arrives strictly AFTER frameConfigUpdate).
	t.Run("ordering_before_publish", func(t *testing.T) {
		sws, cws, cleanup := makeTestWSPair(t)
		defer cleanup()

		wd, err := NewWorkerDriver(Config{
			ID:     "order-worker",
			Driver: DriverWorker,
			Worker: &WorkerConfig{AllowedRoots: []string{"/new-root"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer wd.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		onlineCh := make(chan struct{}, 1)
		wd.onStatusChange = func(info Info) {
			if info.Status == StatusOnline {
				select {
				case onlineCh <- struct{}{}:
				default:
				}
			}
		}

		attachDone := make(chan struct{})
		go func() {
			defer close(attachDone)
			wd.attach(ctx, sws, workerHello{ID: "order-worker", PathStyle: PathStylePOSIX}, []string{"/stale-root"})
		}()

		// Immediately trigger a Ping as soon as wd transitions to StatusOnline.
		pingDone := make(chan error, 1)
		go func() {
			select {
			case <-onlineCh:
				_, err := wd.Ping(ctx)
				pingDone <- err
			case <-ctx.Done():
				pingDone <- ctx.Err()
			}
		}()

		// First frame received on client WebSocket MUST be frameConfigUpdate with ["/new-root"]!
		_, raw1, err := cws.Read(ctx)
		if err != nil {
			t.Fatalf("read frame 1: %v", err)
		}
		f1, err := decodeWorkerFrame(raw1)
		if err != nil {
			t.Fatalf("decode frame 1: %v", err)
		}
		if f1.typ != frameConfigUpdate {
			t.Fatalf("first frame type = %d, want frameConfigUpdate (%d)", f1.typ, frameConfigUpdate)
		}
		var upd workerConfigUpdate
		if err := json.Unmarshal(f1.payload, &upd); err != nil {
			t.Fatalf("unmarshal config update: %v", err)
		}
		if !stringSlicesEqual(upd.AllowedRoots, []string{"/new-root"}) {
			t.Fatalf("config update roots = %v, want [/new-root]", upd.AllowedRoots)
		}

		// Second frame is the Ping sent after publish; reply with Pong.
		_, raw2, err := cws.Read(ctx)
		if err != nil {
			t.Fatalf("read frame 2: %v", err)
		}
		f2, err := decodeWorkerFrame(raw2)
		if err != nil || f2.typ != framePing {
			t.Fatalf("second frame = (%+v, %v), want framePing", f2, err)
		}
		_ = cws.Write(ctx, websocket.MessageBinary, encodeWorkerFrame(f2.streamID, framePong, []byte("{}")))

		if err := <-pingDone; err != nil {
			t.Fatalf("Ping after attach: %v", err)
		}
		cancel()
		_ = cws.CloseNow()
		<-attachDone
	})

	// 2. If writing frameConfigUpdate fails during attach, attach MUST fail closed
	// without publishing d.conn or marking StatusOnline.
	t.Run("fail_closed_on_config_update_write_error", func(t *testing.T) {
		sws, cws, cleanup := makeTestWSPair(t)
		defer cleanup()

		wd, err := NewWorkerDriver(Config{
			ID:     "fail-attach-worker",
			Driver: DriverWorker,
			Worker: &WorkerConfig{AllowedRoots: []string{"/new-root"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer wd.Close()

		var sawOnline atomic.Bool
		wd.onStatusChange = func(info Info) {
			if info.Status == StatusOnline {
				sawOnline.Store(true)
			}
		}

		// Break the WebSocket before attach writes frameConfigUpdate.
		_ = cws.CloseNow()
		_ = sws.CloseNow()

		wd.attach(context.Background(), sws, workerHello{ID: "fail-attach-worker"}, []string{"/stale-root"})

		if sawOnline.Load() || wd.isOnline() || wd.SnapshotInfo().Status == StatusOnline {
			t.Fatalf("attach should have failed closed without going online: status=%s", wd.SnapshotInfo().Status)
		}
		wd.mu.Lock()
		conn := wd.conn
		wd.mu.Unlock()
		if conn != nil {
			t.Fatalf("attach should not have published d.conn on write failure")
		}
	})
}

func TestWorkerRegistrationAvoidsStaleAndConcurrentIdentityCollisions(t *testing.T) {
	dir := t.TempDir()
	manager := func() *Manager {
		m, err := NewManager(ManagerOptions{AgentDir: dir, IdleTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		return m
	}
	a, b := manager(), manager()
	old, first, err := a.RegisterWorker("lab")
	if err != nil || first.ID != "lab" {
		t.Fatalf("worker %s: %v", first.ID, err)
	}
	secondToken, second, err := b.RegisterWorker("lab")
	if err != nil || second.ID != "lab-2" {
		t.Fatalf("worker %s: %v", second.ID, err)
	}
	// Both credential changes must preserve another process's newer settings,
	// including in the live driver and the event returned by the manager.
	rotator, editor := manager(), manager()
	for _, info := range []Info{first, second} {
		cfg := info.Config
		cfg.Description = "edited elsewhere"
		cfg.DefaultCWD = "/new"
		cfg.Worker.AllowedRoots = []string{"/new"}
		if _, err := editor.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	newToken, rotated, err := rotator.RotateWorkerToken(first.ID)
	if err != nil || rotated.Description != "edited elsewhere" || rotated.DefaultCWD != "/new" {
		t.Fatalf("rotation lost settings: %+v, %v", rotated, err)
	}
	if err := b.RevokeWorker(secondToken); err != nil {
		t.Fatal(err)
	}
	disk := manager()
	for _, tc := range []struct {
		mgr    *Manager
		id     string
		paired bool
	}{
		{rotator, first.ID, true}, {disk, first.ID, true},
		{b, second.ID, false}, {disk, second.ID, false},
	} {
		info, ok := tc.mgr.GetInfo(tc.id)
		if !ok || info.Description != "edited elsewhere" || info.DefaultCWD != "/new" || info.Config.HasToken() != tc.paired ||
			len(info.Config.Worker.AllowedRoots) != 1 || info.Config.Worker.AllowedRoots[0] != "/new" {
			t.Fatalf("credential change lost worker settings: %+v", info)
		}
	}
	if err := a.RevokeWorker(old); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("stale revocation: %v", err)
	}
	seen := make(chan string, 8)
	for i := range 8 {
		go func() {
			m := []*Manager{a, b}[i%2]
			_, info, err := m.RegisterWorker(strings.Repeat("a", 64))
			if err != nil {
				t.Error(err)
			}
			seen <- info.ID
		}()
	}
	unique := map[string]bool{}
	for range 8 {
		id := <-seen
		if unique[id] || ValidateID(id) != nil {
			t.Errorf("invalid or repeated id %q", id)
		}
		unique[id] = true
	}
	check := manager()
	if id, _ := check.matchWorkerToken(newToken); id != first.ID {
		t.Fatal("new pairing was overwritten")
	}
}

func TestManualPairingDoesNotReplaceExistingDevice(t *testing.T) {
	dir := t.TempDir()
	const id = "office"
	one, err := NewManager(ManagerOptions{AgentDir: dir, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	two, err := NewManager(ManagerOptions{AgentDir: dir, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer two.Close()
	type result struct {
		token string
		err   error
	}
	pair := make(chan result, 2)
	for _, mgr := range []*Manager{one, two} {
		go func() {
			token, _, err := mgr.CreateWorker(Config{ID: id, Name: "Office"})
			pair <- result{token, err}
		}()
	}
	win, lose := <-pair, <-pair
	if win.err != nil {
		win, lose = lose, win
	}
	if win.err != nil || !errors.Is(lose.err, ErrWorkerIDTaken) {
		t.Fatalf("concurrent creates: %v %v", win.err, lose.err)
	}
	loaded, err := LoadConfigs(dir)
	if err != nil || len(loaded) != 1 || !VerifyToken(win.token, loaded[0].Worker.TokenHash) {
		t.Fatal("losing create overwrote the credential")
	}
}
