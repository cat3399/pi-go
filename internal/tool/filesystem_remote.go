package tool

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/cat3399/pi-go/internal/env"
)

const (
	remoteImageMemoryLimit = 8 * 1024 * 1024
	remoteImageMinSpoolCap = 64 * 1024 * 1024
)

func spoolRemoteImageSource(
	ctx context.Context,
	prefix []byte,
	prefixEOF bool,
	rest io.Reader,
	declaredSize int64,
	maxSpoolBytes int64,
) (imageSourceHandle, int64, func(), error) {
	if prefixEOF {
		return bytes.NewReader(prefix), int64(len(prefix)), nil, nil
	}
	if declaredSize > 0 && declaredSize > maxSpoolBytes {
		return nil, 0, nil, fmt.Errorf("%w: remote image exceeds safe spool limit", errImageOutput)
	}

	var (
		memBuf  bytes.Buffer
		tmpFile *os.File
		total   int64
	)
	memBuf.Write(prefix)
	total = int64(len(prefix))

	cleanupTmp := func() {
		if tmpFile != nil {
			name := tmpFile.Name()
			_ = tmpFile.Close()
			_ = os.Remove(name)
		}
	}

	writeChunk := func(chunk []byte) error {
		if total+int64(len(chunk)) > maxSpoolBytes {
			return fmt.Errorf("%w: remote image exceeds safe spool limit", errImageOutput)
		}
		if tmpFile == nil && total+int64(len(chunk)) > remoteImageMemoryLimit {
			f, err := os.CreateTemp("", "pi-remote-img-*")
			if err != nil {
				return err
			}
			tmpFile = f
			if memBuf.Len() > 0 {
				if _, err := tmpFile.Write(memBuf.Bytes()); err != nil {
					return err
				}
				memBuf.Reset()
			}
		}
		if tmpFile != nil {
			if _, err := tmpFile.Write(chunk); err != nil {
				return err
			}
		} else {
			memBuf.Write(chunk)
		}
		total += int64(len(chunk))
		return nil
	}

	buf := make([]byte, 32*1024)
	for {
		if err := contextFailure(ctx); err != nil {
			cleanupTmp()
			return nil, 0, nil, err
		}
		n, err := rest.Read(buf)
		if n > 0 {
			if wErr := writeChunk(buf[:n]); wErr != nil {
				cleanupTmp()
				return nil, 0, nil, wErr
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanupTmp()
			return nil, 0, nil, err
		}
		if n == 0 {
			cleanupTmp()
			return nil, 0, nil, io.ErrNoProgress
		}
	}

	if tmpFile != nil {
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			cleanupTmp()
			return nil, 0, nil, err
		}
		return tmpFile, total, cleanupTmp, nil
	}
	data := memBuf.Bytes()
	return bytes.NewReader(data), int64(len(data)), nil, nil
}

