package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/cat3399/pi-go/internal/control"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/product"
)

const cliEnvHelp = `Usage: %s [--agent-dir DIR] <command> [args...]

Configuration commands:
  add --id <id> --driver ssh|docker [options]
                                        Add or update an environment in environments.json
  remove <id> [--json]                  Remove a configured environment

Control & execution commands:
  list [--json]                         List configured environments (no network I/O)
  info <id> [--json]                    Show metadata for one environment
  test <id> [--json]                    Probe connectivity to an environment
  exec <id> [--cwd <dir>] [--] <cmd...> Run a one-shot command in an environment
  read <id> <path> [--offset N] [--limit N]
                                        Read a file in an environment
  write <id> <path> [--content TEXT]    Write a file in an environment (or read stdin)
  edit <id> <path> --old TEXT --new TEXT
                                        Replace exact text in a file in an environment
  ls <id> [path] [--limit N]            List directory entries in an environment
  grep <id> <pattern> [path] [--glob G] [-i] [--literal] [--limit N]
                                        Search file contents in an environment
  find <id> <pattern> [path] [--limit N]
                                        Find files by glob pattern in an environment
  cp <srcEnv>:<srcPath> <dstEnv>:<dstPath>
                                        Copy a file or directory across environments

When PI_SESSION_ENDPOINT and PI_SESSION_TOKEN are set (for example inside an
external ACP session), control/execution commands automatically forward through
Core's live pooled environment manager.
`

const cliEnvAddHelp = `Usage: %s add --id <id> --driver ssh|docker [options]

Common options:
  --id <id>                 Environment identifier (required; [a-zA-Z0-9._-])
  --driver <ssh|docker>     Environment driver (required)
  --name <name>             Display name
  --note <text>             Short description / note
  --cwd <dir>               Default working directory
  --shell <path>            Shell executable override
  --command-prefix <cmd>    Shell prefix run before commands
  --env <KEY=VALUE>         Environment variable overlay (repeatable)
  --agent-dir <dir>         Agent data directory override
  --json                    Output saved metadata as JSON

SSH options (--driver ssh):
  --host <host>             SSH hostname or ~/.ssh/config alias (required)
  --port <port>             SSH port (default 22 or ~/.ssh/config)
  --user <user>             SSH username
  --identity <path>         SSH private key path
  --password <secret>       SSH password
  --known-hosts <path>      SSH known_hosts path
  --insecure-host-key       Skip SSH host key verification

Docker options (--driver docker):
  --container <name>        Target container name or ID (required)
  --docker-host <uri>       DOCKER_HOST override
  --docker-user <user>      Container user (docker exec -u)
  --docker-binary <path>    Docker CLI binary override
`

func RunEnv(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return CommandLine{}.runEnv(ctx, args, stdin, stdout, stderr)
}

