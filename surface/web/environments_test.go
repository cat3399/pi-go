package web

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/surfacewire"
)

func buildWebTestDOCX(t *testing.T, bodyText string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	xmlDoc := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">` +
		`<w:body><w:p><w:r><w:t>` + bodyText + `</w:t></w:r></w:p></w:body></w:document>`
	if _, err := w.Write([]byte(xmlDoc)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func doAuthedJSON(t *testing.T, client *http.Client, method, target, token string, payload any) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s %s: %v", method, target, err)
	}
	return resp, data
}

func connectTestWorker(t *testing.T, httpBaseURL, workerID, token, workerDir string) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(httpBaseURL, "http") + "/api/v1/environments/worker-ws"
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	connected := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           workerID,
			Name:         "Test Worker " + workerID,
			DefaultCWD:   workerDir,
			AllowedRoots: []string{workerDir},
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
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	select {
	case <-connected:
	case err := <-done:
		t.Fatalf("worker exited before connecting: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not connect within timeout")
	}
}

func TestEnvironmentCRUDTestAndWorkerPairingWithPasswordAuth(t *testing.T) {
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

	service := testService(t, app.ProductionConfig{
		WorkingDir:  localDir,
		AgentDir:    agentDir,
		Environment: []string{},
	}, nil)
	server, err := New(Options{
		Version:     "test",
		Application: service,
		Password:    "web-ui-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	client := httpServer.Client()

	// 1. Regular environments endpoint requires Web UI auth.
	unauthResp, _ := doAuthedJSON(t, client, http.MethodGet, httpServer.URL+"/api/v1/environments", "", nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v1/environments = %d, want 401", unauthResp.StatusCode)
	}

	// 2. Log in to Web UI to obtain browser Bearer token.
	loginResp, loginData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/auth/login", "", map[string]string{
		"passwordHash": passwordHash("web-ui-password"),
	})
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d %s", loginResp.StatusCode, loginData)
	}
	var loginBody authStatusResponse
	if err := json.Unmarshal(loginData, &loginBody); err != nil || loginBody.Token == "" {
		t.Fatalf("login body = %s, err = %v", loginData, err)
	}
	webToken := loginBody.Token

	// 3. GET /api/v1/environments lists local with zero network I/O.
	listResp, listData := doAuthedJSON(t, client, http.MethodGet, httpServer.URL+"/api/v1/environments", webToken, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/environments = %d %s", listResp.StatusCode, listData)
	}
	var listBody struct {
		Environments []env.Info `json:"environments"`
	}
	if err := json.Unmarshal(listData, &listBody); err != nil || len(listBody.Environments) != 1 || listBody.Environments[0].ID != env.LocalID {
		t.Fatalf("initial environments = %s", listData)
	}

	// 4. POST /api/v1/environments creates an SSH env and redacts secret password.
	saveResp, saveData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments", webToken, env.Config{
		ID:     "ssh-box",
		Name:   "SSH Box",
		Driver: env.DriverSSH,
		SSH: &env.SSHConfig{
			Host:     "192.0.2.10", // RFC 5737 TEST-NET; unreachable if network were touched
			Port:     22,
			User:     "dev",
			Password: "top-secret-password",
		},
	})
	if saveResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/environments = %d %s", saveResp.StatusCode, saveData)
	}
	var saveBody struct {
		Environment env.Info `json:"environment"`
	}
	if err := json.Unmarshal(saveData, &saveBody); err != nil {
		t.Fatal(err)
	}
	if saveBody.Environment.ID != "ssh-box" || saveBody.Environment.Status != env.StatusReady || saveBody.Environment.Config.SSH == nil ||
		saveBody.Environment.Config.SSH.Password != "" || !saveBody.Environment.Config.SSH.HasPassword {
		t.Fatalf("saved ssh env was not ready/redacted properly: %#v", saveBody.Environment)
	}

	// 5. PUT /api/v1/environments/{id} sets cfg.ID from path when omitted, and rejects mismatch.
	putResp, putData := doAuthedJSON(t, client, http.MethodPut, httpServer.URL+"/api/v1/environments/ssh-box", webToken, env.Config{
		Name:        "SSH Box Updated",
		Description: "Updated via PUT",
		Driver:      env.DriverSSH,
		SSH:         &env.SSHConfig{Host: "192.0.2.10", Port: 2222, User: "dev"},
	})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/environments/ssh-box = %d %s", putResp.StatusCode, putData)
	}
	if err := json.Unmarshal(putData, &saveBody); err != nil || saveBody.Environment.ID != "ssh-box" ||
		saveBody.Environment.Status != env.StatusReady ||
		saveBody.Environment.Description != "Updated via PUT" || !saveBody.Environment.Config.SSH.HasPassword {
		t.Fatalf("updated ssh env = %s", putData)
	}

	mismatchResp, _ := doAuthedJSON(t, client, http.MethodPut, httpServer.URL+"/api/v1/environments/ssh-box", webToken, env.Config{
		ID:     "other-id",
		Driver: env.DriverSSH,
		SSH:    &env.SSHConfig{Host: "192.0.2.10"},
	})
	if mismatchResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatched PUT id = %d, want 400", mismatchResp.StatusCode)
	}

	// 6. GET /api/v1/environments stays zero network I/O even with unreachable SSH configured.
	start := time.Now()
	listResp2, listData2 := doAuthedJSON(t, client, http.MethodGet, httpServer.URL+"/api/v1/environments", webToken, nil)
	if listResp2.StatusCode != http.StatusOK || time.Since(start) > 2*time.Second {
		t.Fatalf("GET /api/v1/environments took %v, status=%d", time.Since(start), listResp2.StatusCode)
	}
	if !strings.Contains(string(listData2), `"ssh-box"`) || strings.Contains(string(listData2), "top-secret-password") {
		t.Fatalf("unexpected environments list: %s", listData2)
	}

	// 7. DELETE /api/v1/environments/local is forbidden; DELETE ssh-box succeeds.
	delLocalResp, _ := doAuthedJSON(t, client, http.MethodDelete, httpServer.URL+"/api/v1/environments/local", webToken, nil)
	if delLocalResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("DELETE local = %d, want 400", delLocalResp.StatusCode)
	}
	delResp, delData := doAuthedJSON(t, client, http.MethodDelete, httpServer.URL+"/api/v1/environments/ssh-box", webToken, nil)
	if delResp.StatusCode != http.StatusOK || !strings.Contains(string(delData), `"deleted":true`) {
		t.Fatalf("DELETE ssh-box = %d %s", delResp.StatusCode, delData)
	}

	// 8. Test endpoints: local succeeds, missing returns 404, invalid config returns 400.
	testLocalResp, testLocalData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/local/test", webToken, nil)
	if testLocalResp.StatusCode != http.StatusOK || !strings.Contains(string(testLocalData), `"status":"online"`) {
		t.Fatalf("POST /environments/local/test = %d %s", testLocalResp.StatusCode, testLocalData)
	}
	testMissingResp, _ := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/missing-env/test", webToken, nil)
	if testMissingResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /environments/missing-env/test = %d, want 404", testMissingResp.StatusCode)
	}
	testCfgOKResp, testCfgOKData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/test", webToken, env.Config{
		ID:     env.LocalID,
		Driver: env.DriverLocal,
	})
	if testCfgOKResp.StatusCode != http.StatusOK || !strings.Contains(string(testCfgOKData), `"status":"online"`) {
		t.Fatalf("POST /environments/test (local) = %d %s", testCfgOKResp.StatusCode, testCfgOKData)
	}
	testCfgBadResp, _ := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/test", webToken, env.Config{
		ID:     "bad-ssh",
		Driver: env.DriverSSH,
	})
	if testCfgBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /environments/test (invalid) = %d, want 400", testCfgBadResp.StatusCode)
	}

	// 9. Worker pairing token creation.
	pairResp, pairData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/worker-token", webToken, env.Config{
		ID:         "auth-worker",
		Name:       "Auth Worker",
		DefaultCWD: workerDir,
		Worker:     &env.WorkerConfig{AllowedRoots: []string{workerDir}},
	})
	if pairResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /environments/worker-token = %d %s", pairResp.StatusCode, pairData)
	}
	var pairBody struct {
		Token       string   `json:"token"`
		Environment env.Info `json:"environment"`
	}
	if err := json.Unmarshal(pairData, &pairBody); err != nil || pairBody.Token == "" || pairBody.Environment.ID != "auth-worker" ||
		pairBody.Environment.Config.Worker == nil || !pairBody.Environment.Config.Worker.HasToken || pairBody.Environment.Config.Worker.TokenHash != "" {
		t.Fatalf("worker-token response = %s", pairData)
	}

	// Disconnected worker test returns 503 with environment snapshot.
	offlineTestResp, offlineTestData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/auth-worker/test", webToken, nil)
	if offlineTestResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(offlineTestData), `"status":"offline"`) {
		t.Fatalf("offline worker test = %d %s", offlineTestResp.StatusCode, offlineTestData)
	}

	// 10. CRITICAL: /api/v1/environments/worker-ws bypasses Web UI password auth,
	//     rejects missing/invalid/web-UI tokens, and accepts the worker pairing token!
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "no-token", token: ""},
		{name: "invalid-token", token: "definitely-invalid-worker-token"},
		{name: "web-ui-token-rejected-by-worker-ws", token: webToken},
	} {
		req, err := http.NewRequest(http.MethodGet, httpServer.URL+"/api/v1/environments/worker-ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("worker-ws %s: %v", tc.name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("worker-ws %s = %d %q, want 401", tc.name, resp.StatusCode, string(body))
		}
		// Must come from AcceptWorkerWebSocket (plain text), NOT Web UI JSON auth middleware!
		if strings.Contains(string(body), `"Unauthorized"`) {
			t.Fatalf("worker-ws %s was intercepted by Web UI password middleware: %s", tc.name, body)
		}
	}

	// Connect real worker using ONLY the worker pairing token (no Web UI password cookie/token).
	connectTestWorker(t, httpServer.URL, "auth-worker", pairBody.Token, workerDir)

	// Now testing the connected worker returns 200 online.
	onlineTestResp, onlineTestData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/auth-worker/test", webToken, nil)
	if onlineTestResp.StatusCode != http.StatusOK || !strings.Contains(string(onlineTestData), `"status":"online"`) {
		t.Fatalf("online worker test = %d %s", onlineTestResp.StatusCode, onlineTestData)
	}
}

