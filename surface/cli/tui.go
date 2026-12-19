package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
	"github.com/cat3399/pi-go/internal/provider"
	tuisurface "github.com/cat3399/pi-go/surface/tui"
)

type tuiLaunchOptions struct {
	production    app.ProductionConfig
	sessionID     string
	envID         string
	envExplicit   bool
	rawCWD        string
	providerID    string
	modelID       string
	thinkingLevel *provider.ThinkingLevel
	screenMode    tuisurface.ScreenMode
	themeSetting  string
	initialPrompt string
	fps           int
}

type tuiSessionPreparer interface {
	DefaultCWD() string
	NewSession(context.Context, application.NewSessionOptions) (application.State, error)
	Dispatch(context.Context, string, application.Command) (application.CommandResult, error)
}

func parseTUILaunchOptions(cmdName string, base app.ProductionConfig, args []string, stderr io.Writer) (tuiLaunchOptions, int, bool) {
	config := base
	flags := flag.NewFlagSet(cmdName+" tui", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rawCWD := flags.String("cwd", "", "working directory for a new session or target --env")
	envFlag := flags.String("env", "", "execution environment ID (defaults to local)")
	flags.StringVar(&config.AgentDir, "agent-dir", "", "pi-go agent directory (defaults to PI_GO_AGENT_DIR or ~/.pi-go/agent)")
	flags.StringVar(&config.DocsDir, "docs-dir", "", "pi-go documentation directory override")
	sessionID := flags.String("session", "", "open an existing session ID")
	modelRef := flags.String("model", "", "initial model as provider/model-id")
	thinking := flags.String("thinking", "", "initial thinking level")
	screen := flags.String("screen", string(tuisurface.ScreenFull), "screen mode: full, inline, or auto")
	theme := flags.String("theme", "", "color theme: auto, dark, or light")
	prompt := flags.String("prompt", "", "send an initial prompt after opening the TUI")
	fps := flags.Int("fps", 60, "maximum terminal render rate (1-120)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return tuiLaunchOptions{}, 0, true
		}
		return tuiLaunchOptions{}, 2, true
	}
	envExplicit := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "env" {
			envExplicit = true
		}
	})
	rawEnvID := strings.TrimSpace(*envFlag)
	if envExplicit {
		if err := env.ValidateID(rawEnvID); err != nil {
			_, _ = fmt.Fprintln(stderr, "pi-go tui: --env:", err)
			return tuiLaunchOptions{}, 2, true
		}
	}
	envID := env.NormalizeID(rawEnvID)
	selectedSession := strings.TrimSpace(*sessionID)
	cwd := strings.TrimSpace(*rawCWD)
	if selectedSession == "" && envID == env.LocalID && cwd != "" {
		config.WorkingDir = cwd
	}

	initialPrompt := strings.TrimSpace(*prompt)
	if positional := strings.TrimSpace(strings.Join(flags.Args(), " ")); positional != "" {
		if initialPrompt != "" {
			initialPrompt += " "
		}
		initialPrompt += positional
	}
	mode, err := tuisurface.ParseScreenMode(*screen)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "pi-go tui:", err)
		return tuiLaunchOptions{}, 2, true
	}
	themeSetting := ""
	if strings.TrimSpace(*theme) != "" {
		themeSetting, err = tuisurface.ParseThemeSetting(*theme)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "pi-go tui:", err)
			return tuiLaunchOptions{}, 2, true
		}
	}
	if *fps < 1 || *fps > 120 {
		_, _ = fmt.Fprintln(stderr, "pi-go tui: --fps must be between 1 and 120")
		return tuiLaunchOptions{}, 2, true
	}
	providerID, modelID, err := parseTUIModel(*modelRef)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "pi-go tui:", err)
		return tuiLaunchOptions{}, 2, true
	}
	var thinkingLevel *provider.ThinkingLevel
	if strings.TrimSpace(*thinking) != "" {
		level := provider.ThinkingLevel(strings.TrimSpace(*thinking))
		if !level.Valid() {
			_, _ = fmt.Fprintf(stderr, "pi-go tui: invalid thinking level %q\n", *thinking)
			return tuiLaunchOptions{}, 2, true
		}
		thinkingLevel = &level
	}

	return tuiLaunchOptions{
		production:    config,
		sessionID:     selectedSession,
		envID:         envID,
		envExplicit:   envExplicit,
		rawCWD:        cwd,
		providerID:    providerID,
		modelID:       modelID,
		thinkingLevel: thinkingLevel,
		screenMode:    mode,
		themeSetting:  themeSetting,
		initialPrompt: initialPrompt,
		fps:           *fps,
	}, 0, false
}