func (c CommandLine) runEnv(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	name := commandName(c.Build) + " env"
	fail := func(err error) int {
		fmt.Fprintln(stderr, name+":", err)
		return 1
	}

	var agentDirFlag string
	explicitAgentDir := false
	for len(args) > 0 {
		switch {
		case args[0] == "--agent-dir" || args[0] == "-agent-dir":
			if len(args) < 2 {
				fmt.Fprintln(stderr, name+": --agent-dir requires a value")
				return 2
			}
			agentDirFlag = args[1]
			explicitAgentDir = true
			args = args[2:]
		case strings.HasPrefix(args[0], "--agent-dir="):
			agentDirFlag = strings.TrimPrefix(args[0], "--agent-dir=")
			explicitAgentDir = true
			args = args[1:]
		case strings.HasPrefix(args[0], "-agent-dir="):
			agentDirFlag = strings.TrimPrefix(args[0], "-agent-dir=")
			explicitAgentDir = true
			args = args[1:]
		default:
			goto parsedRoot
		}
	}

parsedRoot:
	endpoint := strings.TrimSpace(os.Getenv("PI_SESSION_ENDPOINT"))
	token := strings.TrimSpace(os.Getenv("PI_SESSION_TOKEN"))
	useLoopback := !explicitAgentDir && endpoint != "" && token != ""

	var controlArgs []string
	if len(args) == 0 {
		if !useLoopback {
			fmt.Fprintf(stdout, cliEnvHelp, name)
			return 0
		}
		controlArgs = []string{"env", "--help"}
	} else {
		sub := args[0]
		rest := args[1:]

		switch sub {
		case "add":
			if useLoopback {
				return fail(fmt.Errorf("%s cannot run inside a hosted session; run pi-go env %s directly on the Core host", sub, sub))
			}
			return runEnvAdd(name, agentDirFlag, rest, stdout, stderr)
		case "remove":
			if useLoopback {
				return fail(fmt.Errorf("%s cannot run inside a hosted session; run pi-go env %s directly on the Core host", sub, sub))
			}
			return runEnvRemove(name, agentDirFlag, rest, stdout, stderr)
		case "test":
			if !useLoopback {
				return runEnvTest(ctx, name, agentDirFlag, rest, stdout, stderr)
			}
		case "--help", "-h", "help":
			if !useLoopback {
				fmt.Fprintf(stdout, cliEnvHelp, name)
				return 0
			}
		case "list", "info", "use", "exec", "read", "write", "edit", "ls", "grep", "find", "cp":
			// Handled by control dispatcher (either via ACP loopback or standalone).
		default:
			if useLoopback {
				// Forward to Core control so consistent error handling applies.
				break
			}
			return fail(fmt.Errorf("unknown env command %q (run `%s --help`)", sub, name))
		}
		controlArgs = append([]string{"env"}, args...)
	}

	var stdinText string
	if needsEnvStdin(args) && stdin != nil {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return fail(fmt.Errorf("read stdin: %w", err))
		}
		stdinText = string(raw)
	}
	var (
		writeMu  sync.Mutex
		streamed bool
	)
	onChunk := func(chunk string) {
		if chunk == "" {
			return
		}
		writeMu.Lock()
		streamed = true
		_, _ = io.WriteString(stdout, chunk)
		writeMu.Unlock()
	}

	var (
		output string
		err    error
	)
	if useLoopback {
		output, err = callSessionControlStream(ctx, endpoint, token, os.Getenv("PI_SESSION_ID"), controlArgs, stdinText, onChunk)
	} else {
		agentDir, cwd, dirErr := resolveEnvAgentDir(agentDirFlag)
		if dirErr != nil {
			return fail(dirErr)
		}
		mgr, mgrErr := env.NewManager(env.ManagerOptions{
			AgentDir:    agentDir,
			LocalCWD:    cwd,
			IdleTimeout: -1,
		})
		if mgrErr != nil {
			return fail(mgrErr)
		}
		defer mgr.Close()
		output, err = control.Execute(ctx, control.Deps{Envs: mgr}, controlArgs, stdinText, onChunk)
	}

	writeMu.Lock()
	didStream := streamed
	writeMu.Unlock()

	if !didStream && output != "" && !(err != nil && output == "(no output)") {
		if strings.HasSuffix(output, "\n") {
			_, _ = io.WriteString(stdout, output)
		} else {
			_, _ = fmt.Fprintln(stdout, output)
		}
	}
	if err != nil {
		return fail(err)
	}
	return 0
}

