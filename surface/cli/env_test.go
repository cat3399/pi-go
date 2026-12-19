package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
	"github.com/cat3399/pi-go/internal/session"
)

func clearSessionControlEnv(t *testing.T) {
	t.Helper()
	t.Setenv("PI_SESSION_ENDPOINT", "")
	t.Setenv("PI_SESSION_TOKEN", "")
	t.Setenv("PI_SESSION_ID", "")
	t.Setenv("PI_SESSION_AGENT_DIR", "")
}

func TestEnvAddListInfoRemoveAndTestLocal(t *testing.T) {
	clearSessionControlEnv(t)
	agentDir := t.TempDir()
	t.Setenv(product.AgentDirectoryEnvironment, agentDir)

	invoke := func(args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		code := RunEnv(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		return stdout.String(), stderr.String(), code
	}

	// 1. Add SSH environment.
	stdout, stderr, code := invoke(
		"add",
		"--id", "prod-ssh",
		"--driver", "ssh",
		"--name", "Prod SSH",
		"--note", "Production bastion",
		"--cwd", "/srv/app",
		"--shell", "/bin/bash",
		"--host", "10.0.0.5",
		"--port", "2222",
		"--user", "deploy",
		"--identity", "/tmp/id_ed25519",
		"--password", "synthetic-test-secret",
		"--insecure-host-key",
		"--json",
	)
	if code != 0 {
		t.Fatalf("env add ssh failed: code=%d stderr=%s", code, stderr)
	}
	if strings.Contains(stdout, "synthetic-test-secret") {
		t.Fatalf("env add leaked SSH password in stdout: %s", stdout)
	}
	var addedSSH env.Info
	if err := json.Unmarshal([]byte(stdout), &addedSSH); err != nil {
		t.Fatalf("decode ssh info JSON: %v\nstdout=%s", err, stdout)
	}
	if addedSSH.ID != "prod-ssh" || addedSSH.Driver != env.DriverSSH || addedSSH.Name != "Prod SSH" ||
		addedSSH.Description != "Production bastion" || addedSSH.DefaultCWD != "/srv/app" ||
		addedSSH.Config.ShellPath != "/bin/bash" || addedSSH.Config.SSH == nil ||
		addedSSH.Config.SSH.Host != "10.0.0.5" || addedSSH.Config.SSH.Port != 2222 ||
		addedSSH.Config.SSH.User != "deploy" || addedSSH.Config.SSH.IdentityFile != "/tmp/id_ed25519" ||
		!addedSSH.Config.SSH.InsecureIgnoreHostKey || !addedSSH.Config.SSH.HasPassword ||
		addedSSH.Config.SSH.Password != "" {
		t.Fatalf("unexpected SSH info: %+v", addedSSH)
	}

	// 2. Add Docker environment.
	stdout, stderr, code = invoke(
		"add",
		"--id", "dev-docker",
		"--driver", "docker",
		"--name", "Dev Container",
		"--note", "Local dev box",
		"--cwd", "/workspace",
		"--container", "app-dev",
		"--docker-host", "unix:///var/run/docker.sock",
		"--docker-user", "node",
	)
	if code != 0 {
		t.Fatalf("env add docker failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "Saved environment dev-docker") {
		t.Fatalf("unexpected add output: %q", stdout)
	}

	// 3. List environments (text and JSON).
	stdout, stderr, code = invoke("list")
	if code != 0 {
		t.Fatalf("env list failed: code=%d stderr=%s", code, stderr)
	}
	for _, want := range []string{"local", "prod-ssh", "dev-docker", "driver=ssh", "driver=docker", "Production bastion"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("env list missing %q:\n%s", want, stdout)
		}
	}

	stdout, stderr, code = invoke("list", "--json")
	if code != 0 {
		t.Fatalf("env list --json failed: code=%d stderr=%s", code, stderr)
	}
	var listed []env.Info
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("decode env list JSON: %v", err)
	}
	if len(listed) != 3 || listed[0].ID != "local" {
		t.Fatalf("unexpected env list: %+v", listed)
	}

	// 4. Info for prod-ssh and dev-docker.
	stdout, stderr, code = invoke("info", "prod-ssh")
	if code != 0 {
		t.Fatalf("env info failed: code=%d stderr=%s", code, stderr)
	}
	for _, want := range []string{"id=prod-ssh", "driver=ssh", "defaultCwd=/srv/app", "description=Production bastion"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("env info missing %q:\n%s", want, stdout)
		}
	}

	stdout, stderr, code = invoke("info", "dev-docker", "--json")
	if code != 0 {
		t.Fatalf("env info --json failed: code=%d stderr=%s", code, stderr)
	}
	var dockerInfo env.Info
	if err := json.Unmarshal([]byte(stdout), &dockerInfo); err != nil {
		t.Fatalf("decode docker info JSON: %v", err)
	}
	if dockerInfo.Config.Docker == nil || dockerInfo.Config.Docker.Container != "app-dev" ||
		dockerInfo.Config.Docker.Host != "unix:///var/run/docker.sock" || dockerInfo.Config.Docker.User != "node" {
		t.Fatalf("unexpected docker config: %+v", dockerInfo.Config.Docker)
	}

	// 5. Test local environment.
	stdout, stderr, code = invoke("test", "local")
	if code != 0 {
		t.Fatalf("env test local failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "OK local") || !strings.Contains(stdout, "status=online") {
		t.Fatalf("unexpected env test output: %q", stdout)
	}

	// 6. Reject removing built-in local environment.
	_, stderr, code = invoke("remove", "local")
	if code == 0 {
		t.Fatal("removing built-in local environment succeeded unexpectedly")
	}
	if !strings.Contains(stderr, "local") {
		t.Fatalf("unexpected remove local stderr: %q", stderr)
	}

	// 7. Remove prod-ssh and verify it is gone.
	stdout, stderr, code = invoke("remove", "prod-ssh")
	if code != 0 {
		t.Fatalf("env remove prod-ssh failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "Removed environment prod-ssh") {
		t.Fatalf("unexpected remove output: %q", stdout)
	}
	_, _, code = invoke("info", "prod-ssh")
	if code == 0 {
		t.Fatal("expected env info prod-ssh to fail after removal")
	}

	// 8. Validation failures for env add.
	for _, badArgs := range [][]string{
		{"add", "--driver", "ssh", "--host", "10.0.0.1"},
		{"add", "--id", "x", "--driver", "invalid"},
		{"add", "--id", "x", "--driver", "ssh"},
		{"add", "--id", "x", "--driver", "docker"},
	} {
		_, _, badCode := invoke(badArgs...)
		if badCode != 2 {
			t.Fatalf("invoke(%v) exit code = %d, want 2", badArgs, badCode)
		}
	}
}

func TestEnvExecReadWriteCpStandalone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell standalone env test")
	}
	clearSessionControlEnv(t)
	agentDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv(product.AgentDirectoryEnvironment, agentDir)

	invoke := func(stdin io.Reader, args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		code := RunEnv(context.Background(), args, stdin, &stdout, &stderr)
		return stdout.String(), stderr.String(), code
	}

	srcFile := filepath.Join(workDir, "hello.txt")
	dstFile := filepath.Join(workDir, "copied.txt")

	// Write from stdin.
	stdout, stderr, code := invoke(strings.NewReader("alpha\nbeta\n"), "write", "local", srcFile)
	if code != 0 {
		t.Fatalf("env write stdin failed: code=%d stderr=%s", code, stderr)
	}
	if stdout == "" {
		t.Fatal("expected confirmation output from env write")
	}

	// Read back.
	stdout, stderr, code = invoke(strings.NewReader(""), "read", "local", srcFile)
	if code != 0 {
		t.Fatalf("env read failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "alpha") || !strings.Contains(stdout, "beta") {
		t.Fatalf("unexpected env read output: %q", stdout)
	}

	// Write with --content MUST NOT block waiting on stdin EOF.
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	inlineFile := filepath.Join(workDir, "inline.txt")
	stdout, stderr, code = invoke(pr, "write", "local", inlineFile, "--content", "inline-ok")
	if code != 0 {
		t.Fatalf("env write --content failed: code=%d stderr=%s", code, stderr)
	}
	data, err := os.ReadFile(inlineFile)
	if err != nil || string(data) != "inline-ok" {
		t.Fatalf("inline file = %q, err=%v", string(data), err)
	}

	// Edit, ls, grep, find, cp.
	_, stderr, code = invoke(strings.NewReader(""), "edit", "local", srcFile, "--old", "beta", "--new", "gamma")
	if code != 0 {
		t.Fatalf("env edit failed: code=%d stderr=%s", code, stderr)
	}
	stdout, stderr, code = invoke(strings.NewReader(""), "grep", "local", "gamma", workDir)
	if code != 0 || !strings.Contains(stdout, "gamma") {
		t.Fatalf("env grep failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	stdout, stderr, code = invoke(strings.NewReader(""), "cp", "local:"+srcFile, "local:"+dstFile)
	if code != 0 || !strings.Contains(stdout, "Copied") {
		t.Fatalf("env cp failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	copiedBytes, err := os.ReadFile(dstFile)
	if err != nil || string(copiedBytes) != "alpha\ngamma\n" {
		t.Fatalf("copied file = %q, err=%v", string(copiedBytes), err)
	}

	// Exec streams output once without duplication.
	stdout, stderr, code = invoke(strings.NewReader(""), "exec", "local", "--cwd", workDir, "--", "sh", "-c", "printf 'STREAM-ONCE\\n'")
	if code != 0 {
		t.Fatalf("env exec failed: code=%d stderr=%s", code, stderr)
	}
	if strings.Count(stdout, "STREAM-ONCE") != 1 {
		t.Fatalf("expected STREAM-ONCE exactly once, got %q", stdout)
	}

	// Non-zero exit code propagates failure while preserving streamed output once.
	stdout, stderr, code = invoke(strings.NewReader(""), "exec", "local", "--", "sh", "-c", "printf 'PARTIAL\\n'; exit 7")
	if code != 1 {
		t.Fatalf("expected exit code 1 for failing command, got %d", code)
	}
	if strings.Count(stdout, "PARTIAL") != 1 {
		t.Fatalf("expected PARTIAL once, got %q", stdout)
	}
	if !strings.Contains(stderr, "code 7") {
		t.Fatalf("expected exit code 7 in stderr, got %q", stderr)
	}
}

type stubControlTarget struct {
	sessionID string
	exec      func(ctx context.Context, args []string, stdin string, report func(string)) (string, error)
}

func (s stubControlTarget) SessionID() string { return s.sessionID }
func (s stubControlTarget) Info() application.SessionInfo {
	return application.SessionInfo{ID: s.sessionID, Backend: "claude-code", CWD: "/core"}
}
func (s stubControlTarget) LiveState() (application.State, error) {
	return application.State{SessionID: s.sessionID, CWD: "/core"}, nil
}
func (s stubControlTarget) ReadHistoryView(session.HistoryViewQuery) (session.HistoryView, error) {
	return session.HistoryView{SessionID: s.sessionID}, nil
}
func (s stubControlTarget) Dispatch(context.Context, application.Command) (application.CommandResult, error) {
	return nil, errors.New("unsupported")
}
func (s stubControlTarget) ExecuteControl(ctx context.Context, args []string, stdin string, report func(string)) (string, error) {
	return s.exec(ctx, args, stdin, report)
}

func TestEnvLoopbackForwardingSharesCoreManagerAndWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker loopback test")
	}

	coreAgentDir := t.TempDir()
	localDir := t.TempDir()
	workerDir := t.TempDir()

	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    coreAgentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	workerToken, err := mgr.CreatePairingToken("worker-a")
	if err != nil {
		t.Fatal(err)
	}

	wsSrv := httptest.NewServer(http.HandlerFunc(mgr.AcceptWorkerWebSocket))
	defer wsSrv.Close()

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connectedCh := make(chan struct{}, 1)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       "ws" + strings.TrimPrefix(wsSrv.URL, "http"),
			Token:        workerToken,
			ID:           "worker-a",
			Name:         "Live Worker A",
			DefaultCWD:   workerDir,
			AllowedRoots: []string{workerDir},
			Once:         true,
			OnConnected: func() {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			},
		})
	}()
	defer func() {
		cancelWorker()
		<-workerDone
	}()

	select {
	case <-connectedCh:
	case err := <-workerDone:
		t.Fatalf("worker exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker-a connect")
	}

	// Wait for Manager to observe StatusOnline.
	deadline := time.Now().Add(3 * time.Second)
	for {
		info, ok := mgr.GetInfo("worker-a")
		if ok && info.Status == env.StatusOnline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker-a never became online: %+v", info)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Mount AttachExternalSession loopback server backed by Core's live mgr.
	target := stubControlTarget{
		sessionID: "acp-live-env-session",
		exec: func(ctx context.Context, args []string, stdin string, report func(string)) (string, error) {
			return control.Execute(ctx, control.Deps{Envs: mgr, TestEnvironment: mgr.Test}, args, stdin, report)
		},
	}
	controlEnv, closer, err := AttachExternalSession(target)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	// Point standalone PI_GO_AGENT_DIR to a DIFFERENT empty dir to PROVE that
	// commands actually forward to Core's pooled manager rather than local disk!
	t.Setenv(product.AgentDirectoryEnvironment, t.TempDir())
	t.Setenv("PI_SESSION_ID", target.sessionID)
	t.Setenv("PI_SESSION_ENDPOINT", controlEnv["PI_SESSION_ENDPOINT"])
	t.Setenv("PI_SESSION_TOKEN", controlEnv["PI_SESSION_TOKEN"])
	t.Setenv("PI_SESSION_AGENT_DIR", coreAgentDir)

	invoke := func(stdin io.Reader, args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		code := RunEnv(context.Background(), args, stdin, &stdout, &stderr)
		return stdout.String(), stderr.String(), code
	}

	// 1. env list sees LIVE online worker-a from Core's pooled manager!
	stdout, stderr, code := invoke(strings.NewReader(""), "list")
	if code != 0 {
		t.Fatalf("forwarded env list failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "worker-a") || !strings.Contains(stdout, "status=online") {
		t.Fatalf("forwarded env list did not see online worker-a:\n%s", stdout)
	}

	// 1b. env test routes through loopback to probe live reverse-connected worker-a!
	stdout, stderr, code = invoke(strings.NewReader(""), "test", "worker-a")
	if code != 0 {
		t.Fatalf("forwarded env test failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "OK worker-a") || !strings.Contains(stdout, "driver=worker") || !strings.Contains(stdout, "status=online") {
		t.Fatalf("unexpected forwarded env test output:\n%s", stdout)
	}
	stdout, stderr, code = invoke(strings.NewReader(""), "test", "worker-a", "--json")
	if code != 0 {
		t.Fatalf("forwarded env test --json failed: code=%d stderr=%s", code, stderr)
	}
	var testedWorker env.Info
	if err := json.Unmarshal([]byte(stdout), &testedWorker); err != nil {
		t.Fatalf("decode forwarded env test JSON: %v\nstdout=%s", err, stdout)
	}
	if testedWorker.ID != "worker-a" || testedWorker.Driver != env.DriverWorker || testedWorker.Status != env.StatusOnline {
		t.Fatalf("unexpected forwarded env test JSON info: %+v", testedWorker)
	}

	// 2. env write + read + exec + cp through worker-a over loopback!
	remoteFile := filepath.Join(workerDir, "remote.txt")
	localCopy := filepath.Join(localDir, "from-worker.txt")

	_, stderr, code = invoke(strings.NewReader("payload-via-acp-loopback\n"), "write", "worker-a", remoteFile)
	if code != 0 {
		t.Fatalf("forwarded env write failed: code=%d stderr=%s", code, stderr)
	}

	stdout, stderr, code = invoke(strings.NewReader(""), "read", "worker-a", remoteFile)
	if code != 0 || !strings.Contains(stdout, "payload-via-acp-loopback") {
		t.Fatalf("forwarded env read failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	stdout, stderr, code = invoke(strings.NewReader(""), "exec", "worker-a", "--", "sh", "-c", "printf 'ACP-WORKER-EXEC\\n'")
	if code != 0 || strings.Count(stdout, "ACP-WORKER-EXEC") != 1 {
		t.Fatalf("forwarded env exec failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	stdout, stderr, code = invoke(strings.NewReader(""), "cp", "worker-a:"+remoteFile, "local:"+localCopy)
	if code != 0 || !strings.Contains(stdout, "Copied") {
		t.Fatalf("forwarded env cp failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	gotLocal, err := os.ReadFile(localCopy)
	if err != nil || string(gotLocal) != "payload-via-acp-loopback\n" {
		t.Fatalf("copied local file = %q, err=%v", string(gotLocal), err)
	}

	// 3. Verify existing /session JSON endpoint remains 100% backward compatible.
	infoResp, err := callSessionControl(context.Background(), controlEnv["PI_SESSION_ENDPOINT"], controlEnv["PI_SESSION_TOKEN"], sessionControlRequest{
		SessionID: target.sessionID,
		Action:    "info",
	})
	if err != nil || infoResp.Info == nil || infoResp.Info.ID != target.sessionID {
		t.Fatalf("legacy /session info failed: resp=%+v err=%v", infoResp, err)
	}

	// 4. Verify /control rejects bad token, browser Origin header, and wrong session ID.
	controlURL := strings.TrimSuffix(controlEnv["PI_SESSION_ENDPOINT"], "/session") + "/control"
	reqBody, _ := json.Marshal(sessionControlExecRequest{SessionID: target.sessionID, Args: []string{"env", "list"}})

	badTokenReq, _ := http.NewRequest(http.MethodPost, controlURL, bytes.NewReader(reqBody))
	badTokenReq.Header.Set("Authorization", "Bearer wrong-token")
	resp, err := http.DefaultClient.Do(badTokenReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d, want 401", resp.StatusCode)
	}

	originReq, _ := http.NewRequest(http.MethodPost, controlURL, bytes.NewReader(reqBody))
	originReq.Header.Set("Authorization", "Bearer "+controlEnv["PI_SESSION_TOKEN"])
	originReq.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(originReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("origin header status = %d, want 401", resp.StatusCode)
	}

	wrongSessionBody, _ := json.Marshal(sessionControlExecRequest{SessionID: "other-session", Args: []string{"env", "list"}})
	wrongSessionReq, _ := http.NewRequest(http.MethodPost, controlURL, bytes.NewReader(wrongSessionBody))
	wrongSessionReq.Header.Set("Authorization", "Bearer "+controlEnv["PI_SESSION_TOKEN"])
	resp, err = http.DefaultClient.Do(wrongSessionReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("wrong session status = %d, want 409", resp.StatusCode)
	}
}

type notifyingWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	onWrite func(string)
}

func (w *notifyingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	cb := w.onWrite
	w.mu.Unlock()
	if cb != nil && len(p) > 0 {
		cb(string(p))
	}
	return n, err
}

func (w *notifyingWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestSessionControlLoopbackStreamingNoTimeoutAndLargePayload(t *testing.T) {
	localDir := t.TempDir()
	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    t.TempDir(),
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// 1. Verify startSessionControlListener sets ReadTimeout=0, WriteTimeout=0, ReadHeaderTimeout=10s.
	releaseSecondChunk := make(chan struct{})
	firstChunkSeen := make(chan struct{}, 1)
	target := stubControlTarget{
		sessionID: "acp-stream-session",
		exec: func(ctx context.Context, args []string, stdin string, report func(string)) (string, error) {
			if len(args) >= 2 && args[0] == "env" && args[1] == "exec" {
				report("chunk-1\n")
				select {
				case <-releaseSecondChunk:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				report("chunk-2\n")
				return "chunk-1\nchunk-2\n", nil
			}
			return control.Execute(ctx, control.Deps{Envs: mgr}, args, stdin, report)
		},
	}

	endpoint, token, server, err := startSessionControlListener(target)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	if server.ReadTimeout != 0 {
		t.Fatalf("ReadTimeout = %v, want 0 (unbounded for large/long control calls)", server.ReadTimeout)
	}
	if server.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v, want 0 (unbounded for streaming exec/cp)", server.WriteTimeout)
	}
	if server.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 10s", server.ReadHeaderTimeout)
	}

	t.Setenv("PI_SESSION_ID", target.sessionID)
	t.Setenv("PI_SESSION_ENDPOINT", endpoint)
	t.Setenv("PI_SESSION_TOKEN", token)

	// 2. Prove incremental streaming: chunk-1 MUST arrive on client stdout
	// BEFORE the server is even allowed to emit chunk-2!
	var once sync.Once
	streamOut := &notifyingWriter{
		onWrite: func(s string) {
			if strings.Contains(s, "chunk-1") {
				once.Do(func() {
					firstChunkSeen <- struct{}{}
				})
			}
		},
	}
	var streamErr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- RunEnv(context.Background(), []string{"exec", "local", "echo", "stream"}, strings.NewReader(""), streamOut, &streamErr)
	}()

	select {
	case <-firstChunkSeen:
		close(releaseSecondChunk)
	case <-time.After(5 * time.Second):
		close(releaseSecondChunk)
		t.Fatal("chunk-1 did not stream to client before server completed")
	}

	if code := <-doneCh; code != 0 {
		t.Fatalf("streaming env exec failed: code=%d stderr=%s", code, streamErr.String())
	}
	if got := streamOut.String(); got != "chunk-1\nchunk-2\n" {
		t.Fatalf("streamed output = %q, want %q", got, "chunk-1\nchunk-2\n")
	}

	// 3. Prove payloads > 16 MiB (18 MiB) succeed over /control loopback without hitting 16 MiB MaxBytesReader!
	const largeSize = 18 << 20 // 18 MiB > old 16 MiB cap
	largePayload := strings.Repeat("0123456789abcdef", largeSize/16)
	largeFile := filepath.Join(localDir, "large-18mb.txt")

	var stdout, stderr bytes.Buffer
	code := RunEnv(context.Background(), []string{"write", "local", largeFile}, strings.NewReader(largePayload), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("18 MiB env write over loopback failed: code=%d stderr=%s", code, stderr.String())
	}
	info, err := os.Stat(largeFile)
	if err != nil {
		t.Fatalf("stat large file: %v", err)
	}
	if info.Size() != int64(len(largePayload)) {
		t.Fatalf("large file size = %d, want %d", info.Size(), len(largePayload))
	}

	// 4. Also verify POST /session with action=="control" streams cleanly!
	actionBody, err := json.Marshal(sessionControlRequest{
		SessionID: target.sessionID,
		Action:    "control",
		Args:      []string{"env", "list"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(actionBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/session action=control status = %d, want 200", resp.StatusCode)
	}
	var ev sessionControlStreamEvent
	if err := json.NewDecoder(resp.Body).Decode(&ev); err != nil {
		t.Fatalf("decode /session action=control stream: %v", err)
	}
	if !ev.Done || ev.Error != "" || !strings.Contains(ev.Output, "local") {
		t.Fatalf("unexpected /session action=control event: %+v", ev)
	}
}

func TestNormalizeWorkerHubURL(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "http://127.0.0.1:30141", want: "ws://127.0.0.1:30141/api/v1/environments/worker-ws"},
		{in: "http://127.0.0.1:30141/", want: "ws://127.0.0.1:30141/api/v1/environments/worker-ws"},
		{in: "https://hub.example.com", want: "wss://hub.example.com/api/v1/environments/worker-ws"},
		{in: "https://hub.example.com/", want: "wss://hub.example.com/api/v1/environments/worker-ws"},
		{in: "http://hub.example.com/custom/ws", want: "ws://hub.example.com/custom/ws"},
		{in: "https://hub.example.com/prefix/worker-ws?x=1", want: "wss://hub.example.com/prefix/worker-ws?x=1"},
		{in: "ws://127.0.0.1:30141", want: "ws://127.0.0.1:30141/api/v1/environments/worker-ws"},
		{in: "wss://hub.example.com/ws/worker", want: "wss://hub.example.com/ws/worker"},
		{in: "", wantErr: true},
		{in: "ftp://hub.example.com", wantErr: true},
		{in: "http:///no-host", wantErr: true},
		{in: "://bad", wantErr: true},
	}
	for _, tc := range tests {
		got, err := normalizeWorkerHubURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("normalizeWorkerHubURL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeWorkerHubURL(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeWorkerHubURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWorkerCLIIntegrationWithHubManager(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker CLI integration test")
	}

	agentDir := t.TempDir()
	workerRoot := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("forbidden"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    t.TempDir(),
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, err := mgr.CreatePairingToken("cli-worker")
	if err != nil {
		t.Fatal(err)
	}

	statusCh := make(chan env.Status, 8)
	unsub := mgr.Subscribe(func(ev env.Event) {
		if ev.Type == env.EventStatusChanged && ev.EnvID == "cli-worker" {
			select {
			case statusCh <- ev.Info.Status:
			default:
			}
		}
	})
	defer unsub()

	// Mount Hub WebSocket at the default /api/v1/environments/worker-ws path so
	// passing bare http://127.0.0.1:<port> tests automatic URL normalization!
	mux := http.NewServeMux()
	mux.HandleFunc(defaultWorkerWSPath, mgr.AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Pass token via PI_WORKER_TOKEN env var to verify fallback!
	t.Setenv("PI_WORKER_TOKEN", token)

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	exitCh := make(chan int, 1)
	go func() {
		exitCh <- RunWorker(workerCtx, []string{
			"--hub", srv.URL,
			"--id", "cli-worker",
			"--name", "CLI Worker",
			"--note", "Reverse tunnel test",
			"--cwd", workerRoot,
			"--root", workerRoot,
		}, &stdout, &stderr)
	}()

	// Wait for worker to register online.
	select {
	case st := <-statusCh:
		if st != env.StatusOnline {
			t.Fatalf("initial status = %q, want online", st)
		}
	case code := <-exitCh:
		t.Fatalf("worker exited early with code %d: %s", code, stderr.String())
	case <-time.After(5 * time.Second):
		cancelWorker()
		t.Fatalf("timed out waiting for worker connect; stderr=%s", stderr.String())
	}

	// Verify metadata reported by worker handshake.
	info, ok := mgr.GetInfo("cli-worker")
	if !ok {
		t.Fatal("cli-worker missing from manager")
	}
	if info.Status != env.StatusOnline || info.Name != "CLI Worker" || info.Description != "Reverse tunnel test" || info.DefaultCWD != workerRoot {
		t.Fatalf("unexpected worker info: %+v", info)
	}

	// Acquire driver and verify Exec + FileIO + AllowedRoots enforcement.
	drv, err := mgr.Acquire(context.Background(), "cli-worker")
	if err != nil {
		t.Fatalf("Acquire(cli-worker): %v", err)
	}
	var execBuf bytes.Buffer
	status, err := drv.Exec(context.Background(), env.ExecRequest{
		Command:    "printf 'CLI-WORKER-OK'",
		WorkingDir: workerRoot,
	}, func(chunk []byte) error {
		_, _ = execBuf.Write(chunk)
		return nil
	})
	if err != nil || !status.HasCode || status.Code != 0 || execBuf.String() != "CLI-WORKER-OK" {
		t.Fatalf("worker exec = %q status=%+v err=%v", execBuf.String(), status, err)
	}

	if _, _, err := drv.FileIO().OpenRead(context.Background(), outsideFile); !errors.Is(err, env.ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied outside --root, got %v", err)
	}

	// Clean shutdown on context cancellation (simulating SIGINT/SIGTERM).
	cancelWorker()
	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("worker exit code on cancel = %d, want 0; stderr=%s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker clean shutdown")
	}

	// Token must never be logged to stderr/stdout.
	if strings.Contains(stderr.String(), token) || strings.Contains(stdout.String(), token) {
		t.Fatal("worker CLI logged pairing token in output")
	}
}

func TestEnvTestLoopbackUsesCoreTestEnvironmentAndStandaloneRespectsAgentDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker loopback test")
	}

	coreAgentDir := t.TempDir()
	localDir := t.TempDir()
	workerDir := t.TempDir()
	standaloneAgentDir := t.TempDir()

	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    coreAgentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	workerToken, err := mgr.CreatePairingToken("worker-probe")
	if err != nil {
		t.Fatal(err)
	}

	wsSrv := httptest.NewServer(http.HandlerFunc(mgr.AcceptWorkerWebSocket))
	defer wsSrv.Close()

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connectedCh := make(chan struct{}, 1)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       "ws" + strings.TrimPrefix(wsSrv.URL, "http"),
			Token:        workerToken,
			ID:           "worker-probe",
			Name:         "Live Probe Worker",
			DefaultCWD:   workerDir,
			AllowedRoots: []string{workerDir},
			Once:         true,
			OnConnected: func() {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			},
		})
	}()
	defer func() {
		cancelWorker()
		<-workerDone
	}()

	select {
	case <-connectedCh:
	case err := <-workerDone:
		t.Fatalf("worker exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker-probe connect")
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		info, ok := mgr.GetInfo("worker-probe")
		if ok && info.Status == env.StatusOnline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker-probe never became online: %+v", info)
		}
		time.Sleep(15 * time.Millisecond)
	}

	var (
		mu        sync.Mutex
		testedIDs []string
	)
	target := stubControlTarget{
		sessionID: "acp-env-test-session",
		exec: func(ctx context.Context, args []string, stdin string, report func(string)) (string, error) {
			return control.Execute(ctx, control.Deps{
				Envs: mgr,
				TestEnvironment: func(ctx context.Context, id string) (env.Info, error) {
					mu.Lock()
					testedIDs = append(testedIDs, id)
					mu.Unlock()
					return mgr.Test(ctx, id)
				},
			}, args, stdin, report)
		},
	}
	controlEnv, closer, err := AttachExternalSession(target)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	t.Setenv(product.AgentDirectoryEnvironment, standaloneAgentDir)
	t.Setenv("PI_SESSION_ID", target.sessionID)
	t.Setenv("PI_SESSION_ENDPOINT", controlEnv["PI_SESSION_ENDPOINT"])
	t.Setenv("PI_SESSION_TOKEN", controlEnv["PI_SESSION_TOKEN"])
	t.Setenv("PI_SESSION_AGENT_DIR", "")

	var stdout, stderr bytes.Buffer
	code := RunEnv(context.Background(), []string{"test", "worker-probe"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("loopback env test failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "OK worker-probe") || !strings.Contains(stdout.String(), "status=online") {
		t.Fatalf("unexpected loopback env test output: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunEnv(context.Background(), []string{"test", "worker-probe", "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("loopback env test --json failed: code=%d stderr=%s", code, stderr.String())
	}
	var got env.Info
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode env test --json: %v\nstdout=%s", err, stdout.String())
	}
	if got.ID != "worker-probe" || got.Driver != env.DriverWorker || got.Status != env.StatusOnline {
		t.Fatalf("unexpected env test --json info: %+v", got)
	}

	mu.Lock()
	called := append([]string(nil), testedIDs...)
	mu.Unlock()
	if len(called) != 2 || called[0] != "worker-probe" || called[1] != "worker-probe" {
		t.Fatalf("Deps.TestEnvironment calls = %v, want [worker-probe worker-probe]", called)
	}

	// Explicit --agent-dir bypasses loopback and uses standalone runEnvTest.
	stdout.Reset()
	stderr.Reset()
	code = RunEnv(context.Background(), []string{"--agent-dir", standaloneAgentDir, "test", "local"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "OK local") {
		t.Fatalf("standalone --agent-dir env test local failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = RunEnv(context.Background(), []string{"--agent-dir", standaloneAgentDir, "test", "worker-probe"}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 {
		t.Fatalf("standalone --agent-dir unexpectedly saw Core live worker: stdout=%q", stdout.String())
	}
}

func TestEnvLoopbackZeroArgHelpAndRejectsAddRemove(t *testing.T) {
	coreAgentDir := t.TempDir()
	localDir := t.TempDir()

	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    coreAgentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Pre-populate a configured environment to ensure loopback `remove` never touches disk.
	if _, err := mgr.SaveConfig(env.Config{
		ID:     "keep-ssh",
		Driver: env.DriverSSH,
		SSH:    &env.SSHConfig{Host: "192.0.2.20"},
	}); err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		forwardedCalls [][]string
	)
	target := stubControlTarget{
		sessionID: "acp-help-guard-session",
		exec: func(ctx context.Context, args []string, stdin string, report func(string)) (string, error) {
			mu.Lock()
			forwardedCalls = append(forwardedCalls, append([]string(nil), args...))
			mu.Unlock()
			return control.Execute(ctx, control.Deps{
				Envs:             mgr,
				DisableEnvSwitch: true,
			}, args, stdin, report)
		},
	}
	controlEnv, closer, err := AttachExternalSession(target)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	t.Setenv(product.AgentDirectoryEnvironment, coreAgentDir)
	t.Setenv("PI_SESSION_ID", target.sessionID)
	t.Setenv("PI_SESSION_ENDPOINT", controlEnv["PI_SESSION_ENDPOINT"])
	t.Setenv("PI_SESSION_TOKEN", controlEnv["PI_SESSION_TOKEN"])
	t.Setenv("PI_SESSION_AGENT_DIR", coreAgentDir)

	invoke := func(args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		code := RunEnv(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		return stdout.String(), stderr.String(), code
	}

	// 1. Zero-arg `pi-go env` inside hosted session forwards `env --help` through loopback
	// and omits `add`, `remove`, and `use`.
	stdout, stderr, code := invoke()
	if code != 0 {
		t.Fatalf("zero-arg loopback env failed: code=%d stderr=%s", code, stderr)
	}
	for _, want := range []string{"list [--json]", "test <id> [--json]", "exec <id>"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("zero-arg loopback env help missing %q:\n%s", want, stdout)
		}
	}
	for _, forbidden := range []string{"add --id", "remove <id>", "use <id>"} {
		if strings.Contains(stdout, forbidden) {
			t.Fatalf("zero-arg loopback env help unexpectedly advertised %q:\n%s", forbidden, stdout)
		}
	}
	mu.Lock()
	if len(forwardedCalls) != 1 || len(forwardedCalls[0]) != 2 || forwardedCalls[0][0] != "env" || forwardedCalls[0][1] != "--help" {
		t.Fatalf("forwarded zero-arg calls = %#v, want [[env --help]]", forwardedCalls)
	}
	mu.Unlock()

	// 2. `add` inside hosted session is rejected without modifying disk.
	stdout, stderr, code = invoke("add", "--id", "rogue-ssh", "--driver", "ssh", "--host", "192.0.2.30")
	if code == 0 {
		t.Fatalf("loopback env add unexpectedly succeeded: stdout=%q", stdout)
	}
	wantAddErr := "add cannot run inside a hosted session; run pi-go env add directly on the Core host"
	if !strings.Contains(stderr, wantAddErr) {
		t.Fatalf("loopback env add stderr = %q, want %q", stderr, wantAddErr)
	}

	// 3. `remove` inside hosted session is rejected without modifying disk.
	stdout, stderr, code = invoke("remove", "keep-ssh")
	if code == 0 {
		t.Fatalf("loopback env remove unexpectedly succeeded: stdout=%q", stdout)
	}
	wantRemoveErr := "remove cannot run inside a hosted session; run pi-go env remove directly on the Core host"
	if !strings.Contains(stderr, wantRemoveErr) {
		t.Fatalf("loopback env remove stderr = %q, want %q", stderr, wantRemoveErr)
	}

	// Confirm on-disk environments.json was untouched by rejected add/remove.
	reloaded, err := env.NewManager(env.ManagerOptions{
		AgentDir:    coreAgentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	if _, ok := reloaded.GetInfo("rogue-ssh"); ok {
		t.Fatal("rejected loopback env add wrote rogue-ssh to disk")
	}
	if _, ok := reloaded.GetInfo("keep-ssh"); !ok {
		t.Fatal("rejected loopback env remove deleted keep-ssh from disk")
	}
}
