package application

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/product"
	agentruntime "github.com/cat3399/pi-go/internal/runtime"
	"github.com/cat3399/pi-go/internal/session"
)

func startConnectedWorker(t *testing.T, s *Service, envID, workerRoot string) (string, func()) {
	t.Helper()
	token, info, err := s.CreateWorkerPairingToken(context.Background(), env.Config{
		ID:         envID,
		Name:       "Worker " + envID,
		DefaultCWD: workerRoot,
		Worker:     &env.WorkerConfig{AllowedRoots: []string{workerRoot}},
	})
	if err != nil {
		t.Fatalf("CreateWorkerPairingToken(%s): %v", envID, err)
	}
	if token == "" || !info.Config.HasToken() || (info.Config.Worker != nil && info.Config.Worker.TokenHash != "") {
		t.Fatalf("unexpected pairing info = %#v (token len=%d)", info, len(token))
	}

	return token, connectWorkerWithToken(t, s, envID, workerRoot, token)
}

func connectWorkerWithToken(t *testing.T, s *Service, envID, workerRoot, token string) func() {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", s.EnvManager().AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connectedCh := make(chan struct{}, 1)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           envID,
			Name:         "Worker " + envID,
			DefaultCWD:   workerRoot,
			AllowedRoots: []string{workerRoot},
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
		srv.Close()
		cancelWorker()
		t.Fatalf("worker exited before connect: %v", err)
	case <-time.After(5 * time.Second):
		srv.Close()
		cancelWorker()
		t.Fatal("timed out waiting for worker connect")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, ok := s.GetEnvironment(envID); ok && got.Status == env.StatusOnline {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, ok := s.GetEnvironment(envID); !ok || got.Status != env.StatusOnline {
		srv.Close()
		cancelWorker()
		t.Fatalf("worker %s did not reach online status: %#v, ok=%v", envID, got, ok)
	}

	stop := sync.OnceFunc(func() {
		cancelWorker()
		srv.Close()
		select {
		case <-workerDone:
		case <-time.After(3 * time.Second):
		}
	})
	t.Cleanup(stop)
	return stop
}

func runLocalGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func TestEnvironmentCRUDRedactionPairingAndEvents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	s := projectTestService(t, localDir, agentDir)

	// Built-in local environment exists with zero network I/O.
	envs := s.ListEnvironments()
	if len(envs) != 1 || envs[0].ID != env.LocalID || envs[0].Status != env.StatusOnline {
		t.Fatalf("initial ListEnvironments = %#v", envs)
	}
	localInfo, ok := s.GetEnvironment("")
	if !ok || localInfo.ID != env.LocalID {
		t.Fatalf("GetEnvironment(\"\") = (%#v, %v)", localInfo, ok)
	}

	// Subscribe to application event stream to verify SSE/event broadcasts.
	cursor := s.CurrentCursor()
	emptySessions := []string{}
	sub, err := s.SubscribeReadEvents(ReadEventOptions{After: &cursor, Sessions: &emptySessions})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	waitEnvEvent := func(wantType env.EventType, wantID string, wantStatus env.Status) EnvironmentChangedEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-sub.Events:
				changed, ok := ev.Value.(EnvironmentChangedEvent)
				if !ok {
					continue
				}
				if changed.Change == wantType && changed.EnvID == wantID && (wantStatus == "" || changed.Info.Status == wantStatus) {
					return changed
				}
			case <-deadline:
				t.Fatalf("timed out waiting for env event (%s, %s, %s)", wantType, wantID, wantStatus)
			}
		}
	}

	// Save SSH config with secret password -> redacted in Info, preserved on update.
	saved, err := s.SaveEnvironment(ctx, env.Config{
		ID:     "prod-ssh",
		Name:   "Prod SSH",
		Driver: env.DriverSSH,
		SSH: &env.SSHConfig{
			Host:     "192.0.2.10",
			Port:     22,
			User:     "ubuntu",
			Password: "super-secret-password",
		},
	})
	if err != nil {
		t.Fatalf("SaveEnvironment: %v", err)
	}
	if saved.Config.SSH == nil || saved.Config.SSH.Password != "" || !saved.Config.SSH.HasPassword {
		t.Fatalf("expected redacted password in saved info, got %#v", saved.Config.SSH)
	}
	savedEv := waitEnvEvent(env.EventConfigSaved, "prod-ssh", "")
	if savedEv.Info.Config.SSH.Password != "" || !savedEv.Info.Config.SSH.HasPassword {
		t.Fatalf("event leaked password: %#v", savedEv.Info.Config.SSH)
	}

	// Update without re-sending password preserves HasPassword.
	updated, err := s.SaveEnvironment(ctx, env.Config{
		ID:     "prod-ssh",
		Name:   "Prod SSH Renamed",
		Driver: env.DriverSSH,
		SSH:    &env.SSHConfig{Host: "192.0.2.10", Port: 2222, User: "ubuntu"},
	})
	if err != nil {
		t.Fatalf("SaveEnvironment update: %v", err)
	}
	if !updated.Config.SSH.HasPassword || updated.Config.SSH.Password != "" || updated.Name != "Prod SSH Renamed" {
		t.Fatalf("updated info = %#v", updated)
	}

	// Test local succeeds, Test offline worker fails with ErrOffline.
	if tested, err := s.TestEnvironment(ctx, env.LocalID); err != nil || tested.Status != env.StatusOnline {
		t.Fatalf("TestEnvironment(local) = (%#v, %v)", tested, err)
	}
	if _, err := s.TestEnvironmentConfig(ctx, env.Config{ID: "new-worker", Driver: env.DriverWorker}); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("TestEnvironmentConfig(offline worker) = %v, want ErrOffline", err)
	}

	// Pair and connect a worker, verifying status broadcast (online -> offline).
	workerRoot := t.TempDir()
	_, stopWorker := startConnectedWorker(t, s, "gpu-box", workerRoot)
	waitEnvEvent(env.EventStatusChanged, "gpu-box", env.StatusOnline)

	// Rotate pairing token while preserving Name/DefaultCWD/AllowedRoots.
	token2, rotatedInfo, err := s.RotateWorkerToken(ctx, "gpu-box")
	if err != nil {
		t.Fatalf("rotate pairing token: %v", err)
	}
	if token2 == "" || !rotatedInfo.Config.HasToken() || rotatedInfo.Config.Worker.TokenHash != "" || rotatedInfo.Name != "Worker gpu-box" {
		t.Fatalf("rotated worker info = %#v", rotatedInfo)
	}
	stopWorker()

	// Deleting local is forbidden; deleting prod-ssh emits config_deleted.
	if err := s.DeleteEnvironment(ctx, env.LocalID); !errors.Is(err, env.ErrInvalidConfig) {
		t.Fatalf("DeleteEnvironment(local) = %v, want ErrInvalidConfig", err)
	}
	if err := s.DeleteEnvironment(ctx, "prod-ssh"); err != nil {
		t.Fatalf("DeleteEnvironment(prod-ssh): %v", err)
	}
	waitEnvEvent(env.EventConfigDeleted, "prod-ssh", "")
	if _, exists := s.GetEnvironment("prod-ssh"); exists {
		t.Fatal("prod-ssh still present after deletion")
	}
}

