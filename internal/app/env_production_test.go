package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/terminal"
	"github.com/cat3399/pi-go/internal/testenv"
)

func startConnectedTestWorker(t *testing.T, agentDir, localDir, workerID, workerDir string, workerEnv map[string]string) (*env.Manager, func()) {
	t.Helper()
	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatalf("env.NewManager: %v", err)
	}
	statusCh := make(chan env.Status, 16)
	unsub := mgr.Subscribe(func(ev env.Event) {
		if ev.Type == env.EventStatusChanged && ev.EnvID == workerID {
			select {
			case statusCh <- ev.Info.Status:
			default:
			}
		}
	})
	token, err := mgr.CreatePairingToken(workerID)
	if err != nil {
		unsub()
		_ = mgr.Close()
		t.Fatalf("CreatePairingToken: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	wsSrv := httptest.NewServer(mux)
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/ws/worker"

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connectedCh := make(chan struct{}, 1)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           workerID,
			Name:         "Remote Test Worker",
			DefaultCWD:   workerDir,
			AllowedRoots: []string{workerDir},
			Env:          workerEnv,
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
		cancelWorker()
		wsSrv.Close()
		unsub()
		_ = mgr.Close()
		t.Fatalf("worker exited early: %v", err)
	case <-time.After(5 * time.Second):
		cancelWorker()
		wsSrv.Close()
		unsub()
		_ = mgr.Close()
		t.Fatal("timed out waiting for worker connect")
	}

	deadline := time.After(5 * time.Second)
	for {
		if info, ok := mgr.GetInfo(workerID); ok && info.Status == env.StatusOnline {
			break
		}
		select {
		case st := <-statusCh:
			if st == env.StatusOnline {
				goto online
			}
		case <-deadline:
			cancelWorker()
			wsSrv.Close()
			unsub()
			_ = mgr.Close()
			t.Fatal("timed out waiting for worker online status")
		}
	}
online:
	cleanup := func() {
		cancelWorker()
		wsSrv.Close()
		unsub()
		_ = mgr.Close()
		select {
		case <-workerDone:
		case <-time.After(2 * time.Second):
		}
	}
	return mgr, cleanup
}

func emitToolCallsSSE(t *testing.T, w http.ResponseWriter, calls ...struct {
	id   string
	name string
	args string
}) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	events := make([]map[string]any, 0, len(calls)*4+1)
	outputItems := make([]any, 0, len(calls))
	for i, c := range calls {
		itemID := "fc_" + c.id
		item := map[string]any{
			"type":      "function_call",
			"id":        itemID,
			"call_id":   c.id,
			"name":      c.name,
			"arguments": c.args,
		}
		events = append(events,
			map[string]any{"type": "response.output_item.added", "output_index": i, "item": map[string]any{"type": "function_call", "id": itemID, "call_id": c.id, "name": c.name, "arguments": ""}},
			map[string]any{"type": "response.function_call_arguments.delta", "output_index": i, "item_id": itemID, "delta": c.args},
			map[string]any{"type": "response.function_call_arguments.done", "output_index": i, "item_id": itemID, "arguments": c.args},
			map[string]any{"type": "response.output_item.done", "output_index": i, "item": item},
		)
		outputItems = append(outputItems, item)
	}
	events = append(events, map[string]any{
		"type":     "response.completed",
		"response": map[string]any{"status": "completed", "output": outputItems},
	})
	writeProductionSSE(t, w, events...)
}

func emitFinalTextSSE(t *testing.T, w http.ResponseWriter, text string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	item := map[string]any{
		"type":    "message",
		"id":      "msg_final",
		"role":    "assistant",
		"content": []any{map[string]any{"type": "output_text", "text": text}},
	}
	writeProductionSSE(t, w,
		map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
		map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": []any{item}}},
	)
}

func extractToolOutputs(payload map[string]any) map[string]string {
	out := make(map[string]string)
	input, _ := payload["input"].([]any)
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "function_call_output" {
			continue
		}
		callID, _ := item["call_id"].(string)
		output, _ := item["output"].(string)
		if callID != "" {
			out[callID] = output
		}
	}
	return out
}

func extractSystemPrompt(payload map[string]any) string {
	input, _ := payload["input"].([]any)
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := item["role"].(string); role == "developer" || role == "system" {
			if text, ok := item["content"].(string); ok {
				return text
			}
		}
	}
	return ""
}