func TestEnvRoutedWorkspaceFilesGitWorktreesProjectsAndForkTo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX worker end-to-end test")
	}
	prevInterval := remoteFileWatchPollInterval
	remoteFileWatchPollInterval = 40 * time.Millisecond
	t.Cleanup(func() { remoteFileWatchPollInterval = prevInterval })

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

	// Populate worker directory with git repo, files, docx, png, and trust-requiring project skill.
	if err := os.WriteFile(filepath.Join(workerDir, "README.md"), []byte("# Worker Repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerDir, "notes.txt"), []byte("line1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	if err := os.WriteFile(filepath.Join(workerDir, "logo.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerDir, "spec.docx"), buildWebTestDOCX(t, "Worker DOCX Body"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(workerDir, "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(workerDir, ".pi-go", "skills", "remote-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("---\nname: remote-skill\ndescription: Remote test\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runWebTestGit(t, workerDir, "init", "-b", "main")
	runWebTestGit(t, workerDir, "add", "README.md", "notes.txt")
	runWebTestGit(t, workerDir, "-c", "user.name=Pi Test", "-c", "user.email=test@example.invalid", "commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(workerDir, "notes.txt"), []byte("line1\nline2-changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	service := testService(t, app.ProductionConfig{
		WorkingDir:  localDir,
		AgentDir:    agentDir,
		Environment: []string{},
	}, nil)
	server, err := New(Options{Version: "test", Application: service})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	client := httpServer.Client()

	// Create pairing token and connect worker over HTTP WS endpoint.
	pairResp, pairData := doAuthedJSON(t, client, http.MethodPost, httpServer.URL+"/api/v1/environments/worker-token", "", env.Config{
		ID:         "worker-1",
		Name:       "Worker One",
		DefaultCWD: workerDir,
		Worker:     &env.WorkerConfig{AllowedRoots: []string{workerRoot}},
	})
	if pairResp.StatusCode != http.StatusOK {
		t.Fatalf("worker-token = %d %s", pairResp.StatusCode, pairData)
	}
	var pairBody struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(pairData, &pairBody); err != nil || pairBody.Token == "" {
		t.Fatalf("pairBody = %s", pairData)
	}
	connectTestWorker(t, httpServer.URL, "worker-1", pairBody.Token, workerRoot)

	// 1. BrowseDirectoriesInEnv & CWD validation in env.
	browseResp, browseData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/system/cwd/browse?env=worker-1&path="+url.QueryEscape(workerDir), "", nil)
	if browseResp.StatusCode != http.StatusOK || !strings.Contains(string(browseData), `"name":"sub"`) {
		t.Fatalf("cwd/browse(worker-1) = %d %s", browseResp.StatusCode, browseData)
	}
	validateResp, validateData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/system/cwd/validate", "", map[string]any{
			"path":          workerDir,
			"environmentId": "worker-1",
		})
	if validateResp.StatusCode != http.StatusOK || !strings.Contains(string(validateData), workerDir) {
		t.Fatalf("cwd/validate(worker-1) = %d %s", validateResp.StatusCode, validateData)
	}
	validateBadResp, _ := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/system/cwd/validate", "", map[string]any{
			"path":          filepath.Join(workerDir, "notes.txt"),
			"environmentId": "worker-1",
		})
	if validateBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cwd/validate(file) = %d, want 400", validateBadResp.StatusCode)
	}

	// 2. AddProjectInEnv (authorizes workerDir as workspace root).
	addProjResp, addProjData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/projects", "", map[string]any{
			"path":          workerDir,
			"environmentId": "worker-1",
		})
	if addProjResp.StatusCode != http.StatusCreated || !strings.Contains(string(addProjData), `"environmentId":"worker-1"`) {
		t.Fatalf("POST /api/v1/projects = %d %s", addProjResp.StatusCode, addProjData)
	}

	// 3. ProjectTrust & TrustProject in env, plus env-routed Skills list & toggle.
	trustGetResp, trustGetData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/system/project-trust?env=worker-1&cwd="+url.QueryEscape(workerDir), "", nil)
	if trustGetResp.StatusCode != http.StatusOK || !strings.Contains(string(trustGetData), `"requiresTrust":true`) || !strings.Contains(string(trustGetData), `"trusted":false`) {
		t.Fatalf("GET project-trust(worker-1) = %d %s", trustGetResp.StatusCode, trustGetData)
	}
	trustPostResp, trustPostData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/system/project-trust", "", map[string]any{
			"cwd":           workerDir,
			"environmentId": "worker-1",
		})
	if trustPostResp.StatusCode != http.StatusOK || !strings.Contains(string(trustPostData), `"trusted":true`) {
		t.Fatalf("POST project-trust(worker-1) = %d %s", trustPostResp.StatusCode, trustPostData)
	}

	skillsResp, skillsData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/skills?env=worker-1&cwd="+url.QueryEscape(workerDir), "", nil)
	if skillsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/skills(worker-1) = %d %s", skillsResp.StatusCode, skillsData)
	}
	var skillsBody struct {
		Skills []struct {
			Name                   string `json:"name"`
			FilePath               string `json:"filePath"`
			DisableModelInvocation bool   `json:"disableModelInvocation"`
		} `json:"skills"`
		ProjectResourcesLoaded bool `json:"projectResourcesLoaded"`
	}
	if err := json.Unmarshal(skillsData, &skillsBody); err != nil {
		t.Fatal(err)
	}
	var remoteSkillPath string
	for _, sk := range skillsBody.Skills {
		if sk.Name == "remote-skill" {
			remoteSkillPath = sk.FilePath
			if sk.DisableModelInvocation {
				t.Fatalf("expected remote-skill disableModelInvocation=false initially: %s", skillsData)
			}
			break
		}
	}
	if !skillsBody.ProjectResourcesLoaded || remoteSkillPath == "" {
		t.Fatalf("GET /api/v1/skills(worker-1) missing remote-skill: %s", skillsData)
	}
	toggleResp, toggleData := doAuthedJSON(t, client, http.MethodPatch,
		httpServer.URL+"/api/v1/skills", "", map[string]any{
			"cwd":                    workerDir,
			"filePath":               remoteSkillPath,
			"disableModelInvocation": true,
			"environmentId":          "worker-1",
		})
	if toggleResp.StatusCode != http.StatusOK || !strings.Contains(string(toggleData), `"success":true`) {
		t.Fatalf("PATCH /api/v1/skills(worker-1) = %d %s", toggleResp.StatusCode, toggleData)
	}
	skillsAfterResp, skillsAfterData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/skills?env=worker-1&cwd="+url.QueryEscape(workerDir), "", nil)
	if skillsAfterResp.StatusCode != http.StatusOK || !strings.Contains(string(skillsAfterData), `"disableModelInvocation":true`) {
		t.Fatalf("GET /api/v1/skills(worker-1) after toggle = %d %s", skillsAfterResp.StatusCode, skillsAfterData)
	}

	// 4. Env-routed files via BOTH ?path= and wildcard /{path...}.
	notesPath := filepath.Join(workerDir, "notes.txt")
	pngPath := filepath.Join(workerDir, "logo.png")
	docxPath := filepath.Join(workerDir, "spec.docx")

	listByQueryResp, listByQueryData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/files?type=list&env=worker-1&path="+url.QueryEscape(workerDir), "", nil)
	if listByQueryResp.StatusCode != http.StatusOK || !strings.Contains(string(listByQueryData), `"name":"notes.txt"`) {
		t.Fatalf("GET /files?path= list = %d %s", listByQueryResp.StatusCode, listByQueryData)
	}
	listByWildcardResp, listByWildcardData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/files/"+encodeTestFilePath(workerDir)+"?type=list&env=worker-1", "", nil)
	if listByWildcardResp.StatusCode != http.StatusOK || !strings.Contains(string(listByWildcardData), `"name":"spec.docx"`) {
		t.Fatalf("GET /files/{path} list = %d %s", listByWildcardResp.StatusCode, listByWildcardData)
	}

	readResp, readData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/files?type=read&env=worker-1&path="+url.QueryEscape(notesPath), "", nil)
	if readResp.StatusCode != http.StatusOK || !strings.Contains(string(readData), `line2-changed`) {
		t.Fatalf("GET /files read(text) = %d %s", readResp.StatusCode, readData)
	}

	embResp, embData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/files?type=embedded-preview&env=worker-1&path="+url.QueryEscape(pngPath), "", nil)
	var embPreview surfacewire.FilePreview
	if err := json.Unmarshal(embData, &embPreview); err != nil {
		t.Fatal(err)
	}
	wantImgURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	if embResp.StatusCode != http.StatusOK || embPreview.EnvironmentID != "worker-1" || embPreview.SourceURL != wantImgURL {
		t.Fatalf("embedded-preview(png) = %d %#v", embResp.StatusCode, embPreview)
	}

	docxPreviewResp, docxPreviewData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/files?type=preview&env=worker-1&path="+url.QueryEscape(docxPath), "", nil)
	if docxPreviewResp.StatusCode != http.StatusOK || !strings.Contains(string(docxPreviewData), "Worker DOCX Body") {
		t.Fatalf("DOCX HTML preview(worker-1) = %d %s", docxPreviewResp.StatusCode, docxPreviewData)
	}

	// Remote download streams via OpenFileInEnv without Accept-Ranges (non-seekable stream).
	dlResp, dlData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/files?type=download&env=worker-1&path="+url.QueryEscape(notesPath), "", nil)
	if dlResp.StatusCode != http.StatusOK || string(dlData) != "line1\nline2-changed\n" {
		t.Fatalf("remote download = %d %q", dlResp.StatusCode, string(dlData))
	}
	if gotRanges := dlResp.Header.Get("Accept-Ranges"); gotRanges != "" {
		t.Fatalf("remote non-seekable download should not advertise Accept-Ranges, got %q", gotRanges)
	}

	// Upload check, upload, and delete via ?path= on worker-1.
	uploadCheckResp, uploadCheckData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/files?type=upload-check&env=worker-1&path="+url.QueryEscape(workerDir),
		"", map[string]any{"fileNames": []string{"notes.txt", "uploaded.txt"}})
	if uploadCheckResp.StatusCode != http.StatusOK || !strings.Contains(string(uploadCheckData), `"conflicts":["notes.txt"]`) {
		t.Fatalf("upload-check(worker-1) = %d %s", uploadCheckResp.StatusCode, uploadCheckData)
	}

	var mpBody bytes.Buffer
	mpWriter := multipart.NewWriter(&mpBody)
	part, err := mpWriter.CreateFormFile("files", "uploaded.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "remote upload payload\n"); err != nil {
		t.Fatal(err)
	}
	if err := mpWriter.Close(); err != nil {
		t.Fatal(err)
	}
	uploadReq, err := http.NewRequest(http.MethodPost,
		httpServer.URL+"/api/v1/files?type=upload&conflict=error&env=worker-1&path="+url.QueryEscape(workerDir),
		&mpBody)
	if err != nil {
		t.Fatal(err)
	}
	uploadReq.Header.Set("Content-Type", mpWriter.FormDataContentType())
	uploadResp, err := client.Do(uploadReq)
	if err != nil {
		t.Fatal(err)
	}
	uploadRespData, _ := io.ReadAll(uploadResp.Body)
	_ = uploadResp.Body.Close()
	if uploadResp.StatusCode != http.StatusOK || !strings.Contains(string(uploadRespData), `"uploaded":["uploaded.txt"]`) {
		t.Fatalf("upload(worker-1) = %d %s", uploadResp.StatusCode, uploadRespData)
	}

	uploadedPath := filepath.Join(workerDir, "uploaded.txt")
	delFileResp, delFileData := doAuthedJSON(t, client, http.MethodDelete,
		httpServer.URL+"/api/v1/files?env=worker-1&path="+url.QueryEscape(uploadedPath), "", nil)
	if delFileResp.StatusCode != http.StatusOK || !strings.Contains(string(delFileData), `"ok":true`) {
		t.Fatalf("DELETE /files(worker-1) = %d %s", delFileResp.StatusCode, delFileData)
	}
	if _, err := os.Stat(uploadedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uploaded file still exists after remote delete: %v", err)
	}

	// Remote watch degrades cleanly to ResolveFileInEnv stat polling SSE.
	watchCtx, cancelWatch := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWatch()
	watchReq, err := http.NewRequestWithContext(watchCtx, http.MethodGet,
		httpServer.URL+"/api/v1/files?type=watch&env=worker-1&path="+url.QueryEscape(notesPath), nil)
	if err != nil {
		t.Fatal(err)
	}
	watchResp, err := client.Do(watchReq)
	if err != nil {
		t.Fatal(err)
	}
	defer watchResp.Body.Close()
	if watchResp.StatusCode != http.StatusOK {
		t.Fatalf("remote watch status = %d", watchResp.StatusCode)
	}
	sseReader := bufio.NewReader(watchResp.Body)
	readEventName := func() string {
		for {
			line, readErr := sseReader.ReadString('\n')
			if readErr != nil {
				t.Fatalf("read watch SSE: %v", readErr)
			}
			if strings.HasPrefix(line, "event: ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			}
		}
	}
	if ev := readEventName(); ev != "connected" {
		t.Fatalf("first remote watch SSE event = %q, want connected", ev)
	}
	if err := os.WriteFile(notesPath, []byte("line1\nline2-changed\nline3-watched\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ev := readEventName(); ev != "change" {
		t.Fatalf("second remote watch SSE event = %q, want change", ev)
	}
	cancelWatch()

	// 5. File index (?root=&query=&env= and ?cwd=&q=&env=).
	idxResp, idxData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/file-index?env=worker-1&root="+url.QueryEscape(workerDir)+"&query=README", "", nil)
	if idxResp.StatusCode != http.StatusOK || !strings.Contains(string(idxData), `"path":"README.md"`) {
		t.Fatalf("file-index(root/query) = %d %s", idxResp.StatusCode, idxData)
	}
	idxResp2, idxData2 := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/file-index?env=worker-1&cwd="+url.QueryEscape(workerDir)+"&q=notes", "", nil)
	if idxResp2.StatusCode != http.StatusOK || !strings.Contains(string(idxData2), `"path":"notes.txt"`) {
		t.Fatalf("file-index(cwd/q) = %d %s", idxResp2.StatusCode, idxData2)
	}

	// 6. Git status and git diff in worker-1.
	gitStatusResp, gitStatusData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/git/status?env=worker-1&cwd="+url.QueryEscape(workerDir), "", nil)
	if gitStatusResp.StatusCode != http.StatusOK || !strings.Contains(string(gitStatusData), `"isGitRepository":true`) || !strings.Contains(string(gitStatusData), `"status":"modified"`) {
		t.Fatalf("git/status(worker-1) = %d %s", gitStatusResp.StatusCode, gitStatusData)
	}
	gitDiffResp, gitDiffData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/git/diff?env=worker-1&cwd="+url.QueryEscape(workerDir)+"&path="+url.QueryEscape(notesPath), "", nil)
	if gitDiffResp.StatusCode != http.StatusOK || !strings.Contains(string(gitDiffData), `"supported":true`) || !strings.Contains(string(gitDiffData), "line2-changed") {
		t.Fatalf("git/diff(worker-1) = %d %s", gitDiffResp.StatusCode, gitDiffData)
	}

	// 7. Worktrees list / add / remove in worker-1.
	wtListResp, wtListData := doAuthedJSON(t, client, http.MethodGet,
		httpServer.URL+"/api/v1/worktrees?env=worker-1&cwd="+url.QueryEscape(workerDir), "", nil)
	if wtListResp.StatusCode != http.StatusOK || !strings.Contains(string(wtListData), `"isGit":true`) {
		t.Fatalf("GET worktrees(worker-1) = %d %s", wtListResp.StatusCode, wtListData)
	}
	wtAddResp, wtAddData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/worktrees", "", map[string]any{
			"cwd":           workerDir,
			"branch":        "feature-remote",
			"environmentId": "worker-1",
		})
	if wtAddResp.StatusCode != http.StatusOK {
		t.Fatalf("POST worktrees(worker-1) = %d %s", wtAddResp.StatusCode, wtAddData)
	}
	var wtCreated struct {
		Path   string `json:"path"`
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal(wtAddData, &wtCreated); err != nil || wtCreated.Path == "" || wtCreated.Branch != "feature-remote" {
		t.Fatalf("worktree created = %s", wtAddData)
	}
	wtDelResp, wtDelData := doAuthedJSON(t, client, http.MethodDelete,
		httpServer.URL+"/api/v1/worktrees", "", map[string]any{
			"cwd":           workerDir,
			"path":          wtCreated.Path,
			"force":         true,
			"environmentId": "worker-1",
		})
	if wtDelResp.StatusCode != http.StatusOK || !strings.Contains(string(wtDelData), `"success":true`) {
		t.Fatalf("DELETE worktrees(worker-1) = %d %s", wtDelResp.StatusCode, wtDelData)
	}

	// 8. POST /api/v1/sessions with environmentId and frontend default tool preset (must mount pi-go!).
	sessResp, sessData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/sessions", "", map[string]any{
			"environmentId": "worker-1",
			"cwd":           workerDir,
			"toolNames":     []string{"read", "bash", "edit", "write", "terminal", "pi-go"},
		})
	if sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/sessions(worker-1) = %d %s", sessResp.StatusCode, sessData)
	}
	var createdSess surfacewire.CreateSessionResult
	if err := json.Unmarshal(sessData, &createdSess); err != nil || createdSess.SessionID == "" || createdSess.EnvironmentID != "worker-1" {
		t.Fatalf("created session = %s", sessData)
	}
	toolsResp, toolsData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/sessions/"+createdSess.SessionID+"/commands", "", map[string]any{"type": "get_tools"})
	if toolsResp.StatusCode != http.StatusOK || !strings.Contains(string(toolsData), `"name":"pi-go"`) || !strings.Contains(string(toolsData), `"active":true`) {
		t.Fatalf("created session get_tools missing active pi-go control tool: %d %s", toolsResp.StatusCode, toolsData)
	}

	// 9. POST /api/v1/sessions/{id}/fork-to from an offline/dead environment onto worker-1!
	deadCWD := "/nonexistent/offline-host/project"
	deadSessDir, err := session.SessionDirForEnvAgentDir("dead-env", env.PathStylePOSIX, deadCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	deadMgr, err := session.CreateSessionManagerWithOptions(deadCWD, deadSessDir, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: "offline-web-src", EnvironmentID: "dead-env", PathStyle: env.PathStylePOSIX},
	})
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := llm.NewUserTextMessage("first user message", time.Now())
	if _, err := deadMgr.AppendLLMMessage(context.Background(), u1); err != nil {
		t.Fatal(err)
	}
	tb, _ := llm.NewTextBlock("first assistant reply")
	a1, _ := llm.NewAssistantTextMessage([]llm.TextBlock{tb}, llm.FinishStop, llm.Usage{}, time.Now(), llm.AssistantProvenance{Provider: "test", API: "test", Model: "m"})
	e2, err := deadMgr.AppendLLMMessage(context.Background(), a1)
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := llm.NewUserTextMessage("excluded after leaf", time.Now())
	if _, err := deadMgr.AppendLLMMessage(context.Background(), u2); err != nil {
		t.Fatal(err)
	}
	if err := deadMgr.Close(); err != nil {
		t.Fatal(err)
	}

	forkResp, forkData := doAuthedJSON(t, client, http.MethodPost,
		httpServer.URL+"/api/v1/sessions/offline-web-src/fork-to", "", map[string]any{
			"leafId":        e2.ID(),
			"environmentId": "worker-1",
			"cwd":           workerDir,
		})
	if forkResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions/offline-web-src/fork-to = %d %s", forkResp.StatusCode, forkData)
	}
	var forkBody struct {
		SessionID     string         `json:"sessionId"`
		EnvironmentID string         `json:"environmentId"`
		CWD           string         `json:"cwd"`
		State         map[string]any `json:"state"`
	}
	if err := json.Unmarshal(forkData, &forkBody); err != nil || forkBody.SessionID == "" || forkBody.SessionID == "offline-web-src" ||
		forkBody.EnvironmentID != "worker-1" || forkBody.CWD != workerDir || forkBody.State == nil {
		t.Fatalf("fork-to body = %s", forkData)
	}
	if count, ok := forkBody.State["messageCount"].(float64); !ok || int(count) != 2 {
		t.Fatalf("forked state messageCount = %#v, want 2", forkBody.State["messageCount"])
	}

	// 10. RemoveProjectInEnv via query param env on DELETE /api/v1/projects.
	delProjResp, delProjData := doAuthedJSON(t, client, http.MethodDelete,
		httpServer.URL+"/api/v1/projects?env=worker-1", "", map[string]any{"path": workerDir})
	if delProjResp.StatusCode != http.StatusOK || !strings.Contains(string(delProjData), `"ok":true`) {
		t.Fatalf("DELETE /api/v1/projects?env=worker-1 = %d %s", delProjResp.StatusCode, delProjData)
	}
}

