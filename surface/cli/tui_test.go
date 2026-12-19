package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
)

type stubTUISessionPreparer struct {
	defaultCWD    string
	newSessionArg *application.NewSessionOptions
	dispatched    []struct {
		sessionID string
		command   application.Command
	}
	switchResult application.SwitchEnvironmentResult
}

func (s *stubTUISessionPreparer) DefaultCWD() string { return s.defaultCWD }

func (s *stubTUISessionPreparer) NewSession(_ context.Context, opts application.NewSessionOptions) (application.State, error) {
	copyOpts := opts
	s.newSessionArg = &copyOpts
	return application.State{
		SessionID:           "new-session-1",
		EnvironmentID:       opts.EnvironmentID,
		CWD:                 opts.CWD,
		ActiveEnvironmentID: opts.EnvironmentID,
		ActiveCWD:           opts.CWD,
	}, nil
}

func (s *stubTUISessionPreparer) Dispatch(_ context.Context, sessionID string, command application.Command) (application.CommandResult, error) {
	s.dispatched = append(s.dispatched, struct {
		sessionID string
		command   application.Command
	}{sessionID: sessionID, command: command})
	if _, ok := command.(application.SwitchEnvironmentCommand); ok {
		if s.switchResult.Result.State != "" {
			return s.switchResult, nil
		}
		return application.SwitchEnvironmentResult{Result: agent.EnvironmentChangeResult{State: "completed"}}, nil
	}
	return application.SetModelResult{}, nil
}

