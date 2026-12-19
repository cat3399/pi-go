package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestDownloadStreamsBinaryBeyondPreviewAndResponseLimits(t *testing.T) {
	chunk := bytes.Repeat([]byte{0, 255, 128, 10}, 16*1024)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer native-download-token" || r.URL.Query().Has("token") {
			t.Error("download did not retain native header authentication")
		}
		if r.URL.Path != "/proxy/api/v1/files/下载.bin" || r.URL.Query().Get("type") != "download" {
			t.Errorf("unexpected URL: %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		for range 1025 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	bridge := NewRemoteBridge()
	bridge.credentials = newMemoryCredentialStore()
	bridge.downloadRoot = t.TempDir()
	bridge.rememberToken(server.URL+"/proxy", "native-download-token")
	file, err := bridge.DownloadFileWithID("download", server.URL+"/proxy", "/api/v1/files/%E4%B8%8B%E8%BD%BD.bin?type=download", "", "下载.bin")
	if err != nil {
		t.Fatal(err)
	}
	if file.Name != "下载.bin" || file.MIMEType != "application/octet-stream" {
		t.Fatalf("metadata = %#v", file)
	}
	reader, err := os.Open(file.Path)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, len(chunk))
	for range 1025 {
		if _, err := io.ReadFull(reader, buffer); err != nil || !bytes.Equal(buffer, chunk) {
			t.Fatalf("binary data changed: %v", err)
		}
	}
	if n, err := reader.Read(buffer); n != 0 || err != io.EOF {
		t.Fatalf("unexpected trailing data: %d %v", n, err)
	}
	_ = reader.Close()
	bridge.DiscardDownload(file.ID)
	if _, err := os.Stat(file.Path); !os.IsNotExist(err) {
		t.Fatalf("staged file remains: %v", err)
	}
}

func TestDownloadCancellationCleansPartialFile(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	bridge := NewRemoteBridge()
	bridge.downloadRoot = t.TempDir()
	result := make(chan error, 1)
	go func() {
		_, err := bridge.DownloadFileWithID("cancel", server.URL, "/api/v1/files/file.bin?type=download", "", "file.bin")
		result <- err
	}()
	<-started
	bridge.CancelRequest("cancel")
	if err := <-result; err == nil {
		t.Fatal("cancelled download succeeded")
	}
	entries, err := os.ReadDir(bridge.downloadRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("partial files remain: %v %v", entries, err)
	}
}

func TestDownloadRejectsAuthenticationFailureWithoutSaving(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"Authentication required"}`)
	}))
	defer server.Close()
	bridge := NewRemoteBridge()
	bridge.ctx = context.Background()
	bridge.credentials = newMemoryCredentialStore()
	bridge.downloadRoot = t.TempDir()
	bridge.rememberToken(server.URL, "expired")
	_, err := bridge.DownloadFileWithID("unauthorized", server.URL, "/api/v1/files/a?type=download", "", "a")
	if err == nil || err.Error() != "Authentication required" {
		t.Fatalf("error = %v", err)
	}
	if bridge.credentialForEndpoint(server.URL, "").token != "" {
		t.Fatal("rejected credential retained")
	}
	entries, _ := os.ReadDir(bridge.downloadRoot)
	if len(entries) != 0 {
		t.Fatal("error response was saved as a file")
	}
}

func TestDownloadAcceptsQueryStyleRemoteAndWindowsPaths(t *testing.T) {
	cases := []struct {
		name        string
		requestPath string
		wantPath    string
		wantEnv     string
		fileName    string
		payload     string
	}{
		{
			name:        "remote posix file with env",
			requestPath: "/api/v1/files?path=%2Fworkspace%2Freport.bin&env=ssh-dev&type=download",
			wantPath:    "/workspace/report.bin",
			wantEnv:     "ssh-dev",
			fileName:    "report.bin",
			payload:     "remote-posix-bytes",
		},
		{
			name:        "remote windows file with env",
			requestPath: "/api/v1/files?path=C%3A%5CUsers%5Cdev%5Cout.zip&env=win-worker&type=download",
			wantPath:    `C:\Users\dev\out.zip`,
			wantEnv:     "win-worker",
			fileName:    `C:\Users\dev\out.zip`,
			payload:     "remote-win-bytes",
		},
		{
			name:        "local query-style windows path without env",
			requestPath: "/api/v1/files?path=D%3A%5Cdata%5Cnotes.txt&type=download",
			wantPath:    `D:\data\notes.txt`,
			wantEnv:     "",
			fileName:    "notes.txt",
			payload:     "local-win-bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer remote-dl-token" {
					t.Errorf("missing Authorization header: %q", r.Header.Get("Authorization"))
				}
				if r.URL.Path != "/proxy/api/v1/files" {
					t.Errorf("path = %q, want /proxy/api/v1/files", r.URL.Path)
				}
				if got := r.URL.Query().Get("path"); got != tc.wantPath {
					t.Errorf("query path = %q, want %q", got, tc.wantPath)
				}
				if got := r.URL.Query().Get("env"); got != tc.wantEnv {
					t.Errorf("query env = %q, want %q", got, tc.wantEnv)
				}
				if got := r.URL.Query().Get("type"); got != "download" {
					t.Errorf("query type = %q, want download", got)
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, tc.payload)
			}))
			defer server.Close()

			bridge := NewRemoteBridge()
			bridge.credentials = newMemoryCredentialStore()
			bridge.downloadRoot = t.TempDir()
			bridge.rememberToken(server.URL+"/proxy", "remote-dl-token")

			staged, err := bridge.DownloadFileWithID("dl-"+tc.name, server.URL+"/proxy", tc.requestPath, "", tc.fileName)
			if err != nil {
				t.Fatalf("DownloadFileWithID failed: %v", err)
			}
			defer bridge.DiscardDownload(staged.ID)

			data, err := os.ReadFile(staged.Path)
			if err != nil {
				t.Fatalf("read staged file: %v", err)
			}
			if string(data) != tc.payload {
				t.Fatalf("staged payload = %q, want %q", string(data), tc.payload)
			}
		})
	}
}

func TestDownloadRejectsInvalidPaths(t *testing.T) {
	bridge := NewRemoteBridge()
	bridge.downloadRoot = t.TempDir()

	invalidPaths := []string{
		"/api/v1/files?type=download",
		"/api/v1/files?path=&env=ssh-dev&type=download",
		"/api/v1/files?path=%20%20&env=ssh-dev&type=download",
		"/api/v1/files/?type=download",
		"/api/v1/files/workspace/a.bin?type=read",
		"/api/v1/files?path=%2Fworkspace%2Fa.bin&type=read",
		"/api/v1/files-other/a.bin?type=download",
		"/api/v1/sessions/s1?type=download",
		"https://evil.example/api/v1/files?path=%2Fetc%2Fpasswd&type=download",
		"//evil.example/api/v1/files/a.bin?type=download",
	}

	for _, requestPath := range invalidPaths {
		_, err := bridge.DownloadFileWithID("invalid", "http://127.0.0.1:1", requestPath, "", "a.bin")
		if err == nil || err.Error() != "invalid file download path" {
			t.Errorf("DownloadFileWithID(%q) error = %v, want invalid file download path", requestPath, err)
		}
	}
}
