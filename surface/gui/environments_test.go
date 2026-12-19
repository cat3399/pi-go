package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	coreapp "github.com/cat3399/pi-go/internal/app"
	coreapplication "github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/surfacewire"
)

func runGUITestGit(t *testing.T, cwd string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", cwd}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestGUIBridgeEnvironmentsWorkspaceForkAndRemoteDownload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	localDir := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	workerRoot := t.TempDir()
	if real, err := filepath.EvalSymlinks(workerRoot); err == nil {
		workerRoot = real
	}
	workerDir := filepath.Join(workerRoot, "repo")
	if err := os.MkdirAll(workerDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(workerDir, "hello.txt"), []byte("hello remote\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(workerDir, ".pi-go", "skills", "gui-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("---\nname: gui-skill\ndescription: GUI test\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGUITestGit(t, workerDir, "init", "-b", "main")
	runGUITestGit(t, workerDir, "add", "hello.txt")
	runGUITestGit(t, workerDir, "-c", "user.name=Pi Test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(workerDir, "hello.txt"), []byte("hello remote\nupdated\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	config := coreapp.ProductionConfig{WorkingDir: localDir, AgentDir: agentDir, Environment: []string{}}
	service, err := coreapplication.NewService(coreapplication.ServiceOptions{
		Context:       context.Background(),
		Production:    config,
		DisableReaper: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close(context.Background()) })

	bridge := NewGUIBridge(config, "", "test")
	bridge.local = service

	// 1. Environment CRUD & Test via GUIBridge.
	initialEnvs, err := bridge.ListEnvironments()
	if err != nil || len(initialEnvs) != 1 || initialEnvs[0].ID != env.LocalID {
		t.Fatalf("ListEnvironments = (%#v, %v)", initialEnvs, err)
	}
	savedSSH, err := bridge.SaveEnvironment(env.Config{
		ID:     "gui-ssh",
		Name:   "GUI SSH",
		Driver: env.DriverSSH,
		SSH:    &env.SSHConfig{Host: "192.0.2.20", User: "dev"},
	})
	if err != nil || savedSSH.ID != "gui-ssh" || savedSSH.Status != env.StatusReady {
		t.Fatalf("SaveEnvironment = (%#v, %v)", savedSSH, err)
	}
	if err := bridge.DeleteEnvironment("gui-ssh"); err != nil {
		t.Fatalf("DeleteEnvironment: %v", err)
	}
	localTested, err := bridge.TestEnvironment(env.LocalID)
	if err != nil || localTested.Status != env.StatusOnline {
		t.Fatalf("TestEnvironment(local) = (%#v, %v)", localTested, err)
	}
	cfgTested, err := bridge.TestEnvironmentConfig(env.Config{ID: env.LocalID, Driver: env.DriverLocal})
	if err != nil || cfgTested.Status != env.StatusOnline {
		t.Fatalf("TestEnvironmentConfig(local) = (%#v, %v)", cfgTested, err)
	}

	// 2. CreateWorkerPairingToken & connect worker over WS.
	paired, err := bridge.CreateWorkerPairingToken(env.Config{
		ID:         "gui-worker",
		Name:       "GUI Worker",
		DefaultCWD: workerDir,
		Worker:     &env.WorkerConfig{AllowedRoots: []string{workerRoot}},
	})
	if err != nil || paired.Token == "" || paired.Environment.ID != "gui-worker" {
		t.Fatalf("CreateWorkerPairingToken = (%#v, %v)", paired, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", service.EnvManager().AcceptWorkerWebSocket)
	wsSrv := httptest.NewServer(mux)
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/ws"
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connected := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       wsURL,
			Token:        paired.Token,
			ID:           "gui-worker",
			Name:         "GUI Worker",
			DefaultCWD:   workerDir,
			AllowedRoots: []string{workerRoot},
			Once:         true,
			OnConnected: func() {
				select {
				case connected <- struct{}{}:
				default:
				}
			},
		})
	}()
	t.Cleanup(func() {
		cancelWorker()
		wsSrv.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("gui worker did not connect")
	}

	// 3. Env-aware workspace bridge methods.
	browsed, err := bridge.BrowseDirectories("gui-worker", workerDir)
	if err != nil || browsed.Path != workerDir {
		t.Fatalf("BrowseDirectories = (%#v, %v)", browsed, err)
	}
	addedProj, err := bridge.AddProject("gui-worker", workerDir)
	if err != nil || addedProj.EnvironmentID != "gui-worker" || addedProj.Path != workerDir {
		t.Fatalf("AddProject = (%#v, %v)", addedProj, err)
	}
	trustBefore, err := bridge.ProjectTrust("gui-worker", workerDir)
	if err != nil || !trustBefore.RequiresTrust || trustBefore.Trusted {
		t.Fatalf("ProjectTrust before = (%#v, %v)", trustBefore, err)
	}
	trustAfter, err := bridge.TrustProject("gui-worker", workerDir)
	if err != nil || !trustAfter.Trusted {
		t.Fatalf("TrustProject = (%#v, %v)", trustAfter, err)
	}

	// Skills list & toggle in remote env (and JSON camelCase contract).
	skillsBefore, err := bridge.ListSkills("gui-worker", workerDir)
	if err != nil || !skillsBefore.ProjectResourcesLoaded {
		t.Fatalf("ListSkills(gui-worker) = (%#v, %v)", skillsBefore, err)
	}
	var guiSkillPath string
	for _, sk := range skillsBefore.Skills {
		if sk.Name == "gui-skill" {
			guiSkillPath = sk.FilePath
			if sk.DisableModelInvocation {
				t.Fatalf("expected gui-skill disableModelInvocation=false initially: %#v", sk)
			}
			break
		}
	}
	if guiSkillPath == "" {
		t.Fatalf("ListSkills(gui-worker) missing gui-skill: %#v", skillsBefore)
	}
	encodedSkills, err := json.Marshal(skillsBefore)
	if err != nil || !strings.Contains(string(encodedSkills), `"projectResourcesLoaded":true`) || !strings.Contains(string(encodedSkills), `"disableModelInvocation":false`) {
		t.Fatalf("SkillsView JSON = %s (%v)", encodedSkills, err)
	}
	if err := bridge.SetSkillModelInvocation("gui-worker", workerDir, guiSkillPath, true); err != nil {
		t.Fatalf("SetSkillModelInvocation(true): %v", err)
	}
	skillsAfter, err := bridge.ListSkills("gui-worker", workerDir)
	if err != nil {
		t.Fatalf("ListSkills after toggle: %v", err)
	}
	toggled := false
	for _, sk := range skillsAfter.Skills {
		if sk.Name == "gui-skill" && sk.DisableModelInvocation {
			toggled = true
			break
		}
	}
	if !toggled {
		t.Fatalf("gui-skill was not toggled in ListSkills: %#v", skillsAfter)
	}
	if _, err := bridge.ListSkills(env.LocalID, localDir); err != nil {
		t.Fatalf("ListSkills(local): %v", err)
	}

	listed, err := bridge.ListFiles("gui-worker", workerDir)
	if err != nil || len(listed.Entries) == 0 {
		t.Fatalf("ListFiles = (%#v, %v)", listed, err)
	}
	helloPath := filepath.Join(workerDir, "hello.txt")
	preview, err := bridge.PreviewFile("gui-worker", helloPath)
	if err != nil || preview.EnvironmentID != "gui-worker" || !strings.Contains(preview.Content, "updated") {
		t.Fatalf("PreviewFile = (%#v, %v)", preview, err)
	}

	// InspectUploadTargets, UploadFiles, DeleteFile.
	insp, err := bridge.InspectUploadTargets("gui-worker", workerDir, []string{"hello.txt", "new.txt"})
	if err != nil || len(insp.Conflicts) != 1 || insp.Conflicts[0] != "hello.txt" {
		t.Fatalf("InspectUploadTargets = (%#v, %v)", insp, err)
	}
	encodedFiles, err := json.Marshal([]encodedUploadFile{{
		Name: "new.txt",
		Data: base64.StdEncoding.EncodeToString([]byte("uploaded via gui")),
	}})
	if err != nil {
		t.Fatal(err)
	}
	upRes, err := bridge.UploadFiles("gui-worker", workerDir, string(encodedFiles), string(coreapplication.UploadConflictError))
	if err != nil || len(upRes.Uploaded) != 1 || upRes.Uploaded[0] != "new.txt" {
		t.Fatalf("UploadFiles = (%#v, %v)", upRes, err)
	}
	if err := bridge.DeleteFile("gui-worker", filepath.Join(workerDir, "new.txt")); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}

	// File index, Git status/diff, Worktrees in env.
	idx, err := bridge.QueryFileIndex("gui-worker", workerDir, "hello")
	if err != nil || !idx.HasQuery || len(idx.Matches) == 0 {
		t.Fatalf("QueryFileIndex = (%#v, %v)", idx, err)
	}
	gitSt, err := bridge.GetGitStatus("gui-worker", workerDir)
	if err != nil || !gitSt.IsGitRepository || len(gitSt.Files) == 0 {
		t.Fatalf("GetGitStatus = (%#v, %v)", gitSt, err)
	}
	gitDiff, err := bridge.GetGitFileDiff("gui-worker", workerDir, helloPath)
	if err != nil || !gitDiff.Supported || !strings.Contains(gitDiff.Patch, "updated") {
		t.Fatalf("GetGitFileDiff = (%#v, %v)", gitDiff, err)
	}
	wtList, err := bridge.ListWorktrees("gui-worker", workerDir)
	if err != nil || !wtList.IsGit || len(wtList.Worktrees) == 0 {
		t.Fatalf("ListWorktrees = (%#v, %v)", wtList, err)
	}
	wtCreated, err := bridge.AddWorktree("gui-worker", workerDir, "gui-wt")
	if err != nil || wtCreated.Path == "" {
		t.Fatalf("AddWorktree = (%#v, %v)", wtCreated, err)
	}
	if err := bridge.RemoveWorktree("gui-worker", workerDir, wtCreated.Path, true); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}

	// Download via OpenFile (zero direct os.Open!).
	destPath := filepath.Join(t.TempDir(), "downloaded.txt")
	if err := bridge.downloadEnvFileToDestination("gui-worker", helloPath, destPath); err != nil {
		t.Fatalf("downloadEnvFileToDestination: %v", err)
	}
	downloadedBytes, err := os.ReadFile(destPath)
	if err != nil || string(downloadedBytes) != "hello remote\nupdated\n" {
		t.Fatalf("downloaded bytes = (%q, %v)", string(downloadedBytes), err)
	}

	// 4. CreateSession with EnvironmentID & ForkSessionTo from offline env onto gui-worker.
	created, err := bridge.CreateSession(surfacewire.CreateSessionRequest{
		EnvironmentID: "gui-worker",
		CWD:           workerDir,
	})
	if err != nil || created.SessionID == "" || created.EnvironmentID != "gui-worker" {
		t.Fatalf("CreateSession(gui-worker) = (%#v, %v)", created, err)
	}

	deadCWD := "/nonexistent/offline-gui/project"
	deadDir, err := session.SessionDirForEnvAgentDir("dead-gui-env", env.PathStylePOSIX, deadCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	deadMgr, err := session.CreateSessionManagerWithOptions(deadCWD, deadDir, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: "offline-gui-src", EnvironmentID: "dead-gui-env", PathStyle: env.PathStylePOSIX},
	})
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := llm.NewUserTextMessage("hi", time.Now())
	if _, err := deadMgr.AppendLLMMessage(context.Background(), u1); err != nil {
		t.Fatal(err)
	}
	tb, _ := llm.NewTextBlock("hello from dead env")
	a1, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	e2, err := deadMgr.AppendLLMMessage(context.Background(), a1)
	if err != nil {
		t.Fatal(err)
	}
	if err := deadMgr.Close(); err != nil {
		t.Fatal(err)
	}

	forked, err := bridge.ForkSessionTo("offline-gui-src", e2.ID(), "gui-worker", workerDir)
	if err != nil || forked.SessionID == "" || forked.SessionID == "offline-gui-src" || forked.EnvironmentID != "gui-worker" {
		t.Fatalf("ForkSessionTo = (%#v, %v)", forked, err)
	}

	if err := bridge.RemoveProject("gui-worker", workerDir); err != nil {
		t.Fatalf("RemoveProject: %v", err)
	}
}