func TestEnvRoutedWorkspaceAPIsWithConnectedWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	workerBase := t.TempDir()
	// Resolve symlinks on workerBase (macOS /var -> /private/var) so paths match Realpath cleanly.
	if real, err := filepath.EvalSymlinks(workerBase); err == nil {
		workerBase = real
	}
	repoDir := filepath.Join(workerBase, "repo")
	plainDir := filepath.Join(workerBase, "plain")
	if err := os.MkdirAll(filepath.Join(repoDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, product.DirectoryName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(plainDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "app.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, product.DirectoryName, "settings.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "nested", "notes.txt"), []byte("plain file\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runLocalGit(t, repoDir, "init")
	runLocalGit(t, repoDir, "add", "README.md", "sub/app.go")
	runLocalGit(t, repoDir, "commit", "-m", "init")
	// Modify tracked file and create untracked file.
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello world\nsecond line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "untracked.txt"), []byte("new line 1\nnew line 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := projectTestService(t, localDir, agentDir)
	_, _ = startConnectedWorker(t, s, "worker-1", workerBase)

	// 1. BrowseDirectories
	browsed, err := s.BrowseDirectories(ctx, "worker-1", "")
	if err != nil {
		t.Fatalf("BrowseDirectories: %v", err)
	}
	if browsed.Path != workerBase || len(browsed.Directories) != 2 {
		t.Fatalf("browsed = %#v", browsed)
	}

	// Before adding project, ListFiles on repoDir is denied.
	if _, err := s.ListFiles(ctx, "worker-1", repoDir); !errors.Is(err, ErrResourceAccessDenied) {
		t.Fatalf("unauthorized ListFiles = %v, want ErrResourceAccessDenied", err)
	}

	// 2. AddProject authorizes repoDir and plainDir on worker-1.
	added, err := s.AddProject(ctx, "worker-1", repoDir)
	if err != nil {
		t.Fatalf("AddProject(repo): %v", err)
	}
	if added.EnvironmentID != "worker-1" || added.Path != repoDir {
		t.Fatalf("added = %#v", added)
	}
	if _, err := s.AddProject(ctx, "worker-1", plainDir); err != nil {
		t.Fatalf("AddProject(plain): %v", err)
	}

	// 3. ListFiles (single bulk ReadDir, excludes .git)
	listed, err := s.ListFiles(ctx, "worker-1", repoDir)
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	foundNames := map[string]bool{}
	for _, e := range listed.Entries {
		foundNames[e.Name] = true
		if e.Name == ".git" {
			t.Fatal("ListFiles leaked ignored .git directory")
		}
	}
	if !foundNames["README.md"] || !foundNames["sub"] || !foundNames["untracked.txt"] {
		t.Fatalf("ListFiles entries = %#v", listed.Entries)
	}

	// 4. ResolveFile & OpenFile
	res, err := s.ResolveFile(ctx, "worker-1", filepath.Join(repoDir, "README.md"), "")
	if err != nil || !res.IsFile || res.Name != "README.md" {
		t.Fatalf("ResolveFile = (%#v, %v)", res, err)
	}
	rc, openRes, err := s.OpenFile(ctx, "worker-1", filepath.Join(repoDir, "README.md"))
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(raw) != "hello world\nsecond line\n" || !openRes.IsFile {
		t.Fatalf("OpenFile content=%q res=%#v err=%v", string(raw), openRes, err)
	}
	if _, _, err := s.OpenFile(ctx, "worker-1", repoDir); !errors.Is(err, ErrNotFile) {
		t.Fatalf("OpenFile(dir) = %v, want ErrNotFile", err)
	}

	// 5. InspectUploadTargets, SaveUploads, DeleteFile
	inspect, err := s.InspectUploadTargets(ctx, "worker-1", repoDir, []string{"README.md", "fresh.txt", "sub"})
	if err != nil {
		t.Fatalf("InspectUploadTargets: %v", err)
	}
	if len(inspect.Conflicts) != 2 || len(inspect.NonReplaceable) != 1 || inspect.NonReplaceable[0] != "sub" {
		t.Fatalf("inspect = %#v", inspect)
	}
	upRes, err := s.SaveUploads(ctx, "worker-1", repoDir, []UploadFile{
		{Name: "uploaded.txt", Data: []byte("uploaded body")},
	}, UploadConflictError)
	if err != nil || len(upRes.Uploaded) != 1 || upRes.Uploaded[0] != "uploaded.txt" {
		t.Fatalf("SaveUploads = (%#v, %v)", upRes, err)
	}
	if err := s.DeleteFile(ctx, "worker-1", repoDir); !errors.Is(err, ErrResourceAccessDenied) {
		t.Fatalf("DeleteFile(unauthorized parent of root) = %v, want ErrResourceAccessDenied", err)
	}
	protectedSub := filepath.Join(repoDir, "protected-root")
	if err := os.MkdirAll(protectedSub, 0o755); err != nil {
		t.Fatal(err)
	}
	s.allowResourceRootInEnv("worker-1", env.PathStylePOSIX, protectedSub)
	if err := s.DeleteFile(ctx, "worker-1", protectedSub); !errors.Is(err, ErrProtectedResourceRoot) {
		t.Fatalf("DeleteFile(nested protected root) = %v, want ErrProtectedResourceRoot", err)
	}
	if err := s.DeleteFile(ctx, "worker-1", filepath.Join(repoDir, "uploaded.txt")); err != nil {
		t.Fatalf("DeleteFile(uploaded.txt): %v", err)
	}

	// 6. QueryFileIndex (git + non-git find fallback)
	gitIdx, err := s.QueryFileIndex(ctx, "worker-1", repoDir, "app.go")
	if err != nil || !gitIdx.HasQuery || len(gitIdx.Matches) == 0 || gitIdx.Matches[0].Path != "sub/app.go" {
		t.Fatalf("QueryFileIndex(git) = (%#v, %v)", gitIdx, err)
	}
	plainIdx, err := s.QueryFileIndex(ctx, "worker-1", plainDir, "")
	if err != nil || len(plainIdx.Files) != 1 || plainIdx.Files[0] != "nested/notes.txt" {
		t.Fatalf("QueryFileIndex(plain find) = (%#v, %v)", plainIdx, err)
	}

	// 7. GetGitStatus & GetGitFileDiff
	gitStatus, err := s.GetGitStatus(ctx, "worker-1", repoDir)
	if err != nil || !gitStatus.IsGitRepository || gitStatus.RepositoryRoot == nil {
		t.Fatalf("GetGitStatus = (%#v, %v)", gitStatus, err)
	}
	// Non-local skips untracked line counting, so Additions only reflects tracked diff (+1 line in README.md).
	if gitStatus.Additions != 1 || gitStatus.Deletions != 0 {
		t.Fatalf("expected tracked-only additions=1 deletions=0 on non-local, got %+v", gitStatus)
	}
	modDiff, err := s.GetGitFileDiff(ctx, "worker-1", repoDir, filepath.Join(repoDir, "README.md"))
	if err != nil || !modDiff.Supported || modDiff.Status != GitStatusModified || !strings.Contains(modDiff.Patch, "+second line") {
		t.Fatalf("GetGitFileDiff(modified) = (%#v, %v)", modDiff, err)
	}
	untrackedDiff, err := s.GetGitFileDiff(ctx, "worker-1", repoDir, filepath.Join(repoDir, "untracked.txt"))
	if err != nil || !untrackedDiff.Supported || untrackedDiff.Status != GitStatusUntracked || !strings.Contains(untrackedDiff.Patch, "+new line 1") {
		t.Fatalf("GetGitFileDiff(untracked) = (%#v, %v)", untrackedDiff, err)
	}

	// 8. Worktrees in remote env
	wtList, err := s.ListWorktrees(ctx, "worker-1", repoDir)
	if err != nil || !wtList.IsGit || !wtList.IsTopLevel || len(wtList.Worktrees) != 1 {
		t.Fatalf("ListWorktrees = (%#v, %v)", wtList, err)
	}
	createdWT, err := s.AddWorktree(ctx, "worker-1", repoDir, "feature/remote-wt")
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	wtList2, err := s.ListWorktrees(ctx, "worker-1", repoDir)
	if err != nil || len(wtList2.Worktrees) != 2 {
		t.Fatalf("ListWorktrees after add = (%#v, %v)", wtList2, err)
	}
	if err := s.RemoveWorktree(ctx, "worker-1", repoDir, createdWT.Path, true); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}

	// 9. ProjectTrust & TrustProject
	trustBefore, err := s.ProjectTrust(ctx, "worker-1", repoDir)
	if err != nil || !trustBefore.RequiresTrust || trustBefore.Trusted {
		t.Fatalf("ProjectTrust before = (%#v, %v)", trustBefore, err)
	}
	trustAfter, err := s.TrustProject(ctx, "worker-1", repoDir)
	if err != nil || !trustAfter.RequiresTrust || !trustAfter.Trusted {
		t.Fatalf("TrustProject = (%#v, %v)", trustAfter, err)
	}
	trustReload, err := s.ProjectTrust(ctx, "worker-1", repoDir)
	if err != nil || !trustReload.RequiresTrust || !trustReload.Trusted {
		t.Fatalf("ProjectTrust after = (%#v, %v)", trustReload, err)
	}

	// 10. OpenBashOutput reads from Core's AgentDir/artifacts directory.
	artifactDir := filepath.Join(agentDir, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(artifactDir, "pi-bash-remote123.log")
	if err := os.WriteFile(artifactPath, []byte("remote overflow output"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessDir, err := session.SessionDirForAgentDir(localDir, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := session.CreateSessionManager(localDir, sessDir, session.NewSessionOptions{ID: "artifact-session"})
	if err != nil {
		t.Fatal(err)
	}
	uMsg, _ := llm.NewUserTextMessage("run remote bash", time.Now())
	if _, err := mgr.AppendLLMMessage(ctx, uMsg); err != nil {
		t.Fatal(err)
	}
	tBlock, _ := llm.NewTextBlock("ok")
	aMsg, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tBlock}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	if _, err := mgr.AppendLLMMessage(ctx, aMsg); err != nil {
		t.Fatal(err)
	}
	bashMsg, err := agentmsg.NewBashExecution(agentmsg.BashExecution{
		Command: "echo remote", Output: "truncated", Truncated: true, FullOutputPath: artifactPath, At: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AppendMessage(ctx, bashMsg); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	bashOut, err := s.OpenBashOutput(ctx, "artifact-session", artifactPath)
	if err != nil {
		t.Fatalf("OpenBashOutput(AgentDir/artifacts): %v", err)
	}
	outBytes, _ := io.ReadAll(bashOut.Reader)
	_ = bashOut.Reader.Close()
	if string(outBytes) != "remote overflow output" {
		t.Fatalf("OpenBashOutput content = %q", string(outBytes))
	}
}

func TestMultiEnvIdenticalPathsDoNotCollide(t *testing.T) {
	ctx := context.Background()
	sharedPath := t.TempDir()
	if real, err := filepath.EvalSymlinks(sharedPath); err == nil {
		sharedPath = real
	}
	agentDir := filepath.Join(t.TempDir(), "agent")
	s := projectTestService(t, sharedPath, agentDir)

	// Register an offline remote worker (zero network I/O when listing projects/sessions!).
	if _, err := s.SaveEnvironment(ctx, env.Config{
		ID:     "offline-box",
		Name:   "Offline Box",
		Driver: env.DriverWorker,
	}); err != nil {
		t.Fatal(err)
	}

	// Create one local session and one remote session BOTH pointing at sharedPath!
	localSessDir, err := session.SessionDirForEnvAgentDir(env.LocalID, env.LocalPathStyle(), sharedPath, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	localMgr, err := session.CreateSessionManagerWithOptions(sharedPath, localSessDir, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: "local-sess", EnvironmentID: env.LocalID},
	})
	if err != nil {
		t.Fatal(err)
	}
	msg1, _ := llm.NewUserTextMessage("local hello", time.Now())
	_, _ = localMgr.AppendLLMMessage(ctx, msg1)
	tb1, _ := llm.NewTextBlock("local reply")
	am1, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb1}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	_, _ = localMgr.AppendLLMMessage(ctx, am1)
	_ = localMgr.Close()

	remoteSessDir, err := session.SessionDirForEnvAgentDir("offline-box", env.PathStylePOSIX, sharedPath, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	remoteMgr, err := session.CreateSessionManagerWithOptions(sharedPath, remoteSessDir, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: "remote-sess", EnvironmentID: "offline-box", PathStyle: env.PathStylePOSIX},
	})
	if err != nil {
		t.Fatal(err)
	}
	msg2, _ := llm.NewUserTextMessage("remote hello", time.Now().Add(time.Second))
	_, _ = remoteMgr.AppendLLMMessage(ctx, msg2)
	tb2, _ := llm.NewTextBlock("remote reply")
	am2, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb2}, llm.FinishStop, llm.Usage{}, time.Now().Add(time.Second), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	_, _ = remoteMgr.AppendLLMMessage(ctx, am2)
	_ = remoteMgr.Close()

	// ListProjects, ReadOverview, ReadProjectDirectory, ReadSessionDirectory: ZERO remote I/O & ZERO collisions!
	projects, err := s.ListProjects()
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	if len(projects) != 2 {
		t.Fatalf("expected 2 distinct projects for identical path across envs, got %#v", projects)
	}
	seenEnvs := map[string]int{}
	for _, p := range projects {
		seenEnvs[p.EnvironmentID] = p.SessionCount
	}
	if seenEnvs[env.LocalID] != 1 || seenEnvs["offline-box"] != 1 {
		t.Fatalf("unexpected project counts by env: %#v", seenEnvs)
	}

	overview, err := s.ReadOverview()
	if err != nil {
		t.Fatalf("ReadOverview: %v", err)
	}
	if len(overview.Directory.Projects) != 2 || overview.SessionCount != 2 {
		t.Fatalf("overview = %#v", overview)
	}
	for _, item := range overview.Directory.Projects {
		if len(item.Sessions.Sessions) != 1 || item.Sessions.Sessions[0].EnvironmentID != item.Project.EnvironmentID {
			t.Fatalf("project directory mixed sessions across envs: %#v", item)
		}
	}

	// ReadSessionDirectory filtered by EnvironmentID + Project returns only that env's sessions.
	localPage, err := s.ReadSessionDirectory(SessionDirectoryQuery{EnvironmentID: env.LocalID, Project: sharedPath})
	if err != nil || len(localPage.Sessions) != 1 || localPage.Sessions[0].ID != "local-sess" {
		t.Fatalf("local directory page = (%#v, %v)", localPage, err)
	}
	remotePage, err := s.ReadSessionDirectory(SessionDirectoryQuery{EnvironmentID: "offline-box", Project: sharedPath})
	if err != nil || len(remotePage.Sessions) != 1 || remotePage.Sessions[0].ID != "remote-sess" {
		t.Fatalf("remote directory page = (%#v, %v)", remotePage, err)
	}

	// allowedRoots isolation: allowing /extra on offline-box does NOT allow /extra on local!
	extraPath := filepath.Join(t.TempDir(), "only-on-remote")
	if err := os.MkdirAll(extraPath, 0o755); err != nil {
		t.Fatal(err)
	}
	s.allowResourceRootInEnv("offline-box", env.PathStylePOSIX, extraPath)
	if _, err := s.authorizeResourcePath(extraPath, true); !errors.Is(err, ErrResourceAccessDenied) {
		t.Fatalf("remote allowedRoot leaked into local: %v", err)
	}

	// fileIndexCache isolation: identical path keys under different envs do NOT collide.
	keyLocal := envCacheKey(env.LocalID, env.LocalPathStyle(), "/workspace")
	keyRemote := envCacheKey("offline-box", env.PathStylePOSIX, "/workspace")
	if keyLocal == keyRemote {
		t.Fatalf("fileIndex cache keys collided: %q == %q", keyLocal, keyRemote)
	}

	// Draft key isolation & backward compatibility.
	localDraftKey := DraftKeyForProject(env.LocalID, "", "/workspace")
	remoteDraftKey := DraftKeyForProject("offline-box", env.PathStylePOSIX, "/workspace/")
	if localDraftKey != "new:/workspace" || remoteDraftKey != "new:env:offline-box:/workspace" {
		t.Fatalf("draft keys = %q, %q", localDraftKey, remoteDraftKey)
	}
	if _, err := s.WriteDraftText(ctx, localDraftKey, DraftTextUpdate{Revision: "r1", Text: "local draft"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteDraftText(ctx, remoteDraftKey, DraftTextUpdate{Revision: "r1", Text: "remote draft"}); err != nil {
		t.Fatal(err)
	}
	gotLocal, err := s.ReadDraftText(ctx, "new:env:local:/workspace")
	if err != nil || gotLocal.Text != "local draft" {
		t.Fatalf("local draft alias = (%#v, %v)", gotLocal, err)
	}
	gotRemote, err := s.ReadDraftText(ctx, "new:env:offline-box:/workspace")
	if err != nil || gotRemote.Text != "remote draft" {
		t.Fatalf("remote draft = (%#v, %v)", gotRemote, err)
	}

	// RemoveProject on offline remote env removes ONLY remote project.
	if err := s.RemoveProject(ctx, "offline-box", sharedPath); err != nil {
		t.Fatalf("RemoveProject(offline): %v", err)
	}
	afterRemove, err := s.ListProjects()
	if err != nil || len(afterRemove) != 1 || afterRemove[0].EnvironmentID != env.LocalID {
		t.Fatalf("projects after removing offline remote = (%#v, %v)", afterRemove, err)
	}
}

func TestOfflineSessionForkSessionToOnlineTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	targetWorkerDir := t.TempDir()
	if real, err := filepath.EvalSymlinks(targetWorkerDir); err == nil {
		targetWorkerDir = real
	}

	// Track every openRuntime call to prove ZERO Runtime is ever opened on dead-env.
	var openedMu sync.Mutex
	var openedEnvs []string
	s, err := NewService(ServiceOptions{
		Context: ctx,
		Production: app.ProductionConfig{
			WorkingDir:  localDir,
			AgentDir:    agentDir,
			Environment: []string{},
		},
		DisableReaper: true,
		OpenRuntime: func(openCtx context.Context, cfg app.ProductionConfig, opts app.ProductionRuntimeOptions) (*agentruntime.Runtime, error) {
			openedMu.Lock()
			openedEnvs = append(openedEnvs, env.NormalizeID(opts.EnvironmentID))
			openedMu.Unlock()
			return app.OpenProductionRuntime(openCtx, cfg, opts)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })

	// Create a durable session on a DEAD/NON-EXISTENT remote environment with a path that does NOT exist on Core!
	deadCWD := "/nonexistent/dead-host/project-x"
	deadSessDir, err := session.SessionDirForEnvAgentDir("dead-env", env.PathStylePOSIX, deadCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	deadMgr, err := session.CreateSessionManagerWithOptions(deadCWD, deadSessDir, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: "offline-source", EnvironmentID: "dead-env", PathStyle: env.PathStylePOSIX},
	})
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := llm.NewUserTextMessage("message one on dead env", time.Now())
	e1, err := deadMgr.AppendLLMMessage(ctx, u1)
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := llm.NewTextBlock("reply one")
	a1, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	e2, err := deadMgr.AppendLLMMessage(ctx, a1)
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := llm.NewUserTextMessage("later message excluded by leafID", time.Now())
	if _, err := deadMgr.AppendLLMMessage(ctx, u2); err != nil {
		t.Fatal(err)
	}
	_ = e1
	if err := deadMgr.Close(); err != nil {
		t.Fatal(err)
	}

	// Reading metadata and history of offline-source works with ZERO network I/O.
	meta, err := s.ReadSessionMetadata("offline-source")
	if err != nil || meta.Info.EnvironmentID != "dead-env" || meta.Info.CWD != deadCWD {
		t.Fatalf("ReadSessionMetadata(offline-source) = (%#v, %v)", meta, err)
	}
	hist, err := s.ReadHistory("offline-source", session.HistoryQuery{})
	if err != nil || hist.Page.Total != 3 {
		t.Fatalf("ReadHistory(offline-source) = (%#v, %v)", hist, err)
	}

	// Connect an online target worker and fork offline-source@e2 onto target-worker!
	_, _ = startConnectedWorker(t, s, "target-worker", targetWorkerDir)
	forkedState, err := s.ForkSessionTo(ctx, "offline-source", e2.ID(), "target-worker", targetWorkerDir)
	if err != nil {
		t.Fatalf("ForkSessionTo: %v", err)
	}
	if forkedState.SessionID == "" || forkedState.SessionID == "offline-source" {
		t.Fatalf("unexpected forked session ID: %q", forkedState.SessionID)
	}
	if forkedState.EnvironmentID != "target-worker" || forkedState.ActiveEnvironmentID != "target-worker" || forkedState.ActiveCWD != targetWorkerDir {
		t.Fatalf("forked state env = (%q, %q, %q)", forkedState.EnvironmentID, forkedState.ActiveEnvironmentID, forkedState.ActiveCWD)
	}
	if forkedState.MessageCount != 2 {
		t.Fatalf("forked message count = %d, want 2 (truncated at leaf e2)", forkedState.MessageCount)
	}

	// Verify ZERO runtime was opened on dead-env!
	openedMu.Lock()
	defer openedMu.Unlock()
	for _, openedEnv := range openedEnvs {
		if openedEnv == "dead-env" {
			t.Fatalf("ForkSessionTo opened a Runtime on offline source env: %v", openedEnvs)
		}
	}
}

func TestSwitchEnvironmentCommandViaDispatchAndExecuteControl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	workerDir := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerDir); err == nil {
		workerDir = real
	}

	s := projectTestService(t, localDir, agentDir)
	_, _ = startConnectedWorker(t, s, "worker-ctrl", workerDir)

	// Create a native session on local.
	state, err := s.NewSession(ctx, NewSessionOptions{CWD: localDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if state.EnvironmentID != env.LocalID || state.ActiveEnvironmentID != env.LocalID || state.ActiveCWD != localDir {
		t.Fatalf("initial state env = (%q, %q, %q)", state.EnvironmentID, state.ActiveEnvironmentID, state.ActiveCWD)
	}

	// Dispatch SwitchEnvironmentCommand onto worker-ctrl.
	rawRes, err := s.Dispatch(ctx, state.SessionID, SwitchEnvironmentCommand{
		EnvironmentID: "worker-ctrl",
		CWD:           workerDir,
	})
	if err != nil {
		t.Fatalf("Dispatch(SwitchEnvironmentCommand): %v", err)
	}
	swRes, ok := rawRes.(SwitchEnvironmentResult)
	if !ok || swRes.Result.State != "completed" || swRes.Result.EnvironmentID != "worker-ctrl" || swRes.Result.CWD != workerDir {
		t.Fatalf("SwitchEnvironmentResult = %#v", rawRes)
	}

	// LiveState, ReadLiveSession, and ReadSessionMetadata reflect header=local, active=(worker-ctrl, workerDir).
	live, isLive, err := s.LiveState(state.SessionID)
	if err != nil || !isLive || live.EnvironmentID != env.LocalID || live.ActiveEnvironmentID != "worker-ctrl" || live.ActiveCWD != workerDir {
		t.Fatalf("LiveState after switch = (%#v, %v, %v)", live, isLive, err)
	}
	liveSnap, active, err := s.ReadLiveSession(state.SessionID)
	if err != nil || !active || liveSnap.EnvironmentID != env.LocalID || liveSnap.ActiveEnvironmentID != "worker-ctrl" || liveSnap.ActiveCWD != workerDir {
		t.Fatalf("ReadLiveSession after switch = (%#v, %v, %v)", liveSnap, active, err)
	}
	meta, err := s.ReadSessionMetadata(state.SessionID)
	if err != nil || meta.Info.EnvironmentID != env.LocalID || meta.ActiveEnvironmentID != "worker-ctrl" || meta.ActiveCWD != workerDir {
		t.Fatalf("ReadSessionMetadata after switch = (%#v, %v)", meta, err)
	}

	// Service.ExecuteControl: env list, env exec, env cp, session info
	listOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "list", "--json"}, "", nil)
	if err != nil || !strings.Contains(listOut, `"worker-ctrl"`) || !strings.Contains(listOut, `"local"`) {
		t.Fatalf("ExecuteControl(env list) = (%q, %v)", listOut, err)
	}

	execOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "exec", "worker-ctrl", "--cwd", workerDir, "--", "echo hello-from-worker"}, "", nil)
	if err != nil || !strings.Contains(execOut, "hello-from-worker") {
		t.Fatalf("ExecuteControl(env exec) = (%q, %v)", execOut, err)
	}

	srcFile := filepath.Join(localDir, "from-local.txt")
	dstFile := filepath.Join(workerDir, "copied-to-worker.txt")
	if err := os.WriteFile(srcFile, []byte("cross-env-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "cp", "local:" + srcFile, "worker-ctrl:" + dstFile}, "", nil); err != nil {
		t.Fatalf("ExecuteControl(env cp): %v", err)
	}
	copied, err := os.ReadFile(dstFile)
	if err != nil || string(copied) != "cross-env-payload" {
		t.Fatalf("copied file = (%q, %v)", string(copied), err)
	}

	infoOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"session", "info", "--json"}, "", nil)
	if err != nil || !strings.Contains(infoOut, `"worker-ctrl"`) {
		t.Fatalf("ExecuteControl(session info) = (%q, %v)", infoOut, err)
	}
}

