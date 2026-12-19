package env

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestNormalizeAndValidateID(t *testing.T) {
	if got := NormalizeID(""); got != LocalID {
		t.Fatalf("NormalizeID(\"\") = %q, want %q", got, LocalID)
	}
	if got := NormalizeID("  \t "); got != LocalID {
		t.Fatalf("NormalizeID(spaces) = %q, want %q", got, LocalID)
	}
	if got := NormalizeID("  gpu-box_01.prod "); got != "gpu-box_01.prod" {
		t.Fatalf("NormalizeID trimmed = %q", got)
	}

	valid := []string{"local", "a", "prod-ssh_1.2", strings.Repeat("a", 64)}
	for _, id := range valid {
		if err := ValidateID(id); err != nil {
			t.Errorf("ValidateID(%q) unexpected error: %v", id, err)
		}
	}

	invalid := []string{"", ".", "..", "a/b", "a\\b", "a b", "a:b", strings.Repeat("a", 65), "env@host"}
	for _, id := range invalid {
		if err := ValidateID(id); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("ValidateID(%q) = %v, want ErrInvalidConfig", id, err)
		}
	}
}

func TestPOSIXPathHelpers(t *testing.T) {
	if got := CleanPath(PathStylePOSIX, "/a/b/../c/"); got != "/a/c" {
		t.Fatalf("CleanPath = %q, want /a/c", got)
	}
	if !IsAbsPath(PathStylePOSIX, "/a/b") || IsAbsPath(PathStylePOSIX, "a/b") {
		t.Fatalf("IsAbsPath POSIX mismatch")
	}
	if got := JoinPath(PathStylePOSIX, "/a/b", "c/../d"); got != "/a/b/d" {
		t.Fatalf("JoinPath = %q, want /a/b/d", got)
	}
	if got := DirPath(PathStylePOSIX, "/a/b/c/"); got != "/a/b" {
		t.Fatalf("DirPath = %q, want /a/b", got)
	}
	if got := DirPath(PathStylePOSIX, "/"); got != "/" {
		t.Fatalf("DirPath(/) = %q, want /", got)
	}
	if got := BasePath(PathStylePOSIX, "/a/b/c/"); got != "c" {
		t.Fatalf("BasePath = %q, want c", got)
	}
	rel, err := RelPath(PathStylePOSIX, "/a/b", "/a/b/c/d")
	if err != nil || rel != "c/d" {
		t.Fatalf("RelPath = (%q, %v), want (c/d, nil)", rel, err)
	}
	rel, err = RelPath(PathStylePOSIX, "/a/b", "/a/c")
	if err != nil || rel != "../c" {
		t.Fatalf("RelPath = (%q, %v), want (../c, nil)", rel, err)
	}
	if _, err := RelPath(PathStylePOSIX, "/a", "b"); err == nil {
		t.Fatalf("RelPath mixed abs/rel should error")
	}

	// PathWithin checks including sibling prefix trap and ..a filename
	if !PathWithin(PathStylePOSIX, "/tmp/foo", "/tmp/foo") {
		t.Errorf("PathWithin same path should be true")
	}
	if !PathWithin(PathStylePOSIX, "/tmp/foo", "/tmp/foo/bar/baz") {
		t.Errorf("PathWithin child should be true")
	}
	if !PathWithin(PathStylePOSIX, "/tmp/foo", "/tmp/foo/..a") {
		t.Errorf("PathWithin ..a child should be true")
	}
	if PathWithin(PathStylePOSIX, "/tmp/foo", "/tmp/foobar") {
		t.Errorf("PathWithin sibling prefix trap should be false")
	}
	if PathWithin(PathStylePOSIX, "/tmp/foo", "/tmp/foo/../bar") {
		t.Errorf("PathWithin escaped parent should be false")
	}

	if PathKey(PathStylePOSIX, "/Users/Dev/") != "/Users/Dev" {
		t.Errorf("PathKey POSIX should preserve case and clean")
	}
}

