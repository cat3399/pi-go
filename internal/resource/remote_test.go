package resource

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/env"
)

// fakeRemoteDriver is an in-memory, non-local env.Driver whose paths never
// touch Core's host filesystem.
type fakeRemoteDriver struct {
	id      string
	kind    env.DriverKind
	style   env.PathStyle
	homeDir string
	fio     *fakeRemoteFileIO
}

func newFakeRemoteDriver(id string, style env.PathStyle, homeDir string) *fakeRemoteDriver {
	return &fakeRemoteDriver{
		id:      id,
		kind:    env.DriverSSH,
		style:   style,
		homeDir: homeDir,
		fio:     newFakeRemoteFileIO(style),
	}
}

func (d *fakeRemoteDriver) ID() string               { return d.id }
func (d *fakeRemoteDriver) Kind() env.DriverKind     { return d.kind }
func (d *fakeRemoteDriver) PathStyle() env.PathStyle { return d.style }
func (d *fakeRemoteDriver) FileIO() env.FileIO       { return d.fio }
func (d *fakeRemoteDriver) Close() error             { return nil }
func (d *fakeRemoteDriver) SnapshotInfo() env.Info {
	return env.Info{
		ID:        d.id,
		Driver:    d.kind,
		PathStyle: d.style,
		HomeDir:   d.homeDir,
		Status:    env.StatusOnline,
		Capabilities: env.Capabilities{
			Exec:   true,
			FileIO: true,
		},
	}
}
func (d *fakeRemoteDriver) Ping(context.Context) (env.Info, error) { return d.SnapshotInfo(), nil }
func (d *fakeRemoteDriver) Exec(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error) {
	return env.ExitStatus{}, env.ErrUnsupported
}
func (d *fakeRemoteDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, env.ErrUnsupported
}

type fakeRemoteFileIO struct {
	mu    sync.RWMutex
	style env.PathStyle
	files map[string][]byte
	dirs  map[string]struct{}
	names map[string]string // canonical PathKey -> original clean path
}

func newFakeRemoteFileIO(style env.PathStyle) *fakeRemoteFileIO {
	return &fakeRemoteFileIO{
		style: style,
		files: map[string][]byte{},
		dirs:  map[string]struct{}{},
		names: map[string]string{},
	}
}

func (f *fakeRemoteFileIO) putFile(p, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	clean := env.CleanPath(f.style, p)
	key := env.PathKey(f.style, clean)
	f.files[key] = []byte(content)
	f.names[key] = clean
	dir := env.DirPath(f.style, clean)
	for {
		dk := env.PathKey(f.style, dir)
		f.dirs[dk] = struct{}{}
		f.names[dk] = dir
		parent := env.DirPath(f.style, dir)
		if parent == dir {
			break
		}
		dir = parent
	}
}

func (f *fakeRemoteFileIO) putDir(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := env.CleanPath(f.style, p)
	for {
		dk := env.PathKey(f.style, dir)
		f.dirs[dk] = struct{}{}
		f.names[dk] = dir
		parent := env.DirPath(f.style, dir)
		if parent == dir {
			break
		}
		dir = parent
	}
}

func (f *fakeRemoteFileIO) Stat(_ context.Context, p string) (env.FileInfo, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	clean := env.CleanPath(f.style, p)
	key := env.PathKey(f.style, clean)
	if data, ok := f.files[key]; ok {
		return env.FileInfo{
			Name:      env.BasePath(f.style, clean),
			Path:      clean,
			Size:      int64(len(data)),
			Mode:      0o644,
			ModTime:   time.Unix(1700000000, 0),
			IsRegular: true,
		}, nil
	}
	if _, ok := f.dirs[key]; ok {
		return env.FileInfo{
			Name:    env.BasePath(f.style, clean),
			Path:    clean,
			Mode:    fs.ModeDir | 0o755,
			ModTime: time.Unix(1700000000, 0),
			IsDir:   true,
		}, nil
	}
	return env.FileInfo{}, env.ErrNotFound
}

