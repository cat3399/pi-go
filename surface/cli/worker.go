package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/cat3399/pi-go/internal/env"
)

const defaultWorkerWSPath = "/api/v1/environments/worker-ws"

const cliWorkerHelp = `Usage: %s --hub <url> [--token <token>] [options]

Connects this machine to a pi-go Hub as a reverse-tunneled worker environment.

Options:
  --hub <url>        Hub URL (http://, https://, ws://, or wss://; required).
                     An empty or root path defaults to /api/v1/environments/worker-ws.
  --token <token>    Worker pairing token (defaults to PI_WORKER_TOKEN)
  --id <id>          Expected environment ID (optional; verified against token)
  --name <name>      Display name reported to the Hub
  --note <text>      Description / note reported to the Hub
  --cwd <dir>        Default working directory on this worker
  --root <dir>       Allowed filesystem root directory (repeatable)
`

func RunWorker(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return CommandLine{}.runWorker(ctx, args, stdout, stderr)
}

func (c CommandLine) runWorker(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	name := commandName(c.Build) + " worker"

	if len(args) > 0 && isEnvHelpArg(args[0]) {
		fmt.Fprintf(stdout, cliWorkerHelp, name)
		return 0
	}

	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stdout, cliWorkerHelp, name)
	}

	hubFlag := fs.String("hub", "", "Hub URL (http://, https://, ws://, wss://)")
	tokenFlag := fs.String("token", os.Getenv("PI_WORKER_TOKEN"), "worker pairing token (or PI_WORKER_TOKEN)")
	idFlag := fs.String("id", "", "worker environment ID")
	nameFlag := fs.String("name", "", "worker display name")
	var note string
	fs.StringVar(&note, "note", "", "worker description / note")
	fs.StringVar(&note, "description", "", "worker description / note")
	cwdFlag := fs.String("cwd", "", "default working directory")

	var allowedRoots []string
	fs.Func("root", "allowed filesystem root directory (repeatable)", func(value string) error {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return errors.New("--root must be non-empty")
		}
		allowedRoots = append(allowedRoots, trimmed)
		return nil
	})

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s: unexpected positional arguments: %s\n", name, strings.Join(fs.Args(), " "))
		return 2
	}

	hubURL, err := normalizeWorkerHubURL(*hubFlag)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}
	token := strings.TrimSpace(*tokenFlag)
	if token == "" {
		fmt.Fprintf(stderr, "%s: --token or PI_WORKER_TOKEN is required\n", name)
		return 2
	}
	workerID := strings.TrimSpace(*idFlag)
	if workerID != "" {
		if err := env.ValidateID(workerID); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", name, err)
			return 2
		}
	}

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := env.WorkerClientOptions{
		HubURL:       hubURL,
		Token:        token,
		ID:           workerID,
		Name:         strings.TrimSpace(*nameFlag),
		Description:  strings.TrimSpace(note),
		DefaultCWD:   strings.TrimSpace(*cwdFlag),
		AllowedRoots: allowedRoots,
		OnConnected: func() {
			fmt.Fprintf(stderr, "%s: connected to %s\n", name, hubURL)
		},
		OnDisconnected: func(disconnectErr error) {
			if sigCtx.Err() != nil {
				return
			}
			if disconnectErr != nil {
				fmt.Fprintf(stderr, "%s: disconnected (%v), reconnecting...\n", name, disconnectErr)
			} else {
				fmt.Fprintf(stderr, "%s: disconnected, reconnecting...\n", name)
			}
		},
	}

	if err := env.RunWorkerClient(sigCtx, opts); err != nil {
		if errors.Is(err, context.Canceled) && sigCtx.Err() != nil {
			fmt.Fprintf(stderr, "%s: stopped\n", name)
			return 0
		}
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}

// normalizeWorkerHubURL accepts http(s):// and ws(s):// Hub URLs, converts
// http(s) schemes to ws(s), and appends /api/v1/environments/worker-ws when
// the path is empty or "/".
func normalizeWorkerHubURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("--hub is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid --hub URL: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		parsed.Scheme = "ws"
	case "https":
		parsed.Scheme = "wss"
	case "ws":
		parsed.Scheme = "ws"
	case "wss":
		parsed.Scheme = "wss"
	default:
		return "", fmt.Errorf("unsupported --hub scheme %q (expected http, https, ws, or wss)", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", errors.New("--hub URL must include a host")
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = defaultWorkerWSPath
	}
	return parsed.String(), nil
}
