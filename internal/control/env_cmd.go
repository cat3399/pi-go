package control

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/tool"
)

func formatEnvHelp(disableSwitch bool) string {
	var out strings.Builder
	out.WriteString("Usage: pi-go env <command> [args...]\n\nCommands:\n")
	out.WriteString("  list [--json]                                         List configured environments (no network I/O)\n")
	out.WriteString("  info <id> [--json]                                    Show metadata for one environment\n")
	out.WriteString("  test <id> [--json]                                    Probe connectivity to an environment\n")
	if !disableSwitch {
		out.WriteString("  use <id> [cwd] [--json]                               Switch the session's active environment and cwd\n")
	}
	out.WriteString("  exec <id> [--cwd <dir>] [--] <cmd...>                 Run a stateless one-shot command in an environment\n")
	out.WriteString("  read <id> <path> [--offset N] [--limit N]             Read a file in an environment\n")
	out.WriteString("  write <id> <path> [--content TEXT]                    Write a file in an environment (or read stdin)\n")
	out.WriteString("  edit <id> <path> --old TEXT --new TEXT                Replace exact text in a file in an environment\n")
	out.WriteString("  ls <id> [path] [--limit N]                            List directory entries in an environment\n")
	out.WriteString("  grep <id> <pattern> [path] [--glob G] [-i] [--literal] [--limit N]\n")
	out.WriteString("                                                        Search file contents in an environment\n")
	out.WriteString("  find <id> <pattern> [path] [--limit N]                Find files by glob pattern in an environment\n")
	out.WriteString("  cp <srcEnv>:<srcPath> <dstEnv>:<dstPath>              Copy a file or directory across environments\n\n")
	out.WriteString("Run any subcommand with --help for details.\n")
	return out.String()
}

const envUseHelp = `Usage: pi-go env use <id> [cwd] [--cwd <dir>] [--json]

Switches the active execution environment and working directory for subsequent
tool calls (read/bash/edit/write/terminal/grep/find/ls). Any sibling tool calls
issued in the same parallel batch still run in the previous environment; all
subsequent tool calls run in the target environment.
`

const envExecHelp = `Usage: pi-go env exec <id> [--cwd <dir>] [--] <cmd...>

Runs a stateless one-shot command on the target environment without switching
the session's active environment. Core host environment variables are never
forwarded to non-local environments.
`

var strippedSessionEnvKeys = []string{
	"PI_ENVIRONMENT_ID",
	"PI_EXECUTABLE",
	"PI_MODEL",
	"PI_PROVIDER",
	"PI_REASONING_LEVEL",
	"PI_SESSION_AGENT_DIR",
	"PI_SESSION_ENDPOINT",
	"PI_SESSION_FILE",
	"PI_SESSION_ID",
	"PI_SESSION_TOKEN",
}

func executeEnv(ctx context.Context, deps Deps, args []string, stdin string, report func(string), allowSpillWithReport bool) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return formatEnvHelp(deps.DisableEnvSwitch), nil
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list":
		return executeEnvList(deps, rest)
	case "info":
		return executeEnvInfo(deps, rest)
	case "test":
		return executeEnvTest(ctx, deps, rest)
	case "use":
		return executeEnvUse(ctx, deps, rest)
	case "exec":
		return executeEnvExec(ctx, deps, rest, report, allowSpillWithReport)
	case "read":
		return executeEnvRead(ctx, deps, rest)
	case "write":
		return executeEnvWrite(ctx, deps, rest, stdin)
	case "edit":
		return executeEnvEdit(ctx, deps, rest)
	case "ls":
		return executeEnvLs(ctx, deps, rest)
	case "grep":
		return executeEnvGrep(ctx, deps, rest)
	case "find":
		return executeEnvFind(ctx, deps, rest)
	case "cp":
		return executeEnvCopy(ctx, deps, rest)
	default:
		return "", fmt.Errorf("unknown env command %q (run `pi-go env --help`)", sub)
	}
}

func requireEnvs(deps Deps) (EnvironmentAccess, error) {
	if deps.Envs == nil {
		return nil, fmt.Errorf("environment manager is not available")
	}
	return deps.Envs, nil
}