func (f *fakeRemoteFileIO) Lstat(ctx context.Context, p string) (env.FileInfo, error) {
	return f.Stat(ctx, p)
}
func (f *fakeRemoteFileIO) Readlink(context.Context, string) (string, error) {
	return "", env.ErrUnsupported
}
func (f *fakeRemoteFileIO) Realpath(_ context.Context, p string) (string, error) {
	return env.CleanPath(f.style, p), nil
}

func (f *fakeRemoteFileIO) ReadDir(_ context.Context, p string) ([]env.DirEntry, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	clean := env.CleanPath(f.style, p)
	dirKey := env.PathKey(f.style, clean)
	if _, ok := f.dirs[dirKey]; !ok {
		return nil, env.ErrNotFound
	}
	seen := map[string]env.DirEntry{}
	for key, data := range f.files {
		orig := f.names[key]
		parent := env.DirPath(f.style, orig)
		if env.PathKey(f.style, parent) == dirKey && key != dirKey {
			name := env.BasePath(f.style, orig)
			seen[name] = env.DirEntry{
				Name:      name,
				Path:      orig,
				Size:      int64(len(data)),
				Mode:      0o644,
				IsRegular: true,
			}
		}
	}
	for key := range f.dirs {
		if key == dirKey {
			continue
		}
		orig := f.names[key]
		parent := env.DirPath(f.style, orig)
		if env.PathKey(f.style, parent) == dirKey {
			name := env.BasePath(f.style, orig)
			if _, exists := seen[name]; !exists {
				seen[name] = env.DirEntry{
					Name:  name,
					Path:  orig,
					Mode:  fs.ModeDir | 0o755,
					IsDir: true,
				}
			}
		}
	}
	entries := make([]env.DirEntry, 0, len(seen))
	for _, entry := range seen {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}

func (f *fakeRemoteFileIO) OpenRead(_ context.Context, p string) (io.ReadCloser, env.FileInfo, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	clean := env.CleanPath(f.style, p)
	key := env.PathKey(f.style, clean)
	if data, ok := f.files[key]; ok {
		copied := append([]byte(nil), data...)
		return io.NopCloser(bytes.NewReader(copied)), env.FileInfo{
			Name:      env.BasePath(f.style, clean),
			Path:      clean,
			Size:      int64(len(copied)),
			Mode:      0o644,
			IsRegular: true,
		}, nil
	}
	if _, ok := f.dirs[key]; ok {
		return nil, env.FileInfo{}, env.ErrNotRegularFile
	}
	return nil, env.FileInfo{}, env.ErrNotFound
}

func (f *fakeRemoteFileIO) WriteAtomic(context.Context, string, io.Reader, fs.FileMode) error {
	return env.ErrUnsupported
}
func (f *fakeRemoteFileIO) MkdirAll(context.Context, string, fs.FileMode) error {
	return env.ErrUnsupported
}
func (f *fakeRemoteFileIO) Remove(context.Context, string) error    { return env.ErrUnsupported }
func (f *fakeRemoteFileIO) RemoveAll(context.Context, string) error { return env.ErrUnsupported }

func TestTrustStoreEnvIsolationAndBackwardCompatibility(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	localWork := filepath.Join(root, "workspace")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localWork, 0o700); err != nil {
		t.Fatal(err)
	}

	store, err := NewTrustStore(agentDir)
	if err != nil {
		t.Fatal(err)
	}

	// Trusting /workspace on envA must NOT trust /workspace on envB or local.
	if err := store.SetForEnv(ctx, "envA", env.PathStylePOSIX, "/workspace//", true); err != nil {
		t.Fatal(err)
	}
	if trusted, known, err := store.GetForEnv(ctx, "envA", env.PathStylePOSIX, "/workspace"); err != nil || !known || !trusted {
		t.Fatalf("envA /workspace = (%v, %v, %v), want (true, true, nil)", trusted, known, err)
	}
	if trusted, known, err := store.GetForEnv(ctx, "envA", env.PathStylePOSIX, "/workspace/sub/dir"); err != nil || !known || !trusted {
		t.Fatalf("envA /workspace/sub/dir = (%v, %v, %v), want (true, true, nil)", trusted, known, err)
	}
	if trusted, known, err := store.GetForEnv(ctx, "envB", env.PathStylePOSIX, "/workspace"); err != nil || known || trusted {
		t.Fatalf("envB /workspace = (%v, %v, %v), want (false, false, nil)", trusted, known, err)
	}
	if trusted, known, err := store.Get(ctx, "/workspace"); err != nil || known || trusted {
		t.Fatalf("local /workspace = (%v, %v, %v), want (false, false, nil)", trusted, known, err)
	}

	// Local Set writes bare normalized path (legacy format) and never leaks to remote envs.
	if err := store.Set(ctx, localWork, true); err != nil {
		t.Fatal(err)
	}
	if trusted, known, err := store.Get(ctx, localWork); err != nil || !known || !trusted {
		t.Fatalf("local Get = (%v, %v, %v)", trusted, known, err)
	}
	if trusted, known, err := store.GetForEnv(ctx, "envB", env.PathStylePOSIX, localWork); err != nil || known || trusted {
		t.Fatalf("local trust leaked to envB: (%v, %v, %v)", trusted, known, err)
	}

	// Cross-OS Windows remote paths clean lexically and inherit case-insensitively.
	if err := store.SetForEnv(ctx, "win1", env.PathStyleWindows, `C:\Workspace\`, true); err != nil {
		t.Fatal(err)
	}
	if trusted, known, err := store.GetForEnv(ctx, "win1", env.PathStyleWindows, `c:\workspace\repo`); err != nil || !known || !trusted {
		t.Fatalf("win1 descendant trust = (%v, %v, %v), want (true, true, nil)", trusted, known, err)
	}

	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, `"env:envA:/workspace": true`) {
		t.Fatalf("trust.json missing envA scoped key:\n%s", text)
	}
	if !strings.Contains(text, `"env:win1:C:\\Workspace": true`) {
		t.Fatalf("trust.json missing win1 scoped key:\n%s", text)
	}
	// Local path must be stored bare without "env:" prefix.
	canonicalLocal, err := normalize(localWork)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, `"env:local:`) || !strings.Contains(text, canonicalLocal) {
		t.Fatalf("trust.json did not keep bare local key:\n%s", text)
	}
}

