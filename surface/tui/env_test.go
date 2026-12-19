package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

type envSwitchRecordingAPI struct {
	modelTestAPI
	envs       []env.Info
	dispatched []application.Command
	switchRes  agent.EnvironmentChangeResult
	switchErr  error
	liveState  application.State
	liveActive bool
}

func (a *envSwitchRecordingAPI) ListEnvironments() []env.Info {
	return append([]env.Info(nil), a.envs...)
}

func (a *envSwitchRecordingAPI) GetEnvironment(id string) (env.Info, bool) {
	for _, info := range a.envs {
		if info.ID == id {
			return info, true
		}
	}
	return env.Info{}, false
}

func (a *envSwitchRecordingAPI) Dispatch(_ context.Context, _ string, command application.Command) (application.CommandResult, error) {
	a.dispatched = append(a.dispatched, command)
	switch command.(type) {
	case application.SwitchEnvironmentCommand:
		if a.switchErr != nil {
			return nil, a.switchErr
		}
		return application.SwitchEnvironmentResult{Result: a.switchRes}, nil
	default:
		return nil, application.ErrInvalidCommand
	}
}

func (a *envSwitchRecordingAPI) LiveState(_ string) (application.State, bool, error) {
	return a.liveState, a.liveActive, nil
}

func TestEnvSlashCommandListsEnvironmentsAndActiveContext(t *testing.T) {
	api := &envSwitchRecordingAPI{
		envs: []env.Info{
			{ID: "local", Driver: env.DriverLocal, Status: env.StatusOnline, DefaultCWD: "/workspace"},
			{ID: "prod-ssh", Driver: env.DriverSSH, Status: env.StatusReady, DefaultCWD: "/srv/app", Description: "Production server"},
			{ID: "gpu-worker", Driver: env.DriverWorker, Status: env.StatusOffline, DefaultCWD: "/ml/work", Description: "Remote GPU"},
			{ID: "broken-docker", Driver: env.DriverDocker, Status: env.StatusError, LastError: "daemon unreachable"},
		},
	}
	model := newModelWithAPIForTest(t, api)
	model.state.ActiveEnvironmentID = "prod-ssh"
	model.state.ActiveCWD = "/srv/app/api"
	model.width, model.height = 120, 24
	model.composer.SetWidth(120)

	model.composer.SetDraft("/env", nil)
	if cmd := model.submit(false); cmd != nil {
		t.Fatalf("/env list unexpectedly returned async command: %v", cmd)
	}
	if model.composer.Value() != "" {
		t.Fatalf("composer not cleared after /env: %q", model.composer.Value())
	}

	view := StripTerminalSequences(model.View().Content)
	for _, want := range []string{
		"Environments",
		"active: prod-ssh (cwd: /srv/app/api)",
		"local",
		"status=online",
		"prod-ssh",
		"driver=ssh",
		"status=ready (on-demand)",
		"defaultCwd=/srv/app",
		"description=Production server",
		"gpu-worker",
		"driver=worker",
		"status=offline",
		"broken-docker",
		"driver=docker",
		"status=error",
		"error=daemon unreachable",
		"[env:prod-ssh]",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("/env view missing %q:\n%s", want, view)
		}
	}
}