func TestProductionAssemblyWithRemoteWorkerControlToolEnvSwitchSecurityAndArtifacts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	agentDir := testenv.AgentDir(t)
	localDir := t.TempDir()
	workerDir := t.TempDir()
	docsDir := t.TempDir()

	// Resolve symlinks on macOS (/var -> /private/var) for accurate pwd comparisons.
	realLocalDir, err := filepath.EvalSymlinks(localDir)
	if err != nil {
		realLocalDir = localDir
	}
	realWorkerDir, err := filepath.EvalSymlinks(workerDir)
	if err != nil {
		realWorkerDir = workerDir
	}

	// Core docs & global skill (present ONLY on Core host, NOT inside workerDir!).
	if err := os.WriteFile(filepath.Join(docsDir, "remote-guide.md"), []byte("# Remote Guide\nCore doc line 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(agentDir, "skills", "core-skill")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: core-skill\ndescription: Core-hosted skill\n---\nCORE_SKILL_INSTRUCTIONS\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, stopWorker := startConnectedTestWorker(t, agentDir, localDir, "remote-box", realWorkerDir, map[string]string{
		"WORKER_MARKER": "from-remote-worker",
	})
	defer stopWorker()

	artifactRefPattern := regexp.MustCompile(`pi-bash-[A-Za-z0-9._-]+\.log`)

	var (
		mu             sync.Mutex
		systemPrompts  []string
		allToolOutputs = map[string]string{}
		turn           int
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode provider request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := simulatedOpenAIResponsesAdmission(payload); err != nil {
			t.Errorf("provider admission error: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		turn++
		curTurn := turn
		systemPrompts = append(systemPrompts, extractSystemPrompt(payload))
		for k, v := range extractToolOutputs(payload) {
			allToolOutputs[k] = v
		}
		prevOverflowOutput := allToolOutputs["call_overflow"]
		mu.Unlock()

		switch curTurn {
		case 1:
			// Turn 1: list envs (zero I/O), queue env use -> remote-box, AND run bash in SAME batch (must stay local!).
			useArgs, _ := json.Marshal(map[string]any{"args": []string{"env", "use", "remote-box", realWorkerDir}})
			listArgs, _ := json.Marshal(map[string]any{"args": []string{"env", "list"}})
			sameBatchBashArgs, _ := json.Marshal(map[string]any{"command": `printf 'SAME_BATCH|pwd=%s|worker=%s\n' "$(pwd)" "$WORKER_MARKER"`})
			emitToolCallsSSE(t, w,
				struct{ id, name, args string }{"call_list", "pi-go", string(listArgs)},
				struct{ id, name, args string }{"call_use", "pi-go", string(useArgs)},
				struct{ id, name, args string }{"call_same_batch", "bash", string(sameBatchBashArgs)},
			)
		case 2:
			// Turn 2: now running on remote-box! Verify cwd, env isolation (NO OPENAI_API_KEY / CORE_ONLY_SECRET / PI_EXECUTABLE / PI_SESSION_FILE).
			remoteInspectArgs, _ := json.Marshal(map[string]any{
				"command": `printf 'REMOTE_TURN2|pwd=%s|env=%s|worker=%s|key=%s|core=%s|exec=%s|file=%s\n' "$(pwd)" "$PI_ENVIRONMENT_ID" "$WORKER_MARKER" "$OPENAI_API_KEY" "$CORE_ONLY_SECRET" "$PI_EXECUTABLE" "$PI_SESSION_FILE"`,
			})
			emitToolCallsSSE(t, w,
				struct{ id, name, args string }{"call_remote_inspect", "bash", string(remoteInspectArgs)},
			)
		case 3:
			// Turn 3: trigger bash overflow into Core artifact dir + read Core docs & Core skill while active env is remote!
			overflowArgs, _ := json.Marshal(map[string]any{
				"command": `i=1; while [ "$i" -le 30 ]; do printf 'OVERFLOW_LINE_%02d_padding_for_byte_threshold\n' "$i"; i=$((i+1)); done`,
			})
			docsArgs, _ := json.Marshal(map[string]any{"args": []string{"docs", "read", "remote-guide.md"}})
			skillArgs, _ := json.Marshal(map[string]any{"args": []string{"skill", "read", "core-skill"}})
			emitToolCallsSSE(t, w,
				struct{ id, name, args string }{"call_overflow", "bash", string(overflowArgs)},
				struct{ id, name, args string }{"call_docs", "pi-go", string(docsArgs)},
				struct{ id, name, args string }{"call_skill", "pi-go", string(skillArgs)},
			)
		case 4:
			// Turn 4: read Core overflow artifact via pi tool.
			ref := artifactRefPattern.FindString(prevOverflowOutput)
			if ref == "" {
				t.Errorf("turn 3 overflow output did not contain artifact ref: %q", prevOverflowOutput)
				emitFinalTextSSE(t, w, "missing artifact")
				return
			}
			artArgs, _ := json.Marshal(map[string]any{"args": []string{"artifact", "read", ref, "--offset", "1", "--limit", "5"}})
			emitToolCallsSSE(t, w,
				struct{ id, name, args string }{"call_artifact", "pi-go", string(artArgs)},
			)
		case 5:
			// Turn 5: submit native in-process handoff without loopback HTTP!
			handoffArgs, _ := json.Marshal(map[string]any{
				"args":  []string{"session", "context", "new", "--handoff-stdin"},
				"stdin": "Switched to remote-box and verified overflow artifact.",
			})
			emitToolCallsSSE(t, w,
				struct{ id, name, args string }{"call_handoff", "pi-go", string(handoffArgs)},
			)
		default:
			emitFinalTextSSE(t, w, "end-to-end remote workflow succeeded")
		}
	}))
	defer providerServer.Close()

	writeModelsJSON(t, agentDir, providerServer.URL+"/v1", nil, nil)

	sessionPath := filepath.Join(agentDir, "sessions", "e2e-env.jsonl")
	cfg := app.ProductionConfig{
		WorkingDir: localDir,
		AgentDir:   agentDir,
		DocsDir:    docsDir,
		EnvManager: mgr, // Shared EnvManager (must NOT be closed when rt disposes!)
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
			"OPENAI_API_KEY=sk-core-secret-do-not-leak",
			"CORE_ONLY_SECRET=top-secret-core-val",
		},
		// Deliberately NO AttachSession loopback HTTP adapter!
		BashMaxOutputLines: 10,
		BashMaxOutputBytes: 400,
	}

	rt, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
		SessionPath: sessionPath,
		ModelID:     "openai/gpt-env",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime: %v", err)
	}

	result, err := rt.Session().Run(ctx, "inspect environments, switch to remote-box, and check artifacts")
	if err != nil || !result.Succeeded() {
		t.Fatalf("Session.Run = %#v, %v", result, err)
	}

	mu.Lock()
	promptsCopy := append([]string(nil), systemPrompts...)
	outputsCopy := make(map[string]string, len(allToolOutputs))
	for k, v := range allToolOutputs {
		outputsCopy[k] = v
	}
	mu.Unlock()

	if len(promptsCopy) < 6 {
		t.Fatalf("expected 6 provider turns, got %d", len(promptsCopy))
	}
	// 1. Static System Prompt MUST stay byte-for-byte unchanged across env use!
	for i := 1; i < len(promptsCopy); i++ {
		if promptsCopy[i] != promptsCopy[0] {
			t.Fatalf("SystemPrompt changed at turn %d after env use!\nwant:\n%s\ngot:\n%s", i+1, promptsCopy[0], promptsCopy[i])
		}
	}

	// 2. Turn 1: env list worked, env use returned clear switch confirmation with resolved cwd, same-batch bash stayed local.
	if !strings.Contains(outputsCopy["call_list"], "remote-box") {
		t.Fatalf("call_list = %q", outputsCopy["call_list"])
	}
	wantUseOut := "Switched active environment to remote-box (cwd: " + realWorkerDir + "). Subsequent tool calls now run in remote-box"
	if !strings.Contains(outputsCopy["call_use"], wantUseOut) {
		t.Fatalf("call_use = %q, want substring %q", outputsCopy["call_use"], wantUseOut)
	}
	if !strings.Contains(outputsCopy["call_same_batch"], "pwd="+realLocalDir) || !strings.Contains(outputsCopy["call_same_batch"], "worker=\n") {
		t.Fatalf("same-batch bash should have stayed on local env: %q", outputsCopy["call_same_batch"])
	}

	// 3. Turn 2: remote bash ran in realWorkerDir with ZERO Core secrets or host-local vars!
	wantRemote := "REMOTE_TURN2|pwd=" + realWorkerDir + "|env=remote-box|worker=from-remote-worker|key=|core=|exec=|file="
	if !strings.Contains(outputsCopy["call_remote_inspect"], wantRemote) {
		t.Fatalf("remote bash inspect output = %q\nwant substring: %q", outputsCopy["call_remote_inspect"], wantRemote)
	}

	// 4. Turn 3: Core docs & Core skills remained readable even while active env is remote!
	if !strings.Contains(outputsCopy["call_docs"], "Core doc line 2") {
		t.Fatalf("docs read while remote = %q", outputsCopy["call_docs"])
	}
	if !strings.Contains(outputsCopy["call_skill"], "CORE_SKILL_INSTRUCTIONS") {
		t.Fatalf("skill read while remote = %q", outputsCopy["call_skill"])
	}

	// 5. Turn 4: overflow artifact stored in agentDir/artifacts & readable via pi artifact read!
	artifactDir := filepath.Join(agentDir, "artifacts")
	if !strings.Contains(outputsCopy["call_overflow"], artifactDir) {
		t.Fatalf("overflow output did not store artifact under %s: %q", artifactDir, outputsCopy["call_overflow"])
	}
	if !strings.Contains(outputsCopy["call_artifact"], "OVERFLOW_LINE_01") || !strings.Contains(outputsCopy["call_artifact"], "OVERFLOW_LINE_05") {
		t.Fatalf("artifact read output = %q", outputsCopy["call_artifact"])
	}
	// Verify native in-process handoff committed a new context window without loopback HTTP!
	status, err := rt.Session().ContextStatus()
	if err != nil || status.WindowID == session.InitialContextWindow {
		t.Fatalf("ContextStatus after in-process pi handoff = %+v, err=%v", status, err)
	}

	// 6. Active environment on live session is remote-box.
	if activeID, activeCWD := rt.Session().ActiveEnvironment(); activeID != "remote-box" || activeCWD != realWorkerDir {
		t.Fatalf("live ActiveEnvironment = (%q, %q), want (remote-box, %q)", activeID, activeCWD, realWorkerDir)
	}

	// 7. Dispose runtime; shared EnvManager MUST stay open and usable!
	if err := rt.Dispose(ctx); err != nil {
		t.Fatalf("rt.Dispose: %v", err)
	}
	if _, err := mgr.Acquire(ctx, "remote-box"); err != nil {
		t.Fatalf("shared EnvManager was closed by runtime dispose: %v", err)
	}

	// 8. Reopen persisted session file and verify EnvironmentChange survived on disk!
	reopened, err := session.OpenSessionManager(sessionPath, "", "")
	if err != nil {
		t.Fatalf("reopen session: %v", err)
	}
	defer reopened.Close()
	if reEnv, reCWD, _ := reopened.ActiveEnvironment(); reEnv != "remote-box" || reCWD != realWorkerDir {
		t.Fatalf("reopened ActiveEnvironment = (%q, %q), want (remote-box, %q)", reEnv, reCWD, realWorkerDir)
	}
}

