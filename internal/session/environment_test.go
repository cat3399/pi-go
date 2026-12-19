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
