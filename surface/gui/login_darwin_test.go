package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopLoginLaunchAgent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := filepath.Join(t.TempDir(), "Work & Personal")
	if loginStartEnabled(dir) {
		t.Fatal("login startup should be opt-in")
	}
	checkShare(t, setLoginStart(dir, true))
	path, err := launchAgentPath(dir)
	checkShare(t, err)
	if !strings.HasPrefix(path, os.Getenv("HOME")+string(os.PathSeparator)) {
		t.Fatal("unexpected launch agent path")
	}
	b, err := os.ReadFile(path)
	checkShare(t, err)
	if !loginStartEnabled(dir) || !strings.Contains(string(b), "--background") || !strings.Contains(string(b), "Work &amp; Personal") {
		t.Fatal("launch agent arguments")
	}
	if out, err := exec.Command("plutil", "-lint", path).CombinedOutput(); err != nil {
		t.Fatalf("invalid launch agent: %v, %s", err, out)
	}
	checkShare(t, setLoginStart(dir, false))
	if loginStartEnabled(dir) {
		t.Fatal("login startup still enabled")
	}
}
