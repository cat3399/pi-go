package app_test

import (
	"bytes"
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
	agentruntime "github.com/cat3399/pi-go/internal/runtime"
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
	token, _, err := mgr.CreateWorker(env.Config{ID: workerID})
	if err != nil {
		unsub()
		_ = mgr.Close()
		t.Fatalf("CreateWorker: %v", err)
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
	coreSkillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(coreSkillFile, []byte("---\nname: core-skill\ndescription: Core-hosted skill\n---\nCORE_SKILL_INSTRUCTIONS\n"), 0o600); err != nil {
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
			skillArgs, _ := json.Marshal(map[string]any{"args": []string{"env", "read", "local", coreSkillFile}})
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
	wantUseOut := "Queued environment switch to remote-box (cwd: " + realWorkerDir + ") [worker,"
	if !strings.Contains(outputsCopy["call_use"], wantUseOut) || !strings.Contains(outputsCopy["call_use"], "It takes effect after this tool batch") {
		t.Fatalf("call_use = %q, want %q + subsequent tool calls guidance", outputsCopy["call_use"], wantUseOut)
	}
	if !strings.Contains(outputsCopy["call_same_batch"], "pwd="+realLocalDir) || !strings.Contains(outputsCopy["call_same_batch"], "worker=\n") {
		t.Fatalf("same-batch bash should have stayed on local env: %q", outputsCopy["call_same_batch"])
	}

	// 3. Turn 2: remote bash ran in realWorkerDir with ZERO Core secrets or host-local vars!
	wantRemote := "REMOTE_TURN2|pwd=" + realWorkerDir + "|env=remote-box|worker=from-remote-worker|key=|core=|exec=|file="
	if !strings.Contains(outputsCopy["call_remote_inspect"], wantRemote) {
		t.Fatalf("remote bash inspect output = %q\nwant substring: %q", outputsCopy["call_remote_inspect"], wantRemote)
	}

	// 4. Turn 3: Core docs & Core files (via env read local using <location> from <available_skills>) remained readable even while active env is remote!
	if !strings.Contains(promptsCopy[0], "<location>"+coreSkillFile+"</location>") {
		t.Fatalf("system prompt <available_skills> missing Core skill <location> %q:\n%s", coreSkillFile, promptsCopy[0])
	}
	if !strings.Contains(outputsCopy["call_docs"], "Core doc line 2") {
		t.Fatalf("docs read while remote = %q", outputsCopy["call_docs"])
	}
	if !strings.Contains(outputsCopy["call_skill"], "CORE_SKILL_INSTRUCTIONS") {
		t.Fatalf("env read local Core skill while remote = %q", outputsCopy["call_skill"])
	}

	// 5. Turn 4: overflow artifact stored in Core agentDir/artifacts, unified remote
	// hint omits Core-host absolute paths, and artifact is readable via pi-go artifact read!
	artifactDir := filepath.Join(agentDir, "artifacts")
	overflowOut := outputsCopy["call_overflow"]
	if strings.Contains(overflowOut, artifactDir) {
		t.Fatalf("remote overflow output leaked Core host artifactDir %s: %q", artifactDir, overflowOut)
	}
	wantArtifactHintRe := regexp.MustCompile(`Full output archived on Core as (pi-bash-[A-Za-z0-9._-]+\.log) \(read via pi-go tool args \["artifact", "read", "(pi-bash-[A-Za-z0-9._-]+\.log)", "--offset", "1", "--limit", "100"\]\)\.`)
	hintMatch := wantArtifactHintRe.FindStringSubmatch(overflowOut)
	if len(hintMatch) != 3 || hintMatch[1] != hintMatch[2] {
		t.Fatalf("overflow output missing unified Core artifact hint: %q", overflowOut)
	}
	if _, statErr := os.Stat(filepath.Join(artifactDir, hintMatch[1])); statErr != nil {
		t.Fatalf("overflow artifact file %s not found under %s: %v", hintMatch[1], artifactDir, statErr)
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
	// Verify system prompt advertises the pi-go control tool without duplicating it in Guidelines.
	prompt := extractSystemPrompt(captured)
	if !strings.Contains(prompt, "- pi-go: Control pi-go environments") {
		t.Fatalf("system prompt missing pi-go control tool snippet:\n%s", prompt)
	}
	if strings.Contains(prompt, "Use the pi-go control tool") {
		t.Fatalf("system prompt still contains duplicate control tool guideline:\n%s", prompt)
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

	token, _, err := mgr.CreateWorker(env.Config{ID: "remote-box"})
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
	if wantRecover := "Queued environment switch to local (cwd: " + realLocalDir + ")"; !strings.Contains(recoverOut, wantRecover) {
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
  echo "$4 started true"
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

func extractExecutionNotices(payload map[string]any) []string {
	input, _ := payload["input"].([]any)
	var notices []string
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || item["role"] != "user" {
			continue
		}
		if text, ok := item["content"].(string); ok {
			if strings.Contains(text, "[Execution environment]") {
				notices = append(notices, text)
			}
			continue
		}
		parts, _ := item["content"].([]any)
		for _, p := range parts {
			part, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok && strings.Contains(text, "[Execution environment]") {
				notices = append(notices, text)
			}
		}
	}
	return notices
}

func TestProductionSaveConfigDriverReplacementLiveEnvResolver(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake docker script test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	agentDir := testenv.AgentDir(t)
	localDir := t.TempDir()
	workDir := t.TempDir()
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		realWorkDir = workDir
	}
	if err := os.WriteFile(filepath.Join(realWorkDir, "sample.txt"), []byte("live-file-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realWorkDir, "AGENTS.md"), []byte("AGENTS_GEN_V1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeBin := t.TempDir()
	activeCtrFile := filepath.Join(fakeBin, "active_container")
	if err := os.WriteFile(activeCtrFile, []byte("ctr-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeDocker := filepath.Join(fakeBin, "docker")
	script := `#!/bin/sh
ACTIVE_CTR=$(cat "` + activeCtrFile + `")
if [ "$1" = "inspect" ]; then
  echo "$4 started true"
  exit 0
fi
if [ "$1" = "exec" ]; then
  shift
  workdir=""
  while [ $# -gt 0 ]; do
    case "$1" in
      -i|-t|-it) shift ;;
      -u) shift 2 ;;
      -w) workdir="$2"; shift 2 ;;
      -e) export "$2"; shift 2 ;;
      *) break ;;
    esac
  done
  container="$1"
  shift
  if [ "$container" != "$ACTIVE_CTR" ]; then
    echo "stale container $container (active=$ACTIVE_CTR)" >&2
    exit 1
  fi
  export FAKE_DOCKER_CONTAINER="$container"
  if [ -n "$workdir" ]; then
    cd "$workdir" || exit 1
  fi
  exec "$@"
fi
exit 1
`
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    localDir,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatalf("env.NewManager: %v", err)
	}
	defer mgr.Close()

	if _, err := mgr.SaveConfig(env.Config{
		ID:         "docker-live",
		Name:       "Docker Live",
		Driver:     env.DriverDocker,
		DefaultCWD: realWorkDir,
		Env:        map[string]string{"CONFIG_GEN": "v1"},
		Docker:     &env.DockerConfig{Container: "ctr-v1"},
	}); err != nil {
		t.Fatalf("SaveConfig v1: %v", err)
	}

	var (
		mu             sync.Mutex
		phase          = 1
		turn           int
		allToolOutputs = map[string]string{}
		lastPrompt     string
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		curPhase := phase
		turn++
		curTurn := turn
		lastPrompt = extractSystemPrompt(payload)
		for k, v := range extractToolOutputs(payload) {
			allToolOutputs[k] = v
		}
		mu.Unlock()

		switch curPhase {
		case 1:
			if curTurn == 1 {
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'V1|ctr=%s|gen=%s\n' "$FAKE_DOCKER_CONTAINER" "$CONFIG_GEN"`})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_v1", "bash", string(bashArgs)})
				return
			}
			emitFinalTextSSE(t, w, "v1 done")
		case 2:
			if curTurn == 1 {
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'V2|ctr=%s|gen=%s\n' "$FAKE_DOCKER_CONTAINER" "$CONFIG_GEN"`})
				readArgs, _ := json.Marshal(map[string]any{"path": "sample.txt"})
				emitToolCallsSSE(t, w,
					struct{ id, name, args string }{"call_v2_bash", "bash", string(bashArgs)},
					struct{ id, name, args string }{"call_v2_read", "read", string(readArgs)},
				)
				return
			}
			emitFinalTextSSE(t, w, "v2 done")
		case 3:
			if curTurn == 1 {
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'AFTER_RELOAD|ctr=%s|gen=%s\n' "$FAKE_DOCKER_CONTAINER" "$CONFIG_GEN"`})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_v2_after_reload", "bash", string(bashArgs)})
				return
			}
			emitFinalTextSSE(t, w, "after reload done")
		}
	}))
	defer providerServer.Close()
	writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

	rt, err := app.OpenProductionRuntime(ctx, app.ProductionConfig{
		WorkingDir: realWorkDir,
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		EnvManager: mgr,
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}, app.ProductionRuntimeOptions{
		ModelID:       "openai/gpt-env",
		EnvironmentID: "docker-live",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime: %v", err)
	}
	defer func() { _ = rt.Dispose(ctx) }()

	// Grab a reference to the v1 driver before SaveConfig replaces & closes it.
	oldDriver, err := mgr.Acquire(ctx, "docker-live")
	if err != nil {
		t.Fatalf("Acquire v1: %v", err)
	}

	if res, err := rt.Session().Run(ctx, "run on v1"); err != nil || !res.Succeeded() {
		t.Fatalf("v1 Run = %#v, %v", res, err)
	}
	mu.Lock()
	v1Out := allToolOutputs["call_v1"]
	mu.Unlock()
	if !strings.Contains(v1Out, "V1|ctr=ctr-v1|gen=v1") {
		t.Fatalf("v1 bash output = %q, want V1|ctr=ctr-v1|gen=v1", v1Out)
	}

	// Replace the docker-live driver via SaveConfig while the session is open!
	if err := os.WriteFile(activeCtrFile, []byte("ctr-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SaveConfig(env.Config{
		ID:         "docker-live",
		Name:       "Docker Live v2",
		Driver:     env.DriverDocker,
		DefaultCWD: realWorkDir,
		ShellPath:  "/bin/sh",
		Env:        map[string]string{"CONFIG_GEN": "v2", "PS1": "", "PS2": ""},
		Docker:     &env.DockerConfig{Container: "ctr-v2"},
	}); err != nil {
		t.Fatalf("SaveConfig v2: %v", err)
	}
	// Confirm SaveConfig replaced the driver and retired ctr-v1 (any pinned oldDriver call fails!).
	if newDriver, err := mgr.Acquire(ctx, "docker-live"); err != nil || newDriver == oldDriver {
		t.Fatalf("expected mgr.Acquire to return a fresh driver after SaveConfig: new=%v old=%v err=%v", newDriver, oldDriver, err)
	}
	if st, oldErr := oldDriver.Exec(ctx, env.ExecRequest{WorkingDir: realWorkDir, Command: "echo stale"}, nil); oldErr == nil && st.Code == 0 {
		t.Fatalf("expected stale old driver Exec to fail against retired ctr-v1, got status=%+v err=%v", st, oldErr)
	}
	if _, statErr := oldDriver.FileIO().Stat(ctx, realWorkDir); statErr == nil {
		t.Fatalf("expected stale old driver FileIO().Stat to fail against retired ctr-v1")
	}
	if err := os.WriteFile(filepath.Join(realWorkDir, "sample.txt"), []byte("live-file-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realWorkDir, "AGENTS.md"), []byte("AGENTS_GEN_V2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Retargeting a container invalidates execution even if its ID did not change.
	if _, err := rt.Session().ExecuteBash(ctx, "pwd", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("retargeted without explicit switch: %v", err)
	}
	if _, err := rt.Session().SwitchEnvironment(ctx, "docker-live", realWorkDir); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	phase = 2
	turn = 0
	mu.Unlock()
	if res, err := rt.Session().Run(ctx, "run bash and read on v2"); err != nil || !res.Succeeded() {
		t.Fatalf("v2 Run = %#v, %v", res, err)
	}
	mu.Lock()
	v2BashOut := allToolOutputs["call_v2_bash"]
	v2ReadOut := allToolOutputs["call_v2_read"]
	mu.Unlock()
	if !strings.Contains(v2BashOut, "V2|ctr=ctr-v2|gen=v2") {
		t.Fatalf("v2 bash output after SaveConfig = %q, want V2|ctr=ctr-v2|gen=v2", v2BashOut)
	}
	if !strings.Contains(v2ReadOut, "live-file-v2") {
		t.Fatalf("v2 read output after SaveConfig = %q, want live-file-v2", v2ReadOut)
	}

	// Standalone ExecuteBash MUST also use the live v2 driver!
	standaloneRes, err := rt.Session().ExecuteBash(ctx, `printf 'STANDALONE|ctr=%s|gen=%s\n' "$FAKE_DOCKER_CONTAINER" "$CONFIG_GEN"`, nil, agent.ExecuteBashOptions{})
	if err != nil || !strings.Contains(standaloneRes.Output, "STANDALONE|ctr=ctr-v2|gen=v2") {
		t.Fatalf("ExecuteBash after SaveConfig = %+v, %v", standaloneRes, err)
	}

	// Terminal open MUST also acquire the live v2 driver via ResolveDriver!
	waitZero := time.Duration(0)
	openedTerm, err := rt.Services().Terminals.Do(ctx, terminal.Request{Action: terminal.Open, Wait: &waitZero}, terminal.Agent)
	if err != nil {
		t.Fatalf("Terminals.Do(Open) after SaveConfig: %v", err)
	}
	waitTerm := 2 * time.Second
	runTerm, err := rt.Services().Terminals.Do(ctx, terminal.Request{
		Action:  terminal.Run,
		ID:      openedTerm.Terminal.ID,
		Command: `printf 'TERM_V2|ctr=%s|gen=%s\n' "$FAKE_DOCKER_CONTAINER" "$CONFIG_GEN"`,
		Wait:    &waitTerm,
	}, terminal.Agent)
	if err != nil || !strings.Contains(runTerm.Text, "TERM_V2|ctr=ctr-v2|gen=v2") {
		t.Fatalf("Terminals.Do(Run) after SaveConfig = %q, %v", runTerm.Text, err)
	}
	_, _ = rt.Services().Terminals.Do(ctx, terminal.Request{Action: terminal.Close, ID: openedTerm.Terminal.ID}, terminal.Agent)

	// Reload (model.Runtime + resource.Service + ReloadTools) MUST succeed using live v2 driver!
	if err := rt.Session().Reload(ctx, agent.ReloadOptions{}); err != nil {
		t.Fatalf("Session.Reload after SaveConfig: %v", err)
	}

	mu.Lock()
	phase = 3
	turn = 0
	mu.Unlock()
	if res, err := rt.Session().Run(ctx, "run after reload"); err != nil || !res.Succeeded() {
		t.Fatalf("after-reload Run = %#v, %v", res, err)
	}
	mu.Lock()
	afterReloadBash := allToolOutputs["call_v2_after_reload"]
	reloadedPrompt := lastPrompt
	mu.Unlock()
	if !strings.Contains(afterReloadBash, "AFTER_RELOAD|ctr=ctr-v2|gen=v2") {
		t.Fatalf("bash after reload = %q, want AFTER_RELOAD|ctr=ctr-v2|gen=v2", afterReloadBash)
	}
	if !strings.Contains(reloadedPrompt, "AGENTS_GEN_V2") {
		t.Fatalf("reloaded system prompt did not pick up updated AGENTS.md via live EnvResolver:\n%s", reloadedPrompt)
	}
}

func startStoppableTestWorker(t *testing.T, mgr *env.Manager, workerID, workerDir string) func() {
	t.Helper()
	token, _, err := mgr.CreateWorker(env.Config{ID: workerID})
	if err != nil {
		t.Fatal(err)
	}
	return connectTestWorker(t, mgr, workerID, workerDir, token)
}

func connectTestWorker(t *testing.T, mgr *env.Manager, workerID, workerDir, token string) (stop func()) {
	t.Helper()
	statusCh := make(chan env.Status, 16)
	unsub := mgr.Subscribe(func(ev env.Event) {
		if ev.Type == env.EventStatusChanged && ev.EnvID == workerID {
			select {
			case statusCh <- ev.Info.Status:
			default:
			}
		}
	})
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
			Name:         "Stoppable Worker",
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

	select {
	case <-connectedCh:
	case err := <-workerDone:
		cancelWorker()
		wsSrv.Close()
		unsub()
		t.Fatalf("worker exited early: %v", err)
	case <-time.After(5 * time.Second):
		cancelWorker()
		wsSrv.Close()
		unsub()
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
			t.Fatal("timed out waiting for worker online")
		}
	}
online:
	var once sync.Once
	return func() {
		once.Do(func() {
			cancelWorker()
			select {
			case <-workerDone:
			case <-time.After(3 * time.Second):
			}
			wsSrv.Close()
			offlineDeadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(offlineDeadline) {
				if info, ok := mgr.GetInfo(workerID); ok && info.Status == env.StatusOffline {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			unsub()
		})
	}
}

func TestProductionOfflineReopenAndRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}

	t.Run("PrimaryOfflineActiveLocal", func(t *testing.T) {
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

		// Core global AGENTS.md vs remote primary AGENTS.md.
		if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("CORE_GLOBAL_AGENTS_RULE\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWorkerDir, "AGENTS.md"), []byte("REMOTE_PRIMARY_ONLY_RULE\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		mgr, err := env.NewManager(env.ManagerOptions{
			AgentDir:    agentDir,
			LocalCWD:    realLocalDir,
			IdleTimeout: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		stopWorker := startStoppableTestWorker(t, mgr, "remote-box", realWorkerDir)
		defer stopWorker()

		var (
			mu             sync.Mutex
			phase          = 1
			turn           int
			reopenPrompt   string
			allToolOutputs = map[string]string{}
		)
		providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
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
			mu.Unlock()

			if curPhase == 1 {
				emitFinalTextSSE(t, w, "seeded on local active")
				return
			}
			if curTurn == 1 {
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'LOCAL_LIVE=%s\n' "$(pwd)"`})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_local_bash", "bash", string(bashArgs)})
				return
			}
			emitFinalTextSSE(t, w, "local execution succeeded while primary offline")
		}))
		defer providerServer.Close()
		writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

		sessionPath := filepath.Join(agentDir, "sessions", "primary-offline-active-local.jsonl")
		cfg := app.ProductionConfig{
			WorkingDir: realWorkerDir,
			AgentDir:   agentDir,
			DocsDir:    t.TempDir(),
			EnvManager: mgr,
			Environment: []string{
				"PATH=" + os.Getenv("PATH"),
			},
		}

		// Phase 1: Create session on remote-box, switch active to local, persist turn.
		rt1, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
			SessionPath:   sessionPath,
			ModelID:       "openai/gpt-env",
			EnvironmentID: "remote-box",
		})
		if err != nil {
			t.Fatalf("phase 1 OpenProductionRuntime: %v", err)
		}
		if _, err := rt1.Session().SwitchEnvironment(ctx, env.LocalID, realLocalDir); err != nil {
			t.Fatalf("SwitchEnvironment to local: %v", err)
		}
		if res, err := rt1.Session().Run(ctx, "seed persisted session"); err != nil || !res.Succeeded() {
			t.Fatalf("phase 1 Run = %#v, %v", res, err)
		}
		if err := rt1.Dispose(ctx); err != nil {
			t.Fatalf("rt1.Dispose: %v", err)
		}

		// Take primary remote-box OFFLINE!
		stopWorker()

		// Phase 2: Reopen session while primary remote-box is offline and active is local.
		mu.Lock()
		phase = 2
		turn = 0
		mu.Unlock()

		rt2, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
			SessionPath: sessionPath,
			ModelID:     "openai/gpt-env",
		})
		if err != nil {
			t.Fatalf("reopen with offline primary / online local failed: %v", err)
		}
		defer func() { _ = rt2.Dispose(ctx) }()

		// Expect a non-fatal warning diagnostic about offline primary environment.
		sawPrimaryWarn := false
		for _, diag := range rt2.Diagnostics() {
			if diag.Kind == agentruntime.DiagnosticWarning && strings.Contains(diag.Message, "remote-box") {
				sawPrimaryWarn = true
			}
		}
		if !sawPrimaryWarn {
			t.Fatalf("expected DiagnosticWarning mentioning remote-box, got %+v", rt2.Diagnostics())
		}
		if rt2.Services().EnvironmentID != "remote-box" || rt2.Services().CWD != realWorkerDir {
			t.Fatalf("primary anchor = (%q, %q), want (remote-box, %q)", rt2.Services().EnvironmentID, rt2.Services().CWD, realWorkerDir)
		}
		if activeID, activeCWD := rt2.Session().ActiveEnvironment(); activeID != env.LocalID || activeCWD != realLocalDir {
			t.Fatalf("reopened ActiveEnvironment = (%q, %q), want (local, %q)", activeID, activeCWD, realLocalDir)
		}
		if offline, reason := rt2.Session().ActiveEnvironmentOffline(); offline {
			t.Fatalf("local active environment unexpectedly marked offline: %q", reason)
		}

		if res, err := rt2.Session().Run(ctx, "run local bash"); err != nil || !res.Succeeded() {
			t.Fatalf("phase 2 Run = %#v, %v", res, err)
		}
		mu.Lock()
		gotPrompt := reopenPrompt
		gotBash := allToolOutputs["call_local_bash"]
		mu.Unlock()
		if !strings.Contains(gotPrompt, "CORE_GLOBAL_AGENTS_RULE") {
			t.Fatalf("degraded prompt missing Core global AGENTS.md:\n%s", gotPrompt)
		}
		if strings.Contains(gotPrompt, "REMOTE_PRIMARY_ONLY_RULE") {
			t.Fatalf("degraded prompt unexpectedly loaded offline remote AGENTS.md:\n%s", gotPrompt)
		}
		if !strings.Contains(gotBash, "LOCAL_LIVE="+realLocalDir) {
			t.Fatalf("local bash output = %q, want LOCAL_LIVE=%s", gotBash, realLocalDir)
		}
	})

	t.Run("ActiveRemoteOfflineFailClosedAndRecover", func(t *testing.T) {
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

		mgr, err := env.NewManager(env.ManagerOptions{
			AgentDir:    agentDir,
			LocalCWD:    realLocalDir,
			IdleTimeout: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		stopWorker := startStoppableTestWorker(t, mgr, "remote-box", realWorkerDir)
		defer stopWorker()

		var (
			mu             sync.Mutex
			phase          = 1
			turn           int
			turnNotices    = map[int][]string{}
			allToolOutputs = map[string]string{}
		)
		providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			curPhase := phase
			turn++
			curTurn := turn
			for k, v := range extractToolOutputs(payload) {
				allToolOutputs[k] = v
			}
			if curPhase == 2 {
				turnNotices[curTurn] = extractExecutionNotices(payload)
			}
			mu.Unlock()

			if curPhase == 1 {
				emitFinalTextSSE(t, w, "seeded on remote-box")
				return
			}
			switch curTurn {
			case 1:
				bashArgs, _ := json.Marshal(map[string]any{"command": `touch ` + filepath.Join(realLocalDir, "MUST_NOT_EXIST_REOPEN")})
				useLocalArgs, _ := json.Marshal(map[string]any{"args": []string{"env", "use", "local", realLocalDir}})
				emitToolCallsSSE(t, w,
					struct{ id, name, args string }{"call_offline_bash", "bash", string(bashArgs)},
					struct{ id, name, args string }{"call_recover_local", "pi-go", string(useLocalArgs)},
				)
			case 2:
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'RECOVERED_AFTER_REOPEN=%s\n' "$(pwd)"`})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_recovered_bash", "bash", string(bashArgs)})
			default:
				emitFinalTextSSE(t, w, "recovered to local after offline reopen")
			}
		}))
		defer providerServer.Close()
		writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

		sessionPath := filepath.Join(agentDir, "sessions", "active-remote-offline-reopen.jsonl")
		cfg := app.ProductionConfig{
			WorkingDir: realWorkerDir,
			AgentDir:   agentDir,
			DocsDir:    t.TempDir(),
			EnvManager: mgr,
			Environment: []string{
				"PATH=" + os.Getenv("PATH"),
			},
		}

		// Phase 1: Create session directly on remote-box (primary=remote-box, active=remote-box), persist turn.
		rt1, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
			SessionPath:   sessionPath,
			ModelID:       "openai/gpt-env",
			EnvironmentID: "remote-box",
		})
		if err != nil {
			t.Fatalf("phase 1 OpenProductionRuntime: %v", err)
		}
		if res, err := rt1.Session().Run(ctx, "seed on remote-box"); err != nil || !res.Succeeded() {
			t.Fatalf("phase 1 Run = %#v, %v", res, err)
		}
		if err := rt1.Dispose(ctx); err != nil {
			t.Fatalf("rt1.Dispose: %v", err)
		}

		// Take remote-box OFFLINE!
		stopWorker()

		// Phase 2: Reopen persisted session; MUST open in fail-closed offline mode (no deadlock!).
		mu.Lock()
		phase = 2
		turn = 0
		mu.Unlock()

		rt2, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
			SessionPath: sessionPath,
			ModelID:     "openai/gpt-env",
		})
		if err != nil {
			t.Fatalf("reopen on offline active remote-box failed: %v", err)
		}
		defer func() { _ = rt2.Dispose(ctx) }()

		if activeID, activeCWD := rt2.Session().ActiveEnvironment(); activeID != "remote-box" || activeCWD != realWorkerDir {
			t.Fatalf("reopened ActiveEnvironment = (%q, %q), want (remote-box, %q)", activeID, activeCWD, realWorkerDir)
		}
		if offline, reason := rt2.Session().ActiveEnvironmentOffline(); !offline || reason == "" {
			t.Fatalf("ActiveEnvironmentOffline = (%v, %q), want (true, non-empty)", offline, reason)
		}

		// Standalone bash & terminal open MUST fail closed with ErrOffline!
		if _, err := rt2.Session().ExecuteBash(ctx, "pwd", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
			t.Fatalf("ExecuteBash on offline reopened session = %v, want ErrOffline", err)
		}
		waitZero := time.Duration(0)
		if _, err := rt2.Services().Terminals.Do(ctx, terminal.Request{Action: terminal.Open, Wait: &waitZero}, terminal.Agent); !errors.Is(err, env.ErrOffline) {
			t.Fatalf("Terminals.Do(Open) on offline reopened session = %v, want ErrOffline", err)
		}

		// Run: workspace bash fails closed while pi-go env use local recovers cleanly!
		if res, err := rt2.Session().Run(ctx, "try bash then switch to local"); err != nil || !res.Succeeded() {
			t.Fatalf("phase 2 Run = %#v, %v", res, err)
		}
		if _, statErr := os.Stat(filepath.Join(realLocalDir, "MUST_NOT_EXIST_REOPEN")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("SPLIT-BRAIN VIOLATION: offline reopened bash executed on local host: statErr=%v", statErr)
		}
		mu.Lock()
		offlineBashOut := allToolOutputs["call_offline_bash"]
		recoverOut := allToolOutputs["call_recover_local"]
		recoveredBashOut := allToolOutputs["call_recovered_bash"]
		turn1Notices := append([]string(nil), turnNotices[1]...)
		turn2Notices := append([]string(nil), turnNotices[2]...)
		mu.Unlock()

		if !strings.Contains(strings.ToLower(offlineBashOut), "offline") {
			t.Fatalf("call_offline_bash = %q, want offline error", offlineBashOut)
		}
		if !strings.Contains(recoverOut, "Queued environment switch to local (cwd: "+realLocalDir+")") {
			t.Fatalf("call_recover_local = %q", recoverOut)
		}
		if !strings.Contains(recoveredBashOut, "RECOVERED_AFTER_REOPEN="+realLocalDir) {
			t.Fatalf("call_recovered_bash = %q", recoveredBashOut)
		}
		if len(turn1Notices) != 1 || !strings.Contains(turn1Notices[0], "remote-box is currently offline") {
			t.Fatalf("turn 1 offline execution notice = %#v", turn1Notices)
		}
		// Turn 2 follows the agent's own pi-go env use local: no redundant notice appended (count remains 1).
		if len(turn2Notices) != 1 {
			t.Fatalf("turn 2 after agent env use recovery should not duplicate notice = %#v", turn2Notices)
		}
		if offline, reason := rt2.Session().ActiveEnvironmentOffline(); offline {
			t.Fatalf("expected ActiveEnvironmentOffline false after recovery, got reason %q", reason)
		}
	})
}

func TestProductionDynamicExecutionEnvironmentNoticeEndToEnd(t *testing.T) {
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

	mgr, stopWorker := startConnectedTestWorker(t, agentDir, realLocalDir, "remote-box", realWorkerDir, nil)
	defer stopWorker()

	var (
		mu             sync.Mutex
		callNum        int
		systemPrompts  []string
		noticesPerCall = map[int][]string{}
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		callNum++
		cur := callNum
		systemPrompts = append(systemPrompts, extractSystemPrompt(payload))
		noticesPerCall[cur] = extractExecutionNotices(payload)
		mu.Unlock()

		switch cur {
		case 1:
			// Run 1 (Turn 1 on local).
			emitFinalTextSSE(t, w, "turn 1 on local ok")
		case 2:
			// Run 2 (after idle SwitchEnvironment -> remote-box).
			emitFinalTextSSE(t, w, "turn 2 after idle switch ok")
		case 3:
			// Run 3 turn 1: mid-run pi-go env use local.
			useLocal, _ := json.Marshal(map[string]any{"args": []string{"env", "use", "local", realLocalDir}})
			emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_mid_switch", "pi-go", string(useLocal)})
		case 4:
			// Run 3 turn 2: after mid-run switch committed -> now initiate handoff.
			handoffArgs, _ := json.Marshal(map[string]any{
				"args":  []string{"session", "context", "new", "--request-id", "ctx-notice-handoff", "--handoff-stdin"},
				"stdin": "Carry forward on local after mid-run switch.",
			})
			emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_handoff", "pi-go", string(handoffArgs)})
		case 5:
			// Run 3 turn 3: first turn in fresh post-handoff context window!
			emitFinalTextSSE(t, w, "post-handoff window ok")
		default:
			t.Errorf("unexpected provider call %d", cur)
			emitFinalTextSSE(t, w, "unexpected")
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
	defer func() { _ = rt.Dispose(ctx) }()

	// 1. Turn 1: initial run on local.
	if res, err := rt.Session().Run(ctx, "initial local prompt"); err != nil || !res.Succeeded() {
		t.Fatalf("Run 1 = %#v, %v", res, err)
	}
	// 2. Manual user SwitchEnvironment while idle -> remote-box, then Run 2.
	if _, err := rt.Session().SwitchEnvironmentWithSource(ctx, "remote-box", realWorkerDir, "user"); err != nil {
		t.Fatalf("idle SwitchEnvironmentWithSource: %v", err)
	}
	if res, err := rt.Session().Run(ctx, "after idle switch prompt"); err != nil || !res.Succeeded() {
		t.Fatalf("Run 2 = %#v, %v", res, err)
	}
	// 3 & 4. Mid-run pi-go env use local + post-handoff new context window.
	if res, err := rt.Session().Run(ctx, "mid-run switch and handoff"); err != nil || !res.Succeeded() {
		t.Fatalf("Run 3 = %#v, %v", res, err)
	}

	mu.Lock()
	promptsCopy := append([]string(nil), systemPrompts...)
	noticesCopy := make(map[int][]string, len(noticesPerCall))
	for k, v := range noticesPerCall {
		noticesCopy[k] = append([]string(nil), v...)
	}
	mu.Unlock()

	if len(promptsCopy) != 5 {
		t.Fatalf("expected 5 provider turns, got %d", len(promptsCopy))
	}
	// Static SystemPrompt MUST remain byte-for-byte unchanged across all 5 turns!
	for i := 1; i < len(promptsCopy); i++ {
		if promptsCopy[i] != promptsCopy[0] {
			t.Fatalf("static SystemPrompt mutated at turn %d!\nwant:\n%s\ngot:\n%s", i+1, promptsCopy[0], promptsCopy[i])
		}
	}

	// Turn 1: plain untouched local session emits zero extra notice (zero degradation).
	if n := noticesCopy[1]; len(n) != 0 {
		t.Fatalf("turn 1 notices = %#v, want empty for plain untouched local", n)
	}
	// Turn 2: after idle user switch -> explicit user-switch notice inserted before user prompt.
	if n := noticesCopy[2]; len(n) != 1 || !strings.Contains(n[0], "User switched execution environment: local ("+realLocalDir+") -> remote-box ("+realWorkerDir+") [worker,") {
		t.Fatalf("turn 2 notices = %#v", n)
	}
	// Turn 3: still on remote-box -> NO duplicate notice emitted (count stays 1).
	if n := noticesCopy[3]; len(n) != 1 {
		t.Fatalf("turn 3 should not duplicate unchanged notice, got %#v", n)
	}
	// Turn 4: after mid-run pi-go env use local -> agent already got full metadata in tool result, zero duplicate notice (count stays 1).
	if n := noticesCopy[4]; len(n) != 1 {
		t.Fatalf("turn 4 after agent env use should not duplicate notice = %#v", n)
	}
	// Turn 5: fresh post-handoff context window (branch had env switches) -> exactly 1 fresh Current notice with active local env!
	if n := noticesCopy[5]; len(n) != 1 || !strings.Contains(n[0], "Current: local (local,") || !strings.Contains(n[0], "Working directory: "+realLocalDir) {
		t.Fatalf("turn 5 notices in post-handoff window = %#v", n)
	}
}

func TestProductionControlSkillReadSettingsSkillsWhileRemote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	agentDir := testenv.AgentDir(t)
	localDir := t.TempDir()
	workerDir := t.TempDir()
	realWorkerDir, err := filepath.EvalSymlinks(workerDir)
	if err != nil {
		realWorkerDir = workerDir
	}

	// Custom Core skill outside <agentDir>/skills, configured via settings.skills.
	extraSkillsRoot := t.TempDir()
	customSkillDir := filepath.Join(extraSkillsRoot, "custom-ops")
	if err := os.MkdirAll(customSkillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	customSkillFile := filepath.Join(customSkillDir, "SKILL.md")
	if err := os.WriteFile(customSkillFile, []byte("---\nname: custom-ops\ndescription: Custom settings.skills entry\n---\nCUSTOM_SETTINGS_SKILL_BODY_OK\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settingsJSON, err := json.Marshal(map[string]any{
		"skills": []string{extraSkillsRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), settingsJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, stopWorker := startConnectedTestWorker(t, agentDir, localDir, "remote-box", realWorkerDir, nil)
	defer stopWorker()

	var (
		mu             sync.Mutex
		turn           int
		systemPrompt   string
		allToolOutputs = map[string]string{}
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		turn++
		curTurn := turn
		if systemPrompt == "" {
			systemPrompt = extractSystemPrompt(payload)
		}
		for k, v := range extractToolOutputs(payload) {
			allToolOutputs[k] = v
		}
		mu.Unlock()

		if curTurn == 1 {
			readArgs, _ := json.Marshal(map[string]any{"args": []string{"env", "read", "local", customSkillFile}})
			removedArgs, _ := json.Marshal(map[string]any{"args": []string{"skill", "list"}})
			emitToolCallsSSE(t, w,
				struct{ id, name, args string }{"call_skill_read", "pi-go", string(readArgs)},
				struct{ id, name, args string }{"call_skill_removed", "pi-go", string(removedArgs)},
			)
			return
		}
		emitFinalTextSSE(t, w, "skill read verified")
	}))
	defer providerServer.Close()
	writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

	rt, err := app.OpenProductionRuntime(ctx, app.ProductionConfig{
		WorkingDir: realWorkerDir,
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		EnvManager: mgr,
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}, app.ProductionRuntimeOptions{
		ModelID:       "openai/gpt-env",
		EnvironmentID: "remote-box",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime: %v", err)
	}
	defer func() { _ = rt.Dispose(ctx) }()

	if res, err := rt.Session().Run(ctx, "read custom-ops skill on Core"); err != nil || !res.Succeeded() {
		t.Fatalf("Run = %#v, %v", res, err)
	}
	mu.Lock()
	gotPrompt := systemPrompt
	readOut := allToolOutputs["call_skill_read"]
	removedOut := allToolOutputs["call_skill_removed"]
	mu.Unlock()

	if !strings.Contains(gotPrompt, "<available_skills>") ||
		!strings.Contains(gotPrompt, "<name>custom-ops</name>") ||
		!strings.Contains(gotPrompt, "<location>"+customSkillFile+"</location>") {
		t.Fatalf("system prompt <available_skills> missing custom-ops <location> %q:\n%s", customSkillFile, gotPrompt)
	}
	if !strings.Contains(readOut, "CUSTOM_SETTINGS_SKILL_BODY_OK") {
		t.Fatalf("pi-go env read local custom-ops while active env is remote = %q", readOut)
	}
	if !strings.Contains(removedOut, `unknown or disallowed pi-go control command "skill"`) {
		t.Fatalf("removed skill subcommand output = %q", removedOut)
	}
}

func TestRunProductionEnvFlagAndValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	agentDir := testenv.AgentDir(t)
	localDir := t.TempDir()
	workerDir := t.TempDir()
	realWorkerDir, err := filepath.EvalSymlinks(workerDir)
	if err != nil {
		realWorkerDir = workerDir
	}

	mgr, stopWorker := startConnectedTestWorker(t, agentDir, localDir, "remote-flag", realWorkerDir, nil)
	defer stopWorker()

	var (
		mu             sync.Mutex
		turn           int
		allToolOutputs = map[string]string{}
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		turn++
		curTurn := turn
		for k, v := range extractToolOutputs(payload) {
			allToolOutputs[k] = v
		}
		mu.Unlock()
		if curTurn == 1 {
			bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'ENV_FLAG_PWD=%s\n' "$(pwd)"`})
			emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_flag_bash", "bash", string(bashArgs)})
			return
		}
		emitFinalTextSSE(t, w, "env-flag-ok")
	}))
	defer providerServer.Close()
	writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

	cfg := app.ProductionConfig{
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		EnvManager: mgr,
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}

	// Reject invalid --env ID and duplicate --env flag.
	for _, badArgs := range [][]string{
		{"--env", "../bad", "-p", "hi"},
		{"--env", "a", "--env", "b", "-p", "hi"},
		{"--env"},
	} {
		var out, errBuf bytes.Buffer
		if code := app.RunProduction(ctx, cfg, badArgs, &out, &errBuf); code != app.ExitFailure {
			t.Fatalf("RunProduction(%v) = %d, want failure (stderr=%q)", badArgs, code, errBuf.String())
		}
	}

	// Valid --env remote-flag runs directly against remote-flag's DefaultCWD!
	var stdout, stderr bytes.Buffer
	code := app.RunProduction(ctx, cfg, []string{
		"--env", "remote-flag",
		"--model", "openai/gpt-env",
		"-p", "check pwd via --env",
	}, &stdout, &stderr)
	if code != app.ExitSuccess || !strings.Contains(stdout.String(), "env-flag-ok") {
		t.Fatalf("RunProduction(--env remote-flag) = %d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	mu.Lock()
	bashOut := allToolOutputs["call_flag_bash"]
	mu.Unlock()
	if !strings.Contains(bashOut, "ENV_FLAG_PWD="+realWorkerDir) {
		t.Fatalf("bash output via --env remote-flag = %q, want ENV_FLAG_PWD=%s", bashOut, realWorkerDir)
	}
}

func TestProductionWorkerDisconnectMidSessionAndReconnectRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker end-to-end test")
	}

	t.Run("MidSessionDisconnectEmitsOfflineNoticeAndReloadFailsClosed", func(t *testing.T) {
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

		mgr, err := env.NewManager(env.ManagerOptions{
			AgentDir:    agentDir,
			LocalCWD:    realLocalDir,
			IdleTimeout: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		stopWorker := startStoppableTestWorker(t, mgr, "remote-drop", realWorkerDir)
		defer stopWorker()

		var (
			mu             sync.Mutex
			callNum        int
			noticesPerCall = map[int][]string{}
			allToolOutputs = map[string]string{}
		)
		providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			callNum++
			cur := callNum
			noticesPerCall[cur] = extractExecutionNotices(payload)
			for k, v := range extractToolOutputs(payload) {
				allToolOutputs[k] = v
			}
			mu.Unlock()

			switch cur {
			case 1:
				bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'ONLINE_PWD=%s\n' "$(pwd)"`})
				emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_online", "bash", string(bashArgs)})
			case 2:
				emitFinalTextSSE(t, w, "online turn ok")
			case 3:
				// Next turn after mid-session disconnect: receives offline notice in conversation context!
				emitFinalTextSSE(t, w, "noticed worker offline")
			default:
				emitFinalTextSSE(t, w, "done")
			}
		}))
		defer providerServer.Close()
		writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

		rt, err := app.OpenProductionRuntime(ctx, app.ProductionConfig{
			WorkingDir: realWorkerDir,
			AgentDir:   agentDir,
			DocsDir:    t.TempDir(),
			EnvManager: mgr,
			Environment: []string{
				"PATH=" + os.Getenv("PATH"),
			},
		}, app.ProductionRuntimeOptions{
			ModelID:       "openai/gpt-env",
			EnvironmentID: "remote-drop",
		})
		if err != nil {
			t.Fatalf("OpenProductionRuntime: %v", err)
		}
		defer func() { _ = rt.Dispose(ctx) }()

		if res, err := rt.Session().Run(ctx, "run while worker online"); err != nil || !res.Succeeded() {
			t.Fatalf("online Run = %#v, %v", res, err)
		}
		mu.Lock()
		onlineOut := allToolOutputs["call_online"]
		turn1Notices := append([]string(nil), noticesPerCall[1]...)
		mu.Unlock()
		if !strings.Contains(onlineOut, "ONLINE_PWD="+realWorkerDir) {
			t.Fatalf("online bash output = %q", onlineOut)
		}
		if len(turn1Notices) != 1 || !strings.Contains(turn1Notices[0], "Current: remote-drop (worker,") || strings.Contains(turn1Notices[0], "offline") {
			t.Fatalf("turn 1 online notices = %#v", turn1Notices)
		}

		// Disconnect the worker mid-session!
		stopWorker()

		// Next turn MUST detect live envManager StatusOffline and emit an offline notice!
		if res, err := rt.Session().Run(ctx, "next turn after disconnect"); err != nil || !res.Succeeded() {
			t.Fatalf("post-disconnect Run = %#v, %v", res, err)
		}
		mu.Lock()
		turn3Notices := append([]string(nil), noticesPerCall[3]...)
		mu.Unlock()
		if len(turn3Notices) != 2 || !strings.Contains(turn3Notices[1], "remote-drop is currently offline") {
			t.Fatalf("post-disconnect notices = %#v, want second notice with remote-drop is currently offline", turn3Notices)
		}

		// Reload keeps execution suspended while the transport is down.
		if err := rt.Session().Reload(ctx, agent.ReloadOptions{}); err != nil {
			t.Fatalf("Reload while offline: %v", err)
		}
		if offline, reason := rt.Session().ActiveEnvironmentOffline(); !offline || reason == "" {
			t.Fatalf("ActiveEnvironmentOffline after offline Reload = (%v, %q), want (true, non-empty)", offline, reason)
		}
		if _, err := rt.Session().ExecuteBash(ctx, "pwd", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
			t.Fatalf("ExecuteBash after offline Reload = %v, want ErrOffline", err)
		}
	})

	t.Run("OfflineOpenThenReconnectRequiresExplicitSelection", func(t *testing.T) {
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

		mgr, err := env.NewManager(env.ManagerOptions{
			AgentDir:    agentDir,
			LocalCWD:    realLocalDir,
			IdleTimeout: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		// A reconnect uses the same pairing. Rotating its token would invalidate
		// the session independently of the disconnect under test.
		token, _, err := mgr.CreateWorker(env.Config{ID: "remote-rec"})
		if err != nil {
			t.Fatal(err)
		}
		stopFirst := connectTestWorker(t, mgr, "remote-rec", realWorkerDir, token)

		var (
			mu             sync.Mutex
			phase          = 1
			turn           int
			noticesByPhase = map[int][]string{}
			allToolOutputs = map[string]string{}
		)
		providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			curPhase := phase
			turn++
			curTurn := turn
			noticesByPhase[curPhase] = extractExecutionNotices(payload)
			for k, v := range extractToolOutputs(payload) {
				allToolOutputs[k] = v
			}
			mu.Unlock()

			switch curPhase {
			case 1:
				emitFinalTextSSE(t, w, "seeded on remote-rec")
			case 2:
				// Reopened while offline: bash fails closed!
				if curTurn == 1 {
					bashArgs, _ := json.Marshal(map[string]any{"command": `echo SHOULD_FAIL_OFFLINE`})
					emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_still_offline", "bash", string(bashArgs)})
					return
				}
				emitFinalTextSSE(t, w, "acknowledged offline")
			case 3:
				// Worker explicitly selected after the reconnect.
				if curTurn == 1 {
					bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'RECONNECTED_LIVE=%s\n' "$(pwd)"`})
					emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_reconnected", "bash", string(bashArgs)})
					return
				}
				emitFinalTextSSE(t, w, "recovered live on remote-rec")
			default:
				emitFinalTextSSE(t, w, "done")
			}
		}))
		defer providerServer.Close()
		writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

		sessionPath := filepath.Join(agentDir, "sessions", "reconnect-recovery.jsonl")
		cfg := app.ProductionConfig{
			WorkingDir: realWorkerDir,
			AgentDir:   agentDir,
			DocsDir:    t.TempDir(),
			EnvManager: mgr,
			Environment: []string{
				"PATH=" + os.Getenv("PATH"),
			},
		}

		// Phase 1: create and persist a session on remote-rec, then stop worker.
		rt1, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
			SessionPath:   sessionPath,
			ModelID:       "openai/gpt-env",
			EnvironmentID: "remote-rec",
		})
		if err != nil {
			stopFirst()
			t.Fatalf("phase 1 OpenProductionRuntime: %v", err)
		}
		if res, err := rt1.Session().Run(ctx, "seed remote-rec session"); err != nil || !res.Succeeded() {
			_ = rt1.Dispose(ctx)
			stopFirst()
			t.Fatalf("phase 1 Run = %#v, %v", res, err)
		}
		if err := rt1.Dispose(ctx); err != nil {
			stopFirst()
			t.Fatalf("rt1.Dispose: %v", err)
		}
		stopFirst()

		// Phase 2: reopen while remote-rec is offline -> fail-closed offline mode.
		mu.Lock()
		phase = 2
		turn = 0
		mu.Unlock()
		rt2, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
			SessionPath: sessionPath,
			ModelID:     "openai/gpt-env",
		})
		if err != nil {
			t.Fatalf("phase 2 reopen while offline: %v", err)
		}
		defer func() { _ = rt2.Dispose(ctx) }()

		if offline, reason := rt2.Session().ActiveEnvironmentOffline(); !offline || reason == "" {
			t.Fatalf("rt2 ActiveEnvironmentOffline = (%v, %q), want (true, non-empty)", offline, reason)
		}
		if res, err := rt2.Session().Run(ctx, "try while offline"); err != nil || !res.Succeeded() {
			t.Fatalf("phase 2 Run = %#v, %v", res, err)
		}
		mu.Lock()
		offlineToolOut := allToolOutputs["call_still_offline"]
		phase2Notices := append([]string(nil), noticesByPhase[2]...)
		mu.Unlock()
		if !strings.Contains(strings.ToLower(offlineToolOut), "offline") {
			t.Fatalf("call_still_offline = %q, want offline error", offlineToolOut)
		}
		if len(phase2Notices) == 0 || !strings.Contains(phase2Notices[len(phase2Notices)-1], "remote-rec is currently offline") {
			t.Fatalf("phase 2 notices = %#v", phase2Notices)
		}

		// Phase 3: reconnect alone must leave workspace operations suspended.
		stopSecond := connectTestWorker(t, mgr, "remote-rec", realWorkerDir, token)
		if _, err := rt2.Session().ExecuteBash(ctx, "pwd", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
			t.Fatalf("automatic recovery: %v", err)
		}
		if _, err := rt2.Session().SwitchEnvironment(ctx, "remote-rec", realWorkerDir); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		phase = 3
		turn = 0
		mu.Unlock()
		if res, err := rt2.Session().Run(ctx, "run after reconnect"); err != nil || !res.Succeeded() {
			stopSecond()
			t.Fatalf("phase 3 Run after reconnect = %#v, %v", res, err)
		}
		mu.Lock()
		reconnectedOut := allToolOutputs["call_reconnected"]
		phase3Notices := append([]string(nil), noticesByPhase[3]...)
		mu.Unlock()
		if !strings.Contains(reconnectedOut, "RECONNECTED_LIVE="+realWorkerDir) {
			stopSecond()
			t.Fatalf("call_reconnected = %q, want RECONNECTED_LIVE=%s", reconnectedOut, realWorkerDir)
		}
		if offline, reason := rt2.Session().ActiveEnvironmentOffline(); offline {
			stopSecond()
			t.Fatalf("expected ActiveEnvironmentOffline false after explicit selection, got reason %q", reason)
		}
		if len(phase3Notices) == 0 || !strings.Contains(phase3Notices[len(phase3Notices)-1], "remote-rec is back online (worker,") || strings.Contains(phase3Notices[len(phase3Notices)-1], "offline") {
			stopSecond()
			t.Fatalf("phase 3 recovered notices = %#v", phase3Notices)
		}
		if err := rt2.Dispose(ctx); err != nil {
			stopSecond()
			t.Fatalf("rt2.Dispose: %v", err)
		}

		// Phase 4: stop worker, reopen offline (rt3), reconnect worker, and verify even explicit Reload cannot restore execution.
		stopSecond()
		rt3, err := app.OpenProductionRuntime(ctx, cfg, app.ProductionRuntimeOptions{
			SessionPath: sessionPath,
			ModelID:     "openai/gpt-env",
		})
		if err != nil {
			t.Fatalf("phase 4 reopen while offline: %v", err)
		}
		defer func() { _ = rt3.Dispose(ctx) }()
		if offline, _ := rt3.Session().ActiveEnvironmentOffline(); !offline {
			t.Fatal("expected rt3 ActiveEnvironmentOffline true before reconnect")
		}
		if _, err := rt3.Session().ExecuteBash(ctx, "pwd", nil, agent.ExecuteBashOptions{}); !errors.Is(err, env.ErrOffline) {
			t.Fatalf("rt3 ExecuteBash while offline = %v, want ErrOffline", err)
		}

		stopThird := connectTestWorker(t, mgr, "remote-rec", realWorkerDir, token)
		defer stopThird()

		if err := rt3.Session().Reload(ctx, agent.ReloadOptions{}); err != nil {
			t.Fatalf("rt3 Reload after reconnect: %v", err)
		}
		if offline, _ := rt3.Session().ActiveEnvironmentOffline(); !offline {
			t.Fatal("reload bypassed interrupted state")
		}
		if _, err := rt3.Session().SwitchEnvironment(ctx, "remote-rec", realWorkerDir); err != nil {
			t.Fatal(err)
		}
		bashRes, err := rt3.Session().ExecuteBash(ctx, `printf 'MANUAL_RELOAD_LIVE=%s\n' "$(pwd)"`, nil, agent.ExecuteBashOptions{})
		if err != nil || !strings.Contains(bashRes.Output, "MANUAL_RELOAD_LIVE="+realWorkerDir) {
			t.Fatalf("rt3 ExecuteBash after manual Reload = (%+v, %v)", bashRes, err)
		}
	})
}