func runEnvAdd(name, defaultAgentDir string, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isEnvHelpArg(args[0]) {
		fmt.Fprintf(stdout, cliEnvAddHelp, name)
		return 0
	}
	fs := flag.NewFlagSet(name+" add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stdout, cliEnvAddHelp, name)
	}

	id := fs.String("id", "", "environment ID")
	driver := fs.String("driver", "", "driver kind (ssh or docker)")
	displayName := fs.String("name", "", "display name")
	var note string
	fs.StringVar(&note, "note", "", "environment description / note")
	fs.StringVar(&note, "description", "", "environment description / note")
	defaultCWD := fs.String("cwd", "", "default working directory")
	shellPath := fs.String("shell", "", "shell executable override")
	commandPrefix := fs.String("command-prefix", "", "command prefix")
	agentDirFlag := fs.String("agent-dir", defaultAgentDir, "agent directory override")
	jsonOut := fs.Bool("json", false, "output JSON")

	envVars := map[string]string{}
	fs.Func("env", "environment variable KEY=VALUE (repeatable)", func(value string) error {
		k, v, ok := strings.Cut(value, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return fmt.Errorf("invalid --env %q (expected KEY=VALUE)", value)
		}
		envVars[k] = v
		return nil
	})

	// SSH flags.
	sshHost := fs.String("host", "", "SSH host")
	sshPort := fs.Int("port", 0, "SSH port")
	sshUser := fs.String("user", "", "SSH username")
	sshIdentity := fs.String("identity", "", "SSH identity file")
	sshPassword := fs.String("password", "", "SSH password")
	sshKnownHosts := fs.String("known-hosts", "", "SSH known_hosts file")
	sshInsecureHostKey := fs.Bool("insecure-host-key", false, "disable SSH host key verification")

	// Docker flags.
	dockerContainer := fs.String("container", "", "Docker container name or ID")
	dockerHost := fs.String("docker-host", "", "DOCKER_HOST override")
	dockerUser := fs.String("docker-user", "", "Docker container user")
	dockerBinary := fs.String("docker-binary", "", "Docker CLI binary override")

	if err := parseSessionLeafFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s add: unexpected positional arguments: %s\n", name, strings.Join(fs.Args(), " "))
		return 2
	}

	envID := strings.TrimSpace(*id)
	if envID == "" {
		fmt.Fprintf(stderr, "%s add: --id is required\n", name)
		return 2
	}
	drv := env.DriverKind(strings.ToLower(strings.TrimSpace(*driver)))
	if drv != env.DriverSSH && drv != env.DriverDocker {
		fmt.Fprintf(stderr, "%s add: --driver must be ssh or docker\n", name)
		return 2
	}

	cfg := env.Config{
		ID:            envID,
		Name:          strings.TrimSpace(*displayName),
		Description:   strings.TrimSpace(note),
		Driver:        drv,
		DefaultCWD:    strings.TrimSpace(*defaultCWD),
		ShellPath:     strings.TrimSpace(*shellPath),
		CommandPrefix: strings.TrimSpace(*commandPrefix),
	}
	if len(envVars) > 0 {
		cfg.Env = envVars
	}
	switch drv {
	case env.DriverSSH:
		cfg.SSH = &env.SSHConfig{
			Host:                  strings.TrimSpace(*sshHost),
			Port:                  *sshPort,
			User:                  strings.TrimSpace(*sshUser),
			IdentityFile:          strings.TrimSpace(*sshIdentity),
			Password:              *sshPassword,
			KnownHosts:            strings.TrimSpace(*sshKnownHosts),
			InsecureIgnoreHostKey: *sshInsecureHostKey,
		}
	case env.DriverDocker:
		cfg.Docker = &env.DockerConfig{
			Container: strings.TrimSpace(*dockerContainer),
			Host:      strings.TrimSpace(*dockerHost),
			User:      strings.TrimSpace(*dockerUser),
			Binary:    strings.TrimSpace(*dockerBinary),
		}
	}

	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(stderr, "%s add: %v\n", name, err)
		return 2
	}

	agentDir, cwd, err := resolveEnvAgentDir(*agentDirFlag)
	if err != nil {
		fmt.Fprintf(stderr, "%s add: %v\n", name, err)
		return 1
	}
	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    cwd,
		IdleTimeout: -1,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s add: %v\n", name, err)
		return 1
	}
	defer mgr.Close()

	info, err := mgr.SaveConfig(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "%s add: %v\n", name, err)
		return 1
	}
	if *jsonOut {
		return writeEnvJSON(stdout, stderr, info)
	}
	fmt.Fprintf(stdout, "Saved environment %s (driver=%s", info.ID, info.Driver)
	if info.DefaultCWD != "" {
		fmt.Fprintf(stdout, ", defaultCwd=%s", info.DefaultCWD)
	}
	fmt.Fprintln(stdout, ")")
	return 0
}

