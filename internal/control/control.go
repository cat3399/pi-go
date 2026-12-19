package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

const rootHelp = `Usage: pi-go <command> [args...]

Commands:
  env --help       Inspect, switch, and operate across execution environments
  session --help   Inspect sessions, manage context windows, and read history
  docs --help      List and read Core pi-go documentation
  artifact --help  Read Core-stored bash/terminal overflow artifacts

Run any subcommand with --help for detailed usage and options.
`

// Execute dispatches one in-process pi-go control invocation against a strict
// capability whitelist (help, env, session, docs, artifact).
func Execute(ctx context.Context, deps Deps, args []string, stdin string, report func(string)) (string, error) {
	return executeControl(ctx, deps, args, stdin, report, false)
}

func executeControl(ctx context.Context, deps Deps, args []string, stdin string, report func(string), allowSpillWithReport bool) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(args) == 0 || isHelpArg(args[0]) {
		return rootHelp, nil
	}
	switch args[0] {
	case "env":
		return executeEnv(ctx, deps, args[1:], stdin, report, allowSpillWithReport)
	case "session":
		return executeSession(ctx, deps, args[1:], stdin)
	case "docs":
		return executeDocs(ctx, deps, args[1:])
	case "artifact":
		return executeArtifact(ctx, deps, args[1:])
	default:
		return "", fmt.Errorf("unknown or disallowed pi-go control command %q (allowed: env, session, docs, artifact; run --help)", args[0])
	}
}

func isHelpArg(value string) bool {
	return value == "--help" || value == "-h" || value == "help"
}

func formatJSON(value any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// newSilentFlagSet creates a FlagSet that never writes directly to os.Stderr.
func newSilentFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseInterleavedFlags reorders recognized flags appearing after positional
// arguments so invocations like `read env1 /path --offset 10` work seamlessly,
// while preserving everything after `--` verbatim as positional arguments.
func parseInterleavedFlags(fs *flag.FlagSet, args []string) error {
	var options, positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		if arg == "-h" || arg == "--help" {
			return flag.ErrHelp
		}
		options = append(options, arg)
		name, _, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		boolean, ok := f.Value.(interface{ IsBoolFlag() bool })
		if !hasValue && !(ok && boolean.IsBoolFlag()) {
			if i+1 >= len(args) {
				return fmt.Errorf("flag needs an argument: %s", arg)
			}
			i++
			options = append(options, args[i])
		}
	}
	reordered := make([]string, 0, len(options)+1+len(positionals))
	reordered = append(reordered, options...)
	if len(positionals) > 0 {
		reordered = append(reordered, "--")
		reordered = append(reordered, positionals...)
	}
	return fs.Parse(reordered)
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func isHelpErr(err error) bool {
	return errors.Is(err, flag.ErrHelp)
}
