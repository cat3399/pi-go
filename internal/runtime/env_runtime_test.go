package agentruntime_test

import (
	"context"
	"errors"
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
}

func (a fakeRuntimeEnvAcquirer) Acquire(_ context.Context, id string) (env.Driver, error) {
	d, ok := a.drivers[env.NormalizeID(id)]
	if !ok {
		return nil, env.ErrOffline
	}
	return d, nil
}

type remoteOnlyDriver struct {
	id    string
	style env.PathStyle
	inner *env.LocalDriver
}

func (d remoteOnlyDriver) ID() string           { return d.id }
func (d remoteOnlyDriver) Kind() env.DriverKind { return env.DriverWorker }
func (d remoteOnlyDriver) SnapshotInfo() env.Info {
	return env.Info{ID: d.id, Driver: env.DriverWorker, PathStyle: d.style, Status: env.StatusOnline}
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