func TestReopenExistingSessionWithExplicitEnvFlag(t *testing.T) {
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
	workerSubDir := filepath.Join(realWorkerDir, "sub")
	if err := os.MkdirAll(workerSubDir, 0o700); err != nil {
		t.Fatal(err)
	}

	mgr, stopWorker := startConnectedTestWorker(t, agentDir, realLocalDir, "worker-reopen", realWorkerDir, nil)
	defer stopWorker()

	var (
		mu             sync.Mutex
		runBash        bool
		turn           int
		allToolOutputs = map[string]string{}
	)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		doBash := runBash
		turn++
		curTurn := turn
		for k, v := range extractToolOutputs(payload) {
			allToolOutputs[k] = v
		}
		mu.Unlock()
		if doBash && curTurn == 1 {
			bashArgs, _ := json.Marshal(map[string]any{"command": `printf 'REOPEN_PWD=%s|ENV=%s\n' "$(pwd)" "$PI_ENVIRONMENT_ID"`})
			emitToolCallsSSE(t, w, struct{ id, name, args string }{"call_reopen_bash", "bash", string(bashArgs)})
			return
		}
		emitFinalTextSSE(t, w, "reopen-ok")
	}))
	defer providerServer.Close()
	writeModelsJSON(t, agentDir, providerServer.URL+"/v1", stringPointer("fixture-key"), nil)

	sessionPath := filepath.Join(agentDir, "sessions", "reopen-explicit-env.jsonl")
	baseCfg := app.ProductionConfig{
		WorkingDir: realLocalDir,
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		EnvManager: mgr,
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}

	// 1. Seed existing session on local.
	rtSeed, err := app.OpenProductionRuntime(ctx, baseCfg, app.ProductionRuntimeOptions{
		SessionPath: sessionPath,
		ModelID:     "openai/gpt-env",
	})
	if err != nil {
		t.Fatalf("seed OpenProductionRuntime: %v", err)
	}
	if res, err := rtSeed.Session().Run(ctx, "seed local"); err != nil || !res.Succeeded() {
		_ = rtSeed.Dispose(ctx)
		t.Fatalf("seed Run = %#v, %v", res, err)
	}
	if err := rtSeed.Dispose(ctx); err != nil {
		t.Fatalf("seed Dispose: %v", err)
	}

	// 2. Reopen WITHOUT explicit EnvironmentID: keeps local untouched, zero EnvironmentChange entries.
	rtPlain, err := app.OpenProductionRuntime(ctx, baseCfg, app.ProductionRuntimeOptions{
		SessionPath: sessionPath,
		ModelID:     "openai/gpt-env",
	})
	if err != nil {
		t.Fatalf("plain reopen: %v", err)
	}
	if envID, cwd := rtPlain.Session().ActiveEnvironment(); envID != env.LocalID || cwd != realLocalDir {
		_ = rtPlain.Dispose(ctx)
		t.Fatalf("plain reopen ActiveEnvironment = (%q, %q), want (local, %q)", envID, cwd, realLocalDir)
	}
	if err := rtPlain.Dispose(ctx); err != nil {
		t.Fatalf("plain Dispose: %v", err)
	}

	// 3. Reopen via RunProduction with explicit --env worker-reopen (no WorkingDir): switches active env cleanly!
	mu.Lock()
	runBash = true
	turn = 0
	mu.Unlock()
	var stdout, stderr bytes.Buffer
	runCfg := app.ProductionConfig{
		AgentDir:   agentDir,
		DocsDir:    t.TempDir(),
		EnvManager: mgr,
		Environment: []string{
			"PATH=" + os.Getenv("PATH"),
		},
	}
	code := app.RunProduction(ctx, runCfg, []string{
		"--session", sessionPath,
		"--env", "worker-reopen",
		"--model", "openai/gpt-env",
		"-p", "check switched env",
	}, &stdout, &stderr)
	if code != app.ExitSuccess || !strings.Contains(stdout.String(), "reopen-ok") {
		t.Fatalf("RunProduction(--session --env worker-reopen) = %d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	mu.Lock()
	reopenBashOut := allToolOutputs["call_reopen_bash"]
	mu.Unlock()
	if !strings.Contains(reopenBashOut, "REOPEN_PWD="+realWorkerDir+"|ENV=worker-reopen") {
		t.Fatalf("reopened --env bash output = %q, want REOPEN_PWD=%s|ENV=worker-reopen", reopenBashOut, realWorkerDir)
	}

	// 4. Reopen again WITHOUT explicit EnvironmentID: preserves switched active env (worker-reopen, realWorkerDir)!
	rtPreserved, err := app.OpenProductionRuntime(ctx, baseCfg, app.ProductionRuntimeOptions{
		SessionPath: sessionPath,
		ModelID:     "openai/gpt-env",
	})
	if err != nil {
		t.Fatalf("reopen without --env after switch: %v", err)
	}
	if envID, cwd := rtPreserved.Session().ActiveEnvironment(); envID != "worker-reopen" || cwd != realWorkerDir {
		_ = rtPreserved.Dispose(ctx)
		t.Fatalf("preserved ActiveEnvironment = (%q, %q), want (worker-reopen, %q)", envID, cwd, realWorkerDir)
	}
	if err := rtPreserved.Dispose(ctx); err != nil {
		t.Fatalf("preserved Dispose: %v", err)
	}

	// 5. Reopen via OpenProductionRuntime with explicit EnvironmentID + WorkingDir (subDir): switches active cwd!
	subCfg := runCfg
	subCfg.WorkingDir = workerSubDir
	rtSub, err := app.OpenProductionRuntime(ctx, subCfg, app.ProductionRuntimeOptions{
		SessionPath:   sessionPath,
		ModelID:       "openai/gpt-env",
		EnvironmentID: "worker-reopen",
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime(--env worker-reopen --cwd sub): %v", err)
	}
	if envID, cwd := rtSub.Session().ActiveEnvironment(); envID != "worker-reopen" || cwd != workerSubDir {
		_ = rtSub.Dispose(ctx)
		t.Fatalf("sub ActiveEnvironment = (%q, %q), want (worker-reopen, %q)", envID, cwd, workerSubDir)
	}
	if err := rtSub.Dispose(ctx); err != nil {
		t.Fatalf("sub Dispose: %v", err)
	}

	// 6. Reopen via OpenProductionRuntime with explicit EnvironmentID="local" + WorkingDir=realLocalDir: switches back to local!
	rtBackLocal, err := app.OpenProductionRuntime(ctx, baseCfg, app.ProductionRuntimeOptions{
		SessionPath:   sessionPath,
		ModelID:       "openai/gpt-env",
		EnvironmentID: env.LocalID,
	})
	if err != nil {
		t.Fatalf("OpenProductionRuntime(--env local): %v", err)
	}
	if envID, cwd := rtBackLocal.Session().ActiveEnvironment(); envID != env.LocalID || cwd != realLocalDir {
		_ = rtBackLocal.Dispose(ctx)
		t.Fatalf("back-local ActiveEnvironment = (%q, %q), want (local, %q)", envID, cwd, realLocalDir)
	}
	// Verify all three explicit switches were recorded with source="user".
	snap, err := rtBackLocal.Session().SessionManager().ReadSnapshot(session.SnapshotOptions{IncludeContext: true})
	if err != nil {
		_ = rtBackLocal.Dispose(ctx)
		t.Fatalf("ReadSnapshot: %v", err)
	}
	var switches []string
	for _, entry := range snap.Entries {
		if ch, ok := entry.EnvironmentChange(); ok {
			switches = append(switches, ch.EnvironmentID+":"+ch.CWD+":"+ch.Source)
		}
	}
	wantSwitches := []string{
		"worker-reopen:" + realWorkerDir + ":user",
		"worker-reopen:" + workerSubDir + ":user",
		"local:" + realLocalDir + ":user",
	}
	if len(switches) != len(wantSwitches) {
		_ = rtBackLocal.Dispose(ctx)
		t.Fatalf("recorded EnvironmentChange entries = %v, want %v", switches, wantSwitches)
	}
	for i := range wantSwitches {
		if switches[i] != wantSwitches[i] {
			_ = rtBackLocal.Dispose(ctx)
			t.Fatalf("EnvironmentChange[%d] = %q, want %q", i, switches[i], wantSwitches[i])
		}
	}
	if err := rtBackLocal.Dispose(ctx); err != nil {
		t.Fatalf("back-local Dispose: %v", err)
	}

	// 7. Reopen via RunProduction with nonexistent --env fails cleanly!
	stdout.Reset()
	stderr.Reset()
	if failCode := app.RunProduction(ctx, runCfg, []string{
		"--session", sessionPath,
		"--env", "does-not-exist",
		"--model", "openai/gpt-env",
		"-p", "should fail",
	}, &stdout, &stderr); failCode != app.ExitFailure {
		t.Fatalf("RunProduction(--session --env does-not-exist) = %d, want failure (stderr=%q)", failCode, stderr.String())
	}
}