func prepareTUISession(ctx context.Context, service tuiSessionPreparer, opts tuiLaunchOptions) (string, error) {
	selectedSession := opts.sessionID
	if selectedSession == "" {
		sessionCWD := opts.rawCWD
		if sessionCWD == "" && opts.envID == env.LocalID {
			sessionCWD = service.DefaultCWD()
		}
		state, err := service.NewSession(ctx, application.NewSessionOptions{
			EnvironmentID: opts.envID,
			CWD:           sessionCWD,
			Provider:      opts.providerID,
			ModelID:       opts.modelID,
			ThinkingLevel: opts.thinkingLevel,
		})
		if err != nil {
			return "", err
		}
		return state.SessionID, nil
	}
	if opts.envExplicit {
		res, err := service.Dispatch(ctx, selectedSession, application.SwitchEnvironmentCommand{
			EnvironmentID: opts.envID,
			CWD:           opts.rawCWD,
		})
		if err != nil {
			return "", err
		}
		if sw, ok := res.(application.SwitchEnvironmentResult); ok &&
			(sw.Result.State == "failed" || sw.Result.State == "cancelled") {
			msg := strings.TrimSpace(sw.Result.Error)
			if msg == "" {
				msg = fmt.Sprintf("environment switch to %s %s", opts.envID, sw.Result.State)
			}
			return "", errors.New(msg)
		}
	}
	if opts.providerID != "" {
		if _, err := service.Dispatch(ctx, selectedSession, application.SetModelCommand{Provider: opts.providerID, ModelID: opts.modelID}); err != nil {
			return "", err
		}
	}
	if opts.thinkingLevel != nil {
		if _, err := service.Dispatch(ctx, selectedSession, application.SetThinkingLevelCommand{Level: *opts.thinkingLevel}); err != nil {
			return "", err
		}
	}
	return selectedSession, nil
}

func (c CommandLine) runTUI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, exitCode, done := parseTUILaunchOptions(commandName(c.Build), c.productionConfig(), args, stderr)
	if done {
		return exitCode
	}

	service, err := application.NewService(application.ServiceOptions{
		NativeOnly: true,
		Context:    ctx, Production: opts.production,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "pi-go tui:", err)
		return 1
	}
	defer func() {
		closeContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if closeErr := service.Close(closeContext); closeErr != nil {
			_, _ = fmt.Fprintln(stderr, "pi-go tui: close:", closeErr)
		}
	}()

	selectedSession, err := prepareTUISession(ctx, service, opts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "pi-go tui:", err)
		return 1
	}

	if err := tuisurface.Run(ctx, tuisurface.Options{
		Application: service, SessionID: selectedSession, Version: product.Version,
		ScreenMode: opts.screenMode, ThemeSetting: opts.themeSetting, InitialPrompt: opts.initialPrompt,
		Input: stdin, Output: stdout, FPS: opts.fps,
	}); err != nil && !errors.Is(err, context.Canceled) {
		_, _ = fmt.Fprintln(stderr, "pi-go tui:", err)
		return 1
	}
	return 0
}

func parseTUIModel(value string) (providerID, modelID string, err error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "", nil
	}
	providerID, modelID, found := strings.Cut(value, "/")
	providerID, modelID = strings.TrimSpace(providerID), strings.TrimSpace(modelID)
	if !found || providerID == "" || modelID == "" {
		return "", "", errors.New("--model must be provider/model-id")
	}
	return providerID, modelID, nil
}