func TestACPRemoteWorkspaceScratchAnchoringAndControlBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker ACP test")
	}
	ctx := t.Context()
	capture := filepath.Join(t.TempDir(), "acp-env.json")
	sessionNewCWDFile := filepath.Join(t.TempDir(), "session-new-cwd.txt")
	t.Setenv("PI_ACP_FIXTURE_CAPTURE", capture)
	t.Setenv("PI_ACP_FIXTURE_SESSION_NEW_CWD", sessionNewCWDFile)

	s, _ := fixtureBackend(t)
	workerRoot := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerRoot); err == nil {
		workerRoot = real
	}
	_, _ = startConnectedWorker(t, s, "acp-worker", workerRoot)

	var attachedTarget SessionControlTarget
	s.attachExternal = func(target SessionControlTarget) (map[string]string, io.Closer, error) {
		attachedTarget = target
		return map[string]string{"PI_SESSION_ENDPOINT": "http://127.0.0.1:9/session", "PI_SESSION_TOKEN": "tok"}, io.NopCloser(strings.NewReader("")), nil
	}

	state, err := s.NewSession(ctx, NewSessionOptions{
		Backend:       "opencode",
		EnvironmentID: "acp-worker",
		CWD:           workerRoot,
	})
	if err != nil {
		t.Fatalf("NewSession(ACP remote): %v", err)
	}
	if state.EnvironmentID != "acp-worker" || state.ActiveEnvironmentID != "acp-worker" || state.CWD != workerRoot {
		t.Fatalf("ACP remote state = %#v", state)
	}

	// ACP process CWD and session/new cwd MUST be anchored to deterministic AgentDir/acp-scratch/<bucket>.
	wantScratch := s.acpScratchDir("acp-worker", env.PathStylePOSIX, workerRoot)
	if real, err := filepath.EvalSymlinks(wantScratch); err == nil {
		wantScratch = real
	}
	rawEnv, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	var envMap map[string]string
	if err := json.Unmarshal(rawEnv, &envMap); err != nil {
		t.Fatal(err)
	}
	gotProcessCWD := envMap["PROCESS_CWD"]
	if real, err := filepath.EvalSymlinks(gotProcessCWD); err == nil {
		gotProcessCWD = real
	}
	if gotProcessCWD != wantScratch {
		t.Fatalf("ACP process cwd = %q, want scratch dir %q", gotProcessCWD, wantScratch)
	}
	if envMap["PI_ENVIRONMENT_ID"] != "acp-worker" || envMap["PI_REMOTE_CWD"] != workerRoot {
		t.Fatalf("ACP env missing remote vars: %+v", envMap)
	}

	sessionNewCWDBytes, err := os.ReadFile(sessionNewCWDFile)
	if err != nil {
		t.Fatal(err)
	}
	gotNewCWD := strings.TrimSpace(string(sessionNewCWDBytes))
	if real, err := filepath.EvalSymlinks(gotNewCWD); err == nil {
		gotNewCWD = real
	}
	if gotNewCWD != wantScratch {
		t.Fatalf("ACP session/new cwd = %q, want scratch dir %q", gotNewCWD, wantScratch)
	}

	// Verify appended prompt includes remote workspace & progressive-disclosure env CLI instructions.
	var ocCfg struct{ Instructions []string }
	if err := json.Unmarshal([]byte(envMap["OPENCODE_CONFIG"]), &ocCfg); err != nil || len(ocCfg.Instructions) != 1 {
		t.Fatalf("opencode config = %q, %v", envMap["OPENCODE_CONFIG"], err)
	}
	promptBytes, err := os.ReadFile(ocCfg.Instructions[0])
	if err != nil {
		t.Fatal(err)
	}
	promptText := string(promptBytes)
	for _, want := range []string{"acp-worker", workerRoot, `"$PI_EXECUTABLE" env list`, `"$PI_EXECUTABLE" env exec`, `"$PI_EXECUTABLE" env cp`, `"$PI_EXECUTABLE" env --help`} {
		if !strings.Contains(promptText, want) {
			t.Fatalf("ACP prompt missing %q:\n%s", want, promptText)
		}
	}

	// Verify SessionInfo keeps the real remote (EnvironmentID, CWD) for Sidebar/Workspace APIs.
	sessions, err := s.ListSessions()
	if err != nil || len(sessions) != 1 || sessions[0].EnvironmentID != "acp-worker" || sessions[0].CWD != workerRoot {
		t.Fatalf("ListSessions(ACP remote) = (%#v, %v)", sessions, err)
	}

	// Verify SessionControlTarget exposes SessionControlExecutor routing straight into Core's env.Manager!
	execTarget, ok := attachedTarget.(SessionControlExecutor)
	if !ok {
		t.Fatalf("attached external target %T does not implement SessionControlExecutor", attachedTarget)
	}
	out, err := execTarget.ExecuteControl(ctx, []string{"env", "list", "--json"}, "", nil)
	if err != nil || !strings.Contains(out, `"acp-worker"`) {
		t.Fatalf("attached ExecuteControl(env list) = (%q, %v)", out, err)
	}
}