func executeEnvList(deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env list")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env list [--json]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 0 {
		return "", fmt.Errorf("env list takes no positional arguments")
	}
	envs, err := requireEnvs(deps)
	if err != nil {
		return "", err
	}
	infos := envs.List()
	if *jsonOut {
		return formatJSON(infos)
	}
	activeID := ""
	if deps.Session != nil && !deps.DisableEnvSwitch {
		if id, _ := deps.Session.ActiveEnvironment(); strings.TrimSpace(id) != "" {
			activeID = env.NormalizeID(id)
		}
	}
	if len(infos) == 0 {
		return "(no environments configured)", nil
	}
	var out strings.Builder
	for i, info := range infos {
		if i > 0 {
			out.WriteByte('\n')
		}
		marker := ""
		if activeID != "" && info.ID == activeID {
			marker = " *"
		}
		osArch := formatOSArch(info.OS, info.Arch)
		name := info.Name
		if name == "" {
			name = info.ID
		}
		fmt.Fprintf(&out, "%s%s\tname=%s\tdriver=%s\tstatus=%s\tplatform=%s",
			info.ID, marker, name, info.Driver, info.Status, osArch)
		if info.DefaultCWD != "" {
			fmt.Fprintf(&out, "\tdefaultCwd=%s", info.DefaultCWD)
		}
		if info.Description != "" {
			fmt.Fprintf(&out, "\tdescription=%s", info.Description)
		}
	}
	return out.String(), nil
}

func executeEnvInfo(deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env info")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env info <id> [--json]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 1 {
		return "", fmt.Errorf("env info requires <id>")
	}
	envs, err := requireEnvs(deps)
	if err != nil {
		return "", err
	}
	id := fs.Arg(0)
	info, ok := envs.GetInfo(id)
	if !ok {
		return "", fmt.Errorf("%w: %q", env.ErrNotFound, id)
	}
	if *jsonOut {
		return formatJSON(info)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "id=%s\n", info.ID)
	if info.Name != "" {
		fmt.Fprintf(&out, "name=%s\n", info.Name)
	}
	fmt.Fprintf(&out, "driver=%s\n", info.Driver)
	fmt.Fprintf(&out, "status=%s\n", info.Status)
	if osArch := formatOSArch(info.OS, info.Arch); osArch != "-" {
		fmt.Fprintf(&out, "platform=%s\n", osArch)
	}
	if info.PathStyle != "" {
		fmt.Fprintf(&out, "pathStyle=%s\n", info.PathStyle)
	}
	if info.DefaultCWD != "" {
		fmt.Fprintf(&out, "defaultCwd=%s\n", info.DefaultCWD)
	}
	if info.HomeDir != "" {
		fmt.Fprintf(&out, "homeDir=%s\n", info.HomeDir)
	}
	if info.Description != "" {
		fmt.Fprintf(&out, "description=%s\n", info.Description)
	}
	fmt.Fprintf(&out, "capabilities=exec:%t,fileIo:%t,pty:%t,search:%t",
		info.Capabilities.Exec, info.Capabilities.FileIO, info.Capabilities.PTY, info.Capabilities.Search)
	if info.LastError != "" {
		fmt.Fprintf(&out, "\nlastError=%s", info.LastError)
	}
	return out.String(), nil
}

func executeEnvTest(ctx context.Context, deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env test")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env test <id> [--json]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 1 {
		return "", fmt.Errorf("env test requires <id>")
	}
	id := strings.TrimSpace(fs.Arg(0))
	if id == "" {
		return "", fmt.Errorf("env test requires <id>")
	}
	var (
		info env.Info
		err  error
	)
	switch {
	case deps.TestEnvironment != nil:
		info, err = deps.TestEnvironment(ctx, id)
	case deps.Envs != nil:
		type envTester interface {
			Test(ctx context.Context, id string) (env.Info, error)
		}
		if tester, ok := deps.Envs.(envTester); ok {
			info, err = tester.Test(ctx, id)
		} else {
			drv, acqErr := deps.Envs.Acquire(ctx, id)
			if acqErr != nil {
				return "", acqErr
			}
			info, err = drv.Ping(ctx)
		}
	default:
		return "", fmt.Errorf("environment manager is not available")
	}
	if err != nil {
		return "", err
	}
	if *jsonOut {
		return formatJSON(info)
	}
	return formatEnvTestResult(info), nil
}