type windowsPathCaptureAPI struct {
	application.API
	browseEnv, browsePath            string
	listEnv, listPath                string
	openEnv, openPath                string
	inspectEnv, inspectDir           string
	deleteEnv, deletePath            string
	skillsEnv, skillsCWD             string
	toggleEnv, toggleCWD, togglePath string
	toggleDisabled                   bool
}

func (a *windowsPathCaptureAPI) BrowseDirectories(_ context.Context, envID, requested string) (application.DirectoryBrowseResult, error) {
	a.browseEnv, a.browsePath = envID, requested
	return application.DirectoryBrowseResult{Path: requested, Directories: []application.DirectoryEntry{}}, nil
}

func (a *windowsPathCaptureAPI) ListFiles(_ context.Context, envID, path string) (application.FileList, error) {
	a.listEnv, a.listPath = envID, path
	return application.FileList{Path: path, Entries: []application.FileEntry{{Name: "notes.txt"}}}, nil
}

func (a *windowsPathCaptureAPI) OpenFile(_ context.Context, envID, path string) (io.ReadCloser, application.FileResource, error) {
	a.openEnv, a.openPath = envID, path
	return io.NopCloser(strings.NewReader("windows content")), application.FileResource{
		Path: path, Name: "notes.txt", Size: int64(len("windows content")), IsFile: true,
	}, nil
}