type fakeRemoteFileIO struct {
	statFn    func(context.Context, string) (env.FileInfo, error)
	readDirFn func(context.Context, string) ([]env.DirEntry, error)
}

func (f *fakeRemoteFileIO) Stat(ctx context.Context, path string) (env.FileInfo, error) {
	if f.statFn != nil {
		return f.statFn(ctx, path)
	}
	return env.FileInfo{}, os.ErrNotExist
}

func (f *fakeRemoteFileIO) Lstat(ctx context.Context, path string) (env.FileInfo, error) {
	return f.Stat(ctx, path)
}
func (f *fakeRemoteFileIO) Readlink(context.Context, string) (string, error) {
	return "", env.ErrUnsupported
}
func (f *fakeRemoteFileIO) Realpath(_ context.Context, path string) (string, error) {
	return path, nil
}
func (f *fakeRemoteFileIO) ReadDir(ctx context.Context, path string) ([]env.DirEntry, error) {
	if f.readDirFn != nil {
		return f.readDirFn(ctx, path)
	}
	return nil, os.ErrNotExist
}
func (f *fakeRemoteFileIO) OpenRead(context.Context, string) (io.ReadCloser, env.FileInfo, error) {
	return nil, env.FileInfo{}, env.ErrUnsupported
}
func (f *fakeRemoteFileIO) WriteAtomic(context.Context, string, io.Reader, fs.FileMode, env.WriteMode) error {
	return env.ErrUnsupported
}
func (f *fakeRemoteFileIO) MkdirAll(context.Context, string, fs.FileMode) error {
	return env.ErrUnsupported
}
func (f *fakeRemoteFileIO) Remove(context.Context, string) error    { return env.ErrUnsupported }
func (f *fakeRemoteFileIO) RemoveAll(context.Context, string) error { return env.ErrUnsupported }

type fakeRemoteDriver struct {
	id         string
	kind       env.DriverKind
	style      env.PathStyle
	info       env.Info
	pingInfo   env.Info
	pingErr    error
	pingCalls  int
	fio        env.FileIO
	execFn     func(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error)
	mu         sync.Mutex
	execReqs   []env.ExecRequest
	readDirReq []string
}

func (d *fakeRemoteDriver) ID() string           { return d.id }
func (d *fakeRemoteDriver) Kind() env.DriverKind { return d.kind }
func (d *fakeRemoteDriver) SnapshotInfo() env.Info {
	return d.info
}
func (d *fakeRemoteDriver) PathStyle() env.PathStyle { return d.style }
func (d *fakeRemoteDriver) FileIO() env.FileIO       { return d.fio }
func (d *fakeRemoteDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, env.ErrUnsupported
}
func (d *fakeRemoteDriver) Close() error { return nil }
func (d *fakeRemoteDriver) Ping(context.Context) (env.Info, error) {
	d.mu.Lock()
	d.pingCalls++
	d.mu.Unlock()
	return d.pingInfo, d.pingErr
}
func (d *fakeRemoteDriver) Exec(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
	d.mu.Lock()
	d.execReqs = append(d.execReqs, req)
	d.mu.Unlock()
	if d.execFn != nil {
		return d.execFn(ctx, req, sink)
	}
	return env.ExitStatus{Code: 0, HasCode: true}, nil
}