func TestWindowsPathHelpers(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`C:/Users/dev/../bob/`, `C:\Users\bob`},
		{`C:\`, `C:\`},
		{`C:\..\..\a`, `C:\a`},
		{`C:a\..\b`, `C:b`},
		{`C:.`, `C:.`},
		{`\\server\share\a\..\b`, `\\server\share\b`},
		{`//server/share/`, `\\server\share`},
		{`a/b/../c`, `a\c`},
		{`../a`, `..\a`},
	}
	for _, tc := range cases {
		if got := CleanPath(PathStyleWindows, tc.in); got != tc.want {
			t.Errorf("CleanPath(win, %q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if !IsAbsPath(PathStyleWindows, `C:\foo`) || !IsAbsPath(PathStyleWindows, `c:/foo`) || !IsAbsPath(PathStyleWindows, `\\srv\share\a`) {
		t.Errorf("expected Windows abs paths to be true")
	}
	if IsAbsPath(PathStyleWindows, `C:foo`) || IsAbsPath(PathStyleWindows, `\foo`) || IsAbsPath(PathStyleWindows, `foo\bar`) {
		t.Errorf("expected Windows relative paths to be false")
	}

	if got := JoinPath(PathStyleWindows, `C:\Users\dev`, `proj/main.go`); got != `C:\Users\dev\proj\main.go` {
		t.Errorf("JoinPath win = %q", got)
	}
	if got := JoinPath(PathStyleWindows, `\\srv\share`, `sub\file.txt`); got != `\\srv\share\sub\file.txt` {
		t.Errorf("JoinPath UNC = %q", got)
	}
	if got := DirPath(PathStyleWindows, `C:\Users\dev\proj\`); got != `C:\Users\dev` {
		t.Errorf("DirPath win = %q", got)
	}
	if got := DirPath(PathStyleWindows, `C:\`); got != `C:\` {
		t.Errorf("DirPath win root = %q", got)
	}
	if got := DirPath(PathStyleWindows, `\\srv\share\a`); got != `\\srv\share` {
		t.Errorf("DirPath UNC = %q", got)
	}
	if got := BasePath(PathStyleWindows, `C:\Users\dev\proj\`); got != `proj` {
		t.Errorf("BasePath win = %q", got)
	}
	if got := BasePath(PathStyleWindows, `C:\`); got != `\` {
		t.Errorf("BasePath win root = %q", got)
	}

	// Case-insensitive PathWithin and RelPath
	rel, err := RelPath(PathStyleWindows, `C:\Work\Repo`, `c:\work\repo\src\App.go`)
	if err != nil || rel != `src\App.go` {
		t.Fatalf("RelPath win = (%q, %v)", rel, err)
	}
	if !PathWithin(PathStyleWindows, `C:\Work`, `c:\work\sub\file.txt`) {
		t.Errorf("PathWithin win case-insensitive failed")
	}
	if PathWithin(PathStyleWindows, `C:\Work`, `D:\Work\file.txt`) {
		t.Errorf("PathWithin different drives should be false")
	}
	if PathWithin(PathStyleWindows, `C:\Work`, `C:\Work2\file.txt`) {
		t.Errorf("PathWithin sibling prefix should be false")
	}
	if PathKey(PathStyleWindows, `C:/Users/Dev/`) != `c:\users\dev` {
		t.Errorf("PathKey win = %q", PathKey(PathStyleWindows, `C:/Users/Dev/`))
	}
}

func TestEncodePathBucketCompatibility(t *testing.T) {
	// Must match internal/session/manager.go defaultSessionDirPath exactly for local:
	// "--" + replacer(trimmed) + "--"
	tests := []struct {
		envID string
		style PathStyle
		cwd   string
		want  string
	}{
		{"", PathStylePOSIX, "/Users/dev/project", "--Users-dev-project--"},
		{LocalID, PathStylePOSIX, "/Users/dev/project/", "--Users-dev-project--"},
		{LocalID, PathStyleWindows, `C:\Users\dev\project`, "--C--Users-dev-project--"},
		{"gpu-box", PathStylePOSIX, "/srv/ml/repo", "--env-gpu-box--srv-ml-repo--"},
		{"win.worker_1", PathStyleWindows, `D:\Repos\App`, "--env-win.worker_1--D--Repos-App--"},
	}
	for _, tc := range tests {
		got := EncodePathBucket(tc.envID, tc.style, tc.cwd)
		if got != tc.want {
			t.Errorf("EncodePathBucket(%q, %q, %q) = %q, want %q", tc.envID, tc.style, tc.cwd, got, tc.want)
		}
	}
}

type stubDriverForResolve struct {
	Driver
	info Info
}

func (s *stubDriverForResolve) PathStyle() PathStyle { return s.info.PathStyle }
func (s *stubDriverForResolve) SnapshotInfo() Info   { return s.info }
func (s *stubDriverForResolve) Ping(context.Context) (Info, error) {
	return s.info, nil
}

func TestResolveEnvPath(t *testing.T) {
	posixDrv := &stubDriverForResolve{
		info: Info{
			ID:         "remote-linux",
			PathStyle:  PathStylePOSIX,
			HomeDir:    "/home/alice",
			DefaultCWD: "/workspace",
		},
	}
	ctx := context.Background()
	if got, err := ResolveEnvPath(ctx, posixDrv, "/workspace/app", "../lib"); err != nil || got != "/workspace/lib" {
		t.Fatalf("ResolveEnvPath relative = (%q, %v)", got, err)
	}
	if got, err := ResolveEnvPath(ctx, posixDrv, "/workspace/app", "~/code/pi"); err != nil || got != "/home/alice/code/pi" {
		t.Fatalf("ResolveEnvPath tilde = (%q, %v)", got, err)
	}
	if got, err := ResolveEnvPath(ctx, posixDrv, "/workspace/app", "~"); err != nil || got != "/home/alice" {
		t.Fatalf("ResolveEnvPath tilde only = (%q, %v)", got, err)
	}
	if got, err := ResolveEnvPath(ctx, posixDrv, "", "sub"); err != nil || got != "/workspace/sub" {
		t.Fatalf("ResolveEnvPath default cwd = (%q, %v)", got, err)
	}

	winDrv := &stubDriverForResolve{
		info: Info{
			ID:         "remote-win",
			PathStyle:  PathStyleWindows,
			HomeDir:    `C:\Users\Alice`,
			DefaultCWD: `C:\Projects`,
		},
	}
	if got, err := ResolveEnvPath(ctx, winDrv, `C:\Projects`, `~\Docs\notes.txt`); err != nil || got != `C:\Users\Alice\Docs\notes.txt` {
		t.Fatalf("ResolveEnvPath win tilde = (%q, %v)", got, err)
	}
	if got, err := ResolveEnvPath(ctx, winDrv, `C:\Projects\App`, `..\Shared`); err != nil || got != `C:\Projects\Shared` {
		t.Fatalf("ResolveEnvPath win relative = (%q, %v)", got, err)
	}
}