func formatEnvTestResult(info env.Info) string {
	var out strings.Builder
	fmt.Fprintf(&out, "OK %s (driver=%s, status=%s", info.ID, info.Driver, info.Status)
	if osArch := formatOSArch(info.OS, info.Arch); osArch != "-" {
		fmt.Fprintf(&out, ", platform=%s", osArch)
	}
	if info.DefaultCWD != "" {
		fmt.Fprintf(&out, ", defaultCwd=%s", info.DefaultCWD)
	}
	out.WriteByte(')')
	return out.String()
}

func executeEnvUse(ctx context.Context, deps Deps, args []string) (string, error) {
	if deps.DisableEnvSwitch {
		return "", fmt.Errorf("this session does not support switching the active execution environment")
	}
	fs := newSilentFlagSet("env use")
	cwdFlag := fs.String("cwd", "", "target working directory")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return envUseHelp, nil
		}
		return "", err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return "", fmt.Errorf("env use requires <id> [cwd]")
	}
	if deps.Session == nil {
		return "", fmt.Errorf("env use requires an active session")
	}
	id := fs.Arg(0)
	cwd := *cwdFlag
	if fs.NArg() == 2 {
		if cwd != "" {
			return "", fmt.Errorf("specify cwd either positionally or via --cwd, not both")
		}
		cwd = fs.Arg(1)
	}
	if deps.Envs != nil {
		if _, ok := deps.Envs.GetInfo(id); !ok {
			return "", fmt.Errorf("%w: %q", env.ErrNotFound, id)
		}
	}
	result, err := deps.Session.SwitchEnvironment(ctx, id, cwd)
	if err != nil {
		return "", err
	}
	if *jsonOut {
		return formatJSON(result)
	}
	switch result.State {
	case "accepted":
		if result.CWD != "" {
			return fmt.Sprintf("Switched active environment to %s (cwd: %s). Subsequent tool calls now run in %s (any sibling tool calls in the same batch ran in the previous environment).", result.EnvironmentID, result.CWD, result.EnvironmentID), nil
		}
		return fmt.Sprintf("Switched active environment to %s. Subsequent tool calls now run in %s (any sibling tool calls in the same batch ran in the previous environment).", result.EnvironmentID, result.EnvironmentID), nil
	case "completed":
		return fmt.Sprintf("Active environment switched to %s (cwd: %s).", result.EnvironmentID, result.CWD), nil
	default:
		if result.Error != "" {
			return fmt.Sprintf("Environment switch to %s: %s (%s)", result.EnvironmentID, result.State, result.Error), nil
		}
		return fmt.Sprintf("Environment switch to %s: %s", result.EnvironmentID, result.State), nil
	}
}