func TestEnvSlashCommandDispatchesSwitchAndHandlesCompletedAcceptedAndError(t *testing.T) {
	api := &envSwitchRecordingAPI{
		envs: []env.Info{
			{ID: "local", Driver: env.DriverLocal, Status: env.StatusOnline},
			{ID: "prod-ssh", Driver: env.DriverSSH, Status: env.StatusReady, DefaultCWD: "/srv/app"},
		},
		switchRes: agent.EnvironmentChangeResult{
			State:         "completed",
			EnvironmentID: "prod-ssh",
			CWD:           "/srv/app/sub",
		},
	}
	model := newModelWithAPIForTest(t, api)
	model.width, model.height = 100, 20
	model.composer.SetWidth(100)

	// 1. Dispatch /env prod-ssh /srv/app/sub -> completed (status updates; no duplicate local transcript card).
	model.composer.SetDraft("/env prod-ssh /srv/app/sub", nil)
	cmd := model.submit(false)
	if cmd == nil {
		t.Fatal("/env prod-ssh did not dispatch a command")
	}
	msg, ok := cmd().(commandFinishedMsg)
	if !ok {
		t.Fatalf("unexpected message type: %T", msg)
	}
	if len(api.dispatched) != 1 {
		t.Fatalf("dispatched count = %d, want 1", len(api.dispatched))
	}
	switchCmd, ok := api.dispatched[0].(application.SwitchEnvironmentCommand)
	if !ok || switchCmd.EnvironmentID != "prod-ssh" || switchCmd.CWD != "/srv/app/sub" {
		t.Fatalf("dispatched command = %#v", api.dispatched[0])
	}
	model.handleCommandFinished(msg)
	if model.state.ActiveEnvironmentID != "prod-ssh" || model.state.ActiveCWD != "/srv/app/sub" {
		t.Fatalf("state after switch = (%q, %q)", model.state.ActiveEnvironmentID, model.state.ActiveCWD)
	}
	if model.status.level != statusSuccess || !strings.Contains(model.status.text, "Active environment switched to prod-ssh (/srv/app/sub)") {
		t.Fatalf("unexpected status after completed switch: %+v", model.status)
	}
	if model.transcript.Len() != 0 {
		t.Fatalf("completed switch unexpectedly appended local transcript notice (items=%d); persisted EntryAppendedEvent should render the sole card", model.transcript.Len())
	}

	// Authoritative persisted EnvironmentChange entry produces exactly ONE transcript card.
	mgr, err := session.InMemorySessionManager(t.TempDir(), session.NewSessionOptions{ID: "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := mgr.AppendEnvironmentChangeContext(context.Background(), "prod-ssh", "/srv/app/sub", env.PathStylePOSIX)
	if err != nil {
		t.Fatal(err)
	}
	model.applyApplicationEvent(application.Event{
		Sequence:  8,
		SessionID: "session-1",
		Value:     application.AgentSessionEvent{Event: agent.EntryAppendedEvent{Entry: entry}},
	})
	if model.transcript.Len() != 1 {
		t.Fatalf("transcript item count after completed switch + EntryAppendedEvent = %d, want 1", model.transcript.Len())
	}
	view := StripTerminalSequences(model.View().Content)
	if !strings.Contains(view, "[env:prod-ssh]") || !strings.Contains(view, "Switched active environment to prod-ssh (/srv/app/sub)") {
		t.Fatalf("view after completed switch:\n%s", view)
	}

	// 2. Dispatch /env local while busy -> accepted (queued for next turn; local notice appended).
	api.switchRes = agent.EnvironmentChangeResult{
		State:         "accepted",
		EnvironmentID: "local",
		CWD:           "/workspace",
	}
	model.composer.SetDraft("/env local /workspace", nil)
	cmd = model.submit(false)
	msg = cmd().(commandFinishedMsg)
	model.handleCommandFinished(msg)
	if model.status.level != statusInfo || !strings.Contains(model.status.text, "queued for next turn") {
		t.Fatalf("unexpected status after accepted switch: %+v", model.status)
	}
	if model.transcript.Len() != 2 {
		t.Fatalf("transcript item count after accepted switch = %d, want 2", model.transcript.Len())
	}

	// 3. Dispatch /env offline-box -> error displayed in status and transcript.
	api.switchErr = errors.New("env: offline: worker is disconnected")
	model.composer.SetDraft("/env offline-box", nil)
	cmd = model.submit(false)
	msg = cmd().(commandFinishedMsg)
	model.handleCommandFinished(msg)
	if model.status.level != statusError || !strings.Contains(model.status.text, "worker is disconnected") {
		t.Fatalf("unexpected status after failed switch: %+v", model.status)
	}
	if model.transcript.Len() != 3 {
		t.Fatalf("transcript item count after failed switch = %d, want 3", model.transcript.Len())
	}
	errView := StripTerminalSequences(model.View().Content)
	if !strings.Contains(errView, "worker is disconnected") {
		t.Fatalf("error missing from transcript view:\n%s", errView)
	}
}

func TestEnvironmentChangeEntryUpdatesStateAndRendersTranscript(t *testing.T) {
	mgr, err := session.InMemorySessionManager(t.TempDir(), session.NewSessionOptions{ID: "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := mgr.AppendEnvironmentChangeContext(context.Background(), "docker-build", "/src/app", env.PathStylePOSIX)
	if err != nil {
		t.Fatal(err)
	}

	api := &envSwitchRecordingAPI{
		envs: []env.Info{
			{ID: "local", Driver: env.DriverLocal, Status: env.StatusOnline},
			{ID: "docker-build", Driver: env.DriverDocker, Status: env.StatusReady},
		},
	}
	model := newModelWithAPIForTest(t, api)
	model.width, model.height = 100, 18
	model.composer.SetWidth(100)

	cmds := model.applyApplicationEvent(application.Event{
		Sequence:  8,
		SessionID: "session-1",
		Value: application.AgentSessionEvent{
			Event: agent.EntryAppendedEvent{Entry: entry},
		},
	})
	if len(cmds) == 0 {
		t.Fatal("expected state refresh command on EntryAppendedEvent")
	}
	if model.state.ActiveEnvironmentID != "docker-build" || model.state.ActiveCWD != "/src/app" {
		t.Fatalf("state after EntryAppendedEvent = (%q, %q)", model.state.ActiveEnvironmentID, model.state.ActiveCWD)
	}
	view := StripTerminalSequences(model.View().Content)
	if !strings.Contains(view, "[env:docker-build]") || !strings.Contains(view, "Switched active environment to docker-build (/src/app)") {
		t.Fatalf("view after environment change entry:\n%s", view)
	}
}

func TestEnvironmentChangedEventRefreshesSlashPaletteCompletions(t *testing.T) {
	api := &envListTestAPI{
		envs: []env.Info{{ID: "local", Driver: env.DriverLocal, Status: env.StatusOnline}},
	}
	model := newModelWithAPIForTest(t, api)
	model.composer.SetDraft("/env ", nil)
	model.updateSlashPalette()
	if len(model.slashPalette.matches) != 1 {
		t.Fatalf("initial env matches = %#v", model.slashPalette.matches)
	}

	api.envs = append(api.envs, env.Info{
		ID: "new-worker", Driver: env.DriverWorker, Status: env.StatusOnline,
	})
	model.applyApplicationEvent(application.Event{
		Sequence: 9,
		Value: application.EnvironmentChangedEvent{
			Change: env.EventStatusChanged,
			EnvID:  "new-worker",
			Info:   api.envs[1],
		},
	})
	if len(model.slashPalette.matches) != 2 {
		t.Fatalf("env matches after EnvironmentChangedEvent = %#v", model.slashPalette.matches)
	}
}

type remoteSessionTUIAPI struct {
	modelTestAPI
	defaultCWD      string
	snapshot        application.SessionSnapshot
	liveState       application.State
	onSubscribe     func()
	uiSettingsCWDs  []string
	setThemeCWDs    []string
	listModelsCWDs  []string
	listProvCWDs    []string
	fileIndexEnvIDs []string
	fileIndexCWDs   []string
	fileIndexQuery  []string
}

func (a *remoteSessionTUIAPI) DefaultCWD() string { return a.defaultCWD }

func (a *remoteSessionTUIAPI) LiveState(string) (application.State, bool, error) {
	return a.liveState, true, nil
}

func (a *remoteSessionTUIAPI) SnapshotSession(string, string) (application.SessionSnapshot, error) {
	return a.snapshot, nil
}

func (a *remoteSessionTUIAPI) SubscribeEvents(uint64) (*application.EventSubscription, error) {
	if a.onSubscribe != nil {
		a.onSubscribe()
	}
	return nil, errors.New("test stop")
}

func (a *remoteSessionTUIAPI) Dispatch(_ context.Context, _ string, command application.Command) (application.CommandResult, error) {
	if _, ok := command.(application.GetCommandsCommand); ok {
		return application.GetCommandsResult{}, nil
	}
	return nil, application.ErrInvalidCommand
}

func assertHostDirExists(cwd string) error {
	info, err := os.Stat(cwd)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}
	return nil
}

func (a *remoteSessionTUIAPI) GetUISettings(_ context.Context, cwd string) (application.UISettings, error) {
	a.uiSettingsCWDs = append(a.uiSettingsCWDs, cwd)
	if err := assertHostDirExists(cwd); err != nil {
		return application.UISettings{}, err
	}
	return application.UISettings{Theme: ThemeDark}, nil
}

func (a *remoteSessionTUIAPI) SetTheme(_ context.Context, cwd, theme string) (application.UISettings, error) {
	a.setThemeCWDs = append(a.setThemeCWDs, cwd)
	if err := assertHostDirExists(cwd); err != nil {
		return application.UISettings{}, err
	}
	return application.UISettings{Theme: theme}, nil
}

func (a *remoteSessionTUIAPI) ListModels(_ context.Context, cwd string) (application.ModelsSnapshot, error) {
	a.listModelsCWDs = append(a.listModelsCWDs, cwd)
	if err := assertHostDirExists(cwd); err != nil {
		return application.ModelsSnapshot{}, err
	}
	return application.ModelsSnapshot{
		Models: []application.AvailableModel{{Provider: "openai", ID: "gpt-5", Name: "GPT-5"}},
	}, nil
}

func (a *remoteSessionTUIAPI) ListModelProviders(_ context.Context, cwd string) ([]application.ProviderAuthInfo, error) {
	a.listProvCWDs = append(a.listProvCWDs, cwd)
	if err := assertHostDirExists(cwd); err != nil {
		return nil, err
	}
	return []application.ProviderAuthInfo{{ID: "openai", Name: "OpenAI", SupportsAPIKey: true}}, nil
}

func (a *remoteSessionTUIAPI) QueryFileIndex(_ context.Context, envID, cwd, query string) (application.FileIndexResult, error) {
	a.fileIndexEnvIDs = append(a.fileIndexEnvIDs, envID)
	a.fileIndexCWDs = append(a.fileIndexCWDs, cwd)
	a.fileIndexQuery = append(a.fileIndexQuery, query)
	return application.FileIndexResult{
		HasQuery: true,
		Matches:  []application.FileIndexEntry{{Path: "srv/main.go"}},
	}, nil
}

func TestRemoteSessionTUIStartupSettingsModelLoginAndFileCompletion(t *testing.T) {
	hostDir := t.TempDir()
	remoteCWD := "/nonexistent-remote-only-host-path/srv/app"
	state := application.State{
		SessionID:           "remote-session-1",
		EnvironmentID:       "prod-ssh",
		CWD:                 remoteCWD,
		ActiveEnvironmentID: "prod-ssh",
		ActiveCWD:           remoteCWD,
		Phase:               agent.PhaseIdle,
	}
	snapshot := application.SessionSnapshot{
		Revision:            1,
		SessionID:           "remote-session-1",
		Info:                application.SessionInfo{ID: "remote-session-1", EnvironmentID: "prod-ssh", CWD: remoteCWD},
		ActiveEnvironmentID: "prod-ssh",
		ActiveCWD:           remoteCWD,
		LiveState:           &state,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	api := &remoteSessionTUIAPI{
		defaultCWD:  hostDir,
		snapshot:    snapshot,
		liveState:   state,
		onSubscribe: cancel,
	}

	// 1. TUI startup (Run) loads UISettings using Core host DefaultCWD(), never remote CWD.
	err := Run(ctx, Options{
		Application: api,
		SessionID:   "remote-session-1",
		ScreenMode:  ScreenInline,
		Input:       bytes.NewReader(nil),
		Output:      io.Discard,
		Environment: []string{"TERM=dumb"},
	})
	if err != nil && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "program was killed") {
		t.Fatalf("Run(remote session) failed during startup: %v", err)
	}
	if len(api.uiSettingsCWDs) != 1 || api.uiSettingsCWDs[0] != hostDir {
		t.Fatalf("GetUISettings cwds = %#v, want [%q]", api.uiSettingsCWDs, hostDir)
	}

	// Build model directly to exercise /settings, /model, /login, and @ file completion.
	model, err := newModel(context.Background(), Options{
		Application:  api,
		SessionID:    "remote-session-1",
		ScreenMode:   ScreenFull,
		ThemeSetting: ThemeDark,
		Theme:        DefaultTheme(),
	}, snapshot)
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	defer model.Close()
	_ = model.composer.Init()

	// 2. /settings theme change uses host DefaultCWD().
	_ = model.openSettingsSelector()
	model.selector.SelectKey(settingTheme)
	themeCmd := model.applySelectorSelection()
	if themeCmd == nil {
		t.Fatal("theme selection did not return command")
	}
	themeMsg, ok := themeCmd().(themeChangedMsg)
	if !ok || themeMsg.err != nil {
		t.Fatalf("themeChangedMsg = %#v", themeMsg)
	}
	if len(api.setThemeCWDs) != 1 || api.setThemeCWDs[0] != hostDir {
		t.Fatalf("SetTheme cwds = %#v, want [%q]", api.setThemeCWDs, hostDir)
	}
	_ = model.closeSelector()

	// 3. /model uses host DefaultCWD().
	modelCmd := selectorCommandAt(t, model.openModelSelector(""), 1)
	modelLoaded, ok := modelCmd().(selectorLoadedMsg)
	if !ok || modelLoaded.err != nil || len(modelLoaded.models.Models) != 1 {
		t.Fatalf("model selector load = %#v", modelLoaded)
	}
	if len(api.listModelsCWDs) != 1 || api.listModelsCWDs[0] != hostDir {
		t.Fatalf("ListModels cwds = %#v, want [%q]", api.listModelsCWDs, hostDir)
	}
	_ = model.closeSelector()

	// 4. /login uses host DefaultCWD().
	loginCmd := selectorCommandAt(t, model.openLoginSelector(""), 1)
	loginLoaded, ok := loginCmd().(selectorLoadedMsg)
	if !ok || loginLoaded.err != nil || len(loginLoaded.providers) != 1 {
		t.Fatalf("login selector load = %#v", loginLoaded)
	}
	if len(api.listProvCWDs) != 1 || api.listProvCWDs[0] != hostDir {
		t.Fatalf("ListModelProviders cwds = %#v, want [%q]", api.listProvCWDs, hostDir)
	}
	_ = model.closeSelector()

	// 5. @ file completion uses QueryFileIndex with live (activeEnvID, activeCWD).
	model.composer.SetDraft("check @main", nil)
	fcCmd := model.refreshFileCompletion()
	if fcCmd == nil {
		t.Fatal("@ completion did not start")
	}
	fcMsg, ok := fcCmd().(fileCompletionsLoadedMsg)
	if !ok || fcMsg.err != nil {
		t.Fatalf("fileCompletionsLoadedMsg = %#v", fcMsg)
	}
	if len(api.fileIndexEnvIDs) != 1 || api.fileIndexEnvIDs[0] != "prod-ssh" || api.fileIndexCWDs[0] != remoteCWD || api.fileIndexQuery[0] != "main" {
		t.Fatalf("QueryFileIndex args = env:%v cwd:%v query:%v", api.fileIndexEnvIDs, api.fileIndexCWDs, api.fileIndexQuery)
	}

	// 6. After switching active environment, @ file completion tracks the live switched (activeEnvID, activeCWD).
	model.state.ActiveEnvironmentID = "docker-build"
	model.state.ActiveCWD = "/nonexistent-container/work"
	model.composer.SetDraft("check @pkg", nil)
	fcCmd2 := model.refreshFileCompletion()
	if fcCmd2 == nil {
		t.Fatal("@ completion after env switch did not start")
	}
	fcMsg2, ok := fcCmd2().(fileCompletionsLoadedMsg)
	if !ok || fcMsg2.err != nil {
		t.Fatalf("fileCompletionsLoadedMsg(switched) = %#v", fcMsg2)
	}
	if len(api.fileIndexEnvIDs) != 2 || api.fileIndexEnvIDs[1] != "docker-build" || api.fileIndexCWDs[1] != "/nonexistent-container/work" || api.fileIndexQuery[1] != "pkg" {
		t.Fatalf("QueryFileIndex(switched) args = env:%v cwd:%v query:%v", api.fileIndexEnvIDs, api.fileIndexCWDs, api.fileIndexQuery)
	}
}

func TestStateLineShowsOfflineAndErrorActiveEnvironmentAndSlashEnvShowsRemoved(t *testing.T) {
	api := &envSwitchRecordingAPI{
		envs: []env.Info{
			{ID: "local", Driver: env.DriverLocal, Status: env.StatusOnline, DefaultCWD: "/workspace"},
			{ID: "prod-ssh", Driver: env.DriverSSH, Status: env.StatusReady, DefaultCWD: "/srv/app"},
			{ID: "gpu-worker", Driver: env.DriverWorker, Status: env.StatusOffline, DefaultCWD: "/ml/work"},
			{ID: "broken-docker", Driver: env.DriverDocker, Status: env.StatusError, LastError: "daemon down"},
		},
	}
	model := newModelWithAPIForTest(t, api)
	model.width, model.height = 120, 24
	model.composer.SetWidth(120)

	// 1. ActiveEnvOffline=true marks active SSH env as :offline even when GetEnvironment reports StatusReady.
	model.state.ActiveEnvironmentID = "prod-ssh"
	model.state.ActiveCWD = "/srv/app"
	model.state.ActiveEnvOffline = true
	if line := StripTerminalSequences(model.renderStateLine(120)); !strings.Contains(line, "[env:prod-ssh:offline]") {
		t.Fatalf("status line with ActiveEnvOffline=true missing [env:prod-ssh:offline]: %q", line)
	}

	// 2. GetEnvironment returning StatusOffline shows :offline even if state.ActiveEnvOffline is false.
	model.state.ActiveEnvironmentID = "gpu-worker"
	model.state.ActiveCWD = "/ml/work"
	model.state.ActiveEnvOffline = false
	if line := StripTerminalSequences(model.renderStateLine(120)); !strings.Contains(line, "[env:gpu-worker:offline]") {
		t.Fatalf("status line for StatusOffline worker missing [env:gpu-worker:offline]: %q", line)
	}

	// 3. GetEnvironment returning StatusError shows :error.
	model.state.ActiveEnvironmentID = "broken-docker"
	model.state.ActiveCWD = "/app"
	model.state.ActiveEnvOffline = false
	if line := StripTerminalSequences(model.renderStateLine(120)); !strings.Contains(line, "[env:broken-docker:error]") {
		t.Fatalf("status line for StatusError env missing [env:broken-docker:error]: %q", line)
	}

	// 4. Deleted/removed active environment renders [env:<id>:offline] in status line
	//    AND appears as a synthetic offline/removed line in `/env`.
	model.state.ActiveEnvironmentID = "deleted-box"
	model.state.ActiveCWD = "/srv/deleted"
	model.state.ActiveEnvOffline = false
	if line := StripTerminalSequences(model.renderStateLine(120)); !strings.Contains(line, "[env:deleted-box:offline]") {
		t.Fatalf("status line for removed env missing [env:deleted-box:offline]: %q", line)
	}

	model.composer.SetDraft("/env", nil)
	if cmd := model.submit(false); cmd != nil {
		t.Fatalf("/env unexpectedly returned async command: %v", cmd)
	}
	view := StripTerminalSequences(model.View().Content)
	for _, want := range []string{
		"active: deleted-box (cwd: /srv/deleted)",
		"deleted-box",
		"offline (removed)",
		"[env:deleted-box:offline]",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("/env view for deleted active environment missing %q:\n%s", want, view)
		}
	}
}
