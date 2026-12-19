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

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", s.AcceptWorkerWebSocket)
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

	stop := func() {
		cancelWorker()
		srv.Close()
		select {
		case <-workerDone:
		case <-time.After(3 * time.Second):
		}
	}
	t.Cleanup(stop)
	return token, stop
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
	token2, rotatedInfo, err := s.CreateWorkerPairingToken(ctx, env.Config{ID: "gpu-box"})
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

	// 1. BrowseDirectoriesInEnv
	browsed, err := s.BrowseDirectoriesInEnv(ctx, "worker-1", "")
	if err != nil {
		t.Fatalf("BrowseDirectoriesInEnv: %v", err)
	}
	if browsed.Path != workerBase || len(browsed.Directories) != 2 {
		t.Fatalf("browsed = %#v", browsed)
	}

	// Before adding project, ListFilesInEnv on repoDir is denied.
	if _, err := s.ListFilesInEnv(ctx, "worker-1", repoDir); !errors.Is(err, ErrResourceAccessDenied) {
		t.Fatalf("unauthorized ListFilesInEnv = %v, want ErrResourceAccessDenied", err)
	}

	// 2. AddProjectInEnv authorizes repoDir and plainDir on worker-1.
	added, err := s.AddProjectInEnv(ctx, "worker-1", repoDir)
	if err != nil {
		t.Fatalf("AddProjectInEnv(repo): %v", err)
	}
	if added.EnvironmentID != "worker-1" || added.Path != repoDir {
		t.Fatalf("added = %#v", added)
	}
	if _, err := s.AddProjectInEnv(ctx, "worker-1", plainDir); err != nil {
		t.Fatalf("AddProjectInEnv(plain): %v", err)
	}

	// 3. ListFilesInEnv (single bulk ReadDir, excludes .git)
	listed, err := s.ListFilesInEnv(ctx, "worker-1", repoDir)
	if err != nil {
		t.Fatalf("ListFilesInEnv: %v", err)
	}
	foundNames := map[string]bool{}
	for _, e := range listed.Entries {
		foundNames[e.Name] = true
		if e.Name == ".git" {
			t.Fatal("ListFilesInEnv leaked ignored .git directory")
		}
	}
	if !foundNames["README.md"] || !foundNames["sub"] || !foundNames["untracked.txt"] {
		t.Fatalf("ListFilesInEnv entries = %#v", listed.Entries)
	}

	// 4. ResolveFileInEnv & OpenFileInEnv
	res, err := s.ResolveFileInEnv(ctx, "worker-1", filepath.Join(repoDir, "README.md"), "")
	if err != nil || !res.IsFile || res.Name != "README.md" {
		t.Fatalf("ResolveFileInEnv = (%#v, %v)", res, err)
	}
	rc, openRes, err := s.OpenFileInEnv(ctx, "worker-1", filepath.Join(repoDir, "README.md"))
	if err != nil {
		t.Fatalf("OpenFileInEnv: %v", err)
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(raw) != "hello world\nsecond line\n" || !openRes.IsFile {
		t.Fatalf("OpenFileInEnv content=%q res=%#v err=%v", string(raw), openRes, err)
	}
	if _, _, err := s.OpenFileInEnv(ctx, "worker-1", repoDir); !errors.Is(err, ErrNotFile) {
		t.Fatalf("OpenFileInEnv(dir) = %v, want ErrNotFile", err)
	}

	// 5. InspectUploadTargetsInEnv, SaveUploadsInEnv, DeleteFileInEnv
	inspect, err := s.InspectUploadTargetsInEnv(ctx, "worker-1", repoDir, []string{"README.md", "fresh.txt", "sub"})
	if err != nil {
		t.Fatalf("InspectUploadTargetsInEnv: %v", err)
	}
	if len(inspect.Conflicts) != 2 || len(inspect.NonReplaceable) != 1 || inspect.NonReplaceable[0] != "sub" {
		t.Fatalf("inspect = %#v", inspect)
	}
	upRes, err := s.SaveUploadsInEnv(ctx, "worker-1", repoDir, []UploadFile{
		{Name: "uploaded.txt", Data: []byte("uploaded body")},
	}, UploadConflictError)
	if err != nil || len(upRes.Uploaded) != 1 || upRes.Uploaded[0] != "uploaded.txt" {
		t.Fatalf("SaveUploadsInEnv = (%#v, %v)", upRes, err)
	}
	if err := s.DeleteFileInEnv(ctx, "worker-1", repoDir); !errors.Is(err, ErrResourceAccessDenied) {
		t.Fatalf("DeleteFileInEnv(unauthorized parent of root) = %v, want ErrResourceAccessDenied", err)
	}
	protectedSub := filepath.Join(repoDir, "protected-root")
	if err := os.MkdirAll(protectedSub, 0o755); err != nil {
		t.Fatal(err)
	}
	s.allowResourceRootInEnv("worker-1", env.PathStylePOSIX, protectedSub)
	if err := s.DeleteFileInEnv(ctx, "worker-1", protectedSub); !errors.Is(err, ErrProtectedResourceRoot) {
		t.Fatalf("DeleteFileInEnv(nested protected root) = %v, want ErrProtectedResourceRoot", err)
	}
	if err := s.DeleteFileInEnv(ctx, "worker-1", filepath.Join(repoDir, "uploaded.txt")); err != nil {
		t.Fatalf("DeleteFileInEnv(uploaded.txt): %v", err)
	}

	// 6. QueryFileIndexInEnv (git + non-git find fallback)
	gitIdx, err := s.QueryFileIndexInEnv(ctx, "worker-1", repoDir, "app.go")
	if err != nil || !gitIdx.HasQuery || len(gitIdx.Matches) == 0 || gitIdx.Matches[0].Path != "sub/app.go" {
		t.Fatalf("QueryFileIndexInEnv(git) = (%#v, %v)", gitIdx, err)
	}
	plainIdx, err := s.QueryFileIndexInEnv(ctx, "worker-1", plainDir, "")
	if err != nil || len(plainIdx.Files) != 1 || plainIdx.Files[0] != "nested/notes.txt" {
		t.Fatalf("QueryFileIndexInEnv(plain find) = (%#v, %v)", plainIdx, err)
	}

	// 7. GetGitStatusInEnv & GetGitFileDiffInEnv
	gitStatus, err := s.GetGitStatusInEnv(ctx, "worker-1", repoDir)
	if err != nil || !gitStatus.IsGitRepository || gitStatus.RepositoryRoot == nil {
		t.Fatalf("GetGitStatusInEnv = (%#v, %v)", gitStatus, err)
	}
	// Non-local skips untracked line counting, so Additions only reflects tracked diff (+1 line in README.md).
	if gitStatus.Additions != 1 || gitStatus.Deletions != 0 {
		t.Fatalf("expected tracked-only additions=1 deletions=0 on non-local, got %+v", gitStatus)
	}
	modDiff, err := s.GetGitFileDiffInEnv(ctx, "worker-1", repoDir, filepath.Join(repoDir, "README.md"))
	if err != nil || !modDiff.Supported || modDiff.Status != GitStatusModified || !strings.Contains(modDiff.Patch, "+second line") {
		t.Fatalf("GetGitFileDiffInEnv(modified) = (%#v, %v)", modDiff, err)
	}
	untrackedDiff, err := s.GetGitFileDiffInEnv(ctx, "worker-1", repoDir, filepath.Join(repoDir, "untracked.txt"))
	if err != nil || !untrackedDiff.Supported || untrackedDiff.Status != GitStatusUntracked || !strings.Contains(untrackedDiff.Patch, "+new line 1") {
		t.Fatalf("GetGitFileDiffInEnv(untracked) = (%#v, %v)", untrackedDiff, err)
	}

	// 8. Worktrees in remote env
	wtList, err := s.ListWorktreesInEnv(ctx, "worker-1", repoDir)
	if err != nil || !wtList.IsGit || !wtList.IsTopLevel || len(wtList.Worktrees) != 1 {
		t.Fatalf("ListWorktreesInEnv = (%#v, %v)", wtList, err)
	}
	createdWT, err := s.AddWorktreeInEnv(ctx, "worker-1", repoDir, "feature/remote-wt")
	if err != nil {
		t.Fatalf("AddWorktreeInEnv: %v", err)
	}
	wtList2, err := s.ListWorktreesInEnv(ctx, "worker-1", repoDir)
	if err != nil || len(wtList2.Worktrees) != 2 {
		t.Fatalf("ListWorktreesInEnv after add = (%#v, %v)", wtList2, err)
	}
	if err := s.RemoveWorktreeInEnv(ctx, "worker-1", repoDir, createdWT.Path, true); err != nil {
		t.Fatalf("RemoveWorktreeInEnv: %v", err)
	}

	// 9. ProjectTrustInEnv & TrustProjectInEnv
	trustBefore, err := s.ProjectTrustInEnv(ctx, "worker-1", repoDir)
	if err != nil || !trustBefore.RequiresTrust || trustBefore.Trusted {
		t.Fatalf("ProjectTrustInEnv before = (%#v, %v)", trustBefore, err)
	}
	trustAfter, err := s.TrustProjectInEnv(ctx, "worker-1", repoDir)
	if err != nil || !trustAfter.RequiresTrust || !trustAfter.Trusted {
		t.Fatalf("TrustProjectInEnv = (%#v, %v)", trustAfter, err)
	}
	trustReload, err := s.ProjectTrustInEnv(ctx, "worker-1", repoDir)
	if err != nil || !trustReload.RequiresTrust || !trustReload.Trusted {
		t.Fatalf("ProjectTrustInEnv after = (%#v, %v)", trustReload, err)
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

	// RemoveProjectInEnv on offline remote env removes ONLY remote project.
	if err := s.RemoveProjectInEnv(ctx, "offline-box", sharedPath); err != nil {
		t.Fatalf("RemoveProjectInEnv(offline): %v", err)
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
func (f *fakeRemoteFileIO) WriteAtomic(context.Context, string, io.Reader, fs.FileMode) error {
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
	listed, err := s.ListFilesInEnv(ctx, "worker-switch", workerDir)
	if err != nil || len(listed.Entries) != 1 || listed.Entries[0].Name != "remote.txt" {
		t.Fatalf("ListFilesInEnv after switch = (%#v, %v)", listed, err)
	}
	idx, err := s.QueryFileIndexInEnv(ctx, "worker-switch", workerDir, "remote")
	if err != nil || len(idx.Matches) != 1 || idx.Matches[0].Path != "remote.txt" {
		t.Fatalf("QueryFileIndexInEnv after switch = (%#v, %v)", idx, err)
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