func TestRemoteServiceDiscoversProjectAssetsSkillsAndExpandsViaDriver(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	homeDir := filepath.Join(root, "home")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Core global assets on Core local disk.
	write(t, filepath.Join(agentDir, "AGENTS.md"), "core global instruction")
	write(t, filepath.Join(agentDir, "skills", "global-only", "SKILL.md"), "---\nname: global-only\ndescription: core skill\n---\ncore skill body")
	write(t, filepath.Join(agentDir, "skills", "shared", "SKILL.md"), "---\nname: shared\ndescription: core shared loser\n---\ncore shared body")
	write(t, filepath.Join(agentDir, "prompts", "global-cmd.md"), "---\ndescription: global prompt\n---\nglobal $1")

	// Remote environment filesystem (completely virtual, does not exist on Core host).
	drv := newFakeRemoteDriver("ssh-alpha", env.PathStylePOSIX, "/home/remote")
	drv.fio.putFile("/workspace/AGENTS.md", "remote parent rule")
	drv.fio.putFile("/workspace/app/AGENTS.md", "remote app rule")
	drv.fio.putFile("/workspace/app/.pi-go/APPEND_SYSTEM.md", "remote trusted appendix")
	drv.fio.putFile("/workspace/app/.pi-go/prompts/deploy.md", "---\ndescription: remote deploy\n---\ndeploy $1")
	drv.fio.putFile("/workspace/app/.pi-go/skills/shared/SKILL.md", "---\nname: shared\ndescription: remote shared winner\n---\nremote v1 body")
	drv.fio.putFile("/workspace/.agents/skills/anc-skill/SKILL.md", "---\nname: anc-skill\ndescription: remote ancestor skill\n---\nancestor body")
	drv.fio.putFile("/home/remote/.agents/skills/skip-home/SKILL.md", "---\nname: skip-home\ndescription: should not load from remote home\n---\nhome")

	svc, err := New(Config{
		CWD:           "/workspace//app/.",
		AgentDir:      agentDir,
		HomeDir:       homeDir,
		Env:           drv,
		EnvironmentID: "ssh-alpha",
		Tools: []Tool{
			{Name: "read", Snippet: "Read files"},
			{Name: "bash", Snippet: "Run commands"},
		},
		ReadmePath: filepath.Join(root, "README.md"),
		DocsPath:   filepath.Join(root, "docs"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Before trusting ("ssh-alpha", "/workspace/app"):
	// Context files (AGENTS.md) load, gated project assets do NOT load.
	// Trusting "/workspace/app" on another env ("ssh-beta") must NOT unlock ssh-alpha.
	if err := svc.Trust().SetForEnv(ctx, "ssh-beta", env.PathStylePOSIX, "/workspace/app", true); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Trusted {
		t.Fatalf("ssh-alpha was trusted despite only ssh-beta being trusted")
	}
	if len(snap.Instructions) != 3 ||
		snap.Instructions[0].Content != "core global instruction" ||
		snap.Instructions[1].Content != "remote parent rule" ||
		snap.Instructions[2].Content != "remote app rule" {
		t.Fatalf("untrusted remote instructions = %#v", snap.Instructions)
	}
	if len(snap.AppendSystem) != 0 {
		t.Fatalf("untrusted remote APPEND_SYSTEM loaded: %#v", snap.AppendSystem)
	}
	// Only Core global skills & prompts should be visible while untrusted.
	for _, skill := range snap.Skills {
		if skill.EnvironmentID != "" {
			t.Fatalf("untrusted remote skill leaked: %#v", skill)
		}
	}

	// 2. Trust ("ssh-alpha", "/workspace") -> ancestor trust unlocks "/workspace/app"!
	if err := svc.Trust().SetForEnv(ctx, "ssh-alpha", env.PathStylePOSIX, "/workspace", true); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err = svc.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Trusted {
		t.Fatal("ssh-alpha not trusted after SetForEnv on ancestor")
	}
	if len(snap.AppendSystem) != 1 || snap.AppendSystem[0] != "remote trusted appendix" {
		t.Fatalf("trusted remote AppendSystem = %#v", snap.AppendSystem)
	}

	skillsByName := map[string]Skill{}
	for _, skill := range snap.Skills {
		skillsByName[skill.Name] = skill
	}
	if s, ok := skillsByName["shared"]; !ok || s.EnvironmentID != "ssh-alpha" || s.Description != "remote shared winner" || s.BaseDir != "/workspace/app/.pi-go/skills/shared" {
		t.Fatalf("remote project skill did not win collision: %#v", s)
	}
	if s, ok := skillsByName["anc-skill"]; !ok || s.EnvironmentID != "ssh-alpha" {
		t.Fatalf("remote ancestor .agents/skills not discovered: %#v", skillsByName)
	}
	if s, ok := skillsByName["global-only"]; !ok || s.EnvironmentID != "" {
		t.Fatalf("core global skill missing or wrong env: %#v", s)
	}

	// Remote project prompt + Core global prompt both available.
	expandedPrompt, err := svc.ExpandInputWithContext(ctx, "/deploy prod")
	if err != nil || expandedPrompt != "deploy prod" {
		t.Fatalf("remote prompt template expansion = (%q, %v)", expandedPrompt, err)
	}
	expandedGlobalPrompt, err := svc.ExpandInputWithContext(ctx, "/global-cmd ok")
	if err != nil || expandedGlobalPrompt != "global ok" {
		t.Fatalf("global prompt template expansion = (%q, %v)", expandedGlobalPrompt, err)
	}

	// ExpandSkillCommand via Service reads remote skill through Env.FileIO and
	// Core global skill from Core local disk; edits on remote take effect immediately.
	expandedRemote, err := svc.ExpandInputWithContext(ctx, "/skill:shared arg1")
	if err != nil || !strings.Contains(expandedRemote, "remote v1 body") || !strings.Contains(expandedRemote, "arg1") {
		t.Fatalf("remote skill expansion v1 = (%q, %v)", expandedRemote, err)
	}
	drv.fio.putFile("/workspace/app/.pi-go/skills/shared/SKILL.md", "---\nname: shared\ndescription: remote shared winner\n---\nremote v2 body")
	expandedRemoteV2, err := svc.ExpandInput("/skill:shared")
	if err != nil || !strings.Contains(expandedRemoteV2, "remote v2 body") {
		t.Fatalf("remote skill live reload expansion = (%q, %v)", expandedRemoteV2, err)
	}
	expandedCore, err := svc.ExpandInputWithContext(ctx, "/skill:global-only")
	if err != nil || !strings.Contains(expandedCore, "core skill body") {
		t.Fatalf("core global skill expansion = (%q, %v)", expandedCore, err)
	}
	// Without a driver, remote skill must pass through unchanged (never touch Core disk).
	if unchanged := ExpandSkillCommand("/skill:shared", snap.Skills); unchanged != "/skill:shared" {
		t.Fatalf("ExpandSkillCommand(nil driver) unexpectedly expanded remote skill: %q", unchanged)
	}

	// Remote system prompt must NOT instruct "$PI_EXECUTABLE" or expose Core local
	// docs or Core global skill paths for remote read.
	if strings.Contains(snap.SystemPrompt, "PI_EXECUTABLE") ||
		strings.Contains(snap.SystemPrompt, "Documentation root:") ||
		strings.Contains(snap.SystemPrompt, filepath.Join(root, "docs")) ||
		strings.Contains(snap.SystemPrompt, filepath.Join(agentDir, "skills")) {
		t.Fatalf("remote system prompt leaked Core local instructions/paths:\n%s", snap.SystemPrompt)
	}
	if !strings.Contains(snap.SystemPrompt, `["--help"]`) ||
		!strings.Contains(snap.SystemPrompt, `["session", ...]`) ||
		!strings.Contains(snap.SystemPrompt, `["env", ...]`) ||
		!strings.Contains(snap.SystemPrompt, `["docs", ...]`) ||
		!strings.Contains(snap.SystemPrompt, `["skill", ...]`) {
		t.Fatalf("remote system prompt missing pi control tool progressive disclosure:\n%s", snap.SystemPrompt)
	}
	// Remote workspace skill keeps its remote path, while Core global skill omits Core host <location>.
	if !strings.Contains(snap.SystemPrompt, "/workspace/app/.pi-go/skills/shared/SKILL.md") {
		t.Fatalf("remote workspace skill location missing from prompt:\n%s", snap.SystemPrompt)
	}
}

func TestRemoteServiceWindowsCrossOSPaths(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	drv := newFakeRemoteDriver("win-worker", env.PathStyleWindows, `C:\Users\dev`)
	drv.fio.putFile(`C:\Projects\App\AGENTS.md`, "windows repo rules")
	drv.fio.putFile(`C:\Projects\App\.pi-go\skills\win-tool\SKILL.md`, "---\nname: win-tool\ndescription: win skill\n---\nwin body")

	svc, err := New(Config{
		CWD:      `C:\Projects\App\`,
		AgentDir: agentDir,
		HomeDir:  t.TempDir(),
		Env:      drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Trust().SetForEnv(ctx, "win-worker", env.PathStyleWindows, `C:\Projects\App`, true); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Instructions) != 1 || snap.Instructions[0].Content != "windows repo rules" {
		t.Fatalf("windows remote instructions = %#v", snap.Instructions)
	}
	if len(snap.Skills) != 1 || snap.Skills[0].Name != "win-tool" || snap.Skills[0].EnvironmentID != "win-worker" {
		t.Fatalf("windows remote skills = %#v", snap.Skills)
	}
	expanded, err := svc.ExpandInputWithContext(ctx, "/skill:win-tool")
	if err != nil || !strings.Contains(expanded, "win body") {
		t.Fatalf("windows skill expansion = (%q, %v)", expanded, err)
	}
}

func TestSystemPromptProgressiveDisclosureControlToolToggle(t *testing.T) {
	root := t.TempDir()
	coreSkillPath := filepath.Join(root, "agent", "skills", "core-s", "SKILL.md")
	baseOpts := BuildSystemPromptOptions{
		CWD:        "/work",
		ReadmePath: filepath.Join(root, "README.md"),
		DocsPath:   filepath.Join(root, "docs"),
		Skills: []Skill{
			{Source: Source{Path: coreSkillPath, Scope: ScopeUser}, Name: "core-s", Description: "core desc"},
		},
	}

	// Default local without control tool: omits pi control tool guidance
	// AND preserves existing local bash/docs guidance and Core skill <location>.
	localPrompt := BuildSystemPrompt(baseOpts)
	if strings.Contains(localPrompt, "Use the pi-go control tool") || strings.Contains(localPrompt, `["--help"]`) {
		t.Fatalf("local prompt without control tool unexpectedly included pi-go control tool guidance:\n%s", localPrompt)
	}
	if !strings.Contains(localPrompt, "PI_EXECUTABLE") ||
		!strings.Contains(localPrompt, "Documentation root: "+root) ||
		!strings.Contains(localPrompt, "docs/context-management.md") ||
		!strings.Contains(localPrompt, coreSkillPath) {
		t.Fatalf("local prompt broke existing bash/docs/skill guidance:\n%s", localPrompt)
	}

	// With HasControlTool: true on local, suppresses "$PI_EXECUTABLE", local doc paths,
	// and Core AgentDir skill <location>, pointing to pi control tool instead.
	ctrlOpts := baseOpts
	ctrlOpts.HasControlTool = true
	ctrlPrompt := BuildSystemPrompt(ctrlOpts)
	if strings.Contains(ctrlPrompt, "PI_EXECUTABLE") ||
		strings.Contains(ctrlPrompt, "Documentation root:") ||
		strings.Contains(ctrlPrompt, "docs/context-management.md") ||
		strings.Contains(ctrlPrompt, coreSkillPath) {
		t.Fatalf("control-tool prompt leaked local bash/docs/core-skill paths:\n%s", ctrlPrompt)
	}
	if !strings.Contains(ctrlPrompt, "Use the pi-go control tool") || !strings.Contains(ctrlPrompt, `["--help"]`) || !strings.Contains(ctrlPrompt, `["docs", ...]`) {
		t.Fatalf("control-tool prompt missing pi guidance:\n%s", ctrlPrompt)
	}
}

type failingRemoteFileIO struct {
	fakeRemoteFileIO
	readDirErr error
	statErr    error
}

func (f *failingRemoteFileIO) ReadDir(ctx context.Context, p string) ([]env.DirEntry, error) {
	if f.readDirErr != nil {
		return nil, f.readDirErr
	}
	return f.fakeRemoteFileIO.ReadDir(ctx, p)
}

func (f *failingRemoteFileIO) Stat(ctx context.Context, p string) (env.FileInfo, error) {
	if f.statErr != nil {
		return env.FileInfo{}, f.statErr
	}
	return f.fakeRemoteFileIO.Stat(ctx, p)
}

type failingRemoteDriver struct {
	id  string
	fio env.FileIO
}

func (d *failingRemoteDriver) ID() string               { return d.id }
func (d *failingRemoteDriver) Kind() env.DriverKind     { return env.DriverSSH }
func (d *failingRemoteDriver) PathStyle() env.PathStyle { return env.PathStylePOSIX }
func (d *failingRemoteDriver) FileIO() env.FileIO       { return d.fio }
func (d *failingRemoteDriver) Close() error             { return nil }
func (d *failingRemoteDriver) SnapshotInfo() env.Info {
	return env.Info{ID: d.id, Driver: env.DriverSSH, PathStyle: env.PathStylePOSIX, HomeDir: "/home/u"}
}
func (d *failingRemoteDriver) Ping(context.Context) (env.Info, error) { return d.SnapshotInfo(), nil }
func (d *failingRemoteDriver) Exec(context.Context, env.ExecRequest, env.OutputSink) (env.ExitStatus, error) {
	return env.ExitStatus{}, env.ErrUnsupported
}
func (d *failingRemoteDriver) OpenPTY(context.Context, env.PTYOptions) (env.PTYSession, error) {
	return nil, env.ErrUnsupported
}

func TestHasTrustRequiringProjectResourcesForEnvFailClosed(t *testing.T) {
	ctx := context.Background()

	// Clean remote workspace returning ErrNotFound / os.ErrNotExist -> returns false.
	cleanDrv := newFakeRemoteDriver("ssh-clean", env.PathStylePOSIX, "/home/u")
	cleanDrv.fio.putDir("/work/clean")
	if HasTrustRequiringProjectResourcesForEnv(ctx, cleanDrv, "/work/clean") {
		t.Fatal("expected clean remote project with ErrNotFound probes to return false")
	}

	// Nil FileIO on remote driver -> fail closed (true).
	if !HasTrustRequiringProjectResourcesForEnv(ctx, &failingRemoteDriver{id: "ssh-nil-fio", fio: nil}, "/work/app") {
		t.Fatal("expected nil FileIO on remote driver to fail closed (true)")
	}

	// Cancelled context -> fail closed (true).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if !HasTrustRequiringProjectResourcesForEnv(cancelCtx, cleanDrv, "/work/clean") {
		t.Fatal("expected canceled context to fail closed (true)")
	}

	// Transient transport error on ReadDir -> fail closed (true).
	for _, errCase := range []struct {
		name string
		err  error
	}{
		{"offline", env.ErrOffline},
		{"access_denied", env.ErrAccessDenied},
		{"io_err", io.ErrUnexpectedEOF},
	} {
		t.Run("readdir_"+errCase.name, func(t *testing.T) {
			fio := &failingRemoteFileIO{fakeRemoteFileIO: *newFakeRemoteFileIO(env.PathStylePOSIX), readDirErr: errCase.err}
			drv := &failingRemoteDriver{id: "ssh-err", fio: fio}
			if !HasTrustRequiringProjectResourcesForEnv(ctx, drv, "/work/app") {
				t.Fatalf("ReadDir %s error bypassed trust (returned false, want true)", errCase.name)
			}
		})
		t.Run("ancestor_stat_"+errCase.name, func(t *testing.T) {
			fio := &failingRemoteFileIO{
				fakeRemoteFileIO: *newFakeRemoteFileIO(env.PathStylePOSIX),
				readDirErr:       os.ErrNotExist,
				statErr:          errCase.err,
			}
			drv := &failingRemoteDriver{id: "ssh-err", fio: fio}
			if !HasTrustRequiringProjectResourcesForEnv(ctx, drv, "/work/app") {
				t.Fatalf("ancestor Stat %s error bypassed trust (returned false, want true)", errCase.name)
			}
		})
	}
}
