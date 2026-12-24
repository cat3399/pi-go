package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
)

func TestSessionEnvironmentBucketsAndCrossOSLexicalCWD(t *testing.T) {
	agentDir := t.TempDir()
	localWorkspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(localWorkspace, 0o755); err != nil {
		t.Fatal(err)
	}

	// Local bucket must preserve exact legacy "--<encoded-cwd>--" shape and
	// omit "environmentId" from wire JSON for backward compatibility.
	localDir, err := SessionDirForAgentDir(localWorkspace, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	localViaEnv, err := SessionDirForEnvAgentDir("", env.LocalPathStyle(), localWorkspace, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if localViaEnv != localDir {
		t.Fatalf("local env dir = %q, want %q", localViaEnv, localDir)
	}
	if strings.Contains(filepath.Base(localDir), "--env-") {
		t.Fatalf("local bucket unexpectedly gained env prefix: %q", filepath.Base(localDir))
	}

	localMgr, err := CreateSessionManager(localWorkspace, localDir, NewSessionOptions{ID: "local-sess"})
	if err != nil {
		t.Fatal(err)
	}
	defer localMgr.Close()
	if strings.Contains(string(localMgr.Header().RawJSON()), `"environmentId"`) {
		t.Fatalf("local wire header unexpectedly encoded environmentId: %s", localMgr.Header().RawJSON())
	}
	if got := localMgr.EnvironmentID(); got != env.LocalID {
		t.Fatalf("local EnvironmentID() = %q, want %q", got, env.LocalID)
	}
	if got := localMgr.Location().EnvironmentID; got != env.LocalID {
		t.Fatalf("local Location().EnvironmentID = %q, want %q", got, env.LocalID)
	}
	if got := localMgr.Summary().EnvironmentID; got != env.LocalID {
		t.Fatalf("local Summary().EnvironmentID = %q, want %q", got, env.LocalID)
	}

	// Two non-local environments with the exact same "/workspace" lexical path
	// must land in distinct "--env-<id>--" buckets and never touch host filepath.Abs.
	dirA, err := SessionDirForEnvAgentDir("ssh-alpha", env.PathStylePOSIX, "/workspace//app/./", agentDir)
	if err != nil {
		t.Fatal(err)
	}
	dirB, err := SessionDirForEnvAgentDir("docker-beta", env.PathStylePOSIX, "/workspace/app", agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirA == dirB {
		t.Fatalf("different environments collided on bucket %q", dirA)
	}
	if want := "--env-ssh-alpha--workspace-app--"; filepath.Base(dirA) != want {
		t.Fatalf("envA bucket = %q, want %q", filepath.Base(dirA), want)
	}
	if want := "--env-docker-beta--workspace-app--"; filepath.Base(dirB) != want {
		t.Fatalf("envB bucket = %q, want %q", filepath.Base(dirB), want)
	}

	// Cross-OS Windows remote path on any host OS must clean lexically without
	// prepending Core's host working directory.
	winDir, err := SessionDirForEnvAgentDir("win-worker", env.PathStyleWindows, `C:\Users\dev\repo\..\app\`, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := "--env-win-worker--C--Users-dev-app--"; filepath.Base(winDir) != want {
		t.Fatalf("windows env bucket = %q, want %q", filepath.Base(winDir), want)
	}

	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	mgrA, err := CreateSessionManagerWithOptions("/workspace//app/./", dirA, ManagerOptions{
		NewSession:    NewSessionOptions{ID: "remote-a"},
		EnvironmentID: "ssh-alpha",
		PathStyle:     env.PathStylePOSIX,
		Now:           func() time.Time { return t0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	if mgrA.Cwd() != "/workspace/app" || mgrA.EnvironmentID() != "ssh-alpha" {
		t.Fatalf("mgrA identity = (%q, %q)", mgrA.EnvironmentID(), mgrA.Cwd())
	}
	if _, err := mgrA.AppendLLMMessage(ctx, mustUserMessage(t, "hello remote a", t0.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := mgrA.AppendLLMMessage(ctx, managerAssistant(t, "hi a", t0.Add(2*time.Second))); err != nil {
		t.Fatal(err)
	}
	pathA, ok := mgrA.SessionFile()
	if !ok {
		t.Fatal("mgrA has no session file")
	}
	if err := mgrA.Close(); err != nil {
		t.Fatal(err)
	}

	mgrWin, err := CreateSessionManagerWithOptions(`C:\Users\dev\repo\..\app\`, winDir, ManagerOptions{
		NewSession:    NewSessionOptions{ID: "remote-win"},
		EnvironmentID: "win-worker",
		PathStyle:     env.PathStyleWindows,
		Now:           func() time.Time { return t0.Add(time.Minute) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if mgrWin.Cwd() != `C:\Users\dev\app` || mgrWin.EnvironmentID() != "win-worker" {
		t.Fatalf("mgrWin identity = (%q, %q)", mgrWin.EnvironmentID(), mgrWin.Cwd())
	}
	if _, err := mgrWin.AppendLLMMessage(ctx, mustUserMessage(t, "hello windows", t0.Add(61*time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := mgrWin.AppendLLMMessage(ctx, managerAssistant(t, "hi win", t0.Add(62*time.Second))); err != nil {
		t.Fatal(err)
	}
	if err := mgrWin.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen and verify header/summary/location/discovery/catalog preservation.
	reopenedA, err := OpenSessionManager(pathA, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer reopenedA.Close()
	if reopenedA.EnvironmentID() != "ssh-alpha" || reopenedA.Cwd() != "/workspace/app" {
		t.Fatalf("reopenedA = (%q, %q)", reopenedA.EnvironmentID(), reopenedA.Cwd())
	}

	// Seed an old v4 catalog cache on disk and verify v5 rebuilds cleanly without error.
	cachePath := filepath.Join(t.TempDir(), "catalog-cache.json")
	oldV4, err := json.Marshal(map[string]any{
		"version":  4,
		"agentDir": agentDir,
		"entries":  []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, append(oldV4, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, err := newCatalogAt(agentDir, cachePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()

	all, err := catalog.ListAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("catalog ListAll() count = %d, want 2: %#v", len(all), all)
	}
	byID := map[string]SessionInfo{}
	for _, info := range all {
		byID[info.ID] = info
	}
	if byID["remote-a"].EnvironmentID != "ssh-alpha" || byID["remote-a"].Cwd != "/workspace/app" {
		t.Fatalf("catalog remote-a = %#v", byID["remote-a"])
	}
	if byID["remote-win"].EnvironmentID != "win-worker" || byID["remote-win"].Cwd != `C:\Users\dev\app` {
		t.Fatalf("catalog remote-win = %#v", byID["remote-win"])
	}

	locs, err := catalog.ListDirectories()
	if err != nil {
		t.Fatal(err)
	}
	if len(locs) != 2 {
		t.Fatalf("catalog ListDirectories() = %#v", locs)
	}
	locByID := map[string]SessionLocation{}
	for _, loc := range locs {
		locByID[loc.ID] = loc
	}
	if locByID["remote-a"].EnvironmentID != "ssh-alpha" || locByID["remote-win"].EnvironmentID != "win-worker" {
		t.Fatalf("directory locations = %#v", locByID)
	}

	recentA, err := FindMostRecentSessionInEnvAgentDir("ssh-alpha", env.PathStylePOSIX, "/workspace/app", agentDir)
	if err != nil || recentA != pathA {
		t.Fatalf("FindMostRecentSessionInEnvAgentDir = (%q, %v), want %q", recentA, err, pathA)
	}
	listedA, err := ListSessionsInEnvAgentDir("ssh-alpha", env.PathStylePOSIX, "/workspace/app", agentDir, nil)
	if err != nil || len(listedA) != 1 || listedA[0].EnvironmentID != "ssh-alpha" {
		t.Fatalf("ListSessionsInEnvAgentDir = (%#v, %v)", listedA, err)
	}

	// Invalid environment ID must be rejected cleanly.
	if _, err := CreateSessionManagerWithOptions("/workspace", dirA, ManagerOptions{EnvironmentID: "bad/env"}); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("invalid env id error = %v, want ErrInvalidSession", err)
	}
}

func TestEnvironmentChangeBranchNavigationAndReadIndexRetention(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	step := 0
	clock := func() time.Time {
		step++
		return now.Add(time.Duration(step) * time.Second)
	}

	m, err := CreateSessionManagerWithOptions("/repo/initial", dir, ManagerOptions{
		NewSession:    NewSessionOptions{ID: "env-branch"},
		EnvironmentID: "env-a",
		PathStyle:     env.PathStylePOSIX,
		Now:           clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Initial active environment falls back to header.
	envID, cwd, style := m.ActiveEnvironment()
	if envID != "env-a" || cwd != "/repo/initial" || style != env.PathStylePOSIX {
		t.Fatalf("initial ActiveEnvironment() = (%q, %q, %q)", envID, cwd, style)
	}

	u1, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "start", clock()))
	if err != nil {
		t.Fatal(err)
	}
	a1, err := m.AppendLLMMessage(ctx, managerAssistant(t, "ok", clock()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendCustomEntry(ctx, "unrelated.custom.v1", json.RawMessage(`{"drop":true}`)); err != nil {
		t.Fatal(err)
	}

	// Branch 1: switch to env-b (POSIX).
	changeB, err := m.AppendEnvironmentChange("env-b", "/srv//project/.", env.PathStylePOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if changeB == "" {
		t.Fatal("AppendEnvironmentChange returned empty id")
	}
	envID, cwd, style = m.ActiveEnvironment()
	if envID != "env-b" || cwd != "/srv/project" || style != env.PathStylePOSIX {
		t.Fatalf("branch1 ActiveEnvironment() = (%q, %q, %q)", envID, cwd, style)
	}
	if m.EnvironmentID() != "env-a" {
		t.Fatalf("header EnvironmentID() mutated to %q", m.EnvironmentID())
	}

	// Navigating back to a1 reverts active environment to header (env-a).
	if err := m.Branch(a1.ID()); err != nil {
		t.Fatal(err)
	}
	envID, cwd, style = m.ActiveEnvironment()
	if envID != "env-a" || cwd != "/repo/initial" || style != env.PathStylePOSIX {
		t.Fatalf("reverted ActiveEnvironment() = (%q, %q, %q)", envID, cwd, style)
	}

	// Branch 2 off a1: switch to win-c (Windows).
	changeWin, err := m.AppendEnvironmentChange("win-c", `D:\Builds\App\`, env.PathStyleWindows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "build on windows", clock())); err != nil {
		t.Fatal(err)
	}
	envID, cwd, style = m.ActiveEnvironment()
	if envID != "win-c" || cwd != `D:\Builds\App` || style != env.PathStyleWindows {
		t.Fatalf("branch2 ActiveEnvironment() = (%q, %q, %q)", envID, cwd, style)
	}

	// Validation rejects malformed environment change inputs.
	if _, err := m.AppendEnvironmentChange("bad/id", "/ok", env.PathStylePOSIX); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("invalid env change id error = %v", err)
	}
	if _, err := m.AppendEnvironmentChange("env-b", "  ", env.PathStylePOSIX); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("empty env change cwd error = %v", err)
	}

	// ResetLeaf falls back to header.
	if err := m.ResetLeaf(); err != nil {
		t.Fatal(err)
	}
	envID, cwd, _ = m.ActiveEnvironment()
	if envID != "env-a" || cwd != "/repo/initial" {
		t.Fatalf("reset leaf ActiveEnvironment() = (%q, %q)", envID, cwd)
	}
	// Restore leaf on branch 2 before persisting check.
	if err := m.Branch(changeWin); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendLLMMessage(ctx, managerAssistant(t, "windows ready", clock())); err != nil {
		t.Fatal(err)
	}
	_ = u1

	filePath, ok := m.SessionFile()
	if !ok {
		t.Fatal("missing session file")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify ReadIndex retains EnvironmentChange payload while still dropping
	// unrelated custom payloads.
	index, err := OpenReadIndex(filePath)
	if err != nil {
		t.Fatal(err)
	}
	idxEnv, idxCwd, idxStyle, err := index.ActiveEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if idxEnv != "win-c" || idxCwd != `D:\Builds\App` || idxStyle != env.PathStyleWindows {
		t.Fatalf("ReadIndex.ActiveEnvironment() = (%q, %q, %q)", idxEnv, idxCwd, idxStyle)
	}
	foundEnvChange := 0
	for _, entry := range index.manager.store.entries {
		if entry.ID() == changeB || entry.ID() == changeWin {
			if _, ok := entry.EnvironmentChange(); !ok {
				t.Fatalf("ReadIndex dropped EnvironmentChange payload for %s", entry.ID())
			}
			foundEnvChange++
		} else if entry.Type() == "custom" {
			if entry.payload != nil {
				t.Fatalf("ReadIndex unexpectedly retained unrelated custom payload: %#v", entry.payload)
			}
		}
	}
	if foundEnvChange != 2 {
		t.Fatalf("ReadIndex retained %d environment changes, want 2", foundEnvChange)
	}
}

func TestForkFileToOfflineCrossEnvironment(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sourceDir := filepath.Join(root, "source-sessions")
	targetDir := filepath.Join(root, "target-sessions")
	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	step := 0
	clock := func() time.Time {
		step++
		return t0.Add(time.Duration(step) * time.Second)
	}

	// Build a persisted source session anchored on an offline/dead environment
	// that later switched to a second dead environment.
	src, err := CreateSessionManagerWithOptions("/dead/repo", sourceDir, ManagerOptions{
		NewSession:    NewSessionOptions{ID: "dead-source"},
		EnvironmentID: "dead-ssh-1",
		PathStyle:     env.PathStylePOSIX,
		Now:           clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	u1, err := src.AppendLLMMessage(ctx, mustUserMessage(t, "investigate bug", clock()))
	if err != nil {
		t.Fatal(err)
	}
	a1, err := src.AppendLLMMessage(ctx, managerAssistant(t, "found clue", clock()))
	if err != nil {
		t.Fatal(err)
	}
	labelText := "checkpoint-1"
	if _, err := src.AppendLabelChange(ctx, a1.ID(), &labelText); err != nil {
		t.Fatal(err)
	}
	if _, err := src.AppendEnvironmentChange("dead-ssh-2", "/dead/other", env.PathStylePOSIX); err != nil {
		t.Fatal(err)
	}
	u2, err := src.AppendLLMMessage(ctx, mustUserMessage(t, "keep going on dead-2", clock()))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := src.AppendLLMMessage(ctx, managerAssistant(t, "done on dead-2", clock()))
	if err != nil {
		t.Fatal(err)
	}
	sourceFile, ok := src.SessionFile()
	if !ok {
		t.Fatal("source has no file")
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	sourceBefore, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Fork the full active leaf (which includes the dead-ssh-2 EnvironmentChange)
	// onto an online target environment.
	forked, err := ForkFileTo(
		sourceFile, "",
		"online-docker", "/online//workspace/./", env.PathStylePOSIX,
		targetDir,
		ManagerOptions{NewSession: NewSessionOptions{ID: "fork-online"}, Now: clock},
	)
	if err != nil {
		t.Fatal(err)
	}
	forkFile, ok := forked.SessionFile()
	if !ok || forkFile == sourceFile {
		t.Fatalf("forkFile = %q (ok=%v), source = %q", forkFile, ok, sourceFile)
	}
	if forked.EnvironmentID() != "online-docker" || forked.Cwd() != "/online/workspace" {
		t.Fatalf("forked header identity = (%q, %q)", forked.EnvironmentID(), forked.Cwd())
	}
	parent, hasParent := forked.Header().ParentSession()
	if !hasParent || parent != sourceFile {
		t.Fatalf("forked parentSession = (%q, %v), want %q", parent, hasParent, sourceFile)
	}
	gotEnv, gotCwd, gotStyle := forked.ActiveEnvironment()
	if gotEnv != "online-docker" || gotCwd != "/online/workspace" || gotStyle != env.PathStylePOSIX {
		t.Fatalf("forked ActiveEnvironment() = (%q, %q, %q)", gotEnv, gotCwd, gotStyle)
	}
	if label, hasLabel := forked.Label(a1.ID()); !hasLabel || label != "checkpoint-1" {
		t.Fatalf("forked label = (%q, %v), want checkpoint-1", label, hasLabel)
	}
	if err := forked.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening the forked file must STILL resolve to online-docker, never dead-ssh-2!
	reopened, err := OpenSessionManager(forkFile, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	gotEnv, gotCwd, gotStyle = reopened.ActiveEnvironment()
	if gotEnv != "online-docker" || gotCwd != "/online/workspace" || gotStyle != env.PathStylePOSIX {
		t.Fatalf("reopened forked ActiveEnvironment() = (%q, %q, %q)", gotEnv, gotCwd, gotStyle)
	}
	msgs := reopened.BuildContext().Messages()
	if len(msgs) != 4 {
		t.Fatalf("reopened forked context message count = %d, want 4", len(msgs))
	}
	_ = u1
	_ = u2
	_ = a2

	// 2. Fork from an earlier leaf (a1, before the dead-ssh-2 EnvironmentChange)
	// onto a Windows target environment.
	forkWin, err := ForkFileTo(
		sourceFile, a1.ID(),
		"online-win", `C:\Work\Target\`, env.PathStyleWindows,
		targetDir,
		ManagerOptions{NewSession: NewSessionOptions{ID: "fork-win"}, Now: clock},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer forkWin.Close()
	if forkWin.EnvironmentID() != "online-win" || forkWin.Cwd() != `C:\Work\Target` {
		t.Fatalf("forkWin identity = (%q, %q)", forkWin.EnvironmentID(), forkWin.Cwd())
	}
	if len(forkWin.BuildContext().Messages()) != 2 {
		t.Fatalf("forkWin context messages = %d, want 2", len(forkWin.BuildContext().Messages()))
	}
	winEnv, winCwd, winStyle := forkWin.ActiveEnvironment()
	if winEnv != "online-win" || winCwd != `C:\Work\Target` || winStyle != env.PathStyleWindows {
		t.Fatalf("forkWin ActiveEnvironment() = (%q, %q, %q)", winEnv, winCwd, winStyle)
	}

	// Verify source file bytes were never mutated.
	sourceAfter, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(sourceAfter) != string(sourceBefore) {
		t.Fatal("ForkFileTo mutated source session file")
	}
}

func TestEnvironmentChangeSourceValidationAndForkAnchor(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t0 := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	step := 0
	clock := func() time.Time {
		step++
		return t0.Add(time.Duration(step) * time.Second)
	}

	m, err := CreateSessionManagerWithOptions("/repo/a", dir, ManagerOptions{
		NewSession:    NewSessionOptions{ID: "env-source"},
		EnvironmentID: "env-a",
		PathStyle:     env.PathStylePOSIX,
		Now:           clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Legacy AppendEnvironmentChangeContext omits "source" on wire JSON.
	legacyEntry, err := m.AppendEnvironmentChangeContext(ctx, "env-b", "/srv/b", env.PathStylePOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyEntry.RawJSON()), `"source"`) {
		t.Fatalf("empty source unexpectedly encoded on wire: %s", legacyEntry.RawJSON())
	}
	if change, ok := legacyEntry.EnvironmentChange(); !ok || change.Source != "" {
		t.Fatalf("legacy EnvironmentChange() = (%#v, %v), want empty source", change, ok)
	}

	// AppendEnvironmentChangeWithSource preserves source ("user", "agent").
	userEntry, err := m.AppendEnvironmentChangeWithSource(ctx, "env-c", "/srv/c", env.PathStylePOSIX, "user")
	if err != nil {
		t.Fatal(err)
	}
	if change, ok := userEntry.EnvironmentChange(); !ok || change.Source != "user" || change.EnvironmentID != "env-c" || change.CWD != "/srv/c" {
		t.Fatalf("user EnvironmentChange() = (%#v, %v)", change, ok)
	}
	agentEntry, err := m.AppendEnvironmentChangeWithSource(ctx, "env-d", "/srv/d", env.PathStylePOSIX, "agent")
	if err != nil {
		t.Fatal(err)
	}
	if change, ok := agentEntry.EnvironmentChange(); !ok || change.Source != "agent" {
		t.Fatalf("agent EnvironmentChange() = (%#v, %v)", change, ok)
	}

	// Control characters and invalid UTF-8 in source must be rejected.
	for _, bad := range []string{"user\n", "agent\x00", "tab\t", "del\x7f", string([]byte{0xff})} {
		if _, err := m.AppendEnvironmentChangeWithSource(ctx, "env-b", "/srv/b", env.PathStylePOSIX, bad); !errors.Is(err, ErrInvalidEntry) {
			t.Fatalf("bad source %q error = %v, want ErrInvalidEntry", bad, err)
		}
	}

	// Flush to disk by appending user + assistant, then test ForkFileTo anchor Source == "fork".
	if _, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "hi", clock())); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendLLMMessage(ctx, managerAssistant(t, "ok", clock())); err != nil {
		t.Fatal(err)
	}
	srcFile, ok := m.SessionFile()
	if !ok {
		t.Fatal("missing source session file")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	forked, err := ForkFileTo(
		srcFile, "",
		"env-target", "/target/work", env.PathStylePOSIX,
		filepath.Join(dir, "forked"),
		ManagerOptions{NewSession: NewSessionOptions{ID: "forked-source"}, Now: clock},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer forked.Close()
	leaf, hasLeaf := forked.LeafEntry()
	if !hasLeaf {
		t.Fatal("forked session missing leaf")
	}
	anchor, ok := leaf.EnvironmentChange()
	if !ok || anchor.EnvironmentID != "env-target" || anchor.CWD != "/target/work" || anchor.Source != "fork" {
		t.Fatalf("fork anchor = (%#v, %v), want source=fork", anchor, ok)
	}
}

func TestSessionManagerSetSessionFilePreservesExistingCrossEnvIdentity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	localA := filepath.Join(root, "local-a")
	localB := filepath.Join(root, "local-b")
	if err := os.MkdirAll(localA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localB, 0o755); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)

	// Create three persisted sessions: remote POSIX, remote Windows, and another local cwd.
	makeSession := func(id, envID, cwd string, style env.PathStyle) string {
		t.Helper()
		sDir := filepath.Join(root, "sessions-"+id)
		mgr, err := CreateSessionManagerWithOptions(cwd, sDir, ManagerOptions{
			NewSession:    NewSessionOptions{ID: id},
			EnvironmentID: envID,
			PathStyle:     style,
			Now:           func() time.Time { return t0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.AppendLLMMessage(ctx, mustUserMessage(t, "hello "+id, t0.Add(time.Second))); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.AppendLLMMessage(ctx, managerAssistant(t, "reply "+id, t0.Add(2*time.Second))); err != nil {
			t.Fatal(err)
		}
		path, ok := mgr.SessionFile()
		if !ok {
			t.Fatalf("%s missing session file", id)
		}
		if err := mgr.Close(); err != nil {
			t.Fatal(err)
		}
		return path
	}

	remotePosixPath := makeSession("rem-posix", "ssh-alpha", "/remote/app", env.PathStylePOSIX)
	remoteWinPath := makeSession("rem-win", "win-worker", `C:\Work\App`, env.PathStyleWindows)
	localBPath := makeSession("loc-b", env.LocalID, localB, env.LocalPathStyle())

	// Persistent local manager anchored at localA switches to each existing session.
	mgr, err := CreateSessionManager(localA, filepath.Join(root, "mgr-sessions"), NewSessionOptions{ID: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if err := mgr.SetSessionFile(remotePosixPath); err != nil {
		t.Fatal(err)
	}
	if mgr.EnvironmentID() != "ssh-alpha" || mgr.Cwd() != "/remote/app" || mgr.Location().Cwd != "/remote/app" || mgr.Summary().Cwd != "/remote/app" {
		t.Fatalf("after SetSessionFile(remotePosix): env=%q cwd=%q loc=%#v sum=%#v", mgr.EnvironmentID(), mgr.Cwd(), mgr.Location(), mgr.Summary())
	}
	if envID, cwd, style := mgr.ActiveEnvironment(); envID != "ssh-alpha" || cwd != "/remote/app" || style != env.PathStylePOSIX {
		t.Fatalf("remotePosix ActiveEnvironment() = (%q, %q, %q)", envID, cwd, style)
	}

	if err := mgr.SetSessionFile(remoteWinPath); err != nil {
		t.Fatal(err)
	}
	if mgr.EnvironmentID() != "win-worker" || mgr.Cwd() != `C:\Work\App` {
		t.Fatalf("after SetSessionFile(remoteWin): env=%q cwd=%q", mgr.EnvironmentID(), mgr.Cwd())
	}
	if envID, cwd, style := mgr.ActiveEnvironment(); envID != "win-worker" || cwd != `C:\Work\App` || style != env.PathStyleWindows {
		t.Fatalf("remoteWin ActiveEnvironment() = (%q, %q, %q)", envID, cwd, style)
	}

	if err := mgr.SetSessionFile(localBPath); err != nil {
		t.Fatal(err)
	}
	if mgr.EnvironmentID() != env.LocalID || mgr.Cwd() != localB {
		t.Fatalf("after SetSessionFile(localB): env=%q cwd=%q want %q", mgr.EnvironmentID(), mgr.Cwd(), localB)
	}

	// In-memory manager opening an existing remote Windows session also preserves header cwd/env/pathStyle.
	inMem, err := InMemorySessionManager(localA, NewSessionOptions{ID: "inmem"})
	if err != nil {
		t.Fatal(err)
	}
	defer inMem.Close()
	if err := inMem.SetSessionFile(remoteWinPath); err != nil {
		t.Fatal(err)
	}
	if inMem.IsPersisted() || inMem.EnvironmentID() != "win-worker" || inMem.Cwd() != `C:\Work\App` {
		t.Fatalf("in-memory SetSessionFile(remoteWin): persisted=%v env=%q cwd=%q", inMem.IsPersisted(), inMem.EnvironmentID(), inMem.Cwd())
	}
	if envID, cwd, style := inMem.ActiveEnvironment(); envID != "win-worker" || cwd != `C:\Work\App` || style != env.PathStyleWindows {
		t.Fatalf("in-memory ActiveEnvironment() = (%q, %q, %q)", envID, cwd, style)
	}
}

func TestEnvironmentChangeVisibleInReadRunsAndReadIndex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) time.Time {
		now = now.Add(d)
		return now
	}
	clock := func() time.Time {
		return advance(time.Second)
	}

	m, err := CreateSessionManagerWithOptions("/repo/a", dir, ManagerOptions{
		NewSession:    NewSessionOptions{ID: "env-runs"},
		EnvironmentID: "env-a",
		PathStyle:     env.PathStylePOSIX,
		Now:           clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Leading EnvironmentChange entries before first user message each start
	// their own standalone visible run without merging into one another.
	leadEnv1, err := m.AppendEnvironmentChangeWithSource(ctx, "env-init", "/srv/init", env.PathStylePOSIX, "user")
	if err != nil {
		t.Fatal(err)
	}
	leadEnv2, err := m.AppendEnvironmentChangeWithSource(ctx, "env-init-2", "/srv/init2", env.PathStylePOSIX, "user")
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1: mid-turn agent-triggered switch BEFORE the assistant final answer
	// stays inside the active turn's process fold.
	u1, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "first turn", clock()))
	if err != nil {
		t.Fatal(err)
	}
	callBlock, err := llm.NewToolCallBlock("tc-env-use", "pi-go", []byte(`{"args":["env","use","env-b","/srv/b"]}`))
	if err != nil {
		t.Fatal(err)
	}
	a1Tool, err := newAssistantToolUseMessage([]llm.AssistantBlock{callBlock}, llm.Usage{}, clock())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendLLMMessage(ctx, a1Tool); err != nil {
		t.Fatal(err)
	}
	resBlock, err := llm.NewTextBlock("Switched active environment to env-b")
	if err != nil {
		t.Fatal(err)
	}
	t1Res, err := llm.NewToolResultMessage("tc-env-use", "pi-go", []llm.TextBlock{resBlock}, false, clock())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendLLMMessage(ctx, t1Res); err != nil {
		t.Fatal(err)
	}
	midTurnEnv, err := m.AppendEnvironmentChangeWithSource(ctx, "env-b", "/srv/b", env.PathStylePOSIX, "agent")
	if err != nil {
		t.Fatal(err)
	}
	a1Final, err := m.AppendLLMMessage(ctx, managerAssistant(t, "first answer", clock()))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate 10 minutes of idle time AFTER Turn 1 completed, followed by
	// two user-triggered idle environment switches. Neither may merge into
	// Turn 1, bury inside Turn 1's process fold, or inflate Turn 1's LastActivity.
	advance(10 * time.Minute)
	idleEnv1, err := m.AppendEnvironmentChangeWithSource(ctx, "env-c", "/srv/c", env.PathStylePOSIX, "user")
	if err != nil {
		t.Fatal(err)
	}
	idleEnv2, err := m.AppendEnvironmentChangeWithSource(ctx, "env-d", "/srv/d", env.PathStylePOSIX, "user")
	if err != nil {
		t.Fatal(err)
	}

	// Turn 2: ordinary completed turn after the idle switches.
	u2, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "second turn", clock()))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := m.AppendLLMMessage(ctx, managerAssistant(t, "second answer", clock()))
	if err != nil {
		t.Fatal(err)
	}

	filePath, ok := m.SessionFile()
	if !ok {
		t.Fatal("missing session file")
	}

	liveRuns, err := m.ReadRuns(RunsQuery{Direction: PageNewer})
	if err != nil {
		t.Fatal(err)
	}
	if len(liveRuns.Items) != 6 {
		t.Fatalf("live runs len = %d, want 6 (2 leading env + turn 1 + 2 idle env + turn 2): %#v", len(liveRuns.Items), liveRuns.Items)
	}

	// Run 0 & Run 1: consecutive leading env switches remain distinct standalone runs.
	for i, wantEnv := range []Entry{leadEnv1, leadEnv2} {
		run := liveRuns.Items[i].Run
		if run.ID != wantEnv.ID() || run.ProcessCount != 0 || run.Result != nil || run.LastEntryID != wantEnv.ID() || len(run.Anchors) != 0 {
			t.Fatalf("leading run %d = %#v, want standalone run for %s", i, run, wantEnv.ID())
		}
		if liveRuns.Items[i].Header == nil || liveRuns.Items[i].Header.ID() != wantEnv.ID() {
			t.Fatalf("leading run %d header = %#v, want %s", i, liveRuns.Items[i].Header, wantEnv.ID())
		}
	}

	// Run 2 (Turn 1): mid-turn agent switch stays in process count (a1Tool + t1Res + midTurnEnv = 3),
	// and LastEntryID / LastActivity remain anchored on a1Final (NOT inflated by idleEnv1).
	turn1 := liveRuns.Items[2].Run
	if turn1.ID != u1.ID() || turn1.Result == nil || turn1.Result.ID != a1Final.ID() {
		t.Fatalf("turn 1 = %#v, want header=%s result=%s", turn1, u1.ID(), a1Final.ID())
	}
	if turn1.ProcessCount != 3 {
		t.Fatalf("turn 1 ProcessCount = %d, want 3 (tool call + tool result + mid-turn env switch)", turn1.ProcessCount)
	}
	if turn1.LastEntryID != a1Final.ID() {
		t.Fatalf("turn 1 LastEntryID = %q, want %q (idle env switch leaked into turn 1)", turn1.LastEntryID, a1Final.ID())
	}
	if !turn1.LastActivity.Equal(a1Final.Timestamp()) {
		t.Fatalf("turn 1 LastActivity = %v, want %v (idle gap inflated turn duration)", turn1.LastActivity, a1Final.Timestamp())
	}

	// Run 3 & Run 4: post-result idle env switches each start their own standalone run.
	for idx, wantEnv := range []struct {
		pos   int
		entry Entry
	}{{3, idleEnv1}, {4, idleEnv2}} {
		run := liveRuns.Items[wantEnv.pos].Run
		if run.ID != wantEnv.entry.ID() || run.ProcessCount != 0 || run.Result != nil || run.LastEntryID != wantEnv.entry.ID() || !run.LastActivity.Equal(wantEnv.entry.Timestamp()) || len(run.Anchors) != 0 {
			t.Fatalf("idle env run[%d] (pos %d) = %#v, want standalone run for %s", idx, wantEnv.pos, run, wantEnv.entry.ID())
		}
		if liveRuns.Items[wantEnv.pos].Header == nil || liveRuns.Items[wantEnv.pos].Header.ID() != wantEnv.entry.ID() {
			t.Fatalf("idle env run[%d] header missing: %#v", idx, liveRuns.Items[wantEnv.pos].Header)
		}
	}

	// Run 5 (Turn 2): normal completed turn.
	turn2 := liveRuns.Items[5].Run
	if turn2.ID != u2.ID() || turn2.Result == nil || turn2.Result.ID != a2.ID() || turn2.ProcessCount != 0 || turn2.LastEntryID != a2.ID() {
		t.Fatalf("turn 2 = %#v, want header=%s result=%s process=0", turn2, u2.ID(), a2.ID())
	}

	// Verify ReadHistory scoped by RunID keeps midTurnEnv inside Turn 1 and idleEnv1 isolated.
	turn1History, err := m.ReadHistory(HistoryQuery{RunID: u1.ID(), Direction: PageNewer})
	if err != nil {
		t.Fatal(err)
	}
	turn1IDs := pageEntryIDs(turn1History.Items)
	foundMid, foundIdle := false, false
	for _, id := range turn1IDs {
		if id == midTurnEnv.ID() {
			foundMid = true
		}
		if id == idleEnv1.ID() {
			foundIdle = true
		}
	}
	if !foundMid || foundIdle {
		t.Fatalf("turn 1 ReadHistory IDs = %v, want midTurnEnv(%s)=true idleEnv1(%s)=false", turn1IDs, midTurnEnv.ID(), idleEnv1.ID())
	}
	idleHistory, err := m.ReadHistory(HistoryQuery{RunID: idleEnv1.ID(), Direction: PageNewer})
	if err != nil {
		t.Fatal(err)
	}
	if got := pageEntryIDs(idleHistory.Items); len(got) != 1 || got[0] != idleEnv1.ID() {
		t.Fatalf("idleEnv1 ReadHistory IDs = %v, want [%s]", got, idleEnv1.ID())
	}

	// Verify incremental tail ReadRuns after a1Final delivers idleEnv1, idleEnv2, and u2 without re-sending Turn 1.
	tailAfterTurn1, err := m.ReadRuns(RunsQuery{AfterID: a1Final.ID(), Direction: PageNewer})
	if err != nil {
		t.Fatal(err)
	}
	if !tailAfterTurn1.Connected || len(tailAfterTurn1.Items) != 3 ||
		tailAfterTurn1.Items[0].Run.ID != idleEnv1.ID() ||
		tailAfterTurn1.Items[1].Run.ID != idleEnv2.ID() ||
		tailAfterTurn1.Items[2].Run.ID != u2.ID() {
		t.Fatalf("ReadRuns(AfterID: a1Final) = %#v", tailAfterTurn1.Items)
	}

	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := OpenReadIndex(filePath)
	if err != nil {
		t.Fatal(err)
	}
	// Verify ReadIndex marks all EnvironmentChange entries visible & envChange in readRecord.
	envIDs := map[string]bool{
		leadEnv1.ID():   true,
		leadEnv2.ID():   true,
		midTurnEnv.ID(): true,
		idleEnv1.ID():   true,
		idleEnv2.ID():   true,
	}
	visibleEnvChanges := 0
	for _, entry := range index.manager.store.entries {
		if envIDs[entry.ID()] {
			if entry.readRecord == nil || !entry.readRecord.visible || !entry.readRecord.envChange {
				t.Fatalf("ReadIndex readRecord for EnvironmentChange %s = %+v, want visible=true envChange=true", entry.ID(), entry.readRecord)
			}
			visibleEnvChanges++
		}
	}
	if visibleEnvChanges != len(envIDs) {
		t.Fatalf("checked %d visible env changes, want %d", visibleEnvChanges, len(envIDs))
	}

	// Verify ReadIndex ReadRuns matches full unprojected session reads identically.
	full, err := openReadIndex(filePath, index.Identity(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []RunsQuery{
		{},
		{Direction: PageNewer},
		{MetadataOnly: true},
		{AroundID: midTurnEnv.ID(), Limit: 1},
		{AroundID: idleEnv1.ID(), Limit: 1},
		{AfterID: a1Final.ID(), Direction: PageNewer},
	} {
		got, gErr := index.ReadRuns(q)
		want, wErr := full.manager.ReadRuns(q)
		if gErr != nil || wErr != nil {
			t.Fatalf("ReadRuns(%+v) errs = %v / %v", q, gErr, wErr)
		}
		if len(got.Items) != len(want.Items) || got.Total != want.Total {
			t.Fatalf("ReadRuns(%+v) mismatch: got %+v, want %+v", q, got, want)
		}
		for i := range got.Items {
			gRun, wRun := got.Items[i].Run, want.Items[i].Run
			if gRun.ID != wRun.ID ||
				gRun.ProcessCount != wRun.ProcessCount ||
				gRun.LastEntryID != wRun.LastEntryID ||
				!gRun.LastActivity.Equal(wRun.LastActivity) ||
				(gRun.Result == nil) != (wRun.Result == nil) ||
				(gRun.Result != nil && gRun.Result.ID != wRun.Result.ID) {
				t.Fatalf("ReadRuns(%+v) item[%d] mismatch:\n got=%+v\nwant=%+v", q, i, gRun, wRun)
			}
		}
	}
}

func TestHistoryViewEnvironmentContextAndDialogueTransitions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t0 := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	step := 0
	clock := func() time.Time {
		step++
		return t0.Add(time.Duration(step) * time.Second)
	}

	m, err := CreateSessionManagerWithOptions("/srv/a", dir, ManagerOptions{
		NewSession:    NewSessionOptions{ID: "hist-multi-env"},
		EnvironmentID: "ssh-a",
		PathStyle:     env.PathStylePOSIX,
		Now:           clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	u1, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "work on a", clock()))
	if err != nil {
		t.Fatal(err)
	}
	a1, err := m.AppendLLMMessage(ctx, managerAssistant(t, "done on a", clock()))
	if err != nil {
		t.Fatal(err)
	}
	sw1, err := m.AppendEnvironmentChangeWithSource(ctx, "ssh-b", "/srv/b", env.PathStylePOSIX, "user")
	if err != nil {
		t.Fatal(err)
	}
	h1, err := m.CommitContextHandoff(ctx, "req-1", "continue on b", 50000)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "work on b", clock()))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := m.AppendLLMMessage(ctx, managerAssistant(t, "done on b", clock()))
	if err != nil {
		t.Fatal(err)
	}
	sw2, err := m.AppendEnvironmentChangeWithSource(ctx, "win-c", `C:\Work\C`, env.PathStyleWindows, "agent")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := m.AppendCompaction(ctx, "summary on c", u2.ID(), 70000, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	u3, err := m.AppendLLMMessage(ctx, mustUserMessage(t, "work on c", clock()))
	if err != nil {
		t.Fatal(err)
	}
	a3, err := m.AppendLLMMessage(ctx, managerAssistant(t, "done on c", clock()))
	if err != nil {
		t.Fatal(err)
	}
	_ = u1
	_ = a2
	_ = u3
	_ = a3

	verifyView := func(label string, read func(HistoryViewQuery) (HistoryView, error)) {
		t.Helper()
		view, err := read(HistoryViewQuery{})
		if err != nil {
			t.Fatalf("%s dialogue err: %v", label, err)
		}
		if view.EnvironmentID != "ssh-a" || view.ActiveEnvironmentID != "win-c" || view.ActiveCWD != `C:\Work\C` {
			t.Fatalf("%s top-level env = (%q, %q, %q)", label, view.EnvironmentID, view.ActiveEnvironmentID, view.ActiveCWD)
		}
		if len(view.Windows) != 3 {
			t.Fatalf("%s windows len = %d, want 3: %#v", label, len(view.Windows), view.Windows)
		}
		if view.Windows[0].ID != InitialContextWindow || view.Windows[0].EnvironmentID != "ssh-a" || view.Windows[0].CWD != "/srv/a" {
			t.Fatalf("%s window[0] = %#v", label, view.Windows[0])
		}
		if view.Windows[1].ID != h1.ID() || view.Windows[1].EnvironmentID != "ssh-b" || view.Windows[1].CWD != "/srv/b" {
			t.Fatalf("%s window[1] = %#v", label, view.Windows[1])
		}
		if view.Windows[2].ID != c1.ID() || view.Windows[2].EnvironmentID != "win-c" || view.Windows[2].CWD != `C:\Work\C` {
			t.Fatalf("%s window[2] = %#v", label, view.Windows[2])
		}

		// Dialogue records: u1, a1, sw1, u2, a2, sw2, u3, a3 (8 records).
		if len(view.Records) != 8 {
			t.Fatalf("%s dialogue records len = %d, want 8: %#v", label, len(view.Records), view.Records)
		}
		recSw1 := view.Records[2]
		if recSw1.EntryID != sw1.ID() || recSw1.Type != "environment_change" || len(recSw1.Blocks) != 1 ||
			recSw1.Blocks[0].Index != 0 || recSw1.Blocks[0].Type != "text" ||
			recSw1.Blocks[0].Text != "Switched active environment to ssh-b (cwd: /srv/b)" {
			t.Fatalf("%s sw1 record = %#v", label, recSw1)
		}
		recSw2 := view.Records[5]
		if recSw2.EntryID != sw2.ID() || recSw2.Type != "environment_change" || len(recSw2.Blocks) != 1 ||
			recSw2.Blocks[0].Text != `Switched active environment to win-c (cwd: C:\Work\C)` {
			t.Fatalf("%s sw2 record = %#v", label, recSw2)
		}

		// Search matches environment switch record in dialogue view.
		found, err := read(HistoryViewQuery{Search: "win-c"})
		if err != nil || len(found.Records) != 1 || found.Records[0].EntryID != sw2.ID() || len(found.Records[0].Matches) != 1 {
			t.Fatalf("%s search win-c = (%#v, %v)", label, found, err)
		}

		// Windows-only view still includes active environment and per-window environments.
		winOnly, err := read(HistoryViewQuery{View: "windows"})
		if err != nil || winOnly.ActiveEnvironmentID != "win-c" || len(winOnly.Records) != 0 || len(winOnly.Windows) != 3 {
			t.Fatalf("%s windows view = (%#v, %v)", label, winOnly, err)
		}

		// Earlier LeafID before any switch resolves to initial environment.
		earlyLeaf := a1.ID()
		early, err := read(HistoryViewQuery{LeafID: &earlyLeaf})
		if err != nil || early.EnvironmentID != "ssh-a" || early.ActiveEnvironmentID != "ssh-a" || early.ActiveCWD != "/srv/a" || len(early.Records) != 2 {
			t.Fatalf("%s early leaf view = (%#v, %v)", label, early, err)
		}

		// Raw view preserves original custom entry type & raw bytes.
		rawView, err := read(HistoryViewQuery{View: "raw", EntryIDs: []string{sw1.ID()}})
		if err != nil || len(rawView.Records) != 1 || rawView.Records[0].Type != "custom" || !strings.Contains(string(rawView.Records[0].Raw), EnvironmentChangeType) {
			t.Fatalf("%s raw sw1 = (%#v, %v)", label, rawView, err)
		}
	}

	verifyView("live", m.ReadHistoryView)

	filePath, ok := m.SessionFile()
	if !ok {
		t.Fatal("missing session file")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := OpenReadIndex(filePath)
	if err != nil {
		t.Fatal(err)
	}
	verifyView("readIndex", index.ReadHistoryView)

	// Single-env session without EnvironmentChange entries keeps dialogue records unchanged.
	singleDir := t.TempDir()
	single, err := InMemorySessionManager(singleDir, NewSessionOptions{ID: "single-env"})
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()
	if _, err := single.AppendLLMMessage(ctx, mustUserMessage(t, "solo q", clock())); err != nil {
		t.Fatal(err)
	}
	if _, err := single.AppendLLMMessage(ctx, managerAssistant(t, "solo a", clock())); err != nil {
		t.Fatal(err)
	}
	singleView, err := single.ReadHistoryView(HistoryViewQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if singleView.EnvironmentID != env.LocalID || singleView.ActiveEnvironmentID != env.LocalID || singleView.ActiveCWD != singleDir {
		t.Fatalf("single env view = (%q, %q, %q)", singleView.EnvironmentID, singleView.ActiveEnvironmentID, singleView.ActiveCWD)
	}
	if len(singleView.Records) != 2 || singleView.Records[0].Type != "message" || singleView.Records[1].Type != "message" {
		t.Fatalf("single env dialogue records altered: %#v", singleView.Records)
	}
}

func TestInterruptionFollowsSessionAcrossNavigationAndOrdinaryFork(t *testing.T) {
	ctx := context.Background()
	m, err := InMemorySessionManager(t.TempDir(), NewSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	root, err := m.AppendThinkingLevelChange(ctx, "off")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.AppendEnvironmentChange("build", "/srv", env.PathStylePOSIX); err != nil {
		t.Fatal(err)
	}
	if _, err = m.InterruptEnvironment(ctx, "build", "worker lost"); err != nil {
		t.Fatal(err)
	}
	if err = m.Branch(root.ID()); err != nil {
		t.Fatal(err)
	}
	if got := m.Execution(); got.Target.EnvironmentID != env.LocalID || got.Interruption != "worker lost" {
		t.Fatalf("navigated: %+v", got)
	}
	fork, err := m.CloneBranchedSession(ctx, root.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer fork.Close()
	if fork.Execution().Interruption != "worker lost" {
		t.Fatal("branch clone bypassed interruption")
	}
	if _, err = fork.AppendEnvironmentChange(env.LocalID, m.Cwd(), env.LocalPathStyle()); err != nil {
		t.Fatal(err)
	}
	if fork.Execution().Interruption != "" || m.Execution().Interruption == "" {
		t.Fatal("explicit recovery should only affect the new session")
	}
}