func executeEnvExec(ctx context.Context, deps Deps, args []string, report func(string), allowSpillWithReport bool) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return envExecHelp, nil
	}
	var (
		envID   string
		cwd     string
		cmdArgs []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rem := args[i+1:]
			if envID == "" {
				if len(rem) < 2 {
					return "", fmt.Errorf("env exec requires <id> and <cmd...>")
				}
				envID = rem[0]
				cmdArgs = rem[1:]
			} else {
				cmdArgs = rem
			}
			break
		}
		if (arg == "--help" || arg == "-h") && len(cmdArgs) == 0 {
			return envExecHelp, nil
		}
		if arg == "--cwd" && len(cmdArgs) == 0 {
			if i+1 >= len(args) {
				return "", fmt.Errorf("--cwd requires a value")
			}
			i++
			cwd = args[i]
			continue
		}
		if strings.HasPrefix(arg, "--cwd=") && len(cmdArgs) == 0 {
			cwd = strings.TrimPrefix(arg, "--cwd=")
			continue
		}
		if envID == "" {
			if strings.HasPrefix(arg, "-") {
				return "", fmt.Errorf("unknown flag %q for env exec (use `--` before command flags)", arg)
			}
			envID = arg
			continue
		}
		cmdArgs = args[i:]
		break
	}
	if envID == "" || len(cmdArgs) == 0 {
		return "", fmt.Errorf("env exec requires <id> [--cwd <dir>] [--] <cmd...>")
	}
	envs, err := requireEnvs(deps)
	if err != nil {
		return "", err
	}
	drv, err := envs.Acquire(ctx, envID)
	if err != nil {
		return "", err
	}
	info := drv.SnapshotInfo()
	baseDir := defaultWorkingDirForEnv(deps, drv)
	resolvedCWD := baseDir
	if cwd != "" {
		resolvedCWD, err = env.ResolveEnvPath(ctx, drv, baseDir, cwd)
		if err != nil {
			return "", err
		}
	}

	execReq := env.ExecRequest{
		WorkingDir: resolvedCWD,
		UnsetEnv:   append([]string(nil), strippedSessionEnvKeys...),
	}
	// Multi-argument invocations run shell-free via ExecRequest.Args (preventing
	// Windows cmd.exe quoting/injection bugs); reserve ExecRequest.Command for a
	// single shell-command string.
	if len(cmdArgs) == 1 {
		execReq.Command = cmdArgs[0]
		execReq.ShellPath = info.Config.ShellPath
		execReq.CommandPrefix = info.Config.CommandPrefix
	} else {
		execReq.Args = append([]string(nil), cmdArgs...)
	}
	// CRITICAL SECURITY INVARIANT: Never pass Core os.Environ() to non-local
	// environments. Non-local drivers merge only their own Config.Env.
	if drv.Kind() == env.DriverLocal {
		execReq.InheritHostEnv = true
	} else {
		execReq.InheritHostEnv = false
		execReq.BaseEnv = nil
		execReq.EnvOverlay = nil
	}

	artifactDir := ""
	if deps.Assets != nil {
		artifactDir = strings.TrimSpace(deps.Assets.ArtifactDir())
	}
	enableSpill := artifactDir != "" && !deps.SkipExecSpill && (report == nil || allowSpillWithReport)
	var mu sync.Mutex
	capture := newEnvExecOutputBuffer(
		tool.DefaultMaxOutputLines,
		tool.DefaultMaxOutputBytes,
		maxEnvExecSpillBytes,
		enableSpill,
	)
	sink := func(chunk []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(chunk) == 0 {
			return nil
		}
		mu.Lock()
		text := capture.append(chunk)
		mu.Unlock()
		if report != nil && text != "" {
			report(text)
		}
		return nil
	}

	status, execErr := drv.Exec(ctx, execReq, sink)
	mu.Lock()
	trailing := capture.finish()
	output := capture.finalize(artifactDir)
	mu.Unlock()
	if report != nil && trailing != "" {
		report(trailing)
	}
	if execErr != nil {
		return output, execErr
	}
	if status.HasCode && status.Code != 0 {
		if output == "" {
			output = "(no output)"
		}
		return output, fmt.Errorf("command exited with code %d", status.Code)
	}
	if output == "" {
		return "(no output)", nil
	}
	return output, nil
}

func executeEnvRead(ctx context.Context, deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env read")
	offset := fs.Int("offset", 0, "1-indexed starting line")
	limit := fs.Int("limit", 0, "maximum lines to read")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env read <id> <path> [--offset N] [--limit N]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 2 {
		return "", fmt.Errorf("env read requires <id> <path>")
	}
	suite, err := acquireEnvFilesystemSuite(ctx, deps, fs.Arg(0))
	if err != nil {
		return "", err
	}
	input := tool.ReadInput{Path: fs.Arg(1)}
	if flagWasSet(fs, "offset") {
		v := *offset
		input.Offset = &v
	}
	if flagWasSet(fs, "limit") {
		v := *limit
		input.Limit = &v
	}
	res, err := suite.Read(ctx, input)
	if err != nil {
		return "", err
	}
	return toolResultToText(res), nil
}

func executeEnvWrite(ctx context.Context, deps Deps, args []string, stdin string) (string, error) {
	fs := newSilentFlagSet("env write")
	contentFlag := fs.String("content", "", "file content (defaults to stdin)")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env write <id> <path> [--content TEXT]\n(Reads content from stdin when --content is omitted.)\n", nil
		}
		return "", err
	}
	if fs.NArg() != 2 {
		return "", fmt.Errorf("env write requires <id> <path>")
	}
	suite, err := acquireEnvFilesystemSuite(ctx, deps, fs.Arg(0))
	if err != nil {
		return "", err
	}
	content := stdin
	if flagWasSet(fs, "content") {
		content = *contentFlag
	}
	res, err := suite.Write(ctx, tool.WriteInput{Path: fs.Arg(1), Content: content})
	if err != nil {
		return "", err
	}
	return toolResultToText(res), nil
}

