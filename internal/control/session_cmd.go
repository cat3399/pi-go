package control

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

const sessionHelp = `Usage: pi-go session <command> [options]

Commands:
  info [--json]            Show live metadata, environment, model, and thinking level
  list [--json]            List saved sessions
  history --help           Read original dialogue, raw entries, or search history
  context --help           Inspect usage, submit a short handoff, or request one

Accepted context changes run after the current tool batch at the next settled
turn boundary; ` + "`session context status`" + ` reports completion.
`

const sessionHistoryHelp = `Usage: pi-go session history <read|search|windows> [options]

  read [--id ID] [--view dialogue|raw] [--entry ID ...]
  search [QUERY | --query QUERY] [--id ID] [--view dialogue|raw] [--case-sensitive]
  windows [--id ID]

Range options: --window initial|current|ID, --leaf ID, --from ID, --to ID,
--limit N (complete matching records; 0 means all), --json.
`

const sessionContextHelp = `Usage: pi-go session context <status|new|compact> [options]

  status [--json]
  new (--handoff-stdin | --handoff TEXT | --handoff-file PATH) [--request-id ID] [--json]
  compact [--instructions TEXT] [--request-id ID] [--json]

new uses an already-written short handoff without another model call.
Original history remains readable via ` + "`pi session history`" + `.
`

func executeSession(ctx context.Context, deps Deps, args []string, stdin string) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return sessionHelp, nil
	}
	// Support optional leading --json / --id flags (matching surface/cli/session.go)
	// as well as trailing flags on subcommands.
	rootJSON := false
	rootID := ""
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--json" {
			rootJSON = true
			i++
			continue
		}
		if arg == "--id" && i+1 < len(args) {
			rootID = args[i+1]
			i += 2
			continue
		}
		if strings.HasPrefix(arg, "--id=") {
			rootID = strings.TrimPrefix(arg, "--id=")
			i++
			continue
		}
		break
	}
	rest := args[i:]
	if len(rest) == 0 || isHelpArg(rest[0]) {
		return sessionHelp, nil
	}
	switch rest[0] {
	case "info":
		return executeSessionInfo(deps, rest[1:], rootJSON)
	case "list":
		return executeSessionList(deps, rest[1:], rootJSON)
	case "context":
		return executeSessionContext(ctx, deps, rest[1:], stdin, rootJSON)
	case "history":
		return executeSessionHistory(deps, rest[1:], rootID, rootJSON)
	default:
		return "", fmt.Errorf("unknown session command %q (run `pi session --help`)", rest[0])
	}
}

func executeSessionInfo(deps Deps, args []string, defaultJSON bool) (string, error) {
	fs := newSilentFlagSet("session info")
	jsonOut := fs.Bool("json", defaultJSON, "JSON output")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go session info [--json]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 0 {
		return "", fmt.Errorf("session info takes no positional arguments")
	}
	if deps.Session == nil {
		return "", fmt.Errorf("no active session available")
	}
	info := deps.Session.LiveInfo()
	if *jsonOut {
		return formatJSON(info)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "session=%s\n", info.SessionID)
	if info.EnvironmentID != "" {
		fmt.Fprintf(&out, "environment=%s\n", info.EnvironmentID)
	}
	if info.ActiveEnvironmentID != "" {
		fmt.Fprintf(&out, "activeEnvironment=%s\n", info.ActiveEnvironmentID)
	}
	if info.ActiveCWD != "" {
		fmt.Fprintf(&out, "cwd=%s\n", info.ActiveCWD)
	}
	if info.Provider != "" || info.Model != "" {
		fmt.Fprintf(&out, "model=%s/%s\n", info.Provider, info.Model)
	}
	if info.ThinkingLevel != "" {
		fmt.Fprintf(&out, "reasoning=%s\n", info.ThinkingLevel)
	}
	if info.SessionName != "" {
		fmt.Fprintf(&out, "name=%s\n", info.SessionName)
	}
	if info.Phase != "" {
		fmt.Fprintf(&out, "phase=%s\n", info.Phase)
	}
	fmt.Fprintf(&out, "messages=%d", info.MessageCount)
	if info.ContextUsage != nil {
		if info.ContextUsage.Tokens != nil && info.ContextUsage.Percent != nil {
			fmt.Fprintf(&out, "\ncontext=%d/%d (%.1f%%)", *info.ContextUsage.Tokens, info.ContextUsage.ContextWindow, *info.ContextUsage.Percent)
		} else if info.ContextUsage.ContextWindow > 0 {
			fmt.Fprintf(&out, "\ncontextWindow=%d", info.ContextUsage.ContextWindow)
		}
	}
	return out.String(), nil
}