func (a *windowsPathCaptureAPI) InspectUploadTargets(_ context.Context, envID, dir string, _ []string) (application.UploadTargetInspection, error) {
	a.inspectEnv, a.inspectDir = envID, dir
	return application.UploadTargetInspection{Conflicts: []string{}, NonReplaceable: []string{}}, nil
}

func (a *windowsPathCaptureAPI) DeleteFile(_ context.Context, envID, path string) error {
	a.deleteEnv, a.deletePath = envID, path
	return nil
}

func (a *windowsPathCaptureAPI) ListSkills(_ context.Context, envID, cwd string) (application.SkillsSnapshot, error) {
	a.skillsEnv, a.skillsCWD = envID, cwd
	return application.SkillsSnapshot{ProjectResourcesLoaded: true}, nil
}

func (a *windowsPathCaptureAPI) SetSkillModelInvocation(_ context.Context, envID, cwd, filePath string, disabled bool) error {
	a.toggleEnv, a.toggleCWD, a.togglePath, a.toggleDisabled = envID, cwd, filePath, disabled
	return nil
}

func TestWindowsQueryPathPreservedAndNonLocalCWDValidateSkipsHostStat(t *testing.T) {
	stub := &windowsPathCaptureAPI{}
	server, err := New(Options{Version: "test", Application: stub})
	if err != nil {
		t.Fatal(err)
	}

	winDir := `C:\Users\dev\repo`
	winFile := `C:\Users\dev\repo\notes.txt`
	winSkill := `C:\Users\dev\repo\.pi-go\skills\demo\SKILL.md`

	// Validate Windows CWD on remote env without ever calling host os.Stat.
	valResp := serveWebAPIRequest(t, server, http.MethodPost, "/api/v1/system/cwd/validate",
		[]byte(`{"path":"C:\\Users\\dev\\repo","environmentId":"win-worker"}`), "application/json")
	if valResp.Code != http.StatusOK || stub.browseEnv != "win-worker" || stub.browsePath != winDir {
		t.Fatalf("cwd/validate(win) = %d %s, captured=(%q, %q)", valResp.Code, valResp.Body.String(), stub.browseEnv, stub.browsePath)
	}

	// GET /api/v1/files?path=C:\Users\dev\repo&env=win-worker&type=list
	listResp := serveWebAPIRequest(t, server, http.MethodGet,
		"/api/v1/files?type=list&env=win-worker&path="+url.QueryEscape(winDir), nil, "")
	if listResp.Code != http.StatusOK || stub.listEnv != "win-worker" || stub.listPath != winDir {
		t.Fatalf("files list(win) = %d %s, captured=(%q, %q)", listResp.Code, listResp.Body.String(), stub.listEnv, stub.listPath)
	}

	// GET /api/v1/files?path=C:\Users\dev\repo\notes.txt&env=win-worker&type=read
	readResp := serveWebAPIRequest(t, server, http.MethodGet,
		"/api/v1/files?type=read&env=win-worker&path="+url.QueryEscape(winFile), nil, "")
	if readResp.Code != http.StatusOK || stub.openEnv != "win-worker" || stub.openPath != winFile || !strings.Contains(readResp.Body.String(), "windows content") {
		t.Fatalf("files read(win) = %d %s, captured=(%q, %q)", readResp.Code, readResp.Body.String(), stub.openEnv, stub.openPath)
	}

	// POST /api/v1/files?path=C:\Users\dev\repo&env=win-worker&type=upload-check
	checkResp := serveWebAPIRequest(t, server, http.MethodPost,
		"/api/v1/files?type=upload-check&env=win-worker&path="+url.QueryEscape(winDir),
		[]byte(`{"fileNames":["a.txt"]}`), "application/json")
	if checkResp.Code != http.StatusOK || stub.inspectEnv != "win-worker" || stub.inspectDir != winDir {
		t.Fatalf("upload-check(win) = %d %s, captured=(%q, %q)", checkResp.Code, checkResp.Body.String(), stub.inspectEnv, stub.inspectDir)
	}

	// DELETE /api/v1/files?path=C:\Users\dev\repo\notes.txt&env=win-worker
	delResp := serveWebAPIRequest(t, server, http.MethodDelete,
		"/api/v1/files?env=win-worker&path="+url.QueryEscape(winFile), nil, "")
	if delResp.Code != http.StatusOK || stub.deleteEnv != "win-worker" || stub.deletePath != winFile {
		t.Fatalf("delete(win) = %d %s, captured=(%q, %q)", delResp.Code, delResp.Body.String(), stub.deleteEnv, stub.deletePath)
	}

	// GET /api/v1/skills?env=win-worker&cwd=C:\Users\dev\repo (must NOT apply host normalizeUserCWD)
	skillsResp := serveWebAPIRequest(t, server, http.MethodGet,
		"/api/v1/skills?env=win-worker&cwd="+url.QueryEscape(winDir), nil, "")
	if skillsResp.Code != http.StatusOK || stub.skillsEnv != "win-worker" || stub.skillsCWD != winDir {
		t.Fatalf("skills(win) = %d %s, captured=(%q, %q)", skillsResp.Code, skillsResp.Body.String(), stub.skillsEnv, stub.skillsCWD)
	}

	// PATCH /api/v1/skills with environmentId forwards remote envID and preserves remote Windows paths.
	toggleResp := serveWebAPIRequest(t, server, http.MethodPatch, "/api/v1/skills",
		[]byte(`{"cwd":"C:\\Users\\dev\\repo","filePath":"C:\\Users\\dev\\repo\\.pi-go\\skills\\demo\\SKILL.md","disableModelInvocation":true,"environmentId":"win-worker"}`),
		"application/json")
	if toggleResp.Code != http.StatusOK || stub.toggleEnv != "win-worker" || stub.toggleCWD != winDir || stub.togglePath != winSkill || !stub.toggleDisabled {
		t.Fatalf("skills toggle(win) = %d %s, captured=(%q, %q, %q, %v)",
			toggleResp.Code, toggleResp.Body.String(), stub.toggleEnv, stub.toggleCWD, stub.togglePath, stub.toggleDisabled)
	}

	// GET /api/v1/environments/worker-ws returns 503 when neither WorkerWebSocket nor EnvManager is configured.
	wsResp := serveWebAPIRequest(t, server, http.MethodGet, "/api/v1/environments/worker-ws", nil, "")
	if wsResp.Code != http.StatusServiceUnavailable || !strings.Contains(wsResp.Body.String(), "worker websocket endpoint unavailable") {
		t.Fatalf("worker-ws without WorkerWebSocket/EnvManager = %d %s, want 503", wsResp.Code, wsResp.Body.String())
	}

	// Explicit Options.WorkerWebSocket is invoked when configured.
	customCalled := false
	customServer, err := New(Options{
		Version:     "test",
		Application: stub,
		WorkerWebSocket: func(w http.ResponseWriter, _ *http.Request) {
			customCalled = true
			w.WriteHeader(http.StatusTeapot)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	customWSResp := serveWebAPIRequest(t, customServer, http.MethodGet, "/api/v1/environments/worker-ws", nil, "")
	if !customCalled || customWSResp.Code != http.StatusTeapot {
		t.Fatalf("explicit WorkerWebSocket = called:%v status:%d, want true/418", customCalled, customWSResp.Code)
	}

	// POST /api/v1/skills/{install,check,update} reject non-local environmentId with HTTP 400.
	for _, tc := range []struct {
		path string
		body string
		want string
	}{
		{
			path: "/api/v1/skills/install",
			body: `{"package":"owner/repo","scope":"project","cwd":"C:\\Users\\dev\\repo","environmentId":"win-worker"}`,
			want: "skill install operates on the Core host",
		},
		{
			path: "/api/v1/skills/check",
			body: `{"cwd":"C:\\Users\\dev\\repo","environmentId":"win-worker"}`,
			want: "skill check operates on the Core host",
		},
		{
			path: "/api/v1/skills/update",
			body: `{"cwd":"C:\\Users\\dev\\repo","package":"owner/repo","scope":"project","environmentId":"win-worker"}`,
			want: "skill update operates on the Core host",
		},
	} {
		resp := serveWebAPIRequest(t, server, http.MethodPost, tc.path, []byte(tc.body), "application/json")
		if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), tc.want) {
			t.Fatalf("POST %s (non-local) = %d %s, want 400 containing %q", tc.path, resp.Code, resp.Body.String(), tc.want)
		}
	}
}

func TestDesktopWorkerRegistrationAndRevocation(t *testing.T) {
	s := testService(t, app.ProductionConfig{AgentDir: t.TempDir(), WorkingDir: t.TempDir(), Environment: []string{}}, nil)
	server, err := New(Options{Application: s, Password: "test-password"})
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(server.Handler())
	defer h.Close()
	post := func(path, token string, body any, want int) []byte {
		t.Helper()
		resp, data := doAuthedJSON(t, h.Client(), "POST", h.URL+"/api/v1/"+path, token, body)
		if resp.StatusCode != want {
			t.Fatalf("%s = %d, want %d", path, resp.StatusCode, want)
		}
		return data
	}
	const register = "environments/worker-register"
	const revoke = "environments/worker-revoke"
	var login authStatusResponse
	if err := json.Unmarshal(post("auth/login", "", map[string]string{"passwordHash": passwordHash("test-password")}, 200), &login); err != nil {
		t.Fatal(err)
	}
	cfg := env.Config{ID: "laptop"}
	post(register, "", cfg, 401)
	post(revoke, login.Token, nil, 401)
	var first, second struct {
		Token string   `json:"token"`
		Env   env.Info `json:"environment"`
	}
	if err := json.Unmarshal(post(register, login.Token, cfg, 200), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(post(register, login.Token, cfg, 200), &second); err != nil {
		t.Fatal(err)
	}
	if first.Env.ID != "laptop" || second.Env.ID != "laptop-2" || first.Token == second.Token || second.Env.Config.Worker.TokenHash != "" {
		t.Fatal("registration did not isolate devices")
	}
	cancel := func(id, webToken, deviceToken string, want int) {
		t.Helper()
		resp, _ := doAuthedJSON(t, h.Client(), http.MethodDelete, h.URL+"/api/v1/environments/"+id+"/registration", webToken, map[string]string{"token": deviceToken})
		if resp.StatusCode != want {
			t.Fatalf("cancel %s = %d, want %d", id, resp.StatusCode, want)
		}
	}
	cancel(first.Env.ID, first.Token, first.Token, 401)
	cancel(first.Env.ID, login.Token, second.Token, 403)
	cancel(first.Env.ID, login.Token, first.Token, 204)
	if _, ok := s.GetEnvironment(first.Env.ID); ok {
		t.Fatal("failed registration left a record")
	}
	if err := json.Unmarshal(post(register, login.Token, cfg, 200), &first); err != nil || first.Env.ID != cfg.ID {
		t.Fatal("retry did not reclaim the original ID")
	}
	post(register, first.Token, cfg, 401)
	post(revoke, "", nil, 401)
	post(revoke, first.Token, map[string]string{"id": second.Env.ID}, http.StatusNoContent)
	post(revoke, first.Token, nil, 401)
	info, ok := s.GetEnvironment(first.Env.ID)
	if !ok || info.Config.HasToken() {
		t.Fatal("expected retained record without credential")
	}
	info, ok = s.GetEnvironment(second.Env.ID)
	if !ok || !info.Config.HasToken() {
		t.Fatal("revoke changed another device")
	}
	post("environments/worker-token", login.Token, env.Config{ID: second.Env.ID}, 409)
	post("environments/worker-rotate", login.Token, env.Config{ID: "missing"}, 404)
	post("environments/worker-rotate", login.Token, env.Config{ID: second.Env.ID}, 200)
	cancel(second.Env.ID, login.Token, second.Token, 403)
	post(revoke, second.Token, nil, 401)
}

func TestWorkerWebSocketURL(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "http://127.0.0.1:30141", want: "ws://127.0.0.1:30141/api/v1/environments/worker-ws"},
		{in: "http://127.0.0.1:30141/", want: "ws://127.0.0.1:30141/api/v1/environments/worker-ws"},
		{in: "https://hub.example.com", want: "wss://hub.example.com/api/v1/environments/worker-ws"},
		{in: "https://hub.example.com/", want: "wss://hub.example.com/api/v1/environments/worker-ws"},
		{in: "https://hub.example.com/pi/", want: "wss://hub.example.com/pi/api/v1/environments/worker-ws"},
		{in: "https://hub.example.com/pi", want: "wss://hub.example.com/pi/api/v1/environments/worker-ws"},
		{in: "ws://hub.example.com/custom/ws", want: "ws://hub.example.com/custom/ws"},
		{in: "wss://hub.example.com/prefix/worker-ws?x=1", want: "wss://hub.example.com/prefix/worker-ws?x=1"},
		{in: "ws://127.0.0.1:30141", want: "ws://127.0.0.1:30141/api/v1/environments/worker-ws"},
		{in: "wss://hub.example.com/ws/worker", want: "wss://hub.example.com/ws/worker"},
		{in: "", wantErr: true},
		{in: "ftp://hub.example.com", wantErr: true},
		{in: "https://user@hub.example.com/pi", wantErr: true},
		{in: "https://hub.example.com/pi?query", wantErr: true},
		{in: "https://hub.example.com/pi#fragment", wantErr: true},
		{in: "http:///no-host", wantErr: true},
		{in: "://bad", wantErr: true},
	}
	for _, tc := range tests {
		got, err := WorkerWebSocketURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("WorkerWebSocketURL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("WorkerWebSocketURL(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("WorkerWebSocketURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