func executeEnvEdit(ctx context.Context, deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env edit")
	oldText := fs.String("old", "", "exact text to replace")
	newText := fs.String("new", "", "replacement text")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env edit <id> <path> --old TEXT --new TEXT\n", nil
		}
		return "", err
	}
	if fs.NArg() != 2 {
		return "", fmt.Errorf("env edit requires <id> <path> --old TEXT --new TEXT")
	}
	if !flagWasSet(fs, "old") || !flagWasSet(fs, "new") {
		return "", fmt.Errorf("env edit requires both --old and --new")
	}
	suite, err := acquireEnvFilesystemSuite(ctx, deps, fs.Arg(0))
	if err != nil {
		return "", err
	}
	res, err := suite.Edit(ctx, tool.EditInput{
		Path:  fs.Arg(1),
		Edits: []tool.Edit{{OldText: *oldText, NewText: *newText}},
	})
	if err != nil {
		return "", err
	}
	return toolResultToText(res), nil
}

func executeEnvLs(ctx context.Context, deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env ls")
	limit := fs.Int("limit", 0, "maximum number of entries")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env ls <id> [path] [--limit N]\n", nil
		}
		return "", err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return "", fmt.Errorf("env ls requires <id> [path]")
	}
	suite, err := acquireEnvFilesystemSuite(ctx, deps, fs.Arg(0))
	if err != nil {
		return "", err
	}
	var input tool.LsInput
	if fs.NArg() == 2 {
		p := fs.Arg(1)
		input.Path = &p
	}
	if flagWasSet(fs, "limit") {
		v := *limit
		input.Limit = &v
	}
	res, err := suite.Ls(ctx, input)
	if err != nil {
		return "", err
	}
	return toolResultToText(res), nil
}

func executeEnvGrep(ctx context.Context, deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env grep")
	glob := fs.String("glob", "", "filter files by glob")
	ignoreCaseShort := fs.Bool("i", false, "case-insensitive search")
	ignoreCaseLong := fs.Bool("ignore-case", false, "case-insensitive search")
	literal := fs.Bool("literal", false, "treat pattern as literal string")
	contextLines := fs.Int("context", 0, "context lines around match")
	limit := fs.Int("limit", 0, "maximum matches")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env grep <id> <pattern> [path] [--glob G] [-i] [--literal] [--context N] [--limit N]\n", nil
		}
		return "", err
	}
	if fs.NArg() < 2 || fs.NArg() > 3 {
		return "", fmt.Errorf("env grep requires <id> <pattern> [path]")
	}
	suite, err := acquireEnvFilesystemSuite(ctx, deps, fs.Arg(0))
	if err != nil {
		return "", err
	}
	input := tool.GrepInput{Pattern: fs.Arg(1)}
	if fs.NArg() == 3 {
		p := fs.Arg(2)
		input.Path = &p
	}
	if flagWasSet(fs, "glob") {
		g := *glob
		input.Glob = &g
	}
	if *ignoreCaseShort || *ignoreCaseLong {
		v := true
		input.IgnoreCase = &v
	}
	if *literal {
		v := true
		input.Literal = &v
	}
	if flagWasSet(fs, "context") {
		v := *contextLines
		input.Context = &v
	}
	if flagWasSet(fs, "limit") {
		v := *limit
		input.Limit = &v
	}
	res, err := suite.Grep(ctx, input)
	if err != nil {
		return "", err
	}
	return toolResultToText(res), nil
}

func executeEnvFind(ctx context.Context, deps Deps, args []string) (string, error) {
	fs := newSilentFlagSet("env find")
	limit := fs.Int("limit", 0, "maximum results")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go env find <id> <pattern> [path] [--limit N]\n", nil
		}
		return "", err
	}
	if fs.NArg() < 2 || fs.NArg() > 3 {
		return "", fmt.Errorf("env find requires <id> <pattern> [path]")
	}
	suite, err := acquireEnvFilesystemSuite(ctx, deps, fs.Arg(0))
	if err != nil {
		return "", err
	}
	input := tool.FindInput{Pattern: fs.Arg(1)}
	if fs.NArg() == 3 {
		p := fs.Arg(2)
		input.Path = &p
	}
	if flagWasSet(fs, "limit") {
		v := *limit
		input.Limit = &v
	}
	res, err := suite.Find(ctx, input)
	if err != nil {
		return "", err
	}
	return toolResultToText(res), nil
}