func executeSessionList(deps Deps, args []string, defaultJSON bool) (string, error) {
	fs := newSilentFlagSet("session list")
	jsonOut := fs.Bool("json", defaultJSON, "JSON output")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go session list [--json]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 0 {
		return "", fmt.Errorf("session list takes no positional arguments")
	}
	var (
		values []session.SessionInfo
		err    error
	)
	switch {
	case deps.ListSessions != nil:
		values, err = deps.ListSessions()
	case deps.Assets != nil && deps.Assets.AgentDir() != "":
		values, err = session.ListAllSessionsInAgentDir(deps.Assets.AgentDir(), nil)
	default:
		return "", fmt.Errorf("session listing is not available")
	}
	if err != nil {
		return "", err
	}
	if *jsonOut {
		return formatJSON(values)
	}
	if len(values) == 0 {
		return "(no sessions found)", nil
	}
	var out strings.Builder
	for i, value := range values {
		if i > 0 {
			out.WriteByte('\n')
		}
		envID := env.NormalizeID(value.EnvironmentID)
		fmt.Fprintf(&out, "%s\t%s\t%s\t%s", value.ID, envID, value.Cwd, value.Name)
	}
	return out.String(), nil
}

func executeSessionContext(ctx context.Context, deps Deps, args []string, stdin string, defaultJSON bool) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return sessionContextHelp, nil
	}
	sub := args[0]
	if deps.Session == nil {
		return "", fmt.Errorf("no active session available")
	}
	switch sub {
	case "status":
		fs := newSilentFlagSet("session context status")
		jsonOut := fs.Bool("json", defaultJSON, "JSON output")
		if err := parseInterleavedFlags(fs, args[1:]); err != nil {
			if isHelpErr(err) {
				return "Usage: pi-go session context status [--json]\n", nil
			}
			return "", err
		}
		if fs.NArg() != 0 {
			return "", fmt.Errorf("session context status takes no positional arguments")
		}
		status, err := deps.Session.ContextStatus()
		if err != nil {
			return "", err
		}
		if *jsonOut {
			return formatJSON(status)
		}
		var out strings.Builder
		fmt.Fprintf(&out, "Session %s · window %s\nEstimated used: %d tokens; remaining: %d; window: %d\nReminder at remaining: %d tokens; handoff at remaining: %d tokens",
			status.SessionID, status.WindowID, status.EstimatedTokens, status.RemainingTokens, status.ContextWindow, status.ReminderTokens, status.ReserveTokens)
		if status.Change != nil {
			out.WriteByte('\n')
			writeContextChangeSummary(&out, *status.Change)
		}
		return out.String(), nil

	case "new":
		fs := newSilentFlagSet("session context new")
		handoff := fs.String("handoff", "", "short handoff text")
		handoffFile := fs.String("handoff-file", "", "read handoff text from file")
		handoffStdin := fs.Bool("handoff-stdin", false, "read handoff text from stdin")
		requestID := fs.String("request-id", "", "stable handoff retry ID")
		jsonOut := fs.Bool("json", defaultJSON, "JSON output")
		if err := parseInterleavedFlags(fs, args[1:]); err != nil {
			if isHelpErr(err) {
				return sessionContextHelp, nil
			}
			return "", err
		}
		if fs.NArg() != 0 {
			return "", fmt.Errorf("unexpected arguments for session context new")
		}
		sources := 0
		if flagWasSet(fs, "handoff") {
			sources++
		}
		if flagWasSet(fs, "handoff-file") {
			sources++
		}
		if *handoffStdin {
			sources++
		}
		if sources != 1 {
			return "", fmt.Errorf("session context new requires exactly one of --handoff-stdin, --handoff, or --handoff-file")
		}
		var handoffText string
		switch {
		case *handoffStdin:
			handoffText = stdin
		case flagWasSet(fs, "handoff-file"):
			text, err := readHandoffFile(ctx, deps, *handoffFile)
			if err != nil {
				return "", err
			}
			handoffText = text
		default:
			handoffText = *handoff
		}
		result, err := deps.Session.RequestContextChange(ctx, agent.ContextChangeRequest{
			ID:      *requestID,
			Mode:    "handoff",
			Handoff: handoffText,
		})
		if err != nil {
			return "", err
		}
		if *jsonOut {
			return formatJSON(result)
		}
		var out strings.Builder
		writeContextChangeSummary(&out, result)
		return out.String(), nil

	case "compact":
		fs := newSilentFlagSet("session context compact")
		instructions := fs.String("instructions", "", "summary instructions")
		requestID := fs.String("request-id", "", "stable request ID")
		jsonOut := fs.Bool("json", defaultJSON, "JSON output")
		if err := parseInterleavedFlags(fs, args[1:]); err != nil {
			if isHelpErr(err) {
				return sessionContextHelp, nil
			}
			return "", err
		}
		if fs.NArg() != 0 {
			return "", fmt.Errorf("unexpected arguments for session context compact")
		}
		result, err := deps.Session.RequestContextChange(ctx, agent.ContextChangeRequest{
			ID:           *requestID,
			Mode:         "compact",
			Instructions: *instructions,
		})
		if err != nil {
			return "", err
		}
		if *jsonOut {
			return formatJSON(result)
		}
		var out strings.Builder
		writeContextChangeSummary(&out, result)
		return out.String(), nil

	default:
		return "", fmt.Errorf("unknown session context command %q (run `pi session context --help`)", sub)
	}
}