func TestRunGitInEnvUsesDirectArgsAndStdoutOnlyForShellMetaAndWindowsPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("git metacharacters and windows paths pass directly via ExecRequest.Args", func(t *testing.T) {
		drv := &fakeRemoteDriver{
			id:    "win-worker",
			kind:  env.DriverWorker,
			style: env.PathStyleWindows,
			execFn: func(_ context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
				_ = sink([]byte("ok-stdout\n"))
				return env.ExitStatus{Code: 0, HasCode: true}, nil
			},
		}
		cwd := `C:\Users\dev\my repo`
		metaBranch := `feat/a;rm -rf /;$(whoami)` + "`id`" + ` "quoted"`
		winWorktree := `C:\Users\dev\my repo-worktrees\feat`
		out, err := runGitInEnv(ctx, drv, cwd, "worktree", "add", "-b", metaBranch, "--", winWorktree)
		if err != nil || out != "ok-stdout" {
			t.Fatalf("runGitInEnv = (%q, %v)", out, err)
		}
		if len(drv.execReqs) != 1 {
			t.Fatalf("exec count = %d, want 1", len(drv.execReqs))
		}
		req := drv.execReqs[0]
		if req.Command != "" {
			t.Fatalf("ExecRequest.Command must be empty (no shell interpolation), got %q", req.Command)
		}
		if !req.StdoutOnly {
			t.Fatal("ExecRequest.StdoutOnly must be true")
		}
		if req.WorkingDir != cwd {
			t.Fatalf("WorkingDir = %q, want %q", req.WorkingDir, cwd)
		}
		wantArgs := []string{"git", "worktree", "add", "-b", metaBranch, "--", winWorktree}
		if !reflect.DeepEqual(req.Args, wantArgs) {
			t.Fatalf("ExecRequest.Args = %#v, want %#v", req.Args, wantArgs)
		}
	})

	t.Run("non-git Windows file index walks FileIO.ReadDir without cmd /c dir", func(t *testing.T) {
		root := `C:\Users\dev\project`
		var drv *fakeRemoteDriver
		drv = &fakeRemoteDriver{
			id:    "win-worker",
			kind:  env.DriverWorker,
			style: env.PathStyleWindows,
			execFn: func(_ context.Context, req env.ExecRequest, _ env.OutputSink) (env.ExitStatus, error) {
				// Simulate non-git repo: git ls-files exits 128.
				return env.ExitStatus{Code: 128, HasCode: true}, nil
			},
			fio: &fakeRemoteFileIO{
				readDirFn: func(_ context.Context, path string) ([]env.DirEntry, error) {
					drv.readDirReq = append(drv.readDirReq, path)
					switch path {
					case root:
						return []env.DirEntry{
							{Name: "README.md", IsRegular: true},
							{Name: "src", IsDir: true},
							{Name: "node_modules", IsDir: true},
							{Name: "link-dir", IsDir: true, IsSymlink: true},
							{Name: "link-file", IsRegular: true, IsSymlink: true},
							{Name: ".DS_Store", IsRegular: true},
						}, nil
					case `C:\Users\dev\project\src`:
						return []env.DirEntry{
							{Name: "main.go", IsRegular: true},
							{Name: "cache.pyc", IsRegular: true},
						}, nil
					default:
						return nil, os.ErrNotExist
					}
				},
			},
		}
		listing, err := loadRemoteFileIndexListing(ctx, drv, root)
		if err != nil {
			t.Fatalf("loadRemoteFileIndexListing(Windows): %v", err)
		}
		// Only git ls-files should have been executed (via Args, never cmd /c dir).
		if len(drv.execReqs) != 1 || drv.execReqs[0].Command != "" || len(drv.execReqs[0].Args) == 0 || drv.execReqs[0].Args[0] != "git" || !drv.execReqs[0].StdoutOnly {
			t.Fatalf("unexpected exec requests on Windows non-git fallback: %#v", drv.execReqs)
		}
		wantFiles := []string{"README.md", "src/main.go"}
		if !reflect.DeepEqual(listing.files, wantFiles) {
			t.Fatalf("Windows ReadDir walk files = %#v, want %#v", listing.files, wantFiles)
		}
	})

	t.Run("non-git POSIX file index invokes find via direct Args with StdoutOnly", func(t *testing.T) {
		drv := &fakeRemoteDriver{
			id:    "posix-ssh",
			kind:  env.DriverSSH,
			style: env.PathStylePOSIX,
			execFn: func(_ context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
				if len(req.Args) > 0 && req.Args[0] == "git" {
					return env.ExitStatus{Code: 128, HasCode: true}, nil
				}
				if len(req.Args) > 0 && req.Args[0] == "find" {
					_ = sink([]byte("./README.md\n./pkg/app.go\n./node_modules/x.js\n"))
					return env.ExitStatus{Code: 0, HasCode: true}, nil
				}
				return env.ExitStatus{Code: 1, HasCode: true}, nil
			},
		}
		listing, err := loadRemoteFileIndexListing(ctx, drv, "/srv/app")
		if err != nil {
			t.Fatalf("loadRemoteFileIndexListing(POSIX): %v", err)
		}
		if len(drv.execReqs) != 2 {
			t.Fatalf("exec count = %d, want 2 (git + find)", len(drv.execReqs))
		}
		for i, req := range drv.execReqs {
			if req.Command != "" || !req.StdoutOnly || len(req.Args) == 0 {
				t.Fatalf("req[%d] did not use direct Args + StdoutOnly: %#v", i, req)
			}
		}
		if drv.execReqs[1].Args[0] != "find" {
			t.Fatalf("second exec = %#v, want find", drv.execReqs[1].Args)
		}
		wantFiles := []string{"README.md", "pkg/app.go"}
		if !reflect.DeepEqual(listing.files, wantFiles) {
			t.Fatalf("POSIX find files = %#v, want %#v", listing.files, wantFiles)
		}
	})
}

