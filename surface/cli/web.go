package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/product"
	websurface "github.com/cat3399/pi-go/surface/web"
)

func (c CommandLine) runWeb(ctx context.Context, args []string, stderr io.Writer) int {
	config := c.productionConfig()
	flags := flag.NewFlagSet(commandName(c.Build)+" web", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", "127.0.0.1:30141", "HTTP listen address")
	flags.StringVar(&config.WorkingDir, "cwd", "", "default working directory")
	flags.StringVar(&config.AgentDir, "agent-dir", "", "pi-go agent directory (defaults to PI_GO_AGENT_DIR or ~/.pi-go/agent)")
	flags.StringVar(&config.DocsDir, "docs-dir", "", "pi-go documentation directory override")
	password := flags.String("password", os.Getenv("PI_GO_WEB_PASSWORD"), "remote access password (or PI_GO_WEB_PASSWORD)")
	apiOnly := flags.Bool("api-only", false, "serve only the Go API (for the frontend development server)")
	assetsDir := flags.String("assets-dir", "", "serve browser assets from a directory instead of the embedded production export")
	var extraAllowedHosts []string
	flags.Func("allowed-host", "additional HTTP Host allowed to access /api (repeatable)", func(value string) error {
		value = strings.TrimSpace(value)
		if value == "" {
			return errors.New("allowed host must be non-empty")
		}
		extraAllowedHosts = append(extraAllowedHosts, value)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "pi-go web: unexpected positional arguments")
		return 2
	}
	if requiresWebPassword(*listen) && strings.TrimSpace(*password) == "" {
		_, _ = fmt.Fprintln(stderr, "pi-go web: a password is required when listening beyond loopback")
		return 2
	}

	assets, err := resolveWebAssets(*apiOnly, *assetsDir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "pi-go web:", err)
		return 1
	}
	service, err := application.NewService(application.ServiceOptions{
		Context: ctx, Production: config, AttachExternalSession: AttachExternalSession,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "pi-go web:", err)
		return 1
	}
	allowedHost := *listen
	if host, _, splitErr := net.SplitHostPort(*listen); splitErr == nil {
		allowedHost = host
	}
	allowedHosts := append([]string{allowedHost}, extraAllowedHosts...)
	var workerWS http.HandlerFunc
	if mgr := service.EnvManager(); mgr != nil {
		workerWS = mgr.AcceptWorkerWebSocket
	}
	surface, err := websurface.New(websurface.Options{
		Version:         product.Version,
		Assets:          assets,
		Application:     service,
		WorkerWebSocket: workerWS,
		AllowedHosts:    allowedHosts,
		Password:        *password,
	})
	if err != nil {
		_ = service.Close(context.Background())
		_, _ = fmt.Fprintln(stderr, "pi-go web:", err)
		return 1
	}

	server := &http.Server{
		Addr:              *listen,
		Handler:           surface.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	_, _ = fmt.Fprintf(stderr, "pi-go web: listening on http://%s\n", *listen)
	serveErr := server.ListenAndServe()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		_, _ = fmt.Fprintln(stderr, "pi-go web:", serveErr)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	closeErr := service.Close(closeCtx)
	if closeErr != nil {
		_, _ = fmt.Fprintln(stderr, "pi-go web: close:", closeErr)
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) || closeErr != nil {
		return 1
	}
	return 0
}

func requiresWebPassword(address string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return true
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func resolveWebAssets(apiOnly bool, directory string) (fs.FS, error) {
	if apiOnly && directory != "" {
		return nil, errors.New("--api-only and --assets-dir cannot be used together")
	}
	if apiOnly {
		return nil, nil
	}
	if directory != "" {
		resolved, err := filepath.Abs(directory)
		if err != nil {
			return nil, fmt.Errorf("resolve assets directory: %w", err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("open assets directory: %w", err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("assets path is not a directory: %s", resolved)
		}
		return os.DirFS(resolved), nil
	}
	assets, err := websurface.EmbeddedAssets()
	if err == nil {
		return assets, nil
	}
	if errors.Is(err, websurface.ErrEmbeddedAssetsUnavailable) {
		return nil, errors.New("embedded Web assets are not linked; use --api-only for development, --assets-dir for an existing export, or build with scripts/build-webui.sh")
	}
	return nil, fmt.Errorf("open embedded assets: %w", err)
}