func TestProductionAssemblyDirectRemotePrimaryEnvironmentAndOwnedManagerCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Part A: Direct non-local primary environment via shared EnvManager.
	agentDir := testenv.AgentDir(t)
	localDir := t.TempDir()
	workerDir := t.TempDir()
	realWorkerDir, err := filepath.EvalSymlinks(workerDir)
	if err != nil {
		realWorkerDir = workerDir
	}
	if err := os.WriteFile(filepath.Join(realWorkerDir, "hello.txt"), []byte("from remote primary\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, stopWorker := startConnectedTestWorker(t, agentDir, localDir, "primary-remote", realWorkerDir, map[string]string{
		"PRIMARY_REMOTE_VAR": "ok",
	})
	defer stopWorker()

	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		emitFinalTextSSE(t, w, "remote primary ready")
	}))
	defer server.Close()
	writeModelsJSON(t, agentDir, server.URL+"/v1", stringPointer("fixture-key"), nil)

	rt, err := app.OpenProductionRuntime(ctx, app.ProductionConfig{
		WorkingDir: realWorkerDir,
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
			"OPENAI_API_KEY=sk-never-leak",
		},
	}, app.ProductionRuntimeOptions{
		ModelID:       "openai/gpt-primary",
		EnvManager:    mgr,
		EnvironmentID: "primary-remote",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime(primary-remote): %v", err)
	}
	if rt.Session().EnvironmentID() != "primary-remote" {
		t.Fatalf("primary EnvironmentID = %q, want primary-remote", rt.Session().EnvironmentID())
	}
	if envID, cwd := rt.Session().ActiveEnvironment(); envID != "primary-remote" || cwd != realWorkerDir {
		t.Fatalf("ActiveEnvironment = (%q, %q)", envID, cwd)
	}
	if _, err := rt.Session().Run(ctx, "hello"); err != nil {
		t.Fatalf("Run on primary-remote: %v", err)
	}
	// Verify system prompt reflects control tool guidance (HasControlTool: true).
	if prompt := extractSystemPrompt(captured); !strings.Contains(prompt, "Use the pi-go control tool") {
		t.Fatalf("system prompt missing control tool guidance:\n%s", prompt)
	}
	if err := rt.Dispose(ctx); err != nil {
		t.Fatalf("Dispose(primary-remote): %v", err)
	}

	// Part B: EnvManager == nil creates runtime-owned manager and cleans it up on Dispose.
	ownedAgentDir := testenv.AgentDir(t)
	writeModelsJSON(t, ownedAgentDir, server.URL+"/v1", stringPointer("fixture-key"), nil)
	rtOwned, err := app.OpenProductionRuntime(ctx, app.ProductionConfig{
		WorkingDir: localDir,
		AgentDir:   ownedAgentDir,
		DocsDir:    t.TempDir(),
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}, app.ProductionRuntimeOptions{
		ModelID: "openai/gpt-owned",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime(owned env manager): %v", err)
	}
	if rtOwned.Session().EnvironmentID() != env.LocalID {
		t.Fatalf("owned runtime EnvironmentID = %q, want local", rtOwned.Session().EnvironmentID())
	}
	if err := rtOwned.Dispose(ctx); err != nil {
		t.Fatalf("Dispose(owned env manager): %v", err)
	}
}