func (s *FilesystemSuite) findRemote(ctx context.Context, driver env.Driver, input FindInput, rootInput string) (ToolResult, error) {
	baseDir, err := s.workingDirForDriver(ctx, driver)
	if err != nil {
		return ToolResult{}, err
	}
	root, err := resolveToolPathForDriver(ctx, driver, baseDir, rootInput)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}
	style := driver.PathStyle()
	if fio := driver.FileIO(); fio != nil {
		info, statErr := fio.Stat(ctx, root)
		if statErr != nil {
			if failure := contextFailure(ctx); failure != nil {
				return ToolResult{Text: operationErrorText(failure)}, failure
			}
			if errors.Is(statErr, fs.ErrNotExist) {
				return ToolResult{}, fmt.Errorf("path not found: %s", root)
			}
			return ToolResult{}, statErr
		}
		if !info.IsDir {
			return ToolResult{}, fmt.Errorf("not a directory: %s", root)
		}
	}
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}

	limit := DefaultFindResults
	if input.Limit != nil {
		limit = *input.Limit
	}
	normalizedInput := normalizeRemoteSlashPattern(style, input.Pattern)
	matchAbsolutePath := env.IsAbsPath(style, input.Pattern)
	effectivePattern := normalizedInput
	if strings.Contains(normalizedInput, "/") && !matchAbsolutePath && !strings.HasPrefix(normalizedInput, "**/") && normalizedInput != "**" {
		effectivePattern = "**/" + normalizedInput
	}
	matcher, err := compileFindGlob(effectivePattern)
	if err != nil {
		return ToolResult{}, fmt.Errorf("invalid glob pattern %q: %w", input.Pattern, err)
	}
	if limit <= 0 {
		return ToolResult{Text: "No files found matching pattern"}, nil
	}

	runFind := func(args []string) ([]string, bool, bool, env.ExitStatus, error) {
		execCtx, cancelExec := context.WithCancel(ctx)
		defer cancelExec()

		var (
			mu          sync.Mutex
			results     []string
			seen        = make(map[string]struct{})
			more        bool
			stoppedSelf bool
			pending     []byte
		)
		processLine := func(rawLine string) {
			line := strings.TrimSuffix(rawLine, "\r")
			if line == "" || stoppedSelf {
				return
			}
			isDir := false
			if strings.HasPrefix(line, "D:") {
				isDir = true
				line = strings.TrimPrefix(line, "D:")
			}
			if style == env.PathStyleWindows {
				line = strings.ReplaceAll(line, `\`, "/")
			}
			line = strings.TrimPrefix(line, "./")
			line = strings.TrimSuffix(line, "/")
			if line == "" || line == "." {
				return
			}

			candidate := line
			if matchAbsolutePath {
				candidate = normalizeRemoteSlashPattern(style, env.JoinPath(style, root, line))
			} else if !strings.Contains(normalizedInput, "/") {
				candidate = path.Base(line)
			}
			if !matcher(candidate) {
				return
			}
			display := line
			if isDir {
				display += "/"
			}
			if _, dup := seen[display]; dup {
				return
			}
			seen[display] = struct{}{}

			// Require observing a (limit+1)-th match before marking truncated so
			// exact count == limit never emits a false limit-reached notice.
			if len(results) >= limit {
				more = true
				stoppedSelf = true
				cancelExec()
				return
			}
			results = append(results, display)
		}

		sink := func(chunk []byte) error {
			mu.Lock()
			defer mu.Unlock()
			if stoppedSelf {
				return nil
			}
			pending = append(pending, chunk...)
			for {
				idx := bytes.IndexByte(pending, '\n')
				if idx < 0 {
					break
				}
				line := string(pending[:idx])
				pending = pending[idx+1:]
				processLine(line)
				if stoppedSelf {
					break
				}
			}
			return nil
		}

		status, execErr := driver.Exec(execCtx, env.ExecRequest{
			Args:           args,
			WorkingDir:     root,
			InheritHostEnv: false,
			BaseEnv:        nil,
			EnvOverlay:     nil,
			StdoutOnly:     true,
		}, sink)

		mu.Lock()
		if len(pending) > 0 && !stoppedSelf {
			processLine(string(pending))
			pending = nil
		}
		wasStoppedSelf := stoppedSelf
		collected := append([]string(nil), results...)
		reachedLimit := more
		mu.Unlock()

		return collected, reachedLimit, wasStoppedSelf, status, execErr
	}

	collected, reachedLimit, wasStoppedSelf, status, execErr := runFind(buildRGFindArgs(false))
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	if !wasStoppedSelf && execErr == nil && status.HasCode && status.Code == 2 && len(collected) == 0 {
		collected, reachedLimit, wasStoppedSelf, status, execErr = runFind(buildRGFindArgs(true))
		if err := contextFailure(ctx); err != nil {
			return ToolResult{Text: operationErrorText(err)}, err
		}
	}
	if !wasStoppedSelf && isCommandUnavailable(status, execErr) {
		if style == env.PathStyleWindows {
			err := fmt.Errorf("remote find requires ripgrep (rg) on the target Windows environment: %w", ErrUnsupportedFilesystemFeature)
			return ToolResult{Text: operationErrorText(err)}, err
		}
		collected, reachedLimit, wasStoppedSelf, status, execErr = runFind(buildPOSIXFindArgs())
		if err := contextFailure(ctx); err != nil {
			return ToolResult{Text: operationErrorText(err)}, err
		}
		if !wasStoppedSelf && isCommandUnavailable(status, execErr) {
			err := fmt.Errorf("remote find requires ripgrep (rg) or POSIX find on the target environment: %w", ErrUnsupportedFilesystemFeature)
			return ToolResult{Text: operationErrorText(err)}, err
		}
	}

	if execErr != nil && !wasStoppedSelf {
		return ToolResult{Text: operationErrorText(execErr)}, fmt.Errorf("remote find failed: %w", execErr)
	}
	if !wasStoppedSelf && status.HasCode && status.Code > 1 && len(collected) == 0 {
		return ToolResult{}, fmt.Errorf("remote find failed with exit code %d", status.Code)
	}
	if len(collected) == 0 {
		return ToolResult{Text: "No files found matching pattern"}, nil
	}
	sort.Strings(collected)
	return s.searchResult(collected, reachedLimit, limit, "results"), nil
}

func (s *FilesystemSuite) grepRemote(ctx context.Context, driver env.Driver, input GrepInput, rootInput string) (ToolResult, error) {
	baseDir, err := s.workingDirForDriver(ctx, driver)
	if err != nil {
		return ToolResult{}, err
	}
	root, err := resolveToolPathForDriver(ctx, driver, baseDir, rootInput)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}

	style := driver.PathStyle()
	isDir := true
	if fio := driver.FileIO(); fio != nil {
		info, statErr := fio.Stat(ctx, root)
		if statErr != nil {
			if failure := contextFailure(ctx); failure != nil {
				return ToolResult{Text: operationErrorText(failure)}, failure
			}
			if errors.Is(statErr, fs.ErrNotExist) {
				return ToolResult{}, fmt.Errorf("path not found: %s", root)
			}
			return ToolResult{}, statErr
		}
		isDir = info.IsDir
	}
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}

	limit := DefaultGrepMatches
	if input.Limit != nil {
		limit = *input.Limit
	}
	limit = maxInt(1, limit)
	contextLines := 0
	if input.Context != nil {
		contextLines = *input.Context
	}
	contextLines = maxInt(0, contextLines)
	ignoreCase := input.IgnoreCase != nil && *input.IgnoreCase
	literal := input.Literal != nil && *input.Literal

	pattern := input.Pattern
	if literal {
		pattern = regexp.QuoteMeta(pattern)
	}
	if ignoreCase {
		pattern = "(?i)" + pattern
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return ToolResult{}, fmt.Errorf("invalid grep pattern: %w", err)
	}

	var glob func(string) bool
	globPattern := ""
	if input.Glob != nil {
		if err := validFilesystemArgument("glob", *input.Glob); err != nil {
			return inputError(err)
		}
		glob, err = compileGrepGlob(*input.Glob)
		if err != nil {
			return ToolResult{}, fmt.Errorf("invalid glob pattern %q: %w", *input.Glob, err)
		}
		globPattern = *input.Glob
	}

	execDir := root
	targetArg := "."
	singleFileDisplay := ""
	if !isDir {
		execDir = env.DirPath(style, root)
		targetArg = env.BasePath(style, root)
		singleFileDisplay = targetArg
	}

	spec := remoteGrepSpec{
		pattern:      input.Pattern,
		target:       targetArg,
		isDir:        isDir,
		globPattern:  globPattern,
		ignoreCase:   ignoreCase,
		literal:      literal,
		contextLines: contextLines,
		limit:        limit,
	}

	runGrep := func(mode string, args []string) (*remoteGrepParser, env.ExitStatus, error) {
		execCtx, cancelExec := context.WithCancel(ctx)
		defer cancelExec()

		parser := &remoteGrepParser{
			style:             style,
			isDir:             isDir,
			singleFileDisplay: singleFileDisplay,
			glob:              glob,
			globPattern:       globPattern,
			contextLines:      contextLines,
			limit:             limit,
			output:            newGrepOutput(s.maxBytes),
			cancel:            cancelExec,
			mode:              mode,
		}

		var (
			mu      sync.Mutex
			pending []byte
		)
		sink := func(chunk []byte) error {
			mu.Lock()
			defer mu.Unlock()
			if parser.stoppedSelf {
				return nil
			}
			pending = append(pending, chunk...)
			for {
				idx := bytes.IndexByte(pending, '\n')
				if idx < 0 {
					break
				}
				line := string(pending[:idx])
				pending = pending[idx+1:]
				parser.consumeLine(line)
				if parser.stoppedSelf {
					break
				}
			}
			return nil
		}

		status, execErr := driver.Exec(execCtx, env.ExecRequest{
			Args:           args,
			WorkingDir:     execDir,
			InheritHostEnv: false,
			BaseEnv:        nil,
			EnvOverlay:     nil,
			StdoutOnly:     true,
		}, sink)

		mu.Lock()
		if len(pending) > 0 && !parser.stoppedSelf {
			parser.consumeLine(string(pending))
			pending = nil
		}
		mu.Unlock()

		return parser, status, execErr
	}

	parser, status, execErr := runGrep("rg", buildRGGrepArgs(spec, false))
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	if !parser.stoppedSelf && execErr == nil && status.HasCode && status.Code == 2 && parser.matches == 0 {
		parser, status, execErr = runGrep("rg", buildRGGrepArgs(spec, true))
		if err := contextFailure(ctx); err != nil {
			return ToolResult{Text: operationErrorText(err)}, err
		}
	}
	if !parser.stoppedSelf && isCommandUnavailable(status, execErr) {
		if style == env.PathStyleWindows {
			err := fmt.Errorf("remote grep requires ripgrep (rg) on the target Windows environment: %w", ErrUnsupportedFilesystemFeature)
			return ToolResult{Text: operationErrorText(err)}, err
		}
		parser, status, execErr = runGrep("grep", buildPOSIXGrepArgs(spec))
		if err := contextFailure(ctx); err != nil {
			return ToolResult{Text: operationErrorText(err)}, err
		}
		if !parser.stoppedSelf && isCommandUnavailable(status, execErr) {
			err := fmt.Errorf("remote grep requires ripgrep (rg) or POSIX grep on the target environment: %w", ErrUnsupportedFilesystemFeature)
			return ToolResult{Text: operationErrorText(err)}, err
		}
	}

	if execErr != nil && !parser.stoppedSelf {
		return ToolResult{Text: operationErrorText(execErr)}, fmt.Errorf("remote grep failed: %w", execErr)
	}
	if !parser.stoppedSelf && status.HasCode && status.Code > 1 && parser.matches == 0 {
		return ToolResult{}, fmt.Errorf("remote grep failed with exit code %d", status.Code)
	}
	if parser.matches == 0 {
		return ToolResult{Text: "No matches found"}, nil
	}
	return s.grepResult(parser.output, parser.more, limit, parser.linesTruncated), nil
}

type remoteGrepSpec struct {
	pattern      string
	target       string
	isDir        bool
	globPattern  string
	ignoreCase   bool
	literal      bool
	contextLines int
	limit        int
}

// buildRGFindArgs constructs a shell-free argv slice for ripgrep file listing.
// Do not pass the user's find pattern as rg --glob because ripgrep's positive
// --glob overrides .gitignore rules; rg --files prunes ignored trees before
// streaming paths for exact Pi glob filtering.
func buildRGFindArgs(minimal bool) []string {
	args := []string{"rg", "--files"}
	if !minimal {
		args = append(args, "--sort=path", "--no-require-git")
	}
	args = append(args, "--color=never", "--hidden", "--no-messages", "--glob", "!.git", "--glob", "!.git/**", "--", ".")
	return args
}

func buildPOSIXFindArgs() []string {
	return []string{
		"find", ".", "-name", ".git", "-prune", "-o",
		"(", "-type", "d", "-exec", "printf", "D:%s\n", "{}", "+", "-o", "-print", ")",
	}
}

// buildRGGrepArgs constructs a shell-free argv slice for ripgrep JSON search,
// avoiding cmd.exe / POSIX shell escaping and command injection completely.
func buildRGGrepArgs(spec remoteGrepSpec, minimal bool) []string {
	args := []string{"rg", "--json"}
	if !minimal {
		args = append(args, "--sort=path", "--no-require-git")
	}
	args = append(args, "--hidden", "--color=never", "--no-messages")
	if spec.ignoreCase {
		args = append(args, "-i")
	}
	if spec.literal {
		args = append(args, "-F")
	}
	if spec.contextLines > 0 {
		args = append(args, "-C", strconv.Itoa(spec.contextLines))
	}
	if spec.globPattern != "" {
		args = append(args, "--glob="+spec.globPattern)
	}
	args = append(args, "--glob", "!.git", "--glob", "!.git/**", "-m", strconv.Itoa(spec.limit+1), "--", spec.pattern, spec.target)
	return args
}

func buildPOSIXGrepArgs(spec remoteGrepSpec) []string {
	grepFlags := []string{"-n", "-I"}
	if spec.isDir {
		grepFlags = append(grepFlags, "-H")
	}
	if spec.literal {
		grepFlags = append(grepFlags, "-F")
	} else {
		grepFlags = append(grepFlags, "-E")
	}
	if spec.ignoreCase {
		grepFlags = append(grepFlags, "-i")
	}
	if spec.contextLines > 0 {
		grepFlags = append(grepFlags, "-C", strconv.Itoa(spec.contextLines))
	}

	if !spec.isDir {
		args := make([]string, 0, len(grepFlags)+5)
		args = append(args, "grep")
		args = append(args, grepFlags...)
		args = append(args, "-e", spec.pattern, "--", spec.target)
		return args
	}

	// Pass spec.pattern through _PI_GREP_PAT via outer sh -c positional $1 so
	// find's -exec parser never sees user patterns such as ";", "{}", or "+".
	innerCmd := "exec grep " + strings.Join(grepFlags, " ") + ` -e "$_PI_GREP_PAT" -- "$@"`
	args := []string{
		"sh", "-c",
		`command -v find >/dev/null 2>&1 && command -v grep >/dev/null 2>&1 || exit 127; _PI_GREP_PAT=$1; export _PI_GREP_PAT; shift; exec find "$@"`,
		"_",
		spec.pattern,
		".", "-name", ".git", "-prune", "-o", "-type", "f",
	}
	if isSimpleFindNameGlob(spec.globPattern) {
		args = append(args, "-name", spec.globPattern)
	}
	args = append(args, "-exec", "sh", "-c", innerCmd, "_", "{}", "+")
	return args
}

func isCommandUnavailable(status env.ExitStatus, execErr error) bool {
	if execErr != nil {
		if errors.Is(execErr, env.ErrOffline) || errors.Is(execErr, env.ErrAccessDenied) || errors.Is(execErr, env.ErrInterrupted) {
			return false
		}
		if errors.Is(execErr, exec.ErrNotFound) || errors.Is(execErr, fs.ErrNotExist) || errors.Is(execErr, env.ErrUnsupported) {
			return true
		}
		msg := strings.ToLower(execErr.Error())
		return strings.Contains(msg, "not found") ||
			strings.Contains(msg, "no such file") ||
			strings.Contains(msg, "cannot find the file")
	}
	return status.HasCode && (status.Code == 127 || status.Code == 126 || status.Code == 9009)
}

type remoteGrepParser struct {
	style             env.PathStyle
	isDir             bool
	singleFileDisplay string
	glob              func(string) bool
	globPattern       string
	contextLines      int
	limit             int
	output            *grepOutput
	cancel            context.CancelFunc

	mode           string
	matches        int
	more           bool
	linesTruncated bool
	stoppedSelf    bool
	lastMatchFile  string
	lastMatchLine  int
}

type rgJSONEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type rgJSONLineData struct {
	Path       rgJSONText `json:"path"`
	Lines      rgJSONText `json:"lines"`
	LineNumber int        `json:"line_number"`
}

type rgJSONText struct {
	Text  string `json:"text"`
	Bytes string `json:"bytes"`
}

func (t rgJSONText) value() string {
	if t.Text != "" {
		return t.Text
	}
	if t.Bytes != "" {
		if decoded, err := base64.StdEncoding.DecodeString(t.Bytes); err == nil {
			return strings.ToValidUTF8(string(decoded), "\ufffd")
		}
	}
	return ""
}

func (p *remoteGrepParser) consumeLine(rawLine string) {
	if p.stoppedSelf {
		return
	}
	line := strings.TrimSuffix(rawLine, "\r")
	if p.mode == "" {
		if strings.HasPrefix(line, "{") {
			p.mode = "rg"
		} else {
			p.mode = "grep"
		}
	}
	if p.mode == "rg" {
		p.consumeRGJSON(line)
	} else {
		p.consumePOSIXGrep(line)
	}
}

func (p *remoteGrepParser) consumeRGJSON(line string) {
	if line == "" {
		return
	}
	var ev rgJSONEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}
	switch ev.Type {
	case "match", "context":
	default:
		// Do not stop on begin/end/summary; wait until either a (limit+1)-th
		// match proves truncation or EOF proves an exact fit.
		return
	}
	var data rgJSONLineData
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		return
	}
	displayPath := p.normalizeDisplayPath(data.Path.value())
	if displayPath == "" {
		return
	}
	isMatch := ev.Type == "match"
	text := strings.TrimSuffix(data.Lines.value(), "\n")
	text = strings.TrimSuffix(text, "\r")
	p.recordEntry(displayPath, data.LineNumber, text, isMatch)
}

func (p *remoteGrepParser) consumePOSIXGrep(line string) {
	if line == "" || line == "--" {
		return
	}
	var (
		displayPath string
		lineNum     int
		text        string
		isMatch     bool
		ok          bool
	)
	if !p.isDir {
		displayPath = p.singleFileDisplay
		lineNum, text, isMatch, ok = parseSingleFileGrepLine(line, p.contextLines > 0)
	} else {
		var rawPath string
		rawPath, lineNum, text, isMatch, ok = parseMultiFileGrepLine(line, p.contextLines > 0)
		if ok {
			displayPath = p.normalizeDisplayPath(rawPath)
		}
	}
	if !ok || displayPath == "" {
		return
	}
	if p.glob != nil && p.isDir {
		globCandidate := displayPath
		if !strings.Contains(p.globPattern, "/") {
			globCandidate = path.Base(globCandidate)
		}
		if !p.glob(globCandidate) {
			return
		}
	}
	p.recordEntry(displayPath, lineNum, text, isMatch)
}

func (p *remoteGrepParser) recordEntry(displayPath string, lineNum int, text string, isMatch bool) {
	if p.matches >= p.limit {
		if isMatch {
			// Observed the (limit+1)-th match: results are genuinely truncated.
			p.more = true
			p.stop()
			return
		}
		// Emit any trailing after-context belonging to the final recorded match,
		// while ignoring before-context for subsequent matches beyond limit.
		if p.contextLines > 0 && displayPath == p.lastMatchFile && lineNum > p.lastMatchLine && lineNum <= p.lastMatchLine+p.contextLines {
			p.emitFormattedLine(displayPath, lineNum, text, false)
		}
		return
	}

	if isMatch {
		p.matches++
		p.lastMatchFile = displayPath
		p.lastMatchLine = lineNum
		p.emitFormattedLine(displayPath, lineNum, text, true)
		return
	}

	p.emitFormattedLine(displayPath, lineNum, text, false)
}

func (p *remoteGrepParser) emitFormattedLine(displayPath string, lineNum int, text string, isMatch bool) {
	truncatedText, truncated := truncateGrepLine(text, DefaultGrepLineRunes)
	if truncated {
		p.linesTruncated = true
	}
	sep := '-'
	if isMatch {
		sep = ':'
	}
	formatted := fmt.Sprintf("%s%c%d%c %s", displayPath, sep, lineNum, sep, truncatedText)
	p.output.addLine(formatted)
}

func (p *remoteGrepParser) normalizeDisplayPath(raw string) string {
	if !p.isDir {
		return p.singleFileDisplay
	}
	if p.style == env.PathStyleWindows {
		raw = strings.ReplaceAll(raw, `\`, "/")
	}
	raw = strings.TrimPrefix(raw, "./")
	return raw
}

func (p *remoteGrepParser) stop() {
	if !p.stoppedSelf {
		p.stoppedSelf = true
		p.cancel()
	}
}

func parseSingleFileGrepLine(line string, allowContext bool) (int, string, bool, bool) {
	if idx := strings.IndexByte(line, ':'); idx > 0 {
		if num, err := strconv.Atoi(line[:idx]); err == nil && num > 0 {
			return num, line[idx+1:], true, true
		}
	}
	if allowContext {
		if idx := strings.IndexByte(line, '-'); idx > 0 {
			if num, err := strconv.Atoi(line[:idx]); err == nil && num > 0 {
				return num, line[idx+1:], false, true
			}
		}
	}
	return 0, "", false, false
}

func parseMultiFileGrepLine(line string, allowContext bool) (string, int, string, bool, bool) {
	bestIdx := -1
	bestEnd := -1
	bestNum := 0
	bestMatch := false

	scan := func(sep byte, isMatch bool) {
		for i := 0; i < len(line); i++ {
			if line[i] != sep || i == 0 {
				continue
			}
			j := i + 1
			for j < len(line) && line[j] >= '0' && line[j] <= '9' {
				j++
			}
			if j == i+1 || j >= len(line) || line[j] != sep {
				continue
			}
			num, err := strconv.Atoi(line[i+1 : j])
			if err != nil || num <= 0 {
				continue
			}
			if bestIdx < 0 || i < bestIdx {
				bestIdx = i
				bestEnd = j + 1
				bestNum = num
				bestMatch = isMatch
			}
			break
		}
	}

	scan(':', true)
	if allowContext {
		scan('-', false)
	}
	if bestIdx < 0 {
		return "", 0, "", false, false
	}
	return line[:bestIdx], bestNum, line[bestEnd:], bestMatch, true
}

func isSimpleFindNameGlob(glob string) bool {
	if glob == "" {
		return false
	}
	if strings.HasPrefix(glob, "!") || strings.Contains(glob, "**") {
		return false
	}
	return !strings.ContainsAny(glob, `/\{}`)
}

func normalizeRemoteSlashPattern(style env.PathStyle, pattern string) string {
	if style == env.PathStyleWindows {
		return strings.ReplaceAll(pattern, `\`, "/")
	}
	return pattern
}