func executeEnvCopy(ctx context.Context, deps Deps, args []string) (string, error) {
	if len(args) > 0 && isHelpArg(args[0]) {
		return "Usage: pi-go env cp <srcEnv>:<srcPath> <dstEnv>:<dstPath>\n", nil
	}
	if len(args) != 2 {
		return "", fmt.Errorf("env cp requires <srcEnv>:<srcPath> <dstEnv>:<dstPath>")
	}
	srcEnvID, srcPath, err := parseEnvPathSpec(args[0])
	if err != nil {
		return "", fmt.Errorf("invalid source %q: %w", args[0], err)
	}
	dstEnvID, dstPath, err := parseEnvPathSpec(args[1])
	if err != nil {
		return "", fmt.Errorf("invalid destination %q: %w", args[1], err)
	}
	envs, err := requireEnvs(deps)
	if err != nil {
		return "", err
	}
	srcDrv, err := envs.Acquire(ctx, srcEnvID)
	if err != nil {
		return "", err
	}
	dstDrv, err := envs.Acquire(ctx, dstEnvID)
	if err != nil {
		return "", err
	}
	resolvedSrc, err := env.ResolveEnvPath(ctx, srcDrv, defaultWorkingDirForEnv(deps, srcDrv), srcPath)
	if err != nil {
		return "", err
	}
	resolvedDst, err := env.ResolveEnvPath(ctx, dstDrv, defaultWorkingDirForEnv(deps, dstDrv), dstPath)
	if err != nil {
		return "", err
	}
	copied, err := env.CopyPath(ctx, srcDrv, resolvedSrc, dstDrv, resolvedDst)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Copied %d bytes from %s:%s to %s:%s", copied, srcDrv.ID(), resolvedSrc, dstDrv.ID(), resolvedDst), nil
}

func parseEnvPathSpec(spec string) (envID, path string, err error) {
	id, p, ok := strings.Cut(spec, ":")
	if !ok || strings.TrimSpace(id) == "" || strings.TrimSpace(p) == "" {
		return "", "", fmt.Errorf("expected <envId>:<path>")
	}
	id = env.NormalizeID(id)
	if err := env.ValidateID(id); err != nil {
		return "", "", err
	}
	return id, p, nil
}

func acquireEnvFilesystemSuite(ctx context.Context, deps Deps, envID string) (*tool.FilesystemSuite, error) {
	envs, err := requireEnvs(deps)
	if err != nil {
		return nil, err
	}
	drv, err := envs.Acquire(ctx, envID)
	if err != nil {
		return nil, err
	}
	workingDir := defaultWorkingDirForEnv(deps, drv)
	if workingDir == "" {
		if drv.Kind() == env.DriverLocal {
			workingDir, _ = os.Getwd()
			if workingDir == "" {
				workingDir = "."
			}
		} else {
			workingDir = "/"
			if drv.PathStyle() == env.PathStyleWindows {
				workingDir = "."
			}
		}
	}
	return tool.NewFilesystemSuite(tool.FilesystemOptions{
		WorkingDir: workingDir,
		Env:        drv,
	})
}

func defaultWorkingDirForEnv(deps Deps, drv env.Driver) string {
	if drv == nil {
		return ""
	}
	if deps.Session != nil {
		activeID, activeCWD := deps.Session.ActiveEnvironment()
		if activeID == drv.ID() && activeCWD != "" {
			return activeCWD
		}
	}
	info := drv.SnapshotInfo()
	if info.DefaultCWD != "" {
		return info.DefaultCWD
	}
	if info.HomeDir != "" {
		return info.HomeDir
	}
	if drv.Kind() == env.DriverLocal {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			return wd
		}
	}
	return ""
}

func formatOSArch(osName, arch string) string {
	switch {
	case osName != "" && arch != "":
		return osName + "/" + arch
	case osName != "":
		return osName
	case arch != "":
		return arch
	default:
		return "-"
	}
}