func TestProductionReopenAnchorsPrimaryResourcesAndRemoteTerminalArtifactRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	agentDir := testenv.AgentDir(t)
	localDir := t.TempDir()
	workerDir := t.TempDir()
	realLocalDir, err := filepath.EvalSymlinks(localDir)
	if err != nil {
		realLocalDir = localDir
	}
	realWorkerDir, err := filepath.EvalSymlinks(workerDir)
	if err != nil {
		realWorkerDir = workerDir
	}

	// Distinct AGENTS.md on PRIMARY (local) vs ACTIVE (remote-box)!
	if err := os.WriteFile(filepath.Join(realLocalDir, "AGENTS.md"), []byte("LOCAL_PRIMARY_RULE_ONLY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realWorkerDir, "AGENTS.md"), []byte("REMOTE_ACTIVE_RULE_NEVER_IN_PRIMARY_PROMPT\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, stopWorker := startConnectedTestWorker(t, agentDir, realLocalDir, "remote-box", realWorkerDir, map[string]string{
		"PATH": "/usr/bin:/bin",
		"PS1":  "",
		"PS2":  "",
	})
	defer stopWorker()

	termIDPattern := regexp.MustCompile(`term_[A-Za-z0-9_-]+`)
	var (
		mu             sync.Mutex
		phase          = 1
		turn           int
		allToolOutputs = map[string]string{}
		reopenPrompt   string
		openedTermID   string
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode provider request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		curPhase := phase
		turn++
		curTurn := turn
		for k, v := range extractToolOutputs(payload) {
			allToolOutputs[k] = v
		}
		if curPhase == 2 && reopenPrompt == "" {
			reopenPrompt = extractSystemPrompt(payload)
		}
		prevTermOut := allToolOutputs["call_term_open"]
		if openedTermID == "" && prevTermOut != "" {
			openedTermID = termIDPattern.FindString(prevTermOut)
		}
		termID := openedTermID
		mu.Unlock()

		if curPhase == 1 {
			switch curTurn {
			case 1:
				// Open remote terminal (on active env remote-box).
				termArgs, _ := json.Marshal(map[string]any{
					"action":  "open",
					"wait_ms": 0,
				})
				emitToolCallsSSE(t, w,
					struct{ id, name, args string }{"call_term_open", "terminal", string(termArgs)},
				)
			case 2:
				if termID == "" {
					t.Errorf("no remote terminal id returned in open output: %q", prevTermOut)
					emitFinalTextSSE(t, w, "missing term id")
					return
				}
				runArgs, _ := json.Marshal(map[string]any{
					"action":  "run",
					"id":      termID,
					"command": "printf 'REMOTE_TERM_ARTIFACT_LINE\\n'",
					"wait_ms": 500,
				})
				emitToolCallsSSE(t, w,
					struct{ id, name, args string }{"call_term_run", "terminal", string(runArgs)},
				)
			case 3:
				// P1-6: Read remote terminal log via `pi artifact read` using centralized <agentDir>/artifacts!
				logRef := termID + ".log"
				artArgs, _ := json.Marshal(map[string]any{
					"args": []string{"artifact", "read", logRef, "--offset", "1", "--limit", "50"},
				})
				emitToolCallsSSE(t, w,
					struct{ id, name, args string }{"call_term_art_read", "pi-go", string(artArgs)},
				)
			default:
				emitFinalTextSSE(t, w, "phase 1 done")
			}
			return
		}

		// Phase 2 (after reopen): run bash to prove active execution is still remote-box!
		switch curTurn {
		case 1:
			bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'REOPEN_PWD=%s|ENV=%s\n' "$(pwd)" "$PI_ENVIRONMENT_ID"`})
			emitToolCallsSSE(t, w,
				struct{ id, name, args string }{"call_reopen_bash", "bash", string(bashArgs)},
			)
		default:
			emitFinalTextSSE(t, w, "phase 2 done")
		}
	}))
	defer providerServer.Close()
	writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

	sessionPath := filepath.Join(agentDir, "sessions", "reopen-primary-anchor.jsonl")
	cfg := app.ProductionConfig{
		WorkingDir: realLocalDir,
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		EnvManager: mgr,
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}

	rt1, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
		SessionPath: sessionPath,
		ModelID:     "openai/gpt-env",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime phase 1: %v", err)
	}
	if _, err := rt1.Session().SwitchEnvironment(ctx, "remote-box", realWorkerDir); err != nil {
		t.Fatalf("SwitchEnvironment to remote-box: %v", err)
	}
	if res, err := rt1.Session().Run(ctx, "open remote terminal and read its artifact"); err != nil || !res.Succeeded() {
		t.Fatalf("phase 1 Run = %#v, %v", res, err)
	}
	mu.Lock()
	termArtOut := allToolOutputs["call_term_art_read"]
	mu.Unlock()
	if !strings.Contains(termArtOut, "REMOTE_TERM_ARTIFACT_LINE") {
		t.Fatalf("P1-6 pi artifact read of remote terminal log = %q, want REMOTE_TERM_ARTIFACT_LINE", termArtOut)
	}
	if err := rt1.Dispose(ctx); err != nil {
		t.Fatalf("rt1.Dispose: %v", err)
	}

	// Phase 2: Reopen persisted session from disk (primary=local/realLocalDir, active=remote-box/realWorkerDir).
	mu.Lock()
	phase = 2
	turn = 0
	mu.Unlock()

	rt2, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
		SessionPath: sessionPath,
		ModelID:     "openai/gpt-env",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime phase 2 reopen: %v", err)
	}
	defer func() {
		_ = rt2.Dispose(ctx)
	}()

	// P1-8: Services.EnvironmentID / Services.CWD MUST anchor to PRIMARY, while ActiveEnvironment is remote-box!
	if rt2.Services().EnvironmentID != env.LocalID || rt2.Services().CWD != realLocalDir {
		t.Fatalf("reopened Services primary anchor = (%q, %q), want (local, %q)", rt2.Services().EnvironmentID, rt2.Services().CWD, realLocalDir)
	}
	if activeEnv, activeCWD := rt2.Session().ActiveEnvironment(); activeEnv != "remote-box" || activeCWD != realWorkerDir {
		t.Fatalf("reopened ActiveEnvironment = (%q, %q), want (remote-box, %q)", activeEnv, activeCWD, realWorkerDir)
	}

	if res, err := rt2.Session().Run(ctx, "verify primary prompt and remote bash"); err != nil || !res.Succeeded() {
		t.Fatalf("phase 2 Run = %#v, %v", res, err)
	}
	mu.Lock()
	gotReopenPrompt := reopenPrompt
	gotReopenBash := allToolOutputs["call_reopen_bash"]
	mu.Unlock()

	if !strings.Contains(gotReopenPrompt, "LOCAL_PRIMARY_RULE_ONLY") {
		t.Fatalf("reopened system prompt missing PRIMARY local AGENTS.md rule:\n%s", gotReopenPrompt)
	}
	if strings.Contains(gotReopenPrompt, "REMOTE_ACTIVE_RULE_NEVER_IN_PRIMARY_PROMPT") {
		t.Fatalf("P1-8 violation: reopened system prompt loaded ACTIVE remote AGENTS.md instead of PRIMARY:\n%s", gotReopenPrompt)
	}
	if !strings.Contains(gotReopenBash, "REOPEN_PWD="+realWorkerDir+"|ENV=remote-box") {
		t.Fatalf("reopened bash did not execute on active remote-box: %q", gotReopenBash)
	}
}

func TestProductionPreflightMidTurnAndNavigateTreeOfflineFailClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	agentDir := testenv.AgentDir(t)
	localDir := t.TempDir()
	workerDir := t.TempDir()
	realLocalDir, err := filepath.EvalSymlinks(localDir)
	if err != nil {
		realLocalDir = localDir
	}
	realWorkerDir, err := filepath.EvalSymlinks(workerDir)
	if err != nil {
		realWorkerDir = workerDir
	}

	// Manage worker lifecycle separately from EnvManager so we can take the worker
	// offline while keeping EnvManager alive!
	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    realLocalDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	token, err := mgr.CreatePairingToken("remote-box")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", mgr.AcceptWorkerWebSocket)
	wsSrv := httptest.NewServer(mux)
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/ws/worker"

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connectedCh := make(chan struct{}, 1)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           "remote-box",
			DefaultCWD:   realWorkerDir,
			AllowedRoots: []string{realWorkerDir},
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
	case <-time.After(5 * time.Second):
		cancelWorker()
		t.Fatal("timed out waiting for worker connect")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, ok := mgr.GetInfo("remote-box"); ok && info.Status == env.StatusOnline {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	var (
		mu             sync.Mutex
		scenario       = "preflight"
		turn           int
		allToolOutputs = map[string]string{}
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		curScenario := scenario
		turn++
		curTurn := turn
		for k, v := range extractToolOutputs(payload) {
			allToolOutputs[k] = v
		}
		mu.Unlock()

		switch curScenario {
		case "preflight":
			switch curTurn {
			case 1:
				// P2-13g: mid-turn env use to nonexistent env must fail inside pi tool, NOT abort AgentLoop!
				badUse, _ := json.Marshal(map[string]any{"args": []string{"env", "use", "nonexistent-box", "/nope"}})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_bad_use", "pi-go", string(badUse)})
			case 2:
				// Loop survived preflight error and stays healthy on local!
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'STILL_LOCAL=%s\n' "$(pwd)"`})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_after_preflight", "bash", string(bashArgs)})
			default:
				emitFinalTextSSE(t, w, "preflight scenario done")
			}
		case "remote_seed":
			emitFinalTextSSE(t, w, "seeded on remote branch")
		case "offline_nav":
			switch curTurn {
			case 1:
				// P0-3: workspace bash MUST fail closed (never touch local!) while pi-go env use local (without explicit cwd) recovers and reports the resolved default cwd!
				bashArgs, _ := json.Marshal(map[string]any{"command": `touch ` + filepath.Join(realLocalDir, "MUST_NOT_EXIST")})
				recoverArgs, _ := json.Marshal(map[string]any{"args": []string{"env", "use", "local"}})
				emitToolCallsSSE(t, w,
					struct{ id, name, args string }{"call_offline_bash", "bash", string(bashArgs)},
					struct{ id, name, args string }{"call_pi_recover_local", "pi-go", string(recoverArgs)},
				)
			case 2:
				// After recovery to local, bash works on local again.
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'RECOVERED_LOCAL=%s\n' "$(pwd)"`})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_recovered_bash", "bash", string(bashArgs)})
			default:
				emitFinalTextSSE(t, w, "offline recovery done")
			}
		}
	}))
	defer providerServer.Close()
	writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

	rt, err := app.OpenProductionRuntime(ctx, app.ProductionConfig{
		WorkingDir: realLocalDir,
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		EnvManager: mgr,
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}, app.ProductionRuntimeOptions{
		ModelID: "openai/gpt-env",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime: %v", err)
	}
	defer func() {
		cancelWorker()
		_ = rt.Dispose(ctx)
	}()

	// Scenario 1 (P2-13g): Preflight rejects invalid env inside pi tool without aborting AgentLoop.
	if res, err := rt.Session().Run(ctx, "try bad env"); err != nil || !res.Succeeded() {
		t.Fatalf("preflight Run failed/aborted: res=%#v err=%v", res, err)
	}
	mu.Lock()
	badUseOut := allToolOutputs["call_bad_use"]
	afterPreflightOut := allToolOutputs["call_after_preflight"]
	mu.Unlock()
	if !strings.Contains(afterPreflightOut, "STILL_LOCAL="+realLocalDir) {
		t.Fatalf("expected post-preflight local bash to succeed, got %q (badUse=%q)", afterPreflightOut, badUseOut)
	}

	// Capture local leaf, switch to remote-box, seed a message on remote branch, then go back to local.
	localLeafID, ok := rt.Session().SessionManager().LeafID()
	if !ok || localLeafID == "" {
		t.Fatal("expected non-empty local leaf ID")
	}
	if _, err := rt.Session().SwitchEnvironment(ctx, "remote-box", realWorkerDir); err != nil {
		t.Fatalf("SwitchEnvironment to remote-box: %v", err)
	}
	mu.Lock()
	scenario = "remote_seed"
	turn = 0
	mu.Unlock()
	if res, err := rt.Session().Run(ctx, "remote message"); err != nil || !res.Succeeded() {
		t.Fatalf("remote seed Run: %#v, %v", res, err)
	}
	remoteLeafID, ok := rt.Session().SessionManager().LeafID()
	if !ok || remoteLeafID == "" {
		t.Fatal("expected non-empty remote leaf ID")
	}

	if _, err := rt.Session().NavigateTree(ctx, localLeafID, agent.NavigateTreeOptions{}); err != nil {
		t.Fatalf("NavigateTree to localLeaf: %v", err)
	}

	// Take remote-box OFFLINE!
	cancelWorker()
	select {
	case <-workerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not exit after cancel")
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, ok := mgr.GetInfo("remote-box"); ok && info.Status == env.StatusOffline {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// NavigateTree to the offline branch MUST succeed and switch active execution to fail-closed offline!
	if _, err := rt.Session().NavigateTree(ctx, remoteLeafID, agent.NavigateTreeOptions{}); err != nil {
		t.Fatalf("NavigateTree to offline remoteLeaf: %v", err)
	}

	// P0-3: Standalone bash and terminal open MUST fail closed with ErrOffline!
	if _, err := rt.Session().ExecuteBash(ctx, "pwd", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("ExecuteBash on offline branch = %v, want ErrOffline", err)
	}
	waitZero := time.Duration(0)
	if _, err := rt.Services().Terminals.Do(ctx, terminal.Request{Action: terminal.Open, Wait: &waitZero}, terminal.Agent); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("Terminals.Do(Open) on offline branch = %v, want ErrOffline", err)
	}

	// P0-3: Model bash tool MUST fail closed (never creates MUST_NOT_EXIST on local!),
	// while pi env use local succeeds and restores live local execution!
	mu.Lock()
	scenario = "offline_nav"
	turn = 0
	mu.Unlock()
	if res, err := rt.Session().Run(ctx, "attempt bash then recover"); err != nil || !res.Succeeded() {
		t.Fatalf("offline recovery Run: %#v, %v", res, err)
	}
	if _, statErr := os.Stat(filepath.Join(realLocalDir, "MUST_NOT_EXIST")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("SPLIT-BRAIN VIOLATION: offline branch bash executed on local host! statErr=%v", statErr)
	}
	mu.Lock()
	offlineBashOut := allToolOutputs["call_offline_bash"]
	recoverOut := allToolOutputs["call_pi_recover_local"]
	recoveredBashOut := allToolOutputs["call_recovered_bash"]
	mu.Unlock()
	if wantRecover := "Switched active environment to local (cwd: " + realLocalDir + ")"; !strings.Contains(recoverOut, wantRecover) {
		t.Fatalf("call_pi_recover_local = %q, want resolved cwd confirmation %q", recoverOut, wantRecover)
	}
	if !strings.Contains(strings.ToLower(offlineBashOut), "offline") {
		t.Fatalf("call_offline_bash = %q, want offline error", offlineBashOut)
	}
	if !strings.Contains(recoveredBashOut, "RECOVERED_LOCAL="+realLocalDir) {
		t.Fatalf("call_recovered_bash = %q, want RECOVERED_LOCAL=%s", recoveredBashOut, realLocalDir)
	}
}

func TestProductionProbeRemoteWorkingDirWhenEnvManagerNil(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake docker script test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	agentDir := testenv.AgentDir(t)
	const probedDir = "/remote/probed/work"
	fakeBin := t.TempDir()
	fakeDocker := filepath.Join(fakeBin, "docker")
	script := `#!/bin/sh
if [ "$1" = "inspect" ]; then
  echo "true"
  exit 0
fi
if [ "$1" = "exec" ]; then
  shift
  while [ $# -gt 0 ]; do
    case "$1" in
      -i|-t|-it) shift ;;
      -u|-w|-e) shift 2 ;;
      *) break ;;
    esac
  done
  shift # container name
  body="$*"
  case "$body" in
    *"uname -s"*)
      printf 'Linux\nx86_64\n/home/probe\n/remote/probed/work\n'
      exit 0
      ;;
    *"for name in .* *"*)
      case "$body" in
        *"p='/remote/probed/work'"*|*"p='/remote/probed'"*|*"p='/remote'"*|*"p='/'"*)
          exit 0
          ;;
        *)
          exit 44
          ;;
      esac
      ;;
    *"follow="*)
      case "$body" in
        *"p='/remote/probed/work'"*|*"p='/remote/probed'"*|*"p='/remote'"*|*"p='/'"*)
          printf 'dir 0 0 755\n'
          exit 0
          ;;
        *)
          exit 44
          ;;
      esac
      ;;
    *"pwd -P"*)
      printf '/remote/probed/work\n'
      exit 0
      ;;
  esac
  exit 44
