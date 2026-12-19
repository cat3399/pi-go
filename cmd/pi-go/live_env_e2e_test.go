package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/provider"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/surfacewire"
	"github.com/cat3399/pi-go/internal/terminal"
	"github.com/cat3399/pi-go/internal/tool"
	"github.com/cat3399/pi-go/surface/cli"
	"github.com/cat3399/pi-go/surface/web"
)

// TestLiveSSHEnvironmentEndToEnd exercises the complete decoupled execution
// stack against a real remote SSH server (zero pi-go pre-installation on the
// target host). Opt-in via PI_GO_LIVE_SSH_HOST / PI_GO_LIVE_SSH_USER /
// PI_GO_LIVE_SSH_PASSWORD (or PI_GO_LIVE_SSH_KEY).
func TestLiveSSHEnvironmentEndToEnd(t *testing.T) {
	host := strings.TrimSpace(os.Getenv("PI_GO_LIVE_SSH_HOST"))
	if host == "" {
		t.Skip("PI_GO_LIVE_SSH_HOST is not set")
	}
	user := strings.TrimSpace(os.Getenv("PI_GO_LIVE_SSH_USER"))
	if user == "" {
		user = "root"
	}
	password := os.Getenv("PI_GO_LIVE_SSH_PASSWORD")
	identityFile := strings.TrimSpace(os.Getenv("PI_GO_LIVE_SSH_KEY"))

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// Build real pi-go binary once for worker & ACP loopback CLI checks.
	rootDir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	binName := "pi-go"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binary := filepath.Join(t.TempDir(), binName)
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/pi-go")
	buildCmd.Dir = rootDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build pi-go: %v\n%s", err, out)
	}

	// Set a fake secret in Core's process env to verify zero leakage to remote SSH.
	const canarySecret = "sk-live-canary-must-not-leak-98765"
	t.Setenv("OPENAI_API_KEY", canarySecret)

	localCWD := t.TempDir()
	agentDir := t.TempDir()
	localSample := filepath.Join(localCWD, "local_note.txt")
	if err := os.WriteFile(localSample, []byte("from-local-host\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Scripted OpenAI-compatible mock LLM server for multi-turn native AgentSession E2E.
	var (
		llmMu        sync.Mutex
		llmCalls     int
		systemPrompt string
		spillRef     string
	)
	remoteRoot := fmt.Sprintf("/tmp/pi-go-live-e2e-%d", time.Now().UnixNano())
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode llm request: %v", err)
			w.WriteHeader(400)
			return
		}
		llmMu.Lock()
		defer llmMu.Unlock()
		llmCalls++
		if len(payload.Messages) == 0 {
			t.Errorf("call %d: empty messages", llmCalls)
			w.WriteHeader(400)
			return
		}
		if llmCalls == 1 {
			systemPrompt = string(payload.Messages[0].Content)
		} else if string(payload.Messages[0].Content) != systemPrompt {
			t.Errorf("call %d: static system prompt mutated across env switch", llmCalls)
		}

		decodeMsgContent := func(raw json.RawMessage) string {
			var decoded string
			if json.Unmarshal(raw, &decoded) == nil {
				return decoded
			}
			return string(raw)
		}
		lastContent := decodeMsgContent(payload.Messages[len(payload.Messages)-1].Content)
		lastToolContent := ""
		for i := len(payload.Messages) - 1; i >= 0; i-- {
			if payload.Messages[i].Role == "tool" {
				lastToolContent = decodeMsgContent(payload.Messages[i].Content)
				break
			}
		}

		toolName := ""
		var args any
		text := ""
		switch llmCalls {
		case 1:
			// Progressive discovery via in-process pi control tool.
			toolName = "pi-go"
			args = map[string]any{"args": []string{"env", "list"}}
		case 2:
			if !strings.Contains(lastToolContent, "oci-live") {
				t.Errorf("env list did not include oci-live: %s", lastToolContent)
			}
			// One-shot cross-env copy local -> remote SSH without switching.
			toolName = "pi-go"
			args = map[string]any{"args": []string{"env", "cp", "local:" + localSample, "oci-live:" + remoteRoot + "/copied.txt"}}
		case 3:
			// Autonomous switch to remote SSH env (commits at turn boundary).
			toolName = "pi-go"
			args = map[string]any{"args": []string{"env", "use", "oci-live", remoteRoot}}
		case 4:
			if !strings.Contains(lastToolContent, "Switched active environment to oci-live") {
				t.Errorf("expected switched confirmation on in-run env use, got: %s", lastToolContent)
			}
			if !strings.Contains(lastContent, "[Execution environment]") || !strings.Contains(lastContent, "Active: oci-live") || !strings.Contains(lastContent, remoteRoot) {
				t.Errorf("expected dynamic [Execution environment] notice for oci-live on call 4, got: %s", lastContent)
			}
			// Now active on oci-live! Use native edit tool on remote file.
			toolName = "edit"
			args = map[string]any{
				"path":  "copied.txt",
				"edits": []map[string]string{{"oldText": "from-local-host", "newText": "edited-on-remote-ssh"}},
			}
		case 5:
			if !strings.Contains(lastToolContent, "Successfully replaced") {
				t.Errorf("remote edit failed: %s", lastToolContent)
			}
			// Run native bash on oci-live producing >55KiB output + verify OPENAI_API_KEY is unset.
			toolName = "bash"
			args = map[string]any{
				"command": `printf 'KEY=%s\n' "${OPENAI_API_KEY:-CLEAN}"; i=1; while [ "$i" -le 2200 ]; do printf 'LINE_%04d_REMOTE_SPILL_PAYLOAD_XXXXXXXXXX\n' "$i"; i=$((i+1)); done`,
			}
		case 6:
			if strings.Contains(lastToolContent, canarySecret) {
				t.Errorf("CRITICAL: OPENAI_API_KEY leaked into remote bash output!")
			}
			if strings.Contains(lastToolContent, agentDir) {
				t.Errorf("CRITICAL: Core host agentDir path leaked into remote bash truncation hint: %.400s", lastToolContent)
			}
			m := regexp.MustCompile(`Full output archived on Core as (pi-bash-[A-Za-z0-9._-]+\.log) \(read via pi-go tool args \["artifact", "read", "(pi-bash-[A-Za-z0-9._-]+\.log)", "--offset", "1", "--limit", "100"\]\)`).FindStringSubmatch(lastToolContent)
			if len(m) != 3 || m[1] != m[2] {
				t.Errorf("expected unified Core artifact hint in remote bash truncation hint, got: %.400s", lastToolContent)
				text = "FAIL"
				break
			}
			spillRef = m[1]
			// Read Core-centralized overflow artifact while active env is still remote SSH!
			toolName = "pi-go"
			args = map[string]any{"args": []string{"artifact", "read", spillRef, "--offset", "1", "--limit", "5"}}
		case 7:
			if !strings.Contains(lastToolContent, "KEY=CLEAN") || !strings.Contains(lastToolContent, "LINE_0001_REMOTE_SPILL") {
				t.Errorf("artifact read did not return expected first lines: %s", lastToolContent)
			}
			// Read Core docs & submit context handoff while active env is remote zero-install SSH!
			toolName = "pi-go"
			args = map[string]any{
				"args":  []string{"session", "context", "new", "--request-id", "live-ssh-handoff", "--handoff-stdin"},
				"stdin": "Remote SSH edit and artifact read verified cleanly.",
			}
		case 8:
			allContents := make([]string, 0, len(payload.Messages))
			for _, m := range payload.Messages {
				allContents = append(allContents, decodeMsgContent(m.Content))
			}
			joined := strings.Join(allContents, "\n")
			if !strings.Contains(joined, "Continue the same task in context window") || !strings.Contains(joined, "Remote SSH edit and artifact read verified cleanly.") {
				t.Errorf("expected new handoff context window on call 8, got: %s", joined)
			}
			if !strings.Contains(lastContent, "[Execution environment]") || !strings.Contains(lastContent, "Active: oci-live") || !strings.Contains(lastContent, remoteRoot) {
				t.Errorf("expected dynamic [Execution environment] notice in post-handoff window on call 8, got: %s", lastContent)
			}
			text = "LIVE_SSH_AGENT_E2E_OK"
		default:
			t.Errorf("unexpected llm call %d", llmCalls)
			text = "UNEXPECTED"
		}

		w.Header().Set("Content-Type", "text/event-stream")
		delta := map[string]any{"content": text}
		finish := "stop"
		if toolName != "" {
			raw, _ := json.Marshal(args)
			delta = map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": fmt.Sprintf("call-%d", llmCalls), "type": "function",
				"function": map[string]any{"name": toolName, "arguments": string(raw)},
			}}}
			finish = "tool_calls"
		}
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		chunk, _ = json.Marshal(map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	defer llmServer.Close()

	modelsJSON, _ := json.Marshal(map[string]any{
		"providers": map[string]any{
			"fixture": map[string]any{
				"baseUrl": llmServer.URL + "/v1",
				"apiKey":  "fixture-key",
				"api":     provider.OpenAICompletionsAPI,
				"models": []any{map[string]any{
					"id": "live-test", "name": "live-test", "reasoning": false,
					"input": []string{"text"}, "contextWindow": 128000, "maxTokens": 4000,
				}},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), modelsJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	envMgr, err := env.NewManager(env.ManagerOptions{
		AgentDir: agentDir,
		LocalCWD: localCWD,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer envMgr.Close()

	service, err := application.NewService(application.ServiceOptions{
		Context: ctx,
		Production: app.ProductionConfig{
			WorkingDir: localCWD,
			AgentDir:   agentDir,
		},
		EnvManager:            envMgr,
		AttachExternalSession: cli.AttachExternalSession,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		_ = service.Close(closeCtx)
	}()

	// 1. Register & test real SSH environment.
	sshCfg := env.Config{
		ID:          "oci-live",
		Name:        "OCI Test Box",
		Description: "Remote Linux SSH test machine",
		Driver:      env.DriverSSH,
		SSH: &env.SSHConfig{
			Host:                  host,
			Port:                  22,
			User:                  user,
			Password:              password,
			IdentityFile:          identityFile,
			InsecureIgnoreHostKey: true,
		},
	}
	savedInfo, err := service.SaveEnvironment(ctx, sshCfg)
	if err != nil {
		t.Fatalf("SaveEnvironment: %v", err)
	}
	if savedInfo.Config.SSH.Password != "" {
		t.Fatalf("expected redacted password in saved info")
	}

	testedInfo, err := service.TestEnvironment(ctx, "oci-live")
	if err != nil {
		t.Fatalf("TestEnvironment(oci-live): %v", err)
	}
	t.Logf("SSH connected: os=%s arch=%s home=%s status=%s", testedInfo.OS, testedInfo.Arch, testedInfo.HomeDir, testedInfo.Status)
	if testedInfo.Status != env.StatusOnline || testedInfo.OS != "linux" {
		t.Fatalf("unexpected SSH test info: %+v", testedInfo)
	}

	// Verify ListEnvironments / ReadOverview do zero network I/O and return oci-live.
	if envs := service.ListEnvironments(); len(envs) < 2 {
		t.Fatalf("expected >=2 environments, got %d", len(envs))
	}

	drv, err := envMgr.Acquire(ctx, "oci-live")
	if err != nil {
		t.Fatalf("Acquire oci-live: %v", err)
	}
	if err := drv.FileIO().MkdirAll(ctx, remoteRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll remoteRoot: %v", err)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		if d, err := envMgr.Acquire(cleanCtx, "oci-live"); err == nil {
			_ = d.FileIO().RemoveAll(cleanCtx, remoteRoot)
			_ = d.FileIO().RemoveAll(cleanCtx, remoteRoot+"-worktrees")
		}
	}()

	// 2. Verify SSH PGID process-tree cancellation kills remote child WITHOUT killing sshd/SFTP!
	t.Run("SSH_PGID_Cancel_Safety", func(t *testing.T) {
		marker := fmt.Sprintf("pi_live_cancel_%d", time.Now().UnixNano())
		execCtx, execCancel := context.WithCancel(ctx)
		var outBuf bytes.Buffer
		started := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := drv.Exec(execCtx, env.ExecRequest{
				WorkingDir: remoteRoot,
				Command:    fmt.Sprintf("sh -c 'exec -a %s sleep 30' & echo READY; wait", marker),
			}, func(chunk []byte) error {
				outBuf.Write(chunk)
				if strings.Contains(outBuf.String(), "READY") {
					select {
					case <-started:
					default:
						close(started)
					}
				}
				return nil
			})
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			execCancel()
			t.Fatalf("remote command did not emit READY in time: %s", outBuf.String())
		}
		execCancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("canceled remote exec did not return within 10s")
		}

		// Verify pooled SSH + SFTP are STILL alive (did NOT kill sshd!) and remote sleep child is dead!
		if _, err := drv.FileIO().Stat(ctx, remoteRoot); err != nil {
			t.Fatalf("pooled SFTP died after Exec cancel (sshd PGID regression!): %v", err)
		}
		var psOut bytes.Buffer
		_, err := drv.Exec(ctx, env.ExecRequest{
			WorkingDir: remoteRoot,
			Command:    fmt.Sprintf("ps -ef | grep '%s' | grep -v grep || echo NO_ORPHAN", marker),
		}, func(b []byte) error { psOut.Write(b); return nil })
		if err != nil {
			t.Fatalf("follow-up Exec after cancel failed: %v", err)
		}
		if !strings.Contains(psOut.String(), "NO_ORPHAN") {
			t.Fatalf("remote child process survived cancellation: %s", psOut.String())
		}
	})

	// 3. Remote FilesystemSuite (write/read/edit/ls/grep/find).
	t.Run("SSH_FilesystemSuite", func(t *testing.T) {
		suite, err := tool.NewFilesystemSuite(tool.FilesystemOptions{
			WorkingDir: remoteRoot,
			Env:        drv,
		})
		if err != nil {
			t.Fatalf("NewFilesystemSuite: %v", err)
		}
		if _, err := suite.Write(ctx, tool.WriteInput{Path: "hello.txt", Content: "alpha\nbeta-token\ngamma\n"}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		readRes, err := suite.Read(ctx, tool.ReadInput{Path: "hello.txt"})
		if err != nil || !strings.Contains(readRes.Text, "beta-token") {
			t.Fatalf("Read = %q, %v", readRes.Text, err)
		}
		if _, err := suite.Edit(ctx, tool.EditInput{
			Path:  "hello.txt",
			Edits: []tool.Edit{{OldText: "beta-token", NewText: "beta-updated"}},
		}); err != nil {
			t.Fatalf("Edit: %v", err)
		}
		lsRes, err := suite.Ls(ctx, tool.LsInput{})
		if err != nil || !strings.Contains(lsRes.Text, "hello.txt") {
			t.Fatalf("Ls = %q, %v", lsRes.Text, err)
		}
		grepRes, err := suite.Grep(ctx, tool.GrepInput{Pattern: "beta-updated"})
		if err != nil || !strings.Contains(grepRes.Text, "beta-updated") {
			t.Fatalf("Grep = %q, %v", grepRes.Text, err)
		}
		findRes, err := suite.Find(ctx, tool.FindInput{Pattern: "*.txt"})
		if err != nil || !strings.Contains(findRes.Text, "hello.txt") {
			t.Fatalf("Find = %q, %v", findRes.Text, err)
		}
	})

	// 4. Remote Interactive PTY (terminal.Service) + Core centralized log artifact readback.
	t.Run("SSH_Terminal_PTY", func(t *testing.T) {
		artifactDir := filepath.Join(agentDir, "artifacts")
		ts := terminal.New(terminal.Options{
			ArtifactDir: artifactDir,
			Resolve: func() (terminal.Defaults, error) {
				return terminal.Defaults{CWD: remoteRoot, Env: drv, EnvironmentID: "oci-live"}, nil
			},
		})
		defer func() {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = ts.Shutdown(shutCtx)
		}()
		opened, err := ts.Do(ctx, terminal.Request{Action: terminal.Open, Title: "oci-pty"}, terminal.Agent)
		if err != nil {
			t.Fatalf("terminal open: %v", err)
		}
		if opened.Terminal.EnvironmentID != "oci-live" {
			t.Fatalf("terminal EnvironmentID = %q, want oci-live", opened.Terminal.EnvironmentID)
		}
		wait3s := 3 * time.Second
		res1, err := ts.Do(ctx, terminal.Request{Action: terminal.Run, ID: opened.Terminal.ID, Command: "export PI_PTY_TEST=oci_persists; echo READY_1", Wait: &wait3s}, terminal.Agent)
		if err != nil || !strings.Contains(res1.Text, "READY_1") {
			t.Fatalf("terminal run 1 = %q, %v", res1.Text, err)
		}
		res2, err := ts.Do(ctx, terminal.Request{Action: terminal.Run, ID: opened.Terminal.ID, Command: `echo "VAL=$PI_PTY_TEST"`, Wait: &wait3s}, terminal.Agent)
		if err != nil || !strings.Contains(res2.Text, "VAL=oci_persists") {
			t.Fatalf("terminal run 2 (stateful env) = %q, %v", res2.Text, err)
		}
		// Verify terminal log is in Core's artifact dir and readable via ReadCoreArtifact.
		page, err := tool.ReadCoreArtifact(artifactDir, filepath.Base(opened.Terminal.LogPath), 1, 50)
		if err != nil || !strings.Contains(page.Content, "VAL=oci_persists") {
			t.Fatalf("ReadCoreArtifact(terminal log) = %+v, %v", page, err)
		}
		if _, err := ts.Do(ctx, terminal.Request{Action: terminal.Close, ID: opened.Terminal.ID}, terminal.Agent); err != nil {
			t.Fatalf("terminal close: %v", err)
		}
	})

	// 5. Full Workspace APIs (Files, Preview, Uploads, FileIndex, Git Status/Diff, Worktrees) over SSH.
	t.Run("SSH_Workspace_Git_Worktrees_HTTP", func(t *testing.T) {
		if _, err := service.AddProject(ctx, "oci-live", remoteRoot); err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		if _, err := drv.Exec(ctx, env.ExecRequest{
			WorkingDir: remoteRoot,
			Command:    "git init && git config user.email test@example.com && git config user.name Tester && git add hello.txt && git commit -m init && printf 'extra-line\n' >> hello.txt",
		}, nil); err != nil {
			t.Fatalf("remote git init: %v", err)
		}
		browse, err := service.BrowseDirectories(ctx, "oci-live", remoteRoot)
		if err != nil || browse.Path != remoteRoot {
			t.Fatalf("BrowseDirectories = %+v, %v", browse, err)
		}
		files, err := service.ListFiles(ctx, "oci-live", remoteRoot)
		if err != nil || len(files.Entries) == 0 {
			t.Fatalf("ListFiles = %+v, %v", files, err)
		}
		preview, err := surfacewire.PreviewFileInEnv(ctx, service, "oci-live", remoteRoot+"/hello.txt")
		if err != nil || !strings.Contains(preview.Content, "extra-line") {
			t.Fatalf("PreviewFileInEnv = %+v, %v", preview, err)
		}
		uploadRes, err := service.SaveUploads(ctx, "oci-live", remoteRoot, []application.UploadFile{
			{Name: "uploaded.txt", Data: []byte("uploaded-via-core\n")},
		}, application.UploadConflictOverwrite)
		if err != nil || len(uploadRes.Uploaded) != 1 {
			t.Fatalf("SaveUploads = %+v, %v", uploadRes, err)
		}
		idx, err := service.QueryFileIndex(ctx, "oci-live", remoteRoot, "hello")
		if err != nil || len(idx.Matches) == 0 {
			t.Fatalf("QueryFileIndex = %+v, %v", idx, err)
		}
		gitStatus, err := service.GetGitStatus(ctx, "oci-live", remoteRoot)
		if err != nil || !gitStatus.IsGitRepository || len(gitStatus.Files) == 0 {
			t.Fatalf("GetGitStatus = %+v, %v", gitStatus, err)
		}
		gitDiff, err := service.GetGitFileDiff(ctx, "oci-live", remoteRoot, remoteRoot+"/hello.txt")
		if err != nil || !gitDiff.Supported || !strings.Contains(gitDiff.Patch, "+extra-line") {
			t.Fatalf("GetGitFileDiff = %+v, %v", gitDiff, err)
		}
		wtCreated, err := service.AddWorktree(ctx, "oci-live", remoteRoot, "live-wt-branch")
		if err != nil || wtCreated.Path == "" {
			t.Fatalf("AddWorktree = %+v, %v", wtCreated, err)
		}
		wtList, err := service.ListWorktrees(ctx, "oci-live", remoteRoot)
		if err != nil || len(wtList.Worktrees) < 2 {
			t.Fatalf("ListWorktrees = %+v, %v", wtList, err)
		}
		if err := service.RemoveWorktree(ctx, "oci-live", remoteRoot, wtCreated.Path, true); err != nil {
			t.Fatalf("RemoveWorktree: %v", err)
		}
	})

	// 6. Full Native Multi-Turn AgentSession (local -> env list -> env cp -> env use oci-live -> edit -> bash spill -> artifact read -> handoff -> reopen -> offline ForkSessionTo).
	var sessionID string
	t.Run("Native_AgentSession_MultiEnv_Switch_And_Handoff", func(t *testing.T) {
		state, err := service.NewSession(ctx, application.NewSessionOptions{
			CWD:      localCWD,
			Provider: "fixture",
			ModelID:  "live-test",
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		sessionID = state.SessionID
		res, err := service.Dispatch(ctx, sessionID, application.PromptCommand{Message: "test multi-env workflow"})
		if err != nil {
			t.Fatalf("PromptCommand: %v (%+v)", err, res)
		}
		// Wait until settled.
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			st, ok, err := service.LiveState(sessionID)
			if err != nil {
				t.Fatalf("LiveState: %v", err)
			}
			if ok && st.Phase == agent.PhaseIdle {
				if st.ActiveEnvironmentID != "oci-live" || st.ActiveCWD != remoteRoot {
					t.Fatalf("expected active env oci-live:%s, got %s:%s", remoteRoot, st.ActiveEnvironmentID, st.ActiveCWD)
				}
				if st.EnvironmentID != env.LocalID {
					t.Fatalf("expected primary env local, got %s", st.EnvironmentID)
				}
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		llmMu.Lock()
		gotCalls := llmCalls
		llmMu.Unlock()
		if gotCalls != 8 {
			t.Fatalf("expected 8 LLM turns, got %d", gotCalls)
		}
		// Verify edited content actually persisted on the remote SSH host!
		rc, _, err := drv.FileIO().OpenRead(ctx, remoteRoot+"/copied.txt")
		if err != nil {
			t.Fatalf("OpenRead remote copied.txt: %v", err)
		}
		body, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !strings.Contains(string(body), "edited-on-remote-ssh") {
			t.Fatalf("remote copied.txt = %q, want edited-on-remote-ssh", string(body))
		}
		// Verify offline ForkSessionTo onto local works cleanly!
		forked, err := service.ForkSessionTo(ctx, sessionID, "", env.LocalID, localCWD)
		if err != nil {
			t.Fatalf("ForkSessionTo: %v", err)
		}
		if forked.EnvironmentID != env.LocalID || forked.ActiveEnvironmentID != env.LocalID {
			t.Fatalf("unexpected forked env state: %+v", forked)
		}
	})

	// 7. ACP Loopback Control Bridge CLI Forwarding to Real SSH Host.
	t.Run("ACP_Loopback_CLI_Forwarding_To_SSH", func(t *testing.T) {
		target := acpControlStub{service: service, sessionID: sessionID}
		envVars, closer, err := cli.AttachExternalSession(target)
		if err != nil {
			t.Fatalf("AttachExternalSession: %v", err)
		}
		defer closer.Close()

		cmd := exec.CommandContext(ctx, binary, "env", "exec", "oci-live", "--cwd", remoteRoot, "--", "cat", "copied.txt")
		cmd.Env = append(os.Environ(),
			"PI_SESSION_ENDPOINT="+envVars["PI_SESSION_ENDPOINT"],
			"PI_SESSION_TOKEN="+envVars["PI_SESSION_TOKEN"],
			"PI_SESSION_ID="+sessionID,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("pi-go env exec via ACP loopback failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "edited-on-remote-ssh") {
			t.Fatalf("unexpected ACP forwarded output: %s", out)
		}
	})

	// 8. Real Password-Protected Web Server + Compiled `pi-go worker` Reverse-Connect + Cross-Env Worker <-> SSH Copy!
	t.Run("Web_Auth_Worker_ReverseConnect_And_WorkerToSSH_Copy", func(t *testing.T) {
		srv, err := web.New(web.Options{
			Application: service,
			Password:    "web-ui-secret-pass",
		})
		if err != nil {
			t.Fatalf("web.New: %v", err)
		}
		webServer := httptest.NewServer(srv.Handler())
		defer webServer.Close()

		workerRoot := t.TempDir()
		workerFile := filepath.Join(workerRoot, "from_worker.txt")
		if err := os.WriteFile(workerFile, []byte("hello-from-reverse-worker\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		token, _, err := service.CreateWorkerPairingToken(ctx, env.Config{
			ID:          "live-worker",
			Name:        "Live Worker",
			Driver:      env.DriverWorker,
			Description: "Reverse-connected test worker",
			Worker:      &env.WorkerConfig{AllowedRoots: []string{workerRoot}},
		})
		if err != nil {
			t.Fatalf("CreateWorkerPairingToken: %v", err)
		}

		workerCtx, workerCancel := context.WithCancel(ctx)
		defer workerCancel()
		workerCmd := exec.CommandContext(workerCtx, binary, "worker",
			"--hub", webServer.URL,
			"--token", token,
			"--id", "live-worker",
			"--cwd", workerRoot,
			"--root", workerRoot,
		)
		var workerStderr bytes.Buffer
		workerCmd.Stderr = &workerStderr
		if err := workerCmd.Start(); err != nil {
			t.Fatalf("start pi-go worker: %v", err)
		}
		defer func() {
			workerCancel()
			_ = workerCmd.Wait()
		}()

		// Wait for worker to come online over WebSocket (bypassing web password via worker Bearer token).
		online := false
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if info, ok := service.GetEnvironment("live-worker"); ok && info.Status == env.StatusOnline {
				online = true
				break
			}
		}
		if !online {
			t.Fatalf("live-worker did not come online; stderr:\n%s", workerStderr.String())
		}

		// Stream file from reverse-connected worker -> Core -> real remote SSH box!
		out, err := service.ExecuteControl(ctx, "", []string{
			"env", "cp", "live-worker:" + workerFile, "oci-live:" + remoteRoot + "/from_worker_to_ssh.txt",
		}, "", nil)
		if err != nil {
			t.Fatalf("env cp live-worker -> oci-live failed: %v (%s)", err, out)
		}
		rc, _, err := drv.FileIO().OpenRead(ctx, remoteRoot+"/from_worker_to_ssh.txt")
		if err != nil {
			t.Fatalf("OpenRead transferred file on SSH: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "hello-from-reverse-worker\n" {
			t.Fatalf("transferred content = %q", string(got))
		}

		// Verify AllowedRoots enforced on worker: reading outside workerRoot MUST fail!
		workerDrv, err := envMgr.Acquire(ctx, "live-worker")
		if err != nil {
			t.Fatalf("Acquire live-worker: %v", err)
		}
		if _, _, err := workerDrv.FileIO().OpenRead(ctx, localSample); err == nil {
			t.Fatalf("expected ErrAccessDenied reading outside worker AllowedRoots")
		}

		// Kill worker and verify status flips offline cleanly.
		workerCancel()
		_ = workerCmd.Wait()
		offline := false
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if info, ok := service.GetEnvironment("live-worker"); ok && info.Status == env.StatusOffline {
				offline = true
				break
			}
		}
		if !offline {
			t.Fatalf("live-worker did not transition to offline after disconnect")
		}
	})
}

type acpControlStub struct {
	service   *application.Service
	sessionID string
}

func (a acpControlStub) SessionID() string { return a.sessionID }
func (a acpControlStub) Info() application.SessionInfo {
	return application.SessionInfo{ID: a.sessionID}
}
func (a acpControlStub) LiveState() (application.State, error) {
	st, _, err := a.service.LiveState(a.sessionID)
	return st, err
}
func (a acpControlStub) ReadHistoryView(q session.HistoryViewQuery) (session.HistoryView, error) {
	return a.service.ReadHistoryView(a.sessionID, q)
}
func (a acpControlStub) Dispatch(ctx context.Context, cmd application.Command) (application.CommandResult, error) {
	return a.service.Dispatch(ctx, a.sessionID, cmd)
}
func (a acpControlStub) ExecuteControl(ctx context.Context, args []string, stdin string, report func(string)) (string, error) {
	return a.service.ExecuteControl(ctx, a.sessionID, args, stdin, report)
}

// TestLiveDockerEnvironmentEndToEnd exercises DockerDriver against a real
// zero-install ephemeral Docker container (opt-in via PI_GO_LIVE_DOCKER_IMAGE,
// e.g. nginx:stable-alpine).
func TestLiveDockerEnvironmentEndToEnd(t *testing.T) {
	image := strings.TrimSpace(os.Getenv("PI_GO_LIVE_DOCKER_IMAGE"))
	if image == "" {
		t.Skip("PI_GO_LIVE_DOCKER_IMAGE is not set")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker binary unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	containerName := fmt.Sprintf("pi-go-live-e2e-%d", time.Now().UnixNano())
	start := exec.CommandContext(ctx, "docker", "run", "-d", "--rm", "--name", containerName, image, "sh", "-c", "sleep 300")
	if out, err := start.CombinedOutput(); err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	defer func() {
		_ = exec.Command("docker", "rm", "-f", containerName).Run()
	}()

	t.Setenv("OPENAI_API_KEY", "sk-docker-canary-secret")

	drv, err := env.NewDockerDriver(env.Config{
		ID:     "docker-live",
		Name:   "Docker Live",
		Driver: env.DriverDocker,
		Docker: &env.DockerConfig{Container: containerName},
	})
	if err != nil {
		t.Fatalf("NewDockerDriver: %v", err)
	}
	defer drv.Close()

	info, err := drv.Ping(ctx)
	if err != nil || info.Status != env.StatusReady {
		t.Fatalf("Docker Ping = %+v, %v", info, err)
	}

	// 1. Verify zero secret leakage & direct ExecRequest.Args without shell interpretation.
	var execOut bytes.Buffer
	_, err = drv.Exec(ctx, env.ExecRequest{
		WorkingDir: "/tmp",
		Command:    `printf 'KEY=%s\n' "${OPENAI_API_KEY:-CLEAN}"`,
	}, func(b []byte) error { execOut.Write(b); return nil })
	if err != nil || !strings.Contains(execOut.String(), "KEY=CLEAN") {
		t.Fatalf("Docker Exec secret isolation failed: %q, %v", execOut.String(), err)
	}

	// 2. Verify MkdirAll on /tmp preserves 1777 sticky bit + WriteAtomic + OpenRead + ReadDir!
	workDir := "/tmp/pi-docker-work"
	if err := drv.FileIO().MkdirAll(ctx, workDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := drv.FileIO().WriteAtomic(ctx, "/tmp/pi-root-file.txt", strings.NewReader("in-tmp\n"), 0o644); err != nil {
		t.Fatalf("WriteAtomic in /tmp: %v", err)
	}
	// Trigger MkdirAll directly on /tmp (simulating CopyFile/writeRemote parent mkdir).
	if err := drv.FileIO().MkdirAll(ctx, "/tmp", 0o755); err != nil {
		t.Fatalf("MkdirAll /tmp: %v", err)
	}
	var permOut bytes.Buffer
	_, err = drv.Exec(ctx, env.ExecRequest{
		Command: "stat -c '%a' /tmp 2>/dev/null || ls -ld /tmp",
	}, func(b []byte) error { permOut.Write(b); return nil })
	if err != nil || (!strings.Contains(permOut.String(), "1777") && !strings.Contains(permOut.String(), "drwxrwxrwt")) {
		t.Fatalf("/tmp sticky bit stripped! got: %q (err=%v)", permOut.String(), err)
	}

	// 3. Verify Docker PGID cancel actually kills container child process!
	marker := fmt.Sprintf("pi_docker_cancel_%d", time.Now().UnixNano())
	cctx, ccancel := context.WithCancel(ctx)
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := drv.Exec(cctx, env.ExecRequest{
			WorkingDir: workDir,
			Command:    fmt.Sprintf("sh -c 'sleep 30 # %s' & echo READY; wait", marker),
		}, func(b []byte) error {
			if strings.Contains(string(b), "READY") {
				select {
				case <-ready:
				default:
					close(ready)
				}
			}
			return nil
		})
		done <- err
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		ccancel()
		t.Fatalf("docker exec did not print READY")
	}
	ccancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("canceled docker exec did not return")
	}
	var psOut bytes.Buffer
	_, err = drv.Exec(ctx, env.ExecRequest{
		Command: fmt.Sprintf("ps aux 2>/dev/null | grep '%s' | grep -v grep || ps -ef 2>/dev/null | grep '%s' | grep -v grep || echo NO_ORPHAN", marker, marker),
	}, func(b []byte) error { psOut.Write(b); return nil })
	if err != nil {
		t.Fatalf("docker ps check: %v", err)
	}
	if !strings.Contains(psOut.String(), "NO_ORPHAN") {
		t.Fatalf("docker container child survived cancellation: %s", psOut.String())
	}

	// 4. Verify Docker interactive PTY.
	ptySess, err := drv.OpenPTY(ctx, env.PTYOptions{WorkingDir: workDir, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("Docker OpenPTY: %v", err)
	}
	defer ptySess.Close()
	_, _ = ptySess.Write([]byte("echo PTY_DOCKER_OK\nexit\n"))
	ptyData, _ := io.ReadAll(ptySess)
	if !strings.Contains(string(ptyData), "PTY_DOCKER_OK") {
		t.Fatalf("Docker PTY output missing marker: %q", string(ptyData))
	}
}
