package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
)

func TestSlashPaletteFiltersAcceptsAndMergesDynamicCommands(t *testing.T) {
	commands := mergeSlashCommands([]application.SlashCommandInfo{
		{Name: "review", Description: "Review the current change", Source: application.CommandSourcePrompt},
		{Name: "help", Description: "must not shadow builtin", Source: application.CommandSourcePrompt},
	})
	palette := slashPaletteModel{}
	palette.SetCommands(commands)
	palette.Update("/rev")
	if !palette.Visible() || len(palette.matches) != 1 || palette.matches[0].name != "review" {
		t.Fatalf("review matches = %#v", palette.matches)
	}
	if value, ok := palette.Accept(); !ok || value != "/review " || palette.Visible() {
		t.Fatalf("accepted palette = %q, %t, visible=%t", value, ok, palette.Visible())
	}
	helpCount := 0
	for _, command := range commands {
		if command.name == "help" {
			helpCount++
		}
	}
	if helpCount != 1 {
		t.Fatalf("merged help command count = %d", helpCount)
	}
}

func TestModelSlashPaletteHandlesSelectionBeforePromptHistory(t *testing.T) {
	model := newModelForTest(t)
	model.composer.AddToHistory("historical prompt")
	model.composer.SetDraft("/", nil)
	model.slashPalette.Update(model.composer.Value())
	if !model.slashPalette.Visible() {
		t.Fatal("slash palette is not visible")
	}
	first := model.slashPalette.matches[0].name
	_, _ = model.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown}))
	selected := model.slashPalette.matches[model.slashPalette.selected].name
	if selected == first || model.composer.Value() != "/" {
		t.Fatalf("Down selected %q from %q and changed composer to %q", selected, first, model.composer.Value())
	}
	_, _ = model.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if !strings.HasPrefix(model.composer.Value(), "/") || !strings.HasSuffix(model.composer.Value(), " ") {
		t.Fatalf("accepted slash command = %q", model.composer.Value())
	}
	if model.slashPalette.Visible() {
		t.Fatal("palette remained visible after completion")
	}
}

func TestModelRendersSlashPaletteAboveComposer(t *testing.T) {
	model := newModelForTest(t)
	model.width, model.height = 80, 18
	model.composer.SetWidth(model.width)
	model.composer.SetDraft("/thi", nil)
	model.slashPalette.Update(model.composer.Value())
	view := StripTerminalSequences(model.View().Content)
	if !strings.Contains(view, "/thinking [level]") || !strings.Contains(view, "reasoning level") {
		t.Fatalf("slash palette view:\n%s", view)
	}
	if rows := strings.Count(model.View().Content, "\n") + 1; rows != model.height {
		t.Fatalf("palette view rows = %d, want %d", rows, model.height)
	}
}

func TestSlashPaletteCompletesThinkingArguments(t *testing.T) {
	model := newModelForTest(t)
	model.composer.SetDraft("/thinking hi", nil)
	model.updateSlashPalette()
	if !model.slashPalette.Visible() || !model.slashPalette.argumentMode {
		t.Fatalf("thinking argument palette = %#v", model.slashPalette)
	}
	value, ok := model.slashPalette.Accept()
	if !ok || value != "/thinking high" {
		t.Fatalf("thinking completion = %q, %t", value, ok)
	}
}

func TestDynamicCommandRetainsArgumentHint(t *testing.T) {
	commands := mergeSlashCommands([]application.SlashCommandInfo{{
		Name: "review", Description: "Review a target", ArgumentHint: "<path>",
		Source: application.CommandSourcePrompt,
	}})
	for _, command := range commands {
		if command.name == "review" {
			if command.argumentHint != "<path>" {
				t.Fatalf("dynamic argument hint = %q", command.argumentHint)
			}
			return
		}
	}
	t.Fatal("dynamic command is missing")
}

func TestModelHidesSlashPaletteForAttachmentDraft(t *testing.T) {
	image, err := llm.NewImageDataBlock("image/png", []byte{1})
	if err != nil {
		t.Fatal(err)
	}
	model := newModelForTest(t)
	model.composer.SetDraft("/help", []llm.ImageBlock{image})
	model.updateSlashPalette()
	if model.slashPalette.Visible() {
		t.Fatal("slash palette offered a local command for an attachment prompt")
	}
}

