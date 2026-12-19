package agentruntime_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
	agentruntime "github.com/cat3399/pi-go/internal/runtime"
	"github.com/cat3399/pi-go/internal/session"
)

type fakeRuntimeEnvAcquirer struct {
	drivers map[string]env.Driver
	errs    map[string]error
}

func (a fakeRuntimeEnvAcquirer) Acquire(ctx context.Context, id string) (env.Driver, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	norm := env.NormalizeID(id)
	if a.errs != nil {
		if err, ok := a.errs[norm]; ok {
			return nil, err
		}
	}
	d, ok := a.drivers[norm]
	if !ok {
		return nil, env.ErrOffline
	}
	return d, nil
}

type remoteOnlyDriver struct {
	id         string
	style      env.PathStyle
	defaultCWD string
	inner      *env.LocalDriver
}

func (d remoteOnlyDriver) ID() string           { return d.id }
func (d remoteOnlyDriver) Kind() env.DriverKind { return env.DriverWorker }
func (d remoteOnlyDriver) SnapshotInfo() env.Info {
	return env.Info{ID: d.id, Driver: env.DriverWorker, PathStyle: d.style, DefaultCWD: d.defaultCWD, Status: env.StatusOnline}
}
func (d remoteOnlyDriver) PathStyle() env.PathStyle { return d.style }
func (d remoteOnlyDriver) Exec(ctx context.Context, req env.ExecRequest, sink env.OutputSink) (env.ExitStatus, error) {
	return d.inner.Exec(ctx, req, sink)
}
func (d remoteOnlyDriver) OpenPTY(ctx context.Context, opts env.PTYOptions) (env.PTYSession, error) {
	return d.inner.OpenPTY(ctx, opts)
}
func (d remoteOnlyDriver) FileIO() env.FileIO                       { return d.inner.FileIO() }
func (d remoteOnlyDriver) Ping(_ context.Context) (env.Info, error) { return d.SnapshotInfo(), nil }
func (d remoteOnlyDriver) Close() error                             { return nil }