func readHandoffFile(ctx context.Context, deps Deps, path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("handoff file path is required")
	}
	if deps.Session == nil {
		return "", fmt.Errorf("no active session available to read handoff file")
	}
	if deps.Envs == nil {
		return "", fmt.Errorf("environment manager is not available to read handoff file")
	}
	activeEnvID, activeCWD := deps.Session.ActiveEnvironment()
	drv, err := deps.Envs.Acquire(ctx, activeEnvID)
	if err != nil {
		return "", err
	}
	fio := drv.FileIO()
	if fio == nil {
		return "", fmt.Errorf("%w: environment %q does not support file IO", env.ErrUnsupported, activeEnvID)
	}
	resolved, err := env.ResolveEnvPath(ctx, drv, activeCWD, path)
	if err != nil {
		return "", err
	}
	rc, _, err := fio.OpenRead(ctx, resolved)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 4<<20))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func executeSessionHistory(deps Deps, args []string, defaultID string, defaultJSON bool) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return sessionHistoryHelp, nil
	}
	sub := args[0]
	query := session.HistoryViewQuery{View: "dialogue", IgnoreCase: true}
	fs := newSilentFlagSet("session history " + sub)
	sessionID := fs.String("id", defaultID, "target session ID")
	jsonOut := fs.Bool("json", defaultJSON, "JSON output")
	fs.StringVar(&query.View, "view", "dialogue", "dialogue or raw")
	fs.StringVar(&query.WindowID, "window", "", "context window ID")
	fs.StringVar(&query.FromID, "from", "", "inclusive first entry")
	fs.StringVar(&query.ToID, "to", "", "inclusive last entry")
	fs.IntVar(&query.Limit, "limit", 0, "maximum complete records (0 means all)")
	queryFlag := fs.String("query", "", "search query")
	fs.Func("entry", "entry ID (repeatable)", func(value string) error {
		query.EntryIDs = append(query.EntryIDs, value)
		return nil
	})
	fs.Func("leaf", "branch leaf ID", func(value string) error {
		v := value
		query.LeafID = &v
		return nil
	})
	caseSensitive := fs.Bool("case-sensitive", false, "case-sensitive search")

	if err := parseInterleavedFlags(fs, args[1:]); err != nil {
		if isHelpErr(err) {
			return sessionHistoryHelp, nil
		}
		return "", err
	}
	query.IgnoreCase = !*caseSensitive

	switch sub {
	case "read":
		if fs.NArg() != 0 {
			return "", fmt.Errorf("session history read takes no positional arguments")
		}
	case "windows":
		if fs.NArg() != 0 {
			return "", fmt.Errorf("session history windows takes no positional arguments")
		}
		query.View = "windows"
	case "search":
		switch {
		case *queryFlag != "" && fs.NArg() == 0:
			query.Search = *queryFlag
		case *queryFlag == "" && fs.NArg() == 1 && fs.Arg(0) != "":
			query.Search = fs.Arg(0)
		default:
			return "", fmt.Errorf("session history search requires one non-empty query (positional or --query)")
		}
	default:
		return "", fmt.Errorf("unknown session history command %q (run `pi session history --help`)", sub)
	}

	var (
		view session.HistoryView
		err  error
	)
	targetID := strings.TrimSpace(*sessionID)
	if targetID == "" || (deps.Session != nil && targetID == deps.Session.SessionID()) {
		if deps.Session == nil {
			return "", fmt.Errorf("no active session available; specify --id <session-id>")
		}
		view, err = deps.Session.ReadHistoryView(query)
	} else {
		if deps.ReadHistoryByID == nil {
			return "", fmt.Errorf("reading history for another session (%s) is not available", targetID)
		}
		view, err = deps.ReadHistoryByID(targetID, query)
	}
	if err != nil {
		return "", err
	}
	if *jsonOut {
		return formatJSON(view)
	}
	var out strings.Builder
	writeHistoryViewSummary(&out, view)
	return strings.TrimRight(out.String(), "\n"), nil
}