func toolResultToText(res tool.ToolResult) string {
	if res.Text != "" {
		return res.Text
	}
	if len(res.Content) == 0 {
		return ""
	}
	var parts []string
	for _, block := range res.Content {
		switch b := block.(type) {
		case llm.TextBlock:
			parts = append(parts, b.Text())
		case llm.ImageBlock:
			parts = append(parts, fmt.Sprintf("[image attachment: %s (%d bytes)]", b.MediaType(), len(b.Data())))
		}
	}
	return strings.Join(parts, "\n")
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func truncateUTF8TailBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

const maxEnvExecSpillBytes = 32 * 1024 * 1024 // 32 MiB hard disk spill cap

type envExecOutputBuffer struct {
	maxLines        int
	maxBytes        int
	maxRollingBytes int
	maxSpillBytes   int
	enableSpill     bool

	pendingUTF8        []byte
	tail               []byte
	tailAtLineBoundary bool

	spillBuf    bytes.Buffer
	spillCapped bool

	totalBytes     uint64
	completedLines uint64
	hasOpenLine    bool
}

func newEnvExecOutputBuffer(maxLines, maxBytes, maxSpillBytes int, enableSpill bool) *envExecOutputBuffer {
	if maxLines <= 0 {
		maxLines = tool.DefaultMaxOutputLines
	}
	if maxBytes <= 0 {
		maxBytes = tool.DefaultMaxOutputBytes
	}
	if maxSpillBytes <= 0 {
		maxSpillBytes = maxEnvExecSpillBytes
	}
	return &envExecOutputBuffer{
		maxLines:           maxLines,
		maxBytes:           maxBytes,
		maxRollingBytes:    maxBytes * 2,
		maxSpillBytes:      maxSpillBytes,
		enableSpill:        enableSpill,
		tailAtLineBoundary: true,
	}
}

func (b *envExecOutputBuffer) append(chunk []byte) string {
	if len(chunk) == 0 {
		return ""
	}
	if b.enableSpill {
		if b.spillBuf.Len() < b.maxSpillBytes {
			remaining := b.maxSpillBytes - b.spillBuf.Len()
			if len(chunk) <= remaining {
				_, _ = b.spillBuf.Write(chunk)
			} else {
				_, _ = b.spillBuf.Write(chunk[:remaining])
				b.spillCapped = true
			}
		} else {
			b.spillCapped = true
		}
	}
	decoded := b.decodeUTF8(chunk, false)
	b.appendDecoded(decoded)
	return decoded
}

func (b *envExecOutputBuffer) finish() string {
	decoded := b.decodeUTF8(nil, true)
	b.appendDecoded(decoded)
	return decoded
}

func (b *envExecOutputBuffer) decodeUTF8(chunk []byte, final bool) string {
	if len(b.pendingUTF8) == 0 && len(chunk) == 0 {
		return ""
	}
	combined := chunk
	if len(b.pendingUTF8) > 0 {
		combined = make([]byte, 0, len(b.pendingUTF8)+len(chunk))
		combined = append(combined, b.pendingUTF8...)
		combined = append(combined, chunk...)
		b.pendingUTF8 = nil
	}
	var out strings.Builder
	out.Grow(len(combined))
	for len(combined) > 0 {
		if !utf8.FullRune(combined) {
			if final {
				for len(combined) > 0 {
					r, w := utf8.DecodeRune(combined)
					out.WriteRune(r)
					combined = combined[w:]
				}
			} else {
				b.pendingUTF8 = append([]byte(nil), combined...)
			}
			break
		}
		r, w := utf8.DecodeRune(combined)
		out.WriteRune(r)
		combined = combined[w:]
	}
	return out.String()
}

func (b *envExecOutputBuffer) appendDecoded(text string) {
	if text == "" {
		return
	}
	b.totalBytes += uint64(len(text))
	b.tail = append(b.tail, text...)
	if len(b.tail) > b.maxRollingBytes*2 {
		b.trimTail()
	}
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			b.completedLines++
			b.hasOpenLine = false
		} else {
			b.hasOpenLine = true
		}
	}
}

func (b *envExecOutputBuffer) trimTail() {
	if len(b.tail) <= b.maxRollingBytes {
		return
	}
	start := len(b.tail) - b.maxRollingBytes
	for start < len(b.tail) && !utf8.RuneStart(b.tail[start]) {
		start++
	}
	if start > 0 {
		b.tailAtLineBoundary = b.tail[start-1] == '\n'
	}
	b.tail = append([]byte(nil), b.tail[start:]...)
}

func (b *envExecOutputBuffer) totalLines() uint64 {
	if b.hasOpenLine {
		return b.completedLines + 1
	}
	return b.completedLines
}

