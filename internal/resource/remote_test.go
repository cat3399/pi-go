package resource

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

func (f *fakeRemoteFileIO) WriteAtomic(context.Context, string, io.Reader, fs.FileMode, env.WriteMode) error {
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

	// Remote system prompt must NOT instruct "$PI_EXECUTABLE", expose Core local
	// docs paths, or duplicate pi-go control tool instructions in Guidelines:.
	if strings.Contains(snap.SystemPrompt, "PI_EXECUTABLE") ||
		strings.Contains(snap.SystemPrompt, "Documentation root:") ||
		strings.Contains(snap.SystemPrompt, filepath.Join(root, "docs")) ||
		strings.Contains(snap.SystemPrompt, "Use the pi-go control tool") ||
		strings.Contains(snap.SystemPrompt, `["skill", ...]`) ||
		strings.Contains(snap.SystemPrompt, "<env>") {
		t.Fatalf("remote system prompt leaked obsolete local docs or redundant control-tool wording:\n%s", snap.SystemPrompt)
	}
	// Skills are orthogonal to execution environments: <available_skills> keeps
	// the original instruction and emits <location> for both remote workspace
	// skills and Core global skills.
	coreGlobalSkillPath := filepath.Join(agentDir, "skills", "global-only", "SKILL.md")
	for _, want := range []string{
		"Use the read tool to load a skill's file when the task matches its description.",
		"<location>/workspace/app/.pi-go/skills/shared/SKILL.md</location>",
		"<location>" + coreGlobalSkillPath + "</location>",
	} {
		if !strings.Contains(snap.SystemPrompt, want) {
			t.Fatalf("remote system prompt missing %q:\n%s", want, snap.SystemPrompt)
		}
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

	// With HasControlTool: true on local, suppresses "$PI_EXECUTABLE" and local doc paths,
	// does NOT duplicate pi-go tool guidance in Guidelines:, and preserves the clean
	// <available_skills> block including Core skill <location>.
	ctrlOpts := baseOpts
	ctrlOpts.HasControlTool = true
	ctrlPrompt := BuildSystemPrompt(ctrlOpts)
	if strings.Contains(ctrlPrompt, "PI_EXECUTABLE") ||
		strings.Contains(ctrlPrompt, "Documentation root:") ||
		strings.Contains(ctrlPrompt, "docs/context-management.md") ||
		strings.Contains(ctrlPrompt, "Use the pi-go control tool") ||
		strings.Contains(ctrlPrompt, `["--help"]`) ||
		strings.Contains(ctrlPrompt, `["skill", ...]`) {
		t.Fatalf("control-tool prompt leaked obsolete local bash/docs or duplicate Guidelines: wording:\n%s", ctrlPrompt)
	}
	for _, want := range []string{
		"Use the read tool to load a skill's file when the task matches its description.",
		"<location>" + coreSkillPath + "</location>",
	} {
		if !strings.Contains(ctrlPrompt, want) {
			t.Fatalf("control-tool prompt missing %q:\n%s", want, ctrlPrompt)
		}
	}

	// Without the read tool selected, <available_skills> is omitted even when HasControlTool is true.
	noReadOpts := ctrlOpts
	noReadOpts.SelectedTools = []string{"bash", "pi-go"}
	noReadPrompt := BuildSystemPrompt(noReadOpts)
	if strings.Contains(noReadPrompt, "<available_skills>") {
		t.Fatalf("prompt without read tool unexpectedly included <available_skills>:\n%s", noReadPrompt)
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

func TestEnvResolverPrecedenceFreshDriverAndFaultIsolation(t *testing.T) {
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

	// Static fallback driver should NOT be used when EnvResolver is provided.
	staleDrv := newFakeRemoteDriver("ssh-stale", env.PathStylePOSIX, "/home/stale")
	staleDrv.fio.putFile("/work/app/AGENTS.md", "stale instruction")

	drvV1 := newFakeRemoteDriver("ssh-dyn", env.PathStylePOSIX, "/home/dyn")
	drvV1.fio.putFile("/work/app/AGENTS.md", "v1 instruction")
	drvV1.fio.putFile("/work/app/.pi-go/APPEND_SYSTEM.md", "v1 appendix")
	drvV1.fio.putFile("/work/app/.pi-go/skills/dyn/SKILL.md", "---\nname: dyn\ndescription: dynamic skill\n---\nv1 skill body")

	drvV2 := newFakeRemoteDriver("ssh-dyn", env.PathStylePOSIX, "/home/dyn")
	drvV2.fio.putFile("/work/app/AGENTS.md", "v2 instruction")
	drvV2.fio.putFile("/work/app/.pi-go/APPEND_SYSTEM.md", "v2 appendix")
	drvV2.fio.putFile("/work/app/.pi-go/skills/dyn/SKILL.md", "---\nname: dyn\ndescription: dynamic skill\n---\nv2 skill body")

	var mu sync.Mutex
	var currentDrv env.Driver = drvV1
	var currentErr error
	var resolverCalls atomic.Int32

	svc, err := New(Config{
		CWD:      "/work/app",
		AgentDir: agentDir,
		HomeDir:  homeDir,
		Env:      staleDrv,
		EnvResolver: func(context.Context) (env.FileSource, error) {
			resolverCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			return currentDrv, currentErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Trust().SetForEnv(ctx, "ssh-dyn", env.PathStylePOSIX, "/work/app", true); err != nil {
		t.Fatal(err)
	}

	// 1. Initial reload acquires drvV1 via EnvResolver (taking precedence over staleDrv).
	if err := svc.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Instructions) != 1 || snap.Instructions[0].Content != "v1 instruction" {
		t.Fatalf("v1 instructions = %#v", snap.Instructions)
	}
	if len(snap.AppendSystem) != 1 || snap.AppendSystem[0] != "v1 appendix" {
		t.Fatalf("v1 appendix = %#v", snap.AppendSystem)
	}
	if strings.Contains(snap.SystemPrompt, "stale instruction") {
		t.Fatalf("static Env leaked despite EnvResolver")
	}

	// 2. Normal prompt text does NOT unnecessarily invoke EnvResolver.
	callsBeforePlain := resolverCalls.Load()
	if got, err := svc.ExpandInputWithContext(ctx, "ordinary text"); err != nil || got != "ordinary text" {
		t.Fatalf("ordinary expand = (%q, %v)", got, err)
	}
	if resolverCalls.Load() != callsBeforePlain {
		t.Fatalf("ordinary input invoked EnvResolver unnecessarily")
	}

	// 3. Swap resolver to reconnected drvV2: remote /skill:dyn expansion acquires drvV2 immediately!
	mu.Lock()
	currentDrv = drvV2
	mu.Unlock()

	expanded, err := svc.ExpandInputWithContext(ctx, "/skill:dyn")
	if err != nil || !strings.Contains(expanded, "v2 skill body") {
		t.Fatalf("reconnected remote skill expand = (%q, %v)", expanded, err)
	}
	if err := svc.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	snap2, err := svc.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.Instructions) != 1 || snap2.Instructions[0].Content != "v2 instruction" {
		t.Fatalf("v2 instructions = %#v", snap2.Instructions)
	}

	// 4. Resolver failure leaves last healthy snapshot intact and leaves remote /skill: unchanged.
	mu.Lock()
	currentDrv = nil
	currentErr = env.ErrOffline
	mu.Unlock()

	if err := svc.Reload(ctx); !errors.Is(err, env.ErrOffline) {
		t.Fatalf("offline Reload() = %v, want env.ErrOffline", err)
	}
	snapAfterErr, err := svc.Snapshot()
	if err != nil || len(snapAfterErr.Instructions) != 1 || snapAfterErr.Instructions[0].Content != "v2 instruction" {
		t.Fatalf("failed reload corrupted healthy snapshot: %#v, %v", snapAfterErr, err)
	}
	if unchanged, err := svc.ExpandInputWithContext(ctx, "/skill:dyn"); err != nil || unchanged != "/skill:dyn" {
		t.Fatalf("offline skill expand = (%q, %v), want unchanged", unchanged, err)
	}

	// 5. EnvResolver-only remote Windows service (Env == nil, EnvironmentID == "", PathStyle == ""):
	// BuildSystemPromptForTools retains resolved Windows PathStyle & remote env without calling resolver.
	winDrv := newFakeRemoteDriver("win-res", env.PathStyleWindows, `C:\Users\dev`)
	winDrv.fio.putFile(`C:\Projects\App\AGENTS.md`, "win resolver rule")
	winSvc, err := New(Config{
		CWD:       `C:\Projects\App\`,
		AgentDir:  agentDir,
		HomeDir:   homeDir,
		PathStyle: env.PathStyleWindows,
		EnvResolver: func(context.Context) (env.FileSource, error) {
			return winDrv, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := winSvc.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	rebuilt, opts, err := winSvc.BuildSystemPromptForTools([]string{"read", "bash"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.EnvironmentID != "win-res" || opts.PathStyle != env.PathStyleWindows {
		t.Fatalf("BuildSystemPromptForTools resolved env = (%q, %q)", opts.EnvironmentID, opts.PathStyle)
	}
	if !strings.Contains(rebuilt, `Current working directory: C:\Projects\App`) {
		t.Fatalf("rebuilt Windows prompt munged CWD:\n%s", rebuilt)
	}
}

func TestUnifiedLocalDriverFileIODiscoveryParity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	homeDir := filepath.Join(root, "home")
	project := filepath.Join(root, "repo", "sub")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agentDir, "AGENTS.md"), "core rule")
	write(t, filepath.Join(root, "repo", "AGENTS.md"), "repo rule")
	write(t, filepath.Join(project, "AGENTS.md"), "sub rule")
	write(t, filepath.Join(project, ".pi-go", "APPEND_SYSTEM.md"), "local appendix")
	write(t, filepath.Join(project, ".pi-go", "prompts", "ship.md"), "---\ndescription: ship\n---\nship $1")
	write(t, filepath.Join(project, ".pi-go", "skills", "local-sk", "SKILL.md"), "---\nname: local-sk\ndescription: local skill\n---\nbody")
	write(t, filepath.Join(root, "repo", ".agents", "skills", "anc-sk", "SKILL.md"), "---\nname: anc-sk\ndescription: ancestor skill\n---\nanc")

	localDrv := env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal})
	if !HasTrustRequiringProjectResources(project) || !HasTrustRequiringProjectResourcesForEnv(ctx, localDrv, project) {
		t.Fatal("expected local project with .pi-go/APPEND_SYSTEM.md to require trust")
	}

	svcNilEnv, err := New(Config{CWD: project, AgentDir: agentDir, HomeDir: homeDir})
	if err != nil {
		t.Fatal(err)
	}
	svcLocalDrv, err := New(Config{CWD: project, AgentDir: agentDir, HomeDir: homeDir, Env: localDrv})
	if err != nil {
		t.Fatal(err)
	}
	if err := svcNilEnv.Trust().Set(ctx, project, true); err != nil {
		t.Fatal(err)
	}
	if err := svcNilEnv.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svcLocalDrv.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	snapA, err := svcNilEnv.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snapB, err := svcLocalDrv.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapA, snapB) {
		t.Fatalf("Env:nil vs LocalDriver snapshot mismatch:\nA=%#v\nB=%#v", snapA, snapB)
	}
}

func TestDiscoverCoreSkillsExtraPathsFrontmatterAndDisableModelInvocation(t *testing.T) {
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	homeDir := filepath.Join(root, "home")
	extraDir := filepath.Join(root, "extra-skills")
	relExtra := "rel-skills"

	// Core agentDir skills: folded YAML description, disabled-model-invocation, invalid non-bool, ignored dir, collision winner.
	write(t, filepath.Join(agentDir, "skills", ".gitignore"), "ignored-dir/\n")
	write(t, filepath.Join(agentDir, "skills", "folded", "SKILL.md"), "---\nname: folded\ndescription: >\n  multiline folded\n  description\n---\nbody")
	write(t, filepath.Join(agentDir, "skills", "hidden", "SKILL.md"), "---\nname: hidden\ndescription: user only\ndisable-model-invocation: true\n---\nbody")
	write(t, filepath.Join(agentDir, "skills", "bad-bool", "SKILL.md"), "---\nname: bad-bool\ndescription: bad\ndisable-model-invocation: 'true'\n---\nbody")
	write(t, filepath.Join(agentDir, "skills", "no-desc", "SKILL.md"), "---\nname: no-desc\n---\nbody")
	write(t, filepath.Join(agentDir, "skills", "ignored-dir", "SKILL.md"), "---\nname: ignored-dir\ndescription: should be skipped\n---\nbody")
	write(t, filepath.Join(agentDir, "skills", "dup", "SKILL.md"), "---\nname: dup\ndescription: agent winner\n---\nbody")

	// Home ~/.agents/skills
	write(t, filepath.Join(homeDir, ".agents", "skills", "home-sk", "SKILL.md"), "---\nname: home-sk\ndescription: from home\n---\nbody")

	// Extra paths (settings.skills): directory, relative path, collision loser, missing path.
	write(t, filepath.Join(extraDir, "from-extra", "SKILL.md"), "---\nname: from-extra\ndescription: from extra settings\n---\nbody")
	write(t, filepath.Join(extraDir, "dup", "SKILL.md"), "---\nname: dup\ndescription: extra loser\n---\nbody")
	write(t, filepath.Join(agentDir, relExtra, "rel-sk", "SKILL.md"), "---\nname: rel-sk\ndescription: relative extra\n---\nbody")

	missingPath := filepath.Join(root, "does-not-exist")
	skills, diagnostics := DiscoverCoreSkillsWithOptions(context.Background(), CoreSkillOptions{
		AgentDir:   agentDir,
		HomeDir:    homeDir,
		ExtraPaths: []string{extraDir, relExtra, missingPath},
	})

	byName := map[string]Skill{}
	for _, sk := range skills {
		byName[sk.Name] = sk
	}
	if len(byName) != 6 {
		t.Fatalf("DiscoverCoreSkillsWithOptions skills = %#v (diagnostics=%#v)", skills, diagnostics)
	}
	if sk := byName["folded"]; sk.Description != "multiline folded description" || sk.DisableModelInvocation {
		t.Fatalf("folded skill = %#v", sk)
	}
	if sk := byName["hidden"]; !sk.DisableModelInvocation || sk.Description != "user only" {
		t.Fatalf("hidden skill = %#v", sk)
	}
	if sk := byName["dup"]; sk.Description != "agent winner" {
		t.Fatalf("collision winner = %#v", sk)
	}
	if _, ok := byName["home-sk"]; !ok {
		t.Fatalf("missing home-sk: %#v", byName)
	}
	if _, ok := byName["from-extra"]; !ok {
		t.Fatalf("missing from-extra: %#v", byName)
	}
	if _, ok := byName["rel-sk"]; !ok {
		t.Fatalf("missing rel-sk: %#v", byName)
	}
	for _, skipped := range []string{"bad-bool", "no-desc", "ignored-dir"} {
		if _, found := byName[skipped]; found {
			t.Fatalf("invalid/ignored skill %q unexpectedly discovered", skipped)
		}
	}

	// Verify collision & warnings were reported.
	var sawCollision, sawMissing, sawBoolErr, sawDescErr bool
	for _, d := range diagnostics {
		switch {
		case d.Kind == "collision" && d.Name == "dup":
			sawCollision = true
		case d.Kind == "warning" && strings.Contains(d.Message, "does not exist"):
			sawMissing = true
		case d.Kind == "warning" && strings.Contains(d.Message, "must be a boolean"):
			sawBoolErr = true
		case d.Kind == "warning" && strings.Contains(d.Message, "description is required"):
			sawDescErr = true
		}
	}
	if !sawCollision || !sawMissing || !sawBoolErr || !sawDescErr {
		t.Fatalf("missing expected diagnostics: collision=%v missing=%v bool=%v desc=%v; all=%#v",
			sawCollision, sawMissing, sawBoolErr, sawDescErr, diagnostics)
	}

	// Smoke-check the shorthand DiscoverCoreSkills(agentDir, extraPaths).
	shortSkills, _ := DiscoverCoreSkills(agentDir, []string{extraDir})
	foundExtra := false
	for _, sk := range shortSkills {
		if sk.Name == "from-extra" {
			foundExtra = true
		}
	}
	if !foundExtra {
		t.Fatalf("DiscoverCoreSkills shorthand missed extraPaths skill: %#v", shortSkills)
	}
}

func TestLoadAppendSystemPromptForEnvRemoteAndLocal(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	agentDir := filepath.Join(root, "agent")
	localCWD := filepath.Join(root, "local-project")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localCWD, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agentDir, "APPEND_SYSTEM.md"), "core fallback append")

	store, err := NewTrustStore(agentDir)
	if err != nil {
		t.Fatal(err)
	}

	// Remote POSIX driver.
	posixDrv := newFakeRemoteDriver("ssh-acp", env.PathStylePOSIX, "/home/u")
	posixDrv.fio.putFile("/remote/repo/.pi-go/APPEND_SYSTEM.md", "remote trusted append")

	// Untrusted remote -> ignores remote file, falls back to Core agentDir APPEND_SYSTEM.md.
	got, err := LoadAppendSystemPromptForEnv(ctx, posixDrv, "ssh-acp", "/remote/repo", agentDir, store)
	if err != nil || got != "core fallback append" {
		t.Fatalf("untrusted remote append = (%q, %v), want core fallback", got, err)
	}

	// Trust remote workspace -> loads remote APPEND_SYSTEM.md via FileIO.
	if err := store.SetForEnv(ctx, "ssh-acp", env.PathStylePOSIX, "/remote/repo", true); err != nil {
		t.Fatal(err)
	}
	got, err = LoadAppendSystemPromptForEnv(ctx, posixDrv, "ssh-acp", "/remote/repo", agentDir, store)
	if err != nil || got != "remote trusted append" {
		t.Fatalf("trusted remote append = (%q, %v), want remote trusted append", got, err)
	}
	// Passing nil trustStore opens agentDir trust store automatically.
	got, err = LoadAppendSystemPromptForEnv(ctx, posixDrv, "ssh-acp", "/remote/repo", agentDir, nil)
	if err != nil || got != "remote trusted append" {
		t.Fatalf("trusted remote append (nil store) = (%q, %v)", got, err)
	}
	// Trusted remote workspace without remote APPEND_SYSTEM.md falls back to Core agentDir.
	if err := store.SetForEnv(ctx, "ssh-acp", env.PathStylePOSIX, "/remote/empty", true); err != nil {
		t.Fatal(err)
	}
	got, err = LoadAppendSystemPromptForEnv(ctx, posixDrv, "ssh-acp", "/remote/empty", agentDir, store)
	if err != nil || got != "core fallback append" {
		t.Fatalf("trusted remote fallback = (%q, %v)", got, err)
	}

	// Remote Windows driver with cross-OS path.
	winDrv := newFakeRemoteDriver("win-acp", env.PathStyleWindows, `C:\Users\dev`)
	winDrv.fio.putFile(`C:\Projects\App\.pi-go\APPEND_SYSTEM.md`, "windows remote append")
	if err := store.SetForEnv(ctx, "win-acp", env.PathStyleWindows, `C:\Projects\App`, true); err != nil {
		t.Fatal(err)
	}
	got, err = LoadAppendSystemPromptForEnv(ctx, winDrv, "win-acp", `C:\Projects\App\`, agentDir, store)
	if err != nil || got != "windows remote append" {
		t.Fatalf("trusted windows remote append = (%q, %v)", got, err)
	}

	// Local nil driver matches LoadAppendSystemPrompt.
	write(t, filepath.Join(localCWD, ".pi-go", "APPEND_SYSTEM.md"), "local trusted append")
	if err := store.Set(ctx, localCWD, true); err != nil {
		t.Fatal(err)
	}
	gotLocal, err := LoadAppendSystemPrompt(ctx, localCWD, agentDir)
	if err != nil || gotLocal != "local trusted append" {
		t.Fatalf("local LoadAppendSystemPrompt = (%q, %v)", gotLocal, err)
	}
}

func TestBuildSystemPromptWindowsPathsAndOracleCompat(t *testing.T) {
	// 1. Control-tool remote prompt: preserves Windows CWD and keeps clean <available_skills>
	// with <location> for both Core and remote workspace skills.
	winPrompt := BuildSystemPrompt(BuildSystemPromptOptions{
		CWD:            `C:\Projects\App`,
		EnvironmentID:  "win-worker",
		PathStyle:      env.PathStyleWindows,
		HasControlTool: true,
		ContextFiles: []Instruction{
			{Source: Source{Path: "/Users/dev/.pi-go/agent/AGENTS.md", Source: "local", Scope: ScopeUser}, Content: "core global rule"},
			{Source: Source{Path: `C:\Projects\App\AGENTS.md`, Source: "win-worker", Scope: ScopeProject}, Content: "win project rule"},
		},
		Skills: []Skill{
			{Source: Source{Path: "/Users/dev/.pi-go/agent/skills/core-sk/SKILL.md", Scope: ScopeUser}, Name: "core-sk", Description: "core desc"},
			{Source: Source{Path: `C:\Projects\App\.pi-go\skills\win-sk\SKILL.md`, Scope: ScopeProject}, Name: "win-sk", Description: "win desc", EnvironmentID: "win-worker"},
		},
	})
	for _, want := range []string{
		`<project_instructions path="/Users/dev/.pi-go/agent/AGENTS.md">`,
		`<project_instructions path="C:\Projects\App\AGENTS.md">`,
		"Use the read tool to load a skill's file when the task matches its description.",
		`<location>/Users/dev/.pi-go/agent/skills/core-sk/SKILL.md</location>`,
		`<location>C:\Projects\App\.pi-go\skills\win-sk\SKILL.md</location>`,
		`Current working directory: C:\Projects\App`,
	} {
		if !strings.Contains(winPrompt, want) {
			t.Fatalf("control-tool Windows prompt missing %q:\n%s", want, winPrompt)
		}
	}
	if strings.Contains(winPrompt, "C:/Projects/App") {
		t.Fatalf("Windows CWD was munged to forward slashes:\n%s", winPrompt)
	}
	if strings.Contains(winPrompt, "Use the pi-go control tool") || strings.Contains(winPrompt, "<env>") {
		t.Fatalf("control-tool prompt included redundant guidelines or <env> tag:\n%s", winPrompt)
	}

	// 2. Control-tool local with Windows drive path preserves backslashes and keeps <location> for all skills.
	localWinCtrl := BuildSystemPrompt(BuildSystemPromptOptions{
		CWD:            `D:\Work\Repo`,
		HasControlTool: true,
		ContextFiles: []Instruction{
			{Source: Source{Path: `D:\Work\Repo\AGENTS.md`, Scope: ScopeProject}, Content: "local repo rule"},
		},
		Skills: []Skill{
			{Source: Source{Path: "/Users/dev/.pi-go/agent/skills/core-only/SKILL.md", Scope: ScopeUser}, Name: "core-only", Description: "core desc"},
			{Source: Source{Path: `D:\Work\Repo\.pi-go\skills\local-sk\SKILL.md`, Scope: ScopeProject}, Name: "local-sk", Description: "local desc"},
		},
	})
	for _, want := range []string{
		`Current working directory: D:\Work\Repo`,
		`<project_instructions path="D:\Work\Repo\AGENTS.md">`,
		`<location>/Users/dev/.pi-go/agent/skills/core-only/SKILL.md</location>`,
		`<location>D:\Work\Repo\.pi-go\skills\local-sk\SKILL.md</location>`,
	} {
		if !strings.Contains(localWinCtrl, want) {
			t.Fatalf("control-tool local prompt missing %q:\n%s", want, localWinCtrl)
		}
	}

	// 3. Non-control-tool local prompt includes docs/environments.md and docs/context-management.md
	// in the local documentation topic map and keeps legacy skill XML.
	nonCtrlRoot := t.TempDir()
	nonCtrlPrompt := BuildSystemPrompt(BuildSystemPromptOptions{
		CWD:           "/work",
		SelectedTools: []string{"read"},
		ReadmePath:    filepath.Join(nonCtrlRoot, "README.md"),
		DocsPath:      filepath.Join(nonCtrlRoot, "docs"),
		Skills: []Skill{
			{Source: Source{Path: "/work/.pi-go/skills/s/SKILL.md", Scope: ScopeProject}, Name: "s", Description: "desc"},
		},
	})
	for _, want := range []string{"docs/environments.md", "docs/context-management.md", "<location>/work/.pi-go/skills/s/SKILL.md</location>"} {
		if !strings.Contains(nonCtrlPrompt, want) {
			t.Fatalf("non-control-tool prompt missing %q:\n%s", want, nonCtrlPrompt)
		}
	}

	// 4. Upstream oracle parity (CustomPrompt != nil and useControlTool == false): exact legacy tags.
	custom := "Oracle custom base"
	oraclePrompt := BuildSystemPrompt(BuildSystemPromptOptions{
		CustomPrompt: &custom,
		CWD:          "/work",
		ContextFiles: []Instruction{
			{Source: Source{Path: "/work/AGENTS.md", Scope: ScopeProject}, Content: "rule"},
		},
		Skills: []Skill{
			{Source: Source{Path: "/work/.pi-go/skills/s/SKILL.md", Scope: ScopeProject}, Name: "s", Description: "desc"},
		},
	})
	if !strings.Contains(oraclePrompt, `<project_instructions path="/work/AGENTS.md">`) ||
		strings.Contains(oraclePrompt, `scope="`) ||
		strings.Contains(oraclePrompt, `<env>`) {
		t.Fatalf("oracle custom prompt format changed:\n%s", oraclePrompt)
	}
}

func TestBuildExternalSystemPromptRemoteWorkspace(t *testing.T) {
	docRoot := t.TempDir()
	localExt := BuildExternalSystemPrompt(BuildExternalSystemPromptOptions{
		Backend:           "codex",
		Executable:        "/usr/local/bin/pi-go",
		SessionID:         "sess-local",
		ReadmePath:        filepath.Join(docRoot, "README.md"),
		DocsPath:          filepath.Join(docRoot, "docs"),
		HasLiveEndpoint:   true,
		IsRemoteWorkspace: false,
	})
	for _, want := range []string{
		"Keep using your own native tools and workflows; native pi-go tool names and JSONL persistence do not apply to this session.",
		"env list|info|test|exec|read|write|edit|ls|grep|find|cp",
		"docs/environments.md",
		"docs/context-management.md",
	} {
		if !strings.Contains(localExt, want) {
			t.Fatalf("local external prompt missing %q:\n%s", want, localExt)
		}
	}

	remoteExt := BuildExternalSystemPrompt(BuildExternalSystemPromptOptions{
		Backend:            "codex",
		Executable:         "/usr/local/bin/pi-go",
		SessionID:          "sess-remote",
		ReadmePath:         filepath.Join(docRoot, "README.md"),
		DocsPath:           filepath.Join(docRoot, "docs"),
		HasLiveEndpoint:    true,
		IsRemoteWorkspace:  true,
		AppendSystemPrompt: "Remote Target Workspace: ssh-alpha (/srv/app)",
	})
	if strings.Contains(remoteExt, "Keep using your own native tools and workflows") {
		t.Fatalf("remote external prompt still contains contradictory native tools sentence:\n%s", remoteExt)
	}
	for _, want := range []string{
		"Native pi-go tool names and JSONL persistence do not apply to this session.",
		"Remote Target Workspace",
		`"$PI_EXECUTABLE" env ...`,
		"env list|info|test|exec|read|write|edit|ls|grep|find|cp",
		"docs/environments.md",
		"docs/context-management.md",
	} {
		if !strings.Contains(remoteExt, want) {
			t.Fatalf("remote external prompt missing %q:\n%s", want, remoteExt)
		}
	}
}