func writeContextChangeSummary(out *strings.Builder, value agent.ContextChangeResult) {
	fmt.Fprintf(out, "%s: %s (request %s", value.Mode, value.State, value.RequestID)
	if value.WindowID != "" {
		fmt.Fprintf(out, ", window %s", value.WindowID)
	}
	out.WriteString(")")
	if value.Error != "" {
		out.WriteByte('\n')
		out.WriteString(value.Error)
	}
}

func writeHistoryViewSummary(out *strings.Builder, view session.HistoryView) {
	fmt.Fprintf(out, "Session %s · branch leaf %s · view %s\n", view.SessionID, view.LeafID, view.View)
	if view.View == "windows" {
		for _, window := range view.Windows {
			fmt.Fprintf(out, "\nWindow %s · %s · previous %s · before entry %s\n", window.ID, window.Method, window.Previous, window.BeforeEntryID)
			if window.Handoff != "" {
				fmt.Fprintln(out, window.Handoff)
			}
		}
		return
	}
	for _, record := range view.Records {
		fmt.Fprintf(out, "\n[entry %s | window %s | %s | %s]\n", record.EntryID, record.WindowID, record.Role, record.Timestamp.Format("2006-01-02T15:04:05.000Z07:00"))
		if len(record.Raw) != 0 {
			fmt.Fprintln(out, string(record.Raw))
		}
		for _, block := range record.Blocks {
			fmt.Fprintf(out, "[block %d", block.Index)
			if block.Phase != "" {
				fmt.Fprintf(out, " | phase=%s", block.Phase)
			}
			fmt.Fprintln(out, "]")
			if block.Type == "text" {
				fmt.Fprintln(out, block.Text)
			} else {
				fmt.Fprintf(out, "[%s attachment; reference %s block %d; mime=%s name=%s]\n", block.Type, record.EntryID, block.Index, block.MIMEType, block.Name)
			}
		}
		for _, match := range record.Matches {
			fmt.Fprintf(out, "[block %d line %d byte %d] %s\n", match.Block, match.Line, match.Offset, match.Text)
		}
	}
	if view.NextEntryID != "" {
		fmt.Fprintf(out, "\nMore matching records: repeat this query with --from %q\n", view.NextEntryID)
	}
}