func TestTUIEnvFlagParsingAndSessionPreparation(t *testing.T) {
	ctx := context.Background()

	// 1. Remote --env with remote --cwd does NOT pollute host production.WorkingDir and does NOT fall back to DefaultCWD.
	var stderr bytes.Buffer
	opts, exitCode, done := parseTUILaunchOptions("pi-go", app.ProductionConfig{}, []string{
		"--env", "prod-ssh",
		"--cwd", "/nonexistent-remote/srv/app",
	}, &stderr)
	if done || exitCode != 0 {
		t.Fatalf("parseTUILaunchOptions remote: done=%v exitCode=%d stderr=%s", done, exitCode, stderr.String())
	}
	if opts.production.WorkingDir != "" {
		t.Fatalf("remote --cwd polluted production.WorkingDir = %q, want empty", opts.production.WorkingDir)
	}
	prep := &stubTUISessionPreparer{defaultCWD: "/host/default"}
	sessID, err := prepareTUISession(ctx, prep, opts)
	if err != nil {
		t.Fatalf("prepareTUISession remote: %v", err)
	}
	if sessID != "new-session-1" || prep.newSessionArg == nil {
		t.Fatalf("unexpected session result: id=%q arg=%+v", sessID, prep.newSessionArg)
	}
	if prep.newSessionArg.EnvironmentID != "prod-ssh" || prep.newSessionArg.CWD != "/nonexistent-remote/srv/app" {
		t.Fatalf("NewSessionOptions = %+v", prep.newSessionArg)
	}

	// 2. Remote --env WITHOUT --cwd leaves CWD empty (never falls back to host DefaultCWD).
	stderr.Reset()
	opts, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{}, []string{"--env", "prod-ssh"}, &stderr)
	if done || exitCode != 0 {
		t.Fatalf("parseTUILaunchOptions remote no cwd: done=%v exitCode=%d stderr=%s", done, exitCode, stderr.String())
	}
	prep = &stubTUISessionPreparer{defaultCWD: "/host/default"}
	if _, err := prepareTUISession(ctx, prep, opts); err != nil {
		t.Fatalf("prepareTUISession remote no cwd: %v", err)
	}
	if prep.newSessionArg.EnvironmentID != "prod-ssh" || prep.newSessionArg.CWD != "" {
		t.Fatalf("remote NewSessionOptions without --cwd = %+v, want empty CWD", prep.newSessionArg)
	}

	// 3. Default local session falls back to DefaultCWD.
	stderr.Reset()
	opts, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{}, nil, &stderr)
	if done || exitCode != 0 {
		t.Fatalf("parseTUILaunchOptions local default: done=%v exitCode=%d stderr=%s", done, exitCode, stderr.String())
	}
	prep = &stubTUISessionPreparer{defaultCWD: "/host/default"}
	if _, err := prepareTUISession(ctx, prep, opts); err != nil {
		t.Fatalf("prepareTUISession local default: %v", err)
	}
	if prep.newSessionArg.EnvironmentID != env.LocalID || prep.newSessionArg.CWD != "/host/default" {
		t.Fatalf("local default NewSessionOptions = %+v", prep.newSessionArg)
	}

	// 4. Local with explicit --cwd sets production.WorkingDir and passes CWD.
	stderr.Reset()
	opts, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{}, []string{"--cwd", "/host/project"}, &stderr)
	if done || exitCode != 0 {
		t.Fatalf("parseTUILaunchOptions local cwd: done=%v exitCode=%d stderr=%s", done, exitCode, stderr.String())
	}
	if opts.production.WorkingDir != "/host/project" {
		t.Fatalf("local WorkingDir = %q, want /host/project", opts.production.WorkingDir)
	}
	prep = &stubTUISessionPreparer{defaultCWD: "/host/project"}
	if _, err := prepareTUISession(ctx, prep, opts); err != nil {
		t.Fatalf("prepareTUISession local cwd: %v", err)
	}
	if prep.newSessionArg.EnvironmentID != env.LocalID || prep.newSessionArg.CWD != "/host/project" {
		t.Fatalf("local explicit cwd NewSessionOptions = %+v", prep.newSessionArg)
	}

	// 5. Existing session with explicit --env dispatches SwitchEnvironmentCommand without polluting host WorkingDir.
	stderr.Reset()
	opts, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{}, []string{
		"--session", "existing-1",
		"--env", "worker-gpu",
		"--cwd", "/ml/run",
	}, &stderr)
	if done || exitCode != 0 {
		t.Fatalf("parseTUILaunchOptions existing session: done=%v exitCode=%d stderr=%s", done, exitCode, stderr.String())
	}
	if opts.production.WorkingDir != "" {
		t.Fatalf("existing remote WorkingDir = %q, want empty", opts.production.WorkingDir)
	}
	prep = &stubTUISessionPreparer{defaultCWD: "/host/default"}
	sessID, err = prepareTUISession(ctx, prep, opts)
	if err != nil {
		t.Fatalf("prepareTUISession existing session: %v", err)
	}
	if sessID != "existing-1" || prep.newSessionArg != nil {
		t.Fatalf("existing session unexpectedly created new session: id=%q arg=%+v", sessID, prep.newSessionArg)
	}
	if len(prep.dispatched) != 1 {
		t.Fatalf("dispatched count = %d, want 1", len(prep.dispatched))
	}
	sw, ok := prep.dispatched[0].command.(application.SwitchEnvironmentCommand)
	if !ok || prep.dispatched[0].sessionID != "existing-1" || sw.EnvironmentID != "worker-gpu" || sw.CWD != "/ml/run" {
		t.Fatalf("dispatched command = %#v", prep.dispatched[0])
	}

	// 6. Existing session WITHOUT --env does NOT dispatch SwitchEnvironmentCommand
	// and does NOT mutate production.WorkingDir even if --cwd is passed.
	stderr.Reset()
	opts, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{WorkingDir: "/host/base"}, []string{
		"--session", "existing-2",
		"--cwd", "/host/override-ignored",
	}, &stderr)
	if done || exitCode != 0 {
		t.Fatalf("parseTUILaunchOptions existing no env: done=%v exitCode=%d stderr=%s", done, exitCode, stderr.String())
	}
	if opts.production.WorkingDir != "/host/base" {
		t.Fatalf("existing session --cwd without --env mutated production.WorkingDir = %q, want /host/base", opts.production.WorkingDir)
	}
	prep = &stubTUISessionPreparer{defaultCWD: "/host/base"}
	if _, err := prepareTUISession(ctx, prep, opts); err != nil {
		t.Fatalf("prepareTUISession existing no env: %v", err)
	}
	if len(prep.dispatched) != 0 {
		t.Fatalf("expected zero dispatched commands without --env, got %#v", prep.dispatched)
	}

	// 6b. Existing session WITH --env local and --cwd leaves production.WorkingDir untouched
	// while still dispatching SwitchEnvironmentCommand(local, cwd).
	stderr.Reset()
	opts, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{WorkingDir: "/host/base"}, []string{
		"--session", "existing-2b",
		"--env", "local",
		"--cwd", "/host/switch-target",
	}, &stderr)
	if done || exitCode != 0 {
		t.Fatalf("parseTUILaunchOptions existing local env: done=%v exitCode=%d stderr=%s", done, exitCode, stderr.String())
	}
	if opts.production.WorkingDir != "/host/base" {
		t.Fatalf("existing session --env local --cwd mutated production.WorkingDir = %q, want /host/base", opts.production.WorkingDir)
	}
	prep = &stubTUISessionPreparer{defaultCWD: "/host/base"}
	if _, err := prepareTUISession(ctx, prep, opts); err != nil {
		t.Fatalf("prepareTUISession existing local env: %v", err)
	}
	if len(prep.dispatched) != 1 {
		t.Fatalf("dispatched count = %d, want 1", len(prep.dispatched))
	}
	if sw, ok := prep.dispatched[0].command.(application.SwitchEnvironmentCommand); !ok || sw.EnvironmentID != env.LocalID || sw.CWD != "/host/switch-target" {
		t.Fatalf("dispatched command = %#v", prep.dispatched[0])
	}

	// 7. Failed SwitchEnvironmentResult surfaces error.
	stderr.Reset()
	opts, _, _ = parseTUILaunchOptions("pi-go", app.ProductionConfig{}, []string{"--session", "existing-3", "--env", "offline-box"}, &stderr)
	prep = &stubTUISessionPreparer{
		defaultCWD: "/host/default",
		switchResult: application.SwitchEnvironmentResult{
			Result: agent.EnvironmentChangeResult{State: "failed", EnvironmentID: "offline-box", Error: "worker disconnected"},
		},
	}
	if _, err := prepareTUISession(ctx, prep, opts); err == nil || !strings.Contains(err.Error(), "worker disconnected") {
		t.Fatalf("expected switch failure error, got %v", err)
	}

	// 8. Invalid --env ID is rejected with exit code 2.
	stderr.Reset()
	_, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{}, []string{"--env", "../bad"}, &stderr)
	if !done || exitCode != 2 {
		t.Fatalf("invalid --env: done=%v exitCode=%d, want true/2", done, exitCode)
	}

	// 9. --help advertises --env.
	stderr.Reset()
	_, exitCode, done = parseTUILaunchOptions("pi-go", app.ProductionConfig{}, []string{"--help"}, &stderr)
	if !done || exitCode != 0 || !strings.Contains(stderr.String(), "-env") {
		t.Fatalf("--help output: done=%v exitCode=%d stderr=%q", done, exitCode, stderr.String())
	}
}
