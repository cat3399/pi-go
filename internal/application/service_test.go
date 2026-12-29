package application

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/app"
	agentruntime "github.com/cat3399/pi-go/internal/runtime"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/testenv"
)

func TestServiceOwnsSurfaceNeutralPathsAndLifecycle(t *testing.T) {
	cwd := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), "agent")
	service, err := NewService(ServiceOptions{
		Context: context.Background(),
		Production: app.ProductionConfig{
			WorkingDir: cwd,
			AgentDir:   agentDir,
		},
		DisableReaper: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if service.DefaultCWD() != cwd || service.AgentDir() != agentDir {
		t.Fatalf("paths = %q, %q", service.DefaultCWD(), service.AgentDir())
	}
	values, err := service.ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 0 {
		t.Fatalf("sessions = %#v", values)
	}
	found, err := service.SessionExists("not-present")
	if err != nil || found {
		t.Fatalf("SessionExists = %v, %v", found, err)
	}
	if err := service.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := service.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestServiceRejectsIncompleteModelSelectionBeforeOpeningRuntime(t *testing.T) {
	cwd := t.TempDir()
	service, err := NewService(ServiceOptions{
		Production: app.ProductionConfig{WorkingDir: cwd, AgentDir: filepath.Join(t.TempDir(), "agent")},
		OpenRuntime: func(context.Context, app.ProductionConfig, app.ProductionRuntimeOptions) (*agentruntime.Runtime, error) {
			t.Fatal("runtime opener must not be called")
			return nil, nil
		},
		DisableReaper: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close(context.Background()) })
	if _, err := service.NewSession(context.Background(), NewSessionOptions{CWD: cwd, Provider: "only-provider"}); err == nil {
		t.Fatal("incomplete model selection was accepted")
	}
}

func durableServiceHistory(t *testing.T, cwd, dir, id string) string {
	t.Helper()
	path, err := session.SessionDirForAgentDir(cwd, dir)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := session.CreateSessionManager(cwd, path, session.NewSessionOptions{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	appendCatalogMessage(t, manager, "question", time.Now(), false)
	appendCatalogMessage(t, manager, "answer", time.Now(), true)
	file, ok := manager.SessionFile()
	if !ok {
		t.Fatal("expected a session file")
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestServiceRejectsOpenCompletingAfterClose(t *testing.T) {
	cwd, dir := t.TempDir(), testenv.AgentDir(t)
	durableServiceHistory(t, cwd, dir, "late-open")
	s := projectTestService(t, cwd, dir)
	original := s.openRuntime
	started, finish := make(chan struct{}), make(chan struct{})
	s.openRuntime = func(ctx context.Context, cfg app.ProductionConfig, opts app.ProductionRuntimeOptions) (*agentruntime.Runtime, error) {
		rt, err := original(ctx, cfg, opts)
		if err == nil {
			close(started)
			<-finish
		}
		return rt, err
	}
	done := make(chan error, 1)
	go func() { _, err := s.Dispatch(t.Context(), "late-open", GetStateCommand{}); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("open failed too early: %v", err)
	}
	err := s.Close(t.Context())
	close(finish)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("late open: %v", err)
	}
	if len(s.sessions) != 0 || len(s.opening) != 0 {
		t.Fatal("late runtime still registered")
	}
	// The discarded runtime must have released the writer.
	other := projectTestService(t, cwd, dir)
	if _, err := other.Dispatch(t.Context(), "late-open", GetStateCommand{}); err != nil {
		t.Fatal(err)
	}
}

func TestServiceReopensSourceAfterFailedImportBinding(t *testing.T) {
	cwd, dir := t.TempDir(), testenv.AgentDir(t)
	durableServiceHistory(t, cwd, dir, "source")
	imported := durableServiceHistory(t, cwd, t.TempDir(), "target")
	s := projectTestService(t, cwd, dir)
	m, err := s.open(t.Context(), "source")
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("injected rebind failure")
	m.session.Runtime().SetRebindSession(func(context.Context, *agent.AgentSession) error { return failure })
	if _, err = s.ImportSession(t.Context(), "source", imported, ""); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, active := s.active("source"); active {
		t.Fatal("closed source still registered")
	}
	result, err := s.Dispatch(t.Context(), "source", GetStateCommand{})
	if err != nil || result.(GetStateResult).State.SessionID != "source" {
		t.Fatalf("reopen: %v", err)
	}
}