func TestAuthorizeResourcePathInEnvAllowsSwitchedActiveEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	workerDir := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerDir); err == nil {
		workerDir = real
	}
	if err := os.WriteFile(filepath.Join(workerDir, "remote.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := projectTestService(t, localDir, agentDir)
	_, _ = startConnectedWorker(t, s, "worker-switch", workerDir)

	state, err := s.NewSession(ctx, NewSessionOptions{CWD: localDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Before switching, workerDir is NOT an authorized root on worker-switch.
	if _, _, err := s.authorizeResourcePathInEnv(ctx, "worker-switch", workerDir, true); !errors.Is(err, ErrResourceAccessDenied) {
		t.Fatalf("authorize before switch = %v, want ErrResourceAccessDenied", err)
	}

	// Switch the native session onto (worker-switch, workerDir).
	if _, err := s.Dispatch(ctx, state.SessionID, SwitchEnvironmentCommand{
		EnvironmentID: "worker-switch",
		CWD:           workerDir,
	}); err != nil {
		t.Fatalf("SwitchEnvironmentCommand: %v", err)
	}

	// After switching, (worker-switch, workerDir) MUST be authorized for FileTree / FileIndex / resources.
	if _, resolved, err := s.authorizeResourcePathInEnv(ctx, "worker-switch", workerDir, true); err != nil || resolved != workerDir {
		t.Fatalf("authorizeResourcePathInEnv after switch = (%q, %v), want (%q, nil)", resolved, err, workerDir)
	}
	listed, err := s.ListFiles(ctx, "worker-switch", workerDir)
	if err != nil || len(listed.Entries) != 1 || listed.Entries[0].Name != "remote.txt" {
		t.Fatalf("ListFiles after switch = (%#v, %v)", listed, err)
	}
	idx, err := s.QueryFileIndex(ctx, "worker-switch", workerDir, "remote")
	if err != nil || len(idx.Matches) != 1 || idx.Matches[0].Path != "remote.txt" {
		t.Fatalf("QueryFileIndex after switch = (%#v, %v)", idx, err)
	}
	// Header local directory remains authorized too.
	if _, err := s.authorizeResourcePath(localDir, true); err != nil {
		t.Fatalf("local header dir unexpectedly denied after switch: %v", err)
	}

	// Duplicate session ID branch in sessionResourceDirectoriesForEnv must still merge activeSessions (including switched ActiveEnvironment).
	dupA := filepath.Join(s.paths.AgentDir, "sessions", "--dup-a--")
	dupB := filepath.Join(s.paths.AgentDir, "sessions", "--dup-b--")
	for _, dir := range []string{dupA, dupB} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		header := `{"type":"session","version":3,"id":"dup-id-1","timestamp":"2026-01-01T00:00:00Z","cwd":` + `"` + localDir + `"}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, "2026-01-01T00-00-00-000Z_dup-id-1.jsonl"), []byte(header), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, resolved, err := s.authorizeResourcePathInEnv(ctx, "worker-switch", workerDir, true); err != nil || resolved != workerDir {
		t.Fatalf("authorizeResourcePathInEnv with duplicate session IDs = (%q, %v), want (%q, nil)", resolved, err, workerDir)
	}
}

func TestValidateCWDInEnvEmptyFallsBackToDefaultCWDAndHomeDir(t *testing.T) {
	ctx := context.Background()

	t.Run("prefers SnapshotInfo DefaultCWD without Ping", func(t *testing.T) {
		drv := &fakeRemoteDriver{
			id:    "ssh-1",
			kind:  env.DriverSSH,
			style: env.PathStylePOSIX,
			info: env.Info{
				ID:         "ssh-1",
				DefaultCWD: "/srv/project",
				HomeDir:    "/home/dev",
				Config:     env.Config{ID: "ssh-1", DefaultCWD: "/srv/project"},
			},
			fio: &fakeRemoteFileIO{
				statFn: func(_ context.Context, path string) (env.FileInfo, error) {
					if path == "/srv/project" {
						return env.FileInfo{Name: "project", Path: path, IsDir: true}, nil
					}
					return env.FileInfo{}, os.ErrNotExist
				},
			},
		}
		got, style, err := validateCWDWithDriver(ctx, "ssh-1", drv, "")
		if err != nil || got != "/srv/project" || style != env.PathStylePOSIX {
			t.Fatalf("validateCWDWithDriver = (%q, %q, %v)", got, style, err)
		}
		if drv.pingCalls != 0 {
			t.Fatalf("expected 0 Ping calls when DefaultCWD present, got %d", drv.pingCalls)
		}
	})

	t.Run("falls back to SnapshotInfo HomeDir without Ping", func(t *testing.T) {
		drv := &fakeRemoteDriver{
			id:    "ssh-2",
			kind:  env.DriverSSH,
			style: env.PathStylePOSIX,
			info: env.Info{
				ID:      "ssh-2",
				HomeDir: "/home/dev",
				Config:  env.Config{ID: "ssh-2"},
			},
			fio: &fakeRemoteFileIO{
				statFn: func(_ context.Context, path string) (env.FileInfo, error) {
					if path == "/home/dev" {
						return env.FileInfo{Name: "dev", Path: path, IsDir: true}, nil
					}
					return env.FileInfo{}, os.ErrNotExist
				},
			},
		}
		got, _, err := validateCWDWithDriver(ctx, "ssh-2", drv, "")
		if err != nil || got != "/home/dev" {
			t.Fatalf("validateCWDWithDriver(HomeDir) = (%q, %v)", got, err)
		}
		if drv.pingCalls != 0 {
			t.Fatalf("expected 0 Ping calls when HomeDir present, got %d", drv.pingCalls)
		}
	})

	t.Run("calls Ping to discover HomeDir when SnapshotInfo has neither", func(t *testing.T) {
		drv := &fakeRemoteDriver{
			id:       "ssh-3",
			kind:     env.DriverSSH,
			style:    env.PathStylePOSIX,
			info:     env.Info{ID: "ssh-3", Config: env.Config{ID: "ssh-3"}},
			pingInfo: env.Info{ID: "ssh-3", HomeDir: "/home/discovered"},
			fio: &fakeRemoteFileIO{
				statFn: func(_ context.Context, path string) (env.FileInfo, error) {
					if path == "/home/discovered" {
						return env.FileInfo{Name: "discovered", Path: path, IsDir: true}, nil
					}
					return env.FileInfo{}, os.ErrNotExist
				},
			},
		}
		got, _, err := validateCWDWithDriver(ctx, "ssh-3", drv, "")
		if err != nil || got != "/home/discovered" {
			t.Fatalf("validateCWDWithDriver(Ping) = (%q, %v)", got, err)
		}
		if drv.pingCalls != 1 {
			t.Fatalf("expected 1 Ping call, got %d", drv.pingCalls)
		}
	})

	t.Run("returns cwd is required when DefaultCWD and HomeDir remain empty", func(t *testing.T) {
		drv := &fakeRemoteDriver{
			id:       "ssh-4",
			kind:     env.DriverSSH,
			style:    env.PathStylePOSIX,
			info:     env.Info{ID: "ssh-4", Config: env.Config{ID: "ssh-4"}},
			pingInfo: env.Info{ID: "ssh-4"},
			fio:      &fakeRemoteFileIO{},
		}
		_, _, err := validateCWDWithDriver(ctx, "ssh-4", drv, "")
		if err == nil || !strings.Contains(err.Error(), "cwd is required") {
			t.Fatalf("error = %v, want cwd is required", err)
		}
		if drv.pingCalls != 1 {
			t.Fatalf("expected 1 Ping call, got %d", drv.pingCalls)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("end-to-end NewSession with empty CWD resolves remote DefaultCWD", func(t *testing.T) {
			localDir := t.TempDir()
			agentDir := filepath.Join(t.TempDir(), "agent")
			workerDir := t.TempDir()
			if real, err := filepath.EvalSymlinks(workerDir); err == nil {
				workerDir = real
			}
			s := projectTestService(t, localDir, agentDir)
			_, _ = startConnectedWorker(t, s, "worker-empty-cwd", workerDir)

			resolved, style, err := s.validateCWDInEnv(ctx, "worker-empty-cwd", "")
			if err != nil || resolved != workerDir || style != env.PathStylePOSIX {
				t.Fatalf("validateCWDInEnv(empty) = (%q, %q, %v), want %q", resolved, style, err, workerDir)
			}
			state, err := s.NewSession(ctx, NewSessionOptions{EnvironmentID: "worker-empty-cwd", CWD: ""})
			if err != nil || state.EnvironmentID != "worker-empty-cwd" || state.CWD != workerDir {
				t.Fatalf("NewSession(empty CWD) = (%#v, %v)", state, err)
			}
		})
	}
}

func TestACPRemoteForkAndDeleteKeepDeterministicScratchDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker ACP test")
	}
	ctx := t.Context()
	cwdLog := filepath.Join(t.TempDir(), "acp-cwd.log")
	t.Setenv("PI_ACP_FIXTURE_FORK", "yes")
	t.Setenv("PI_ACP_FIXTURE_DELETE", "yes")
	t.Setenv("PI_ACP_FIXTURE_CWD_LOG", cwdLog)

	s, _ := fixtureBackend(t)
	workerRoot := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerRoot); err == nil {
		workerRoot = real
	}
	_, _ = startConnectedWorker(t, s, "acp-worker-fork", workerRoot)

	wantScratch := s.acpScratchDir("acp-worker-fork", env.PathStylePOSIX, workerRoot)
	if !strings.Contains(wantScratch, env.EncodePathBucket("acp-worker-fork", env.PathStylePOSIX, workerRoot)) {
		t.Fatalf("acpScratchDir = %q, expected deterministic EncodePathBucket", wantScratch)
	}

	sourceState, err := s.NewSession(ctx, NewSessionOptions{
		Backend:       "opencode",
		EnvironmentID: "acp-worker-fork",
		CWD:           workerRoot,
	})
	if err != nil {
		t.Fatalf("NewSession(ACP remote): %v", err)
	}

	// Send one prompt so the session has a leaf entry to fork from.
	if _, err := s.Dispatch(ctx, sourceState.SessionID, PromptCommand{Message: "hello remote"}); err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	waitDeadline := time.Now().Add(5 * time.Second)
	var leafID string
	for time.Now().Before(waitDeadline) {
		snap, snapErr := s.SnapshotSession(sourceState.SessionID, "")
		if snapErr == nil && snap.LeafID != nil && *snap.LeafID != "" {
			if live, ok, _ := s.LiveState(sourceState.SessionID); ok && !live.IsPromptRunning {
				leafID = *snap.LeafID
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if leafID == "" {
		t.Fatal("timed out waiting for ACP prompt leaf")
	}

	// Fork the remote ACP session.
	rawFork, err := s.Dispatch(ctx, sourceState.SessionID, ForkCommand{EntryID: leafID})
	if err != nil {
		t.Fatalf("ForkCommand(ACP remote): %v", err)
	}
	forkRes, ok := rawFork.(ForkResult)
	if !ok || forkRes.SessionID == nil || *forkRes.SessionID == "" {
		t.Fatalf("ForkResult = %#v", rawFork)
	}
	forkedID := *forkRes.SessionID

	// Deleting the source session MUST NOT remove the shared scratch directory.
	if err := s.DeleteSession(ctx, sourceState.SessionID); err != nil {
		t.Fatalf("DeleteSession(source): %v", err)
	}
	if info, statErr := os.Stat(wantScratch); statErr != nil || !info.IsDir() {
		t.Fatalf("shared ACP scratch dir missing after deleting source session: %v", statErr)
	}

	// Detach and reload the forked session to force a fresh session/load.
	for _, m := range s.detachSessions(map[string]struct{}{forkedID: {}}) {
		_ = m.dispose(ctx)
	}
	if _, err := s.Dispatch(ctx, forkedID, GetStateCommand{}); err != nil {
		t.Fatalf("reload forked ACP session: %v", err)
	}

	// Verify session/new, session/fork, and session/load ALL received the identical deterministic scratch dir.
	rawLog, err := os.ReadFile(cwdLog)
	if err != nil {
		t.Fatalf("read cwd log: %v", err)
	}
	wantReal := wantScratch
	if real, err := filepath.EvalSymlinks(wantScratch); err == nil {
		wantReal = real
	}
	seenMethods := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		if line == "" {
			continue
		}
		method, gotCWD, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("malformed cwd log line: %q", line)
		}
		gotReal := gotCWD
		if real, err := filepath.EvalSymlinks(gotCWD); err == nil {
			gotReal = real
		}
		if gotReal != wantReal {
			t.Fatalf("%s received cwd = %q, want deterministic scratch dir %q", method, gotReal, wantReal)
		}
		seenMethods[method]++
	}
	for _, method := range []string{"session/new", "session/fork", "session/load"} {
		if seenMethods[method] == 0 {
			t.Fatalf("expected %s in ACP cwd log, got %v\nlog:\n%s", method, seenMethods, string(rawLog))
		}
	}
}

func TestExportSessionJSONLPreservesRemoteEnvironmentID(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	s := projectTestService(t, localDir, agentDir)

	// Remote session export preserves environmentId in v3 JSONL header.
	remoteCWD := "/srv/remote/export-repo"
	remoteDir, err := session.SessionDirForEnvAgentDir("worker-export", env.PathStylePOSIX, remoteCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	remoteMgr, err := session.CreateSessionManagerWithOptions(remoteCWD, remoteDir, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: "remote-export", EnvironmentID: "worker-export", PathStyle: env.PathStylePOSIX},
	})
	if err != nil {
		t.Fatal(err)
	}
	uMsg, _ := llm.NewUserTextMessage("export me", time.Now())
	if _, err := remoteMgr.AppendLLMMessage(ctx, uMsg); err != nil {
		t.Fatal(err)
	}
	tb, _ := llm.NewTextBlock("exported reply")
	aMsg, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	if _, err := remoteMgr.AppendLLMMessage(ctx, aMsg); err != nil {
		t.Fatal(err)
	}
	if err := remoteMgr.Close(); err != nil {
		t.Fatal(err)
	}

	remoteExport, err := s.ExportSessionJSONL(ctx, "remote-export")
	if err != nil {
		t.Fatalf("ExportSessionJSONL(remote): %v", err)
	}
	firstLine, _, _ := strings.Cut(string(remoteExport.JSONL), "\n")
	var remoteHeader map[string]any
	if err := json.Unmarshal([]byte(firstLine), &remoteHeader); err != nil {
		t.Fatalf("unmarshal remote header %q: %v", firstLine, err)
	}
	if remoteHeader["environmentId"] != "worker-export" || remoteHeader["cwd"] != remoteCWD {
		t.Fatalf("remote JSONL header = %#v", remoteHeader)
	}

	// Local session export omits environmentId for v3 compatibility.
	localSessDir, err := session.SessionDirForAgentDir(localDir, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	localMgr, err := session.CreateSessionManager(localDir, localSessDir, session.NewSessionOptions{ID: "local-export"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := localMgr.AppendLLMMessage(ctx, uMsg); err != nil {
		t.Fatal(err)
	}
	if _, err := localMgr.AppendLLMMessage(ctx, aMsg); err != nil {
		t.Fatal(err)
	}
	if err := localMgr.Close(); err != nil {
		t.Fatal(err)
	}

	localExport, err := s.ExportSessionJSONL(ctx, "local-export")
	if err != nil {
		t.Fatalf("ExportSessionJSONL(local): %v", err)
	}
	localFirstLine, _, _ := strings.Cut(string(localExport.JSONL), "\n")
	var localHeader map[string]any
	if err := json.Unmarshal([]byte(localFirstLine), &localHeader); err != nil {
		t.Fatalf("unmarshal local header %q: %v", localFirstLine, err)
	}
	if _, hasEnv := localHeader["environmentId"]; hasEnv {
		t.Fatalf("local JSONL header unexpectedly included environmentId: %#v", localHeader)
	}
}

func TestSwitchEnvironmentRecordsSourceAndControlWiring(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	docsDir := t.TempDir()
	workerDir := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerDir); err == nil {
		workerDir = real
	}
	if err := os.WriteFile(filepath.Join(docsDir, "environments.md"), []byte("# Environments\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := NewService(ServiceOptions{
		Context: ctx,
		Production: app.ProductionConfig{
			WorkingDir:  localDir,
			AgentDir:    agentDir,
			DocsDir:     docsDir,
			Environment: []string{},
		},
		DisableReaper: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })

	_, stopWorker := startConnectedWorker(t, s, "worker-wire", workerDir)

	state, err := s.NewSession(ctx, NewSessionOptions{CWD: localDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if state.ActiveEnvOffline {
		t.Fatalf("initial local state unexpectedly marked ActiveEnvOffline")
	}

	// 1. Dispatch SwitchEnvironmentCommand records source="user".
	if _, err := s.Dispatch(ctx, state.SessionID, SwitchEnvironmentCommand{
		EnvironmentID: "worker-wire",
		CWD:           workerDir,
	}); err != nil {
		t.Fatalf("Dispatch(SwitchEnvironmentCommand): %v", err)
	}

	// 2. ExecuteControl `env use` (via control.NewAgentSessionAccess) records source="agent".
	if _, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "use", env.LocalID, localDir}, "", nil); err != nil {
		t.Fatalf("ExecuteControl(env use): %v", err)
	}

	snap, err := s.SnapshotSession(state.SessionID, "")
	if err != nil {
		t.Fatalf("SnapshotSession: %v", err)
	}
	var sources []string
	for _, entry := range snap.Entries {
		if ch, ok := entry.EnvironmentChange(); ok {
			sources = append(sources, ch.EnvironmentID+":"+ch.Source)
		}
	}
	wantSources := []string{"worker-wire:user", "local:agent"}
	if !reflect.DeepEqual(sources, wantSources) {
		t.Fatalf("recorded EnvironmentChange sources = %v, want %v", sources, wantSources)
	}

	// 3. ExecuteControl `env list`, `env test`, `docs list`, and `session info` work cleanly;
	// removed `skill` subcommand is rejected.
	envListOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "list", "--json"}, "", nil)
	if err != nil || !strings.Contains(envListOut, `"worker-wire"`) || !strings.Contains(envListOut, `"local"`) {
		t.Fatalf("ExecuteControl(env list) = (%q, %v)", envListOut, err)
	}
	testOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "test", "worker-wire", "--json"}, "", nil)
	if err != nil || !strings.Contains(testOut, `"worker-wire"`) || !strings.Contains(testOut, `"online"`) {
		t.Fatalf("ExecuteControl(env test) = (%q, %v)", testOut, err)
	}
	docsOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"docs", "list"}, "", nil)
	if err != nil || !strings.Contains(docsOut, "environments.md") {
		t.Fatalf("ExecuteControl(docs list) = (%q, %v)", docsOut, err)
	}
	sessionInfoOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"session", "info", "--json"}, "", nil)
	if err != nil || !strings.Contains(sessionInfoOut, state.SessionID) {
		t.Fatalf("ExecuteControl(session info) = (%q, %v)", sessionInfoOut, err)
	}
	if _, err := s.ExecuteControl(ctx, state.SessionID, []string{"skill", "list"}, "", nil); err == nil {
		t.Fatal("ExecuteControl(skill list) unexpectedly succeeded after skill subcommand removal")
	}

	// 4. Switch onto worker-wire and verify State.ActiveEnvOffline flips true when worker disconnects!
	// Seed a user+assistant pair first so the session flushes to disk for the reopen check below.
	if managed, ok := s.active(state.SessionID); !ok || managed.manager() == nil {
		t.Fatal("expected active session manager")
	} else {
		seedUser, _ := llm.NewUserTextMessage("seed turn", time.Now())
		if _, err := managed.manager().AppendLLMMessage(ctx, seedUser); err != nil {
			t.Fatalf("AppendLLMMessage(user): %v", err)
		}
		seedText, _ := llm.NewTextBlock("seed reply")
		seedAssistant, _ := llm.NewAssistantTextMessage([]llm.TextBlock{seedText}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
		if _, err := managed.manager().AppendLLMMessage(ctx, seedAssistant); err != nil {
			t.Fatalf("AppendLLMMessage(assistant): %v", err)
		}
	}
	if _, err := s.Dispatch(ctx, state.SessionID, SwitchEnvironmentCommand{
		EnvironmentID: "worker-wire",
		CWD:           workerDir,
	}); err != nil {
		t.Fatalf("SwitchEnvironment(worker-wire): %v", err)
	}
	liveOnline, ok, err := s.LiveState(state.SessionID)
	if err != nil || !ok || liveOnline.ActiveEnvOffline || liveOnline.ActiveEnvironmentID != "worker-wire" {
		t.Fatalf("LiveState while worker online = (%+v, ok=%v, err=%v)", liveOnline, ok, err)
	}

	stopWorker()
	offlineDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(offlineDeadline) {
		if info, exists := s.GetEnvironment("worker-wire"); exists && info.Status == env.StatusOffline {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	liveOffline, ok, err := s.LiveState(state.SessionID)
	if err != nil || !ok || !liveOffline.ActiveEnvOffline {
		t.Fatalf("LiveState after worker disconnect = (%+v, ok=%v, err=%v), want ActiveEnvOffline=true", liveOffline, ok, err)
	}
	getStateRes, err := s.Dispatch(ctx, state.SessionID, GetStateCommand{})
	if err != nil {
		t.Fatalf("Dispatch(GetStateCommand): %v", err)
	}
	if gs, ok := getStateRes.(GetStateResult); !ok || !gs.State.ActiveEnvOffline {
		t.Fatalf("GetStateCommand after worker disconnect = %+v, want ActiveEnvOffline=true", getStateRes)
	}
	offlineSnap, err := s.SnapshotSession(state.SessionID, "")
	if err != nil || offlineSnap.LiveState == nil || !offlineSnap.LiveState.ActiveEnvOffline {
		t.Fatalf("SnapshotSession after worker disconnect = (%+v, err=%v), want LiveState.ActiveEnvOffline=true", offlineSnap.LiveState, err)
	}

	// Close service and reopen the persisted session (header=local, active=worker-wire offline):
	// openExisting MUST preserve active=worker-wire AND report ActiveEnvOffline=true!
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close service before reopen: %v", err)
	}
	reopenedSvc, err := NewService(ServiceOptions{
		Context: ctx,
		Production: app.ProductionConfig{
			WorkingDir:  localDir,
			AgentDir:    agentDir,
			DocsDir:     docsDir,
			Environment: []string{},
		},
		DisableReaper: true,
	})
	if err != nil {
		t.Fatalf("NewService(reopen): %v", err)
	}
	t.Cleanup(func() { _ = reopenedSvc.Close(context.Background()) })

	reopenedRes, err := reopenedSvc.Dispatch(ctx, state.SessionID, GetStateCommand{})
	if err != nil {
		t.Fatalf("reopen Dispatch(GetStateCommand): %v", err)
	}
	reopenedState := reopenedRes.(GetStateResult).State
	if reopenedState.EnvironmentID != env.LocalID ||
		reopenedState.ActiveEnvironmentID != "worker-wire" ||
		reopenedState.ActiveCWD != workerDir ||
		!reopenedState.ActiveEnvOffline {
		t.Fatalf("reopened state = %+v, want header=local active=(worker-wire, %q) ActiveEnvOffline=true", reopenedState, workerDir)
	}
	if _, err := reopenedSvc.Dispatch(ctx, state.SessionID, SwitchEnvironmentCommand{
		EnvironmentID: env.LocalID,
		CWD:           localDir,
	}); err != nil {
		t.Fatalf("recover SwitchEnvironment to local: %v", err)
	}
	recoveredState, ok, err := reopenedSvc.LiveState(state.SessionID)
	if err != nil || !ok || recoveredState.ActiveEnvOffline || recoveredState.ActiveEnvironmentID != env.LocalID {
		t.Fatalf("recovered LiveState = (%+v, ok=%v, err=%v)", recoveredState, ok, err)
	}

	// 5. Readonly (inactive) session disables `env use`.
	inactiveDir, err := session.SessionDirForAgentDir(localDir, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	inactiveMgr, err := session.CreateSessionManager(localDir, inactiveDir, session.NewSessionOptions{ID: "readonly-ctrl"})
	if err != nil {
		t.Fatal(err)
	}
	uMsg, _ := llm.NewUserTextMessage("hi", time.Now())
	_, _ = inactiveMgr.AppendLLMMessage(ctx, uMsg)
	tb, _ := llm.NewTextBlock("ok")
	aMsg, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	_, _ = inactiveMgr.AppendLLMMessage(ctx, aMsg)
	_ = inactiveMgr.Close()

	readonlyHelp, err := reopenedSvc.ExecuteControl(ctx, "readonly-ctrl", []string{"env", "--help"}, "", nil)
	if err != nil || strings.Contains(readonlyHelp, "env use") {
		t.Fatalf("readonly env --help should omit env use: (%q, %v)", readonlyHelp, err)
	}
	if _, err := reopenedSvc.ExecuteControl(ctx, "readonly-ctrl", []string{"env", "use", "worker-wire"}, "", nil); err == nil {
		t.Fatal("readonly session unexpectedly allowed env use")
	}
}

func TestRemoteWorkspaceSkillsListAndToggle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	workerDir := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerDir); err == nil {
		workerDir = real
	}
	remoteSkillPath := filepath.Join(workerDir, product.DirectoryName, "skills", "remote-review", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(remoteSkillPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(remoteSkillPath, skillDocument("remote-review", "Remote workspace skill", false), 0o600); err != nil {
		t.Fatal(err)
	}

	s := projectTestService(t, localDir, agentDir)
	_, _ = startConnectedWorker(t, s, "worker-skills", workerDir)

	// Untrusted remote project hides remote project skill.
	before, err := s.ListSkills(ctx, "worker-skills", workerDir)
	if err != nil {
		t.Fatalf("ListSkills(untrusted remote): %v", err)
	}
	if before.ProjectResourcesLoaded || skillNamed(before.Skills, "remote-review") != nil {
		t.Fatalf("untrusted remote skill leaked: %#v", before)
	}

	// Trust remote project -> skill is discovered.
	if _, err := s.TrustProject(ctx, "worker-skills", workerDir); err != nil {
		t.Fatalf("TrustProject(remote): %v", err)
	}
	after, err := s.ListSkills(ctx, "worker-skills", workerDir)
	if err != nil {
		t.Fatalf("ListSkills(trusted remote): %v", err)
	}
	sk := skillNamed(after.Skills, "remote-review")
	if !after.ProjectResourcesLoaded || sk == nil || sk.DisableModelInvocation {
		t.Fatalf("trusted remote skill = (%#v, loaded=%v)", sk, after.ProjectResourcesLoaded)
	}

	// Toggle DisableModelInvocation=true on remote skill via Worker FileIO.
	if err := s.SetSkillModelInvocation(ctx, "worker-skills", workerDir, sk.FilePath, true); err != nil {
		t.Fatalf("SetSkillModelInvocation(remote true): %v", err)
	}
	toggled, err := s.ListSkills(ctx, "worker-skills", workerDir)
	if err != nil {
		t.Fatalf("ListSkills after toggle: %v", err)
	}
	sk2 := skillNamed(toggled.Skills, "remote-review")
	if sk2 == nil || !sk2.DisableModelInvocation {
		t.Fatalf("remote skill toggle not persisted: %#v", sk2)
	}
	raw, err := os.ReadFile(remoteSkillPath)
	if err != nil || !strings.Contains(string(raw), "disable-model-invocation: true") {
		t.Fatalf("remote SKILL.md = (%q, %v)", string(raw), err)
	}

	// Toggle back to false.
	if err := s.SetSkillModelInvocation(ctx, "worker-skills", workerDir, sk.FilePath, false); err != nil {
		t.Fatalf("SetSkillModelInvocation(remote false): %v", err)
	}
	toggledBack, err := s.ListSkills(ctx, "worker-skills", workerDir)
	if err != nil {
		t.Fatalf("ListSkills after untoggle: %v", err)
	}
	if sk3 := skillNamed(toggledBack.Skills, "remote-review"); sk3 == nil || sk3.DisableModelInvocation {
		t.Fatalf("remote skill untoggle not persisted: %#v", sk3)
	}
}

func TestModelsAndUISettingsFallbackOnRemoteCWD(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	s := projectTestService(t, localDir, agentDir)

	if err := s.SetProviderAPIKey(ctx, "deepseek", "test-key"); err != nil {
		t.Fatalf("SetProviderAPIKey: %v", err)
	}

	for _, remoteCWD := range []string{"/nonexistent/remote/repo", `C:\Nonexistent\Remote\Repo`} {
		if _, err := s.ListModels(ctx, remoteCWD); err != nil {
			t.Fatalf("ListModels(%q) = %v", remoteCWD, err)
		}
		if _, err := s.GetUISettings(ctx, remoteCWD); err != nil {
			t.Fatalf("GetUISettings(%q) = %v", remoteCWD, err)
		}
		if ui, err := s.SetTheme(ctx, remoteCWD, "dark"); err != nil || ui.Theme != "dark" {
			t.Fatalf("SetTheme(%q) = (%#v, %v)", remoteCWD, ui, err)
		}
		if providers, err := s.ListModelProviders(ctx, remoteCWD); err != nil || len(providers) == 0 {
			t.Fatalf("ListModelProviders(%q) = (len=%d, %v)", remoteCWD, len(providers), err)
		}
		if models, err := s.ListProviderModels(ctx, remoteCWD, "deepseek"); err != nil || len(models) == 0 {
			t.Fatalf("ListProviderModels(%q) = (len=%d, %v)", remoteCWD, len(models), err)
		}
	}
}

func TestACPRemoteWorkspacePromptQuotingAppendSystemAndControl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker ACP test")
	}
	ctx := t.Context()
	capture := filepath.Join(t.TempDir(), "acp-env.json")
	t.Setenv("PI_ACP_FIXTURE_CAPTURE", capture)

	s, _ := fixtureBackend(t)
	workerBase := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerBase); err == nil {
		workerBase = real
	}
	// Remote workspace path containing spaces AND a single quote to test shell-quoting!
	workerRoot := filepath.Join(workerBase, "dev's remote repo")
	if err := os.MkdirAll(filepath.Join(workerRoot, product.DirectoryName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerRoot, product.DirectoryName, "APPEND_SYSTEM.md"), []byte("REMOTE_APPEND_MARKER"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.AgentDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.AgentDir(), "APPEND_SYSTEM.md"), []byte("CORE_GLOBAL_APPEND_MARKER"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stopWorker := startConnectedWorker(t, s, "acp-prompt-worker", workerBase)

	// Untrusted remote workspace: loads Core global APPEND_SYSTEM.md, NOT remote workspace APPEND_SYSTEM.md.
	untrustedExtra, err := s.loadExternalAppendSystemPrompt(ctx, "acp-prompt-worker", workerRoot, t.TempDir())
	if err != nil {
		t.Fatalf("loadExternalAppendSystemPrompt(untrusted): %v", err)
	}
	if untrustedExtra != "CORE_GLOBAL_APPEND_MARKER" {
		t.Fatalf("untrusted append = %q, want CORE_GLOBAL_APPEND_MARKER", untrustedExtra)
	}

	// Trust remote workspace -> ACP session loads remote workspace APPEND_SYSTEM.md!
	if _, err := s.TrustProject(ctx, "acp-prompt-worker", workerRoot); err != nil {
		t.Fatalf("TrustProject(acp remote): %v", err)
	}
	state, err := s.NewSession(ctx, NewSessionOptions{
		Backend:       "opencode",
		EnvironmentID: "acp-prompt-worker",
		CWD:           workerRoot,
	})
	if err != nil {
		t.Fatalf("NewSession(ACP remote): %v", err)
	}

	rawEnv, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	var envMap map[string]string
	if err := json.Unmarshal(rawEnv, &envMap); err != nil {
		t.Fatal(err)
	}
	var ocCfg struct{ Instructions []string }
	if err := json.Unmarshal([]byte(envMap["OPENCODE_CONFIG"]), &ocCfg); err != nil || len(ocCfg.Instructions) != 1 {
		t.Fatalf("opencode config = %q, %v", envMap["OPENCODE_CONFIG"], err)
	}
	promptBytes, err := os.ReadFile(ocCfg.Instructions[0])
	if err != nil {
		t.Fatal(err)
	}
	promptText := string(promptBytes)
	// IsRemoteWorkspace: true -> no self-contradiction.
	if strings.Contains(promptText, "Keep using your own native tools and workflows") {
		t.Fatalf("remote ACP prompt still contains contradictory local workflow instruction:\n%s", promptText)
	}
	if !strings.Contains(promptText, "targets a remote execution environment") {
		t.Fatalf("remote ACP prompt missing remote workspace preamble:\n%s", promptText)
	}
	// Remote APPEND_SYSTEM.md loaded from remote workspace!
	if !strings.Contains(promptText, "REMOTE_APPEND_MARKER") {
		t.Fatalf("remote ACP prompt missing trusted remote APPEND_SYSTEM.md:\n%s", promptText)
	}
	// Properly shell-quoted --cwd for path with spaces and single quote + env test command!
	wantQuoted := "--cwd " + shellSingleQuote(workerRoot)
	if !strings.Contains(promptText, wantQuoted) {
		t.Fatalf("remote ACP prompt missing shell-quoted %q:\n%s", wantQuoted, promptText)
	}
	if !strings.Contains(promptText, `env test acp-prompt-worker`) {
		t.Fatalf("remote ACP prompt missing env test command:\n%s", promptText)
	}

	// External ACP ExecuteControl checks:
	// 1. env test <worker> works via wired TestEnvironment.
	testOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "test", "acp-prompt-worker", "--json"}, "", nil)
	if err != nil || !strings.Contains(testOut, `"acp-prompt-worker"`) {
		t.Fatalf("ACP ExecuteControl(env test) = (%q, %v)", testOut, err)
	}
	// 2. DisableEnvSwitch hides `use` and rejects `env use`.
	helpOut, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "--help"}, "", nil)
	if err != nil || strings.Contains(helpOut, "env use") {
		t.Fatalf("ACP env --help should omit env use:\n%s (err=%v)", helpOut, err)
	}
	if _, err := s.ExecuteControl(ctx, state.SessionID, []string{"env", "use", "local"}, "", nil); err == nil {
		t.Fatal("ACP session unexpectedly allowed env use")
	}
	// 3. Context status returns consistent English error.
	if _, err := s.ExecuteControl(ctx, state.SessionID, []string{"session", "context", "status"}, "", nil); err == nil || !strings.Contains(err.Error(), "external ACP sessions do not support") {
		t.Fatalf("ACP session context status error = %v, want English unsupported message", err)
	}

	// Stop worker -> offline graceful degradation loads Core global APPEND_SYSTEM.md without error
	// and LiveState reports ActiveEnvOffline=true.
	stopWorker()
	offlineDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(offlineDeadline) {
		if info, ok := s.GetEnvironment("acp-prompt-worker"); ok && info.Status == env.StatusOffline {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if liveState, ok, err := s.LiveState(state.SessionID); err != nil || !ok || !liveState.ActiveEnvOffline {
		t.Fatalf("ACP LiveState after worker stop = (%+v, ok=%v, err=%v), want ActiveEnvOffline=true", liveState, ok, err)
	}
	offlineExtra, err := s.loadExternalAppendSystemPrompt(ctx, "acp-prompt-worker", workerRoot, t.TempDir())
	if err != nil {
		t.Fatalf("loadExternalAppendSystemPrompt(offline): %v", err)
	}
	if offlineExtra != "CORE_GLOBAL_APPEND_MARKER" {
		t.Fatalf("offline degraded append = %q, want CORE_GLOBAL_APPEND_MARKER", offlineExtra)
	}
}

func TestOpenFileLocalReturnsReadSeekerAndConcurrentPairingTokens(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	s := projectTestService(t, localDir, agentDir)

	filePath := filepath.Join(localDir, "seekable.bin")
	if err := os.WriteFile(filePath, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, res, err := s.OpenFile(ctx, "", filePath)
	if err != nil {
		t.Fatalf("OpenFile(local): %v", err)
	}
	defer rc.Close()
	if !res.IsFile || res.Size != 10 {
		t.Fatalf("OpenFile resource = %#v", res)
	}
	seeker, ok := rc.(io.ReadSeeker)
	if !ok {
		t.Fatalf("local OpenFile reader %T does not implement io.ReadSeeker", rc)
	}
	if _, err := seeker.Seek(6, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	tail, err := io.ReadAll(seeker)
	if err != nil || string(tail) != "6789" {
		t.Fatalf("seeked read = (%q, %v), want 6789", string(tail), err)
	}

	// Concurrent rotations stay race-free and preserve the initial metadata.
	if _, _, err := s.CreateWorkerPairingToken(ctx, env.Config{ID: "race-worker", Name: "Race Worker", DefaultCWD: "/srv/race"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok, info, err := s.RotateWorkerToken(ctx, "race-worker")
			if err != nil {
				errs <- err
				return
			}
			if tok == "" || !info.Config.HasToken() || (info.Config.Worker != nil && info.Config.Worker.TokenHash != "") {
				errs <- errors.New("unexpected pairing token info")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent RotateWorkerToken error: %v", err)
	}
	info, ok := s.GetEnvironment("race-worker")
	if !ok || !info.Config.HasToken() || info.DefaultCWD != "/srv/race" {
		t.Fatalf("race-worker final info = (%#v, %v)", info, ok)
	}
}

func TestResourceWritesAreScopedAndWaitingIsCancellable(t *testing.T) {
	cwd := t.TempDir()
	s := projectTestService(t, cwd, t.TempDir())
	release, err := s.lockResources(t.Context(), "remote")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := s.SaveUploads(ctx, env.LocalID, cwd, []UploadFile{{Name: "independent", Data: []byte("ok")}}, UploadConflictError); err != nil {
		t.Fatal(err)
	}
	wait, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer stop()
	if _, err := s.lockResources(wait, "remote"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same-environment waiter: %v", err)
	}
}