func TestCommandsLoadedMessageRejectsStaleSession(t *testing.T) {
	model := newModelForTest(t)
	model.commandsRequest = 2
	_, _ = model.Update(commandsLoadedMsg{
		sessionID: "other", sessionGeneration: model.sessionGeneration, request: 2,
		commands: []application.SlashCommandInfo{{Name: "stale", Source: application.CommandSourcePrompt}},
	})
	model.slashPalette.Update("/stale")
	if model.slashPalette.Visible() {
		t.Fatal("stale command result entered the palette")
	}
	_, _ = model.Update(commandsLoadedMsg{
		sessionID: model.sessionID, sessionGeneration: model.sessionGeneration, request: 2,
		commands: []application.SlashCommandInfo{{Name: "fresh", Source: application.CommandSourcePrompt}},
	})
	model.slashPalette.Update("/fresh")
	if !model.slashPalette.Visible() || model.slashPalette.matches[0].name != "fresh" {
		t.Fatalf("fresh commands = %#v", model.slashPalette.matches)
	}
}

func TestRequestCommandsDropsPreviousDynamicCommandsWhileLoading(t *testing.T) {
	model := newModelForTest(t)
	model.slashPalette.SetCommands(mergeSlashCommands([]application.SlashCommandInfo{{
		Name: "old-command", Description: "belongs to the previous resource set", Source: application.CommandSourcePrompt,
	}}))
	model.slashPalette.Update("/old")
	if !model.slashPalette.Visible() {
		t.Fatal("dynamic command was not installed for the test")
	}

	if command := model.requestCommands(); command == nil {
		t.Fatal("command refresh returned no command")
	}
	model.slashPalette.Update("/old")
	if model.slashPalette.Visible() {
		t.Fatalf("old dynamic command remained during refresh: %#v", model.slashPalette.matches)
	}
}

type envListTestAPI struct {
	modelTestAPI
	envs []env.Info
}

func (a *envListTestAPI) ListEnvironments() []env.Info {
	return append([]env.Info(nil), a.envs...)
}

func (a *envListTestAPI) GetEnvironment(id string) (env.Info, bool) {
	for _, info := range a.envs {
		if info.ID == id {
			return info, true
		}
	}
	return env.Info{}, false
}

func TestSlashPaletteIncludesEnvCommandAndCompletesEnvironments(t *testing.T) {
	api := &envListTestAPI{
		envs: []env.Info{
			{ID: "local", Driver: env.DriverLocal, Status: env.StatusOnline, DefaultCWD: "/workspace"},
			{ID: "prod-ssh", Driver: env.DriverSSH, Status: env.StatusReady, DefaultCWD: "/srv/app", Description: "Production box"},
			{ID: "gpu-worker", Driver: env.DriverWorker, Status: env.StatusOffline, DefaultCWD: "/data/ml"},
		},
	}
	model := newModelWithAPIForTest(t, api)
	model.composer.SetDraft("/en", nil)
	model.updateSlashPalette()
	if !model.slashPalette.Visible() {
		t.Fatal("/en did not open slash palette")
	}
	foundEnv := false
	for _, cmd := range model.slashPalette.matches {
		if cmd.name == "env" && cmd.argumentHint == "[env-id] [cwd]" {
			foundEnv = true
			break
		}
	}
	if !foundEnv {
		t.Fatalf("/env command with argumentHint missing: %#v", model.slashPalette.matches)
	}

	model.composer.SetDraft("/env pr", nil)
	model.updateSlashPalette()
	if !model.slashPalette.Visible() || !model.slashPalette.argumentMode {
		t.Fatalf("expected /env argument completion palette: %#v", model.slashPalette)
	}
	if len(model.slashPalette.matches) != 1 || !strings.Contains(model.slashPalette.matches[0].description, "ready (on-demand)") {
		t.Fatalf("expected ready (on-demand) label in /env completion: %#v", model.slashPalette.matches)
	}
	value, ok := model.slashPalette.Accept()
	if !ok || value != "/env prod-ssh" {
		t.Fatalf("env completion = %q, %t", value, ok)
	}
}