func runEnvRemove(name, defaultAgentDir string, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isEnvHelpArg(args[0]) {
		fmt.Fprintf(stdout, "Usage: %s remove <id> [--agent-dir DIR] [--json]\n", name)
		return 0
	}
	fs := flag.NewFlagSet(name+" remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	agentDirFlag := fs.String("agent-dir", defaultAgentDir, "agent directory override")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := parseSessionLeafFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "%s remove: requires <id>\n", name)
		return 2
	}
	envID := strings.TrimSpace(fs.Arg(0))
	agentDir, cwd, err := resolveEnvAgentDir(*agentDirFlag)
	if err != nil {
		fmt.Fprintf(stderr, "%s remove: %v\n", name, err)
		return 1
	}
	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    cwd,
		IdleTimeout: -1,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s remove: %v\n", name, err)
		return 1
	}
	defer mgr.Close()

	if err := mgr.DeleteConfig(envID); err != nil {
		fmt.Fprintf(stderr, "%s remove: %v\n", name, err)
		return 1
	}
	if *jsonOut {
		return writeEnvJSON(stdout, stderr, map[string]string{"removed": envID})
	}
	fmt.Fprintf(stdout, "Removed environment %s\n", envID)
	return 0
}

func runEnvTest(ctx context.Context, name, defaultAgentDir string, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isEnvHelpArg(args[0]) {
		fmt.Fprintf(stdout, "Usage: %s test <id> [--agent-dir DIR] [--json]\n", name)
		return 0
	}
	fs := flag.NewFlagSet(name+" test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	agentDirFlag := fs.String("agent-dir", defaultAgentDir, "agent directory override")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := parseSessionLeafFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "%s test: requires <id>\n", name)
		return 2
	}
	envID := strings.TrimSpace(fs.Arg(0))
	agentDir, cwd, err := resolveEnvAgentDir(*agentDirFlag)
	if err != nil {
		fmt.Fprintf(stderr, "%s test: %v\n", name, err)
		return 1
	}
	mgr, err := env.NewManager(env.ManagerOptions{
		AgentDir:    agentDir,
		LocalCWD:    cwd,
		IdleTimeout: -1,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s test: %v\n", name, err)
		return 1
	}
	defer mgr.Close()

	info, err := mgr.Test(ctx, envID)
	if err != nil {
		fmt.Fprintf(stderr, "%s test: %v\n", name, err)
		return 1
	}
	if *jsonOut {
		return writeEnvJSON(stdout, stderr, info)
	}
	fmt.Fprintf(stdout, "OK %s (driver=%s, status=%s", info.ID, info.Driver, info.Status)
	if info.OS != "" || info.Arch != "" {
		platform := info.OS
		if info.Arch != "" {
			if platform != "" {
				platform += "/"
			}
			platform += info.Arch
		}
		fmt.Fprintf(stdout, ", platform=%s", platform)
	}
	if info.DefaultCWD != "" {
		fmt.Fprintf(stdout, ", defaultCwd=%s", info.DefaultCWD)
	}
	fmt.Fprintln(stdout, ")")
	return 0
}

func resolveEnvAgentDir(explicit string) (agentDir string, cwd string, err error) {
	cwd, _ = os.Getwd()
	if cwd == "" {
		cwd = "."
	}
	selected := strings.TrimSpace(explicit)
	if selected == "" {
		selected = strings.TrimSpace(os.Getenv("PI_SESSION_AGENT_DIR"))
	}
	agentDir, err = product.ResolveAgentDirectory(selected, cwd, nil)
	if err != nil {
		return "", "", err
	}
	return agentDir, cwd, nil
}

func needsEnvStdin(args []string) bool {
	if len(args) < 3 || args[0] != "write" {
		return false
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if isEnvHelpArg(arg) {
			return false
		}
		if arg == "--content" || arg == "-content" ||
			strings.HasPrefix(arg, "--content=") || strings.HasPrefix(arg, "-content=") {
			return false
		}
	}
	return true
}

func isEnvHelpArg(value string) bool {
	return value == "--help" || value == "-h" || value == "help"
}

func writeEnvJSON(stdout, stderr io.Writer, value any) int {
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
