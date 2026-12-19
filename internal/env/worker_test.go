package env

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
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
	token, err := mgr.CreatePairingToken("gpu-worker")
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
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
	if err := fio.WriteAtomic(ctx, wFile, bytes.NewReader(bigPayload), 0o640); err != nil {
		t.Fatalf("Worker WriteAtomic: %v", err)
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

	token, err := mgr.CreatePairingToken("reconn-worker")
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
	if wc, err := wd.currentConn(); err == nil {
		wc.close()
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

	token, err := mgr.CreatePairingToken("mux-worker")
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

	token, err := mgr.CreatePairingToken("hub-rooted-worker")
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