fi
exit 0
`
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Persist a docker env config WITHOUT DefaultCWD in agentDir/environments.json.
	if err := env.SaveConfigs(agentDir, []env.Config{{
		ID:     "docker-probe",
		Name:   "Docker Probe",
		Driver: env.DriverDocker,
		Docker: &env.DockerConfig{Container: "fake-probe-ctr"},
	}}); err != nil {
		t.Fatalf("SaveConfigs: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		emitFinalTextSSE(t, w, "ok")
	}))
	defer server.Close()
	writeModelsJSON(t, agentDir, server.URL+"/v1", stringPointer("fixture-key"), nil)

	// P2-13f: EnvManager == nil, WorkingDir == "", EnvironmentID == "docker-probe"
	// MUST probe remote WorkingDir & PathStyle via env.Manager!
	rt, err := app.OpenProductionRuntime(ctx, app.ProductionConfig{
		WorkingDir: "",
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}, app.ProductionRuntimeOptions{
		ModelID:       "openai/gpt-probe",
		EnvironmentID: "docker-probe",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime(docker-probe with nil EnvManager): %v", err)
	}
	defer func() {
		if err := rt.Dispose(ctx); err != nil {
			t.Errorf("Dispose: %v", err)
		}
	}()

	if rt.Session().EnvironmentID() != "docker-probe" {
		t.Fatalf("EnvironmentID = %q, want docker-probe", rt.Session().EnvironmentID())
	}
	if rt.Services().CWD != probedDir {
		t.Fatalf("probed primary Services.CWD = %q, want %q", rt.Services().CWD, probedDir)
	}
	if _, activeCWD := rt.Session().ActiveEnvironment(); activeCWD != probedDir {
		t.Fatalf("probed activeCWD = %q, want %q", activeCWD, probedDir)
	}
}
