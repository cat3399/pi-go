package surfacewire

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

func buildMinimalDOCX(t *testing.T, bodyText string) []byte {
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

func TestPreviewFileInEnvAndWireProjectionsWithConnectedWorker(t *testing.T) {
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

	s, err := application.NewService(application.ServiceOptions{
		Context: ctx,
		Production: app.ProductionConfig{
			WorkingDir:  localDir,
			AgentDir:    agentDir,
			Environment: []string{},
		},
		DisableReaper: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })

	token, _, err := s.CreateWorkerPairingToken(ctx, env.Config{
		ID:         "wire-worker",
		Name:       "Wire Worker",
		DefaultCWD: workerDir,
		Worker:     &env.WorkerConfig{AllowedRoots: []string{workerDir}},
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", s.EnvManager().AcceptWorkerWebSocket)
	srv := httptest.NewServer(mux)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"

	workerCtx, cancelWorker := context.WithCancel(ctx)
	connected := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- env.RunWorkerClient(workerCtx, env.WorkerClientOptions{
			HubURL:       wsURL,
			Token:        token,
			ID:           "wire-worker",
			Name:         "Wire Worker",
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
		srv.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not connect")
	}

	// Write text, image, and docx files on workerDir.
	goFile := filepath.Join(workerDir, "main.go")
	if err := os.WriteFile(goFile, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	pngFile := filepath.Join(workerDir, "logo.png")
	if err := os.WriteFile(pngFile, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	docxFile := filepath.Join(workerDir, "spec.docx")
	if err := os.WriteFile(docxFile, buildMinimalDOCX(t, "Remote DOCX Hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// PreviewFileInEnv: text, image, and docx via api.OpenFileInEnv!
	textPrev, err := PreviewFileInEnv(ctx, s, "wire-worker", goFile)
	if err != nil {
		t.Fatalf("PreviewFileInEnv(go): %v", err)
	}
	if textPrev.EnvironmentID != "wire-worker" || textPrev.Kind != "text" || textPrev.Language != "go" || !strings.Contains(textPrev.Content, "package main") {
		t.Fatalf("text preview = %#v", textPrev)
	}

	imgPrev, err := PreviewFileInEnv(ctx, s, "wire-worker", pngFile)
	if err != nil {
		t.Fatalf("PreviewFileInEnv(png): %v", err)
	}
	wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	if imgPrev.EnvironmentID != "wire-worker" || imgPrev.Kind != "image" || imgPrev.SourceURL != wantURL {
		t.Fatalf("image preview = %#v", imgPrev)
	}

	docxPrev, err := PreviewFileInEnv(ctx, s, "wire-worker", docxFile)
	if err != nil {
		t.Fatalf("PreviewFileInEnv(docx): %v", err)
	}
	if docxPrev.EnvironmentID != "wire-worker" || docxPrev.Kind != "docx" || !strings.Contains(docxPrev.Content, "Remote DOCX Hello") {
		t.Fatalf("docx preview = %#v", docxPrev)
	}

	// Add remote project & create remote session -> verify wire projections for Overview, Snapshot, SessionView, Metadata, Events.
	addedProj, err := AddProjectInEnv(ctx, s, "wire-worker", workerDir)
	if err != nil || addedProj.EnvironmentID != "wire-worker" || addedProj.Path != workerDir {
		t.Fatalf("AddProjectInEnv wire = (%#v, %v)", addedProj, err)
	}
	created, err := CreateSession(ctx, s, CreateSessionRequest{
		EnvironmentID: "wire-worker",
		CWD:           workerDir,
	})
	if err != nil || created.EnvironmentID != "wire-worker" {
		t.Fatalf("CreateSession(remote) = (%#v, %v)", created, err)
	}

	ovResp, err := ReadApplicationResource(s, "overview", ApplicationReadRequest{}, "")
	if err != nil {
		t.Fatalf("ReadApplicationResource(overview): %v", err)
	}
	var ov Overview
	if err := json.Unmarshal(ovResp.Data, &ov); err != nil {
		t.Fatal(err)
	}
	if len(ov.Environments) < 2 || len(ov.Projects) != 1 || ov.Projects[0].EnvironmentID != "wire-worker" {
		t.Fatalf("overview projection = %#v", ov)
	}

	view, err := SessionViewFor(s, created.SessionID, "", false, false)
	if err != nil {
		t.Fatalf("SessionViewFor: %v", err)
	}
	if view.EnvironmentID != "wire-worker" || view.ActiveEnvironmentID != "wire-worker" || view.ActiveCWD != workerDir || view.Info.EnvironmentID != "wire-worker" {
		t.Fatalf("SessionView env fields = %#v", view)
	}

	metaResp, err := ReadSessionResource(ctx, s, created.SessionID, "metadata", ReadResourceRequest{}, "")
	if err != nil {
		t.Fatalf("ReadSessionResource(metadata): %v", err)
	}
	var metaMap map[string]any
	if err := json.Unmarshal(metaResp.Data, &metaMap); err != nil {
		t.Fatal(err)
	}
	if metaMap["environmentId"] != "wire-worker" || metaMap["activeEnvironmentId"] != "wire-worker" || metaMap["activeCwd"] != workerDir {
		t.Fatalf("metadata projection = %s", metaResp.Data)
	}

	envEnvelope, err := EncodeEvent(application.Event{
		Sequence: 9,
		Value: application.EnvironmentChangedEvent{
			Change: env.EventStatusChanged,
			EnvID:  "wire-worker",
			Info:   env.Info{ID: "wire-worker", Driver: env.DriverWorker, Status: env.StatusOnline},
		},
	})
	if err != nil {
		t.Fatalf("EncodeEvent(EnvironmentChangedEvent): %v", err)
	}
	encodedBytes, _ := json.Marshal(envEnvelope)
	if !strings.Contains(string(encodedBytes), `"environment_changed"`) || !strings.Contains(string(encodedBytes), `"wire-worker"`) {
		t.Fatalf("encoded event envelope = %s", encodedBytes)
	}

	// Models projection degrades gracefully when given a non-local remote CWD.
	if _, err := Models(ctx, s, "/nonexistent/remote/workspace"); err != nil {
		t.Fatalf("Models(remote cwd) failed: %v", err)
	}
}

func TestProjectEntryEnvironmentChangeIncludesSourceAndDetails(t *testing.T) {
	mgr, err := session.InMemorySessionManager(t.TempDir(), session.NewSessionOptions{ID: "env-proj"})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	cases := []struct {
		name      string
		envID     string
		cwd       string
		pathStyle env.PathStyle
		source    string
	}{
		{name: "user switch", envID: "worker-1", cwd: "/srv/app", pathStyle: env.PathStylePOSIX, source: "user"},
		{name: "agent switch", envID: "win-box", cwd: `C:\Work\Repo`, pathStyle: env.PathStyleWindows, source: "agent"},
		{name: "legacy empty source", envID: "local", cwd: "/tmp/local", pathStyle: env.PathStylePOSIX, source: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry, err := mgr.AppendEnvironmentChangeWithSource(context.Background(), tc.envID, tc.cwd, tc.pathStyle, tc.source)
			if err != nil {
				t.Fatalf("AppendEnvironmentChangeWithSource: %v", err)
			}
			raw, projected, err := ProjectEntry(entry, false, false)
			if err != nil || !projected {
				t.Fatalf("ProjectEntry = (%s, %v, %v)", string(raw), projected, err)
			}
			var decoded struct {
				Role       string `json:"role"`
				CustomType string `json:"customType"`
				Content    string `json:"content"`
				Display    bool   `json:"display"`
				Details    struct {
					EnvironmentID string `json:"environmentId"`
					CWD           string `json:"cwd"`
					PathStyle     string `json:"pathStyle"`
					Source        string `json:"source"`
				} `json:"details"`
				Timestamp int64 `json:"timestamp"`
			}
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal projected entry: %v\n%s", err, string(raw))
			}
			if decoded.Role != "custom" || decoded.CustomType != session.EnvironmentChangeType || !decoded.Display {
				t.Fatalf("projected header = %+v", decoded)
			}
			wantContent := "Switched active environment to " + tc.envID + " (" + tc.cwd + ")"
			if decoded.Content != wantContent {
				t.Fatalf("content = %q, want %q", decoded.Content, wantContent)
			}
			if decoded.Details.EnvironmentID != tc.envID ||
				decoded.Details.CWD != tc.cwd ||
				decoded.Details.PathStyle != string(tc.pathStyle) ||
				decoded.Details.Source != tc.source {
				t.Fatalf("details = %+v, want env=%q cwd=%q style=%q source=%q",
					decoded.Details, tc.envID, tc.cwd, tc.pathStyle, tc.source)
			}
			if decoded.Timestamp <= 0 {
				t.Fatalf("expected positive timestamp, got %d", decoded.Timestamp)
			}
		})
	}
}
