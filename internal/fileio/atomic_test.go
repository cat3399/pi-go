package fileio

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAtomicWritePublishesCompleteFileWithRequestedPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	check := func(text string, mode os.FileMode) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != text {
			t.Fatalf("contents %q: %v", data, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != mode {
			t.Fatalf("mode %o, want %o", info.Mode().Perm(), mode)
		}
	}
	if err := WriteAtomic(path, []byte("original"), 0640); err != nil {
		t.Fatal(err)
	}
	check("original", 0640)
	if err := WritePrivate(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	check("new", 0600)
	// A failed rename must leave the target and surrounding directory intact.
	if err := os.Mkdir(filepath.Join(dir, "occupied"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivate(filepath.Join(dir, "occupied"), []byte("x")); err == nil {
		t.Fatal("replaced directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 || !entries[0].IsDir() {
		t.Fatalf("failed publication left unexpected files: %v %v", entries, err)
	}
}