func (b *envExecOutputBuffer) tailText() (text string, singleLinePartial bool) {
	if b.tailAtLineBoundary {
		return string(b.tail), false
	}
	if firstNL := bytes.IndexByte(b.tail, '\n'); firstNL >= 0 && firstNL+1 < len(b.tail) {
		return string(b.tail[firstNL+1:]), false
	}
	raw := b.tail
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	return string(raw), true
}

func (b *envExecOutputBuffer) finalize(artifactDir string) string {
	totalLines := b.totalLines()
	if totalLines <= uint64(b.maxLines) && b.totalBytes <= uint64(b.maxBytes) {
		return string(b.tail)
	}

	var artifactRef string
	if b.enableSpill && artifactDir != "" {
		if fullPath, err := tool.WriteCoreArtifact(artifactDir, "pi-control-", b.spillBuf.Bytes()); err == nil {
			artifactRef = filepath.Base(fullPath)
		}
	}

	formatFooter := func(startLine, endLine uint64, partialBytes int, lastLinePartial bool) string {
		var suffix string
		switch {
		case artifactRef != "" && b.spillCapped:
			capLabel := formatSpillCap(b.maxSpillBytes)
			suffix = fmt.Sprintf("Output exceeded %s spill cap (first %s archived). %s", capLabel, capLabel, formatCoreArtifactHint(artifactRef))
		case artifactRef != "":
			suffix = formatCoreArtifactHint(artifactRef)
		default:
			suffix = "Output truncated."
		}
		if lastLinePartial {
			return fmt.Sprintf("[Showing last %d bytes of line %d (%d bytes total). %s]", partialBytes, totalLines, b.totalBytes, suffix)
		}
		return fmt.Sprintf("[Showing lines %d-%d of %d (%d bytes total). %s]", startLine, endLine, totalLines, b.totalBytes, suffix)
	}

	estFooterA := formatFooter(totalLines, totalLines, b.maxBytes, false)
	estFooterB := formatFooter(totalLines, totalLines, b.maxBytes, true)
	footerReserve := len(estFooterA)
	if len(estFooterB) > footerReserve {
		footerReserve = len(estFooterB)
	}
	availBytes := b.maxBytes - footerReserve - 2
	if availBytes < 0 {
		availBytes = 0
	}
	availLines := b.maxLines - 2
	if availLines < 1 {
		availLines = 1
	}

	content, singleLinePartial := b.tailText()
	var (
		shown           string
		shownLines      int
		lastLinePartial bool
	)
	if singleLinePartial {
		shown = truncateUTF8TailBytes(content, availBytes)
		shownLines = 1
		lastLinePartial = true
	} else {
		shown, shownLines, lastLinePartial = extractTailLines(content, availLines, availBytes)
	}

	var startLine uint64 = 1
	if uint64(shownLines) <= totalLines && shownLines > 0 {
		startLine = totalLines - uint64(shownLines) + 1
	} else if totalLines > 0 {
		startLine = totalLines
	}
	footer := formatFooter(startLine, totalLines, len(shown), lastLinePartial)
	if shown == "" {
		return footer
	}
	return shown + "\n\n" + footer
}

func extractTailLines(content string, maxLines, maxBytes int) (string, int, bool) {
	if content == "" {
		return "", 0, false
	}
	trimmed := strings.TrimSuffix(content, "\n")
	lines := strings.Split(trimmed, "\n")
	if maxLines <= 0 {
		maxLines = 1
	}
	kept := make([]string, 0, min(len(lines), maxLines))
	keptBytes := 0
	lastLinePartial := false
	for i := len(lines) - 1; i >= 0 && len(kept) < maxLines; i-- {
		line := lines[i]
		add := len(line)
		if len(kept) > 0 {
			add++ // '\n'
		}
		if keptBytes+add > maxBytes {
			if len(kept) == 0 {
				kept = append(kept, truncateUTF8TailBytes(line, maxBytes))
				lastLinePartial = true
			}
			break
		}
		kept = append(kept, line)
		keptBytes += add
	}
	for l, r := 0, len(kept)-1; l < r; l, r = l+1, r-1 {
		kept[l], kept[r] = kept[r], kept[l]
	}
	return strings.Join(kept, "\n"), len(kept), lastLinePartial
}

func formatSpillCap(bytes int) string {
	const mib = 1024 * 1024
	if bytes >= mib && bytes%mib == 0 {
		return fmt.Sprintf("%d MiB", bytes/mib)
	}
	return fmt.Sprintf("%d bytes", bytes)
}