func TestAssertSessionWorkspaceExistsSkipsHostStatForRemote(t *testing.T) {
	ctx := context.Background()
	sessionDir := filepath.Join(t.TempDir(), "sessions")
	nonExistentHostPath := "/nonexistent/remote/workspace/that/is/not/on/core"

	mgr, err := session.CreateSessionManager(nonExistentHostPath, sessionDir, session.NewSessionOptions{
		EnvironmentID: "ssh-prod",
		PathStyle:     env.PathStylePOSIX,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// AssertSessionCwdExists MUST NOT call host os.Stat for non-local sessions!
	if err := agentruntime.AssertSessionCwdExists(mgr, t.TempDir()); err != nil {
		t.Fatalf("AssertSessionCwdExists failed on remote session: %v", err)
	}

	// With an EnvironmentAcquirer whose remote dir is missing, AssertSessionWorkspaceExists returns MissingSessionCwdError.
	remoteBacking := t.TempDir()
	drv := remoteOnlyDriver{
		id:    "ssh-prod",
		style: env.PathStylePOSIX,
		inner: env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal, DefaultCWD: remoteBacking}),
	}
	err = agentruntime.AssertSessionWorkspaceExists(ctx, mgr, fakeRuntimeEnvAcquirer{drivers: map[string]env.Driver{"ssh-prod": drv}}, t.TempDir())
	var missing *agentruntime.MissingSessionCwdError
	if !errors.As(err, &missing) || missing.Issue.EnvironmentID != "ssh-prod" || !strings.Contains(err.Error(), "Environment: ssh-prod") {
		t.Fatalf("expected MissingSessionCwdError for missing remote dir, got %v", err)
	}

	// When remote dir exists on driver, AssertSessionWorkspaceExists succeeds!
	mgrValid, err := session.CreateSessionManager(remoteBacking, sessionDir, session.NewSessionOptions{
		EnvironmentID: "ssh-prod",
		PathStyle:     env.PathStylePOSIX,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgrValid.Close()
	if err := agentruntime.AssertSessionWorkspaceExists(ctx, mgrValid, fakeRuntimeEnvAcquirer{drivers: map[string]env.Driver{"ssh-prod": drv}}, t.TempDir()); err != nil {
		t.Fatalf("AssertSessionWorkspaceExists valid remote dir = %v", err)
	}
}

func TestRuntimePreservesEnvironmentIDAcrossNewSessionForkAndCreateFork(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	sessionDir := filepath.Join(agentDir, "sessions", "--env-worker-a--remote-proj--")
	remoteCWD := "/remote/proj"

	mgr, err := session.CreateSessionManager(remoteCWD, sessionDir, session.NewSessionOptions{
		EnvironmentID: "worker-a",
		PathStyle:     env.PathStylePOSIX,
	})
	if err != nil {
		t.Fatal(err)
	}

	modelRef, err := provider.NewModel(provider.ModelSpec{
		Provider: "scripted", API: "scripted", ID: "m1", Name: "m1", BaseURL: "https://example.invalid",
		Input: []provider.InputKind{provider.InputText}, ContextWindow: 128000, MaxTokens: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	scripted, err := provider.NewScriptedProvider(provider.ScriptedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, opts agentruntime.CreateOptions) (agentruntime.CreateResult, error) {
		sess, sErr := agent.NewSession(agent.SessionConfig{
			Provider:       scripted,
			SessionManager: opts.SessionManager,
			Model:          modelRef,
		})
		if sErr != nil {
			return agentruntime.CreateResult{}, sErr
		}
		return agentruntime.CreateResult{
			Session: sess,
			Services: &agentruntime.Services{
				CWD:           opts.SessionManager.Cwd(),
				EnvironmentID: opts.SessionManager.EnvironmentID(),
				AgentDir:      opts.AgentDir,
				Provider:      scripted,
			},
		}, nil
	}

	rt, err := agentruntime.Create(ctx, factory, agentruntime.InitialOptions{
		CWD:            remoteCWD,
		AgentDir:       agentDir,
		SessionManager: mgr,
	})
	if err != nil {
		t.Fatalf("Runtime.Create: %v", err)
	}
	defer rt.Dispose(ctx)

	// Append first user message + assistant reply so session is persisted and forkable both before u1 (targetLeafID=="") and at a1.
	u1, _ := llm.NewUserTextMessage("first remote prompt", time.Now())
	u1Entry, err := rt.Session().SessionManager().AppendLLMMessage(ctx, u1)
	if err != nil {
		t.Fatal(err)
	}
	txt, _ := llm.NewTextBlock("reply")
	usage, _ := llm.NewUsage(llm.UsageSpec{Input: 10, Output: 5})
	a1, _ := llm.NewAssistantTextMessage([]llm.TextBlock{txt}, llm.FinishStop, usage, time.Now(), llm.AssistantProvenance{API: "scripted", Provider: "scripted", Model: "m1"})
	a1Entry, err := rt.Session().SessionManager().AppendLLMMessage(ctx, a1)
	if err != nil {
		t.Fatal(err)
	}

	// 1. CreateFork before first user message (targetLeafID == "")
	forkBefore, _, err := rt.CreateFork(ctx, u1Entry.ID(), agentruntime.ForkOptions{Position: agent.ForkBefore})
	if err != nil {
		t.Fatalf("CreateFork(ForkBefore u1): %v", err)
	}
	defer forkBefore.Dispose(ctx)
	if got := forkBefore.Session().EnvironmentID(); got != "worker-a" {
		t.Fatalf("CreateFork(ForkBefore u1) EnvironmentID = %q, want worker-a", got)
	}

	// 2. CreateFork at assistant message (targetLeafID != "")
	forkAt, _, err := rt.CreateFork(ctx, a1Entry.ID(), agentruntime.ForkOptions{Position: agent.ForkAt})
	if err != nil {
		t.Fatalf("CreateFork(ForkAt a1): %v", err)
	}
	defer forkAt.Dispose(ctx)
	if got := forkAt.Session().EnvironmentID(); got != "worker-a" {
		t.Fatalf("CreateFork(ForkAt a1) EnvironmentID = %q, want worker-a", got)
	}

	// 3. Fork in-place before first user message
	if _, err := rt.Fork(ctx, u1Entry.ID(), agentruntime.ForkOptions{Position: agent.ForkBefore}); err != nil {
		t.Fatalf("Fork(ForkBefore u1): %v", err)
	}
	if got := rt.Session().EnvironmentID(); got != "worker-a" {
		t.Fatalf("Fork EnvironmentID = %q, want worker-a", got)
	}

	// 4. NewSession preserves EnvironmentID by default
	if _, err := rt.NewSession(ctx, agentruntime.NewOptions{}); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if got := rt.Session().EnvironmentID(); got != "worker-a" {
		t.Fatalf("NewSession EnvironmentID = %q, want worker-a", got)
	}
}

func TestAssertSessionWorkspaceExistsAllowsOfflineRemoteAndRejectsMissingOrFile(t *testing.T) {
	ctx := context.Background()
	sessionDir := filepath.Join(t.TempDir(), "sessions")
	remoteCWD := "/srv/offline-project"

	mgr, err := session.CreateSessionManager(remoteCWD, sessionDir, session.NewSessionOptions{
		EnvironmentID: "ssh-offline",
		PathStyle:     env.PathStylePOSIX,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// 1. Acquire returns env.ErrOffline -> allowed so OpenProductionRuntime can open in fail-closed mode.
	if err := agentruntime.AssertSessionWorkspaceExists(ctx, mgr, fakeRuntimeEnvAcquirer{}, t.TempDir()); err != nil {
		t.Fatalf("AssertSessionWorkspaceExists on offline env = %v, want nil", err)
	}

	// 2. Acquire returns non-cancellation transport error (e.g. unreachable SSH host) -> allowed for fail-closed mode.
	unreachable := fakeRuntimeEnvAcquirer{
		errs: map[string]error{"ssh-offline": errors.New("dial tcp 192.0.2.1:22: i/o timeout")},
	}
	if err := agentruntime.AssertSessionWorkspaceExists(ctx, mgr, unreachable, t.TempDir()); err != nil {
		t.Fatalf("AssertSessionWorkspaceExists on unreachable env = %v, want nil", err)
	}

	// 3. Caller context cancellation MUST still propagate!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := agentruntime.AssertSessionWorkspaceExists(canceledCtx, mgr, fakeRuntimeEnvAcquirer{}, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("AssertSessionWorkspaceExists with canceled ctx = %v, want context.Canceled", err)
	}

	// 4. Online remote target whose path is a regular file (not a directory) -> MissingSessionCwdError!
	remoteFile := filepath.Join(t.TempDir(), "not-a-dir.txt")
	if err := os.WriteFile(remoteFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	drv := remoteOnlyDriver{
		id:    "ssh-online",
		style: env.PathStylePOSIX,
		inner: env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal, DefaultCWD: filepath.Dir(remoteFile)}),
	}
	mgrFile, err := session.CreateSessionManager(remoteFile, sessionDir, session.NewSessionOptions{
		EnvironmentID: "ssh-online",
		PathStyle:     env.PathStylePOSIX,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgrFile.Close()
	err = agentruntime.AssertSessionWorkspaceExists(ctx, mgrFile, fakeRuntimeEnvAcquirer{drivers: map[string]env.Driver{"ssh-online": drv}}, t.TempDir())
	var missing *agentruntime.MissingSessionCwdError
	if !errors.As(err, &missing) || missing.Issue.EnvironmentID != "ssh-online" {
		t.Fatalf("AssertSessionWorkspaceExists on remote regular file = %v, want MissingSessionCwdError", err)
	}
}

func TestRuntimeNewSessionCrossEnvResolvesTargetCWDAndBucket(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	localCWD := t.TempDir()
	localCWD2 := t.TempDir()
	ociDefaultCWD := "/srv/oci-app"

	localDir, err := session.SessionDirForAgentDir(localCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := session.CreateSessionManager(localCWD, localDir, session.NewSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}

	ociDriver := remoteOnlyDriver{
		id:         "oci",
		style:      env.PathStylePOSIX,
		defaultCWD: ociDefaultCWD,
		inner:      env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal, DefaultCWD: localCWD}),
	}
	localDriver := env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal, DefaultCWD: localCWD2})
	acquirer := fakeRuntimeEnvAcquirer{
		drivers: map[string]env.Driver{
			"oci":       ociDriver,
			env.LocalID: localDriver,
		},
	}

	modelRef, err := provider.NewModel(provider.ModelSpec{
		Provider: "scripted", API: "scripted", ID: "m1", Name: "m1", BaseURL: "https://example.invalid",
		Input: []provider.InputKind{provider.InputText}, ContextWindow: 128000, MaxTokens: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	scripted, err := provider.NewScriptedProvider(provider.ScriptedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, opts agentruntime.CreateOptions) (agentruntime.CreateResult, error) {
		sess, sErr := agent.NewSession(agent.SessionConfig{
			Provider:       scripted,
			SessionManager: opts.SessionManager,
			Model:          modelRef,
		})
		if sErr != nil {
			return agentruntime.CreateResult{}, sErr
		}
		return agentruntime.CreateResult{
			Session: sess,
			Services: &agentruntime.Services{
				CWD:           opts.CWD,
				EnvironmentID: opts.SessionManager.EnvironmentID(),
				AgentDir:      opts.AgentDir,
				Envs:          acquirer,
				Provider:      scripted,
			},
		}, nil
	}

	rt, err := agentruntime.Create(ctx, factory, agentruntime.InitialOptions{
		CWD:            localCWD,
		AgentDir:       agentDir,
		Envs:           acquirer,
		SessionManager: mgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Dispose(ctx)

	// Switch NewSession from local -> oci: MUST resolve oci's DefaultCWD and oci's bucket!
	if _, err := rt.NewSession(ctx, agentruntime.NewOptions{EnvironmentID: "oci"}); err != nil {
		t.Fatalf("NewSession(local -> oci): %v", err)
	}
	wantOCIDir, err := session.SessionDirForEnvAgentDir("oci", env.PathStylePOSIX, ociDefaultCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if gotEnv := rt.Session().EnvironmentID(); gotEnv != "oci" {
		t.Fatalf("NewSession(oci) EnvironmentID = %q, want oci", gotEnv)
	}
	if gotCWD := rt.CWD(); gotCWD != ociDefaultCWD {
		t.Fatalf("NewSession(oci) CWD = %q, want %q", gotCWD, ociDefaultCWD)
	}
	if gotDir := rt.Session().SessionManager().SessionDir(); gotDir != wantOCIDir {
		t.Fatalf("NewSession(oci) SessionDir = %q, want %q (must not reuse local dir %q)", gotDir, wantOCIDir, localDir)
	}

	// Switch NewSession from oci -> local: MUST resolve local's DefaultCWD and local's bucket!
	if _, err := rt.NewSession(ctx, agentruntime.NewOptions{EnvironmentID: env.LocalID}); err != nil {
		t.Fatalf("NewSession(oci -> local): %v", err)
	}
	wantLocalDir2, err := session.SessionDirForAgentDir(localCWD2, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if gotEnv := rt.Session().EnvironmentID(); gotEnv != env.LocalID {
		t.Fatalf("NewSession(local) EnvironmentID = %q, want local", gotEnv)
	}
	if gotCWD := rt.CWD(); gotCWD != localCWD2 {
		t.Fatalf("NewSession(local) CWD = %q, want %q", gotCWD, localCWD2)
	}
	if gotDir := rt.Session().SessionManager().SessionDir(); gotDir != wantLocalDir2 {
		t.Fatalf("NewSession(local) SessionDir = %q, want %q", gotDir, wantLocalDir2)
	}
}

func TestRuntimeImportFromJSONLUsesRemoteHeaderEnvironmentBucket(t *testing.T) {
	ctx := context.Background()
	agentDir := t.TempDir()
	localCWD := t.TempDir()
	localDir, err := session.SessionDirForAgentDir(localCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	localMgr, err := session.CreateSessionManager(localCWD, localDir, session.NewSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Create an external JSONL file whose header belongs to remote env "ssh-prod" at "/srv/remote-app".
	remoteCWD := "/srv/remote-app"
	exportDir := filepath.Join(t.TempDir(), "exports")
	remoteExport, err := session.CreateSessionManager(remoteCWD, exportDir, session.NewSessionOptions{
		EnvironmentID: "ssh-prod",
		PathStyle:     env.PathStylePOSIX,
	})
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := llm.NewUserTextMessage("remote imported question", time.Now())
	if _, err := remoteExport.AppendLLMMessage(ctx, u1); err != nil {
		t.Fatal(err)
	}
	txt, _ := llm.NewTextBlock("remote imported answer")
	usage, _ := llm.NewUsage(llm.UsageSpec{Input: 10, Output: 5})
	a1, _ := llm.NewAssistantTextMessage([]llm.TextBlock{txt}, llm.FinishStop, usage, time.Now(), llm.AssistantProvenance{API: "scripted", Provider: "scripted", Model: "m1"})
	if _, err := remoteExport.AppendLLMMessage(ctx, a1); err != nil {
		t.Fatal(err)
	}
	importFile, _ := remoteExport.SessionFile()
	if err := remoteExport.Close(); err != nil {
		t.Fatal(err)
	}

	// Acquirer has ssh-prod OFFLINE -> also validates importing a remote session whose env is currently offline!
	acquirer := fakeRuntimeEnvAcquirer{}

	modelRef, err := provider.NewModel(provider.ModelSpec{
		Provider: "scripted", API: "scripted", ID: "m1", Name: "m1", BaseURL: "https://example.invalid",
		Input: []provider.InputKind{provider.InputText}, ContextWindow: 128000, MaxTokens: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	scripted, err := provider.NewScriptedProvider(provider.ScriptedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, opts agentruntime.CreateOptions) (agentruntime.CreateResult, error) {
		sess, sErr := agent.NewSession(agent.SessionConfig{
			Provider:       scripted,
			SessionManager: opts.SessionManager,
			Model:          modelRef,
		})
		if sErr != nil {
			return agentruntime.CreateResult{}, sErr
		}
		return agentruntime.CreateResult{
			Session: sess,
			Services: &agentruntime.Services{
				CWD:           opts.CWD,
				EnvironmentID: opts.SessionManager.EnvironmentID(),
				AgentDir:      opts.AgentDir,
				Envs:          acquirer,
				Provider:      scripted,
			},
		}, nil
	}

	rt, err := agentruntime.Create(ctx, factory, agentruntime.InitialOptions{
		CWD:            localCWD,
		AgentDir:       agentDir,
		Envs:           acquirer,
		SessionManager: localMgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Dispose(ctx)

	res, err := rt.ImportFromJSONL(ctx, importFile, "")
	if err != nil || res.Cancelled {
		t.Fatalf("ImportFromJSONL(remote) = (%+v, %v)", res, err)
	}

	wantRemoteDir, err := session.SessionDirForEnvAgentDir("ssh-prod", env.PathStylePOSIX, remoteCWD, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if gotEnv := rt.Session().EnvironmentID(); gotEnv != "ssh-prod" {
		t.Fatalf("imported EnvironmentID = %q, want ssh-prod", gotEnv)
	}
	if gotCWD := rt.CWD(); gotCWD != remoteCWD {
		t.Fatalf("imported CWD = %q, want %q", gotCWD, remoteCWD)
	}
	gotDir := rt.Session().SessionManager().SessionDir()
	if gotDir != wantRemoteDir {
		t.Fatalf("imported SessionDir = %q, want %q (must not dump remote session into local bucket %q)", gotDir, wantRemoteDir, localDir)
	}
	gotFile, ok := rt.Session().SessionManager().SessionFile()
	if !ok || filepath.Dir(gotFile) != wantRemoteDir {
		t.Fatalf("imported SessionFile = (%q, %v), want under %q", gotFile, ok, wantRemoteDir)
	}
	if msgs := rt.Session().SessionManager().BuildContext().Messages(); len(msgs) != 2 {
		t.Fatalf("imported messages = %d, want 2", len(msgs))
	}
}
