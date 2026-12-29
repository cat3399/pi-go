package env

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func posixQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func posixSafePath(p string) string {
	if strings.HasPrefix(p, "-") {
		return "./" + p
	}
	return p
}

func isValidPOSIXEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		ch := k[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func envEntriesToMap(entries []string) map[string]string {
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		if k, v, ok := SplitEnvEntry(entry); ok {
			out[k] = v
		}
	}
	return out
}

// posixUnsetPrefix builds a POSIX shell prefix ("unset K1 K2 2>/dev/null || true; ")
// for valid POSIX identifier names in unset that are not explicitly re-set in overlay.
func posixUnsetPrefix(unset []string, overlay map[string]string) string {
	if len(unset) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(unset))
	keys := make([]string, 0, len(unset))
	for _, k := range unset {
		if !isValidPOSIXEnvKey(k) {
			continue
		}
		if _, overridden := overlay[k]; overridden {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	return "unset " + strings.Join(keys, " ") + " 2>/dev/null || true; "
}

func generatePGIDToken() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

const defaultMarkerWaitTimeout = 250 * time.Millisecond

type remoteProcessTarget struct {
	id     int64
	isPGID bool
}

type remoteProcessTracker struct {
	target atomic.Pointer[remoteProcessTarget]
	ready  chan struct{}
	once   sync.Once
}

func newRemoteProcessTracker() *remoteProcessTracker {
	return &remoteProcessTracker{
		ready: make(chan struct{}),
	}
}

func (t *remoteProcessTracker) set(target remoteProcessTarget) {
	if target.id <= 0 {
		return
	}
	t.target.Store(&target)
	t.once.Do(func() { close(t.ready) })
}

func (t *remoteProcessTracker) get() (remoteProcessTarget, bool) {
	p := t.target.Load()
	if p == nil || p.id <= 0 {
		return remoteProcessTarget{}, false
	}
	return *p, true
}

func (t *remoteProcessTracker) wait(timeout time.Duration, done <-chan struct{}) (remoteProcessTarget, bool) {
	if target, ok := t.get(); ok {
		return target, true
	}
	if timeout <= 0 {
		return remoteProcessTarget{}, false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-t.ready:
		return t.get()
	case <-done:
		return t.get()
	case <-timer.C:
		return t.get()
	}
}

// buildIsolatedPOSIXLauncher wraps shellPath -c script in a new session/process
// group when setsid, perl, or python3 is available. Trailing `; exit $?`
// prevents shells from tail-call exec'ing the launcher so the child PID is
// guaranteed distinct from the outer PGID (avoiding util-linux setsid forking
// and exiting early).
func buildIsolatedPOSIXLauncher(shellPath, script string) string {
	quotedShell := posixQuote(shellPath)
	quotedScript := posixQuote(script)
	return fmt.Sprintf(
		"if command -v setsid >/dev/null 2>&1; then setsid %s -c %s; exit $?; "+
			"elif command -v perl >/dev/null 2>&1; then perl -e 'eval { require POSIX; POSIX::setsid(); }; exec @ARGV or exit 127' -- %s -c %s; exit $?; "+
			"elif command -v python3 >/dev/null 2>&1; then python3 -c 'import os,sys\ntry:\n os.setsid()\nexcept Exception:\n pass\nos.execvp(sys.argv[1],sys.argv[1:])' %s -c %s; exit $?; "+
			"else exec %s -c %s; fi",
		quotedShell, quotedScript,
		quotedShell, quotedScript,
		quotedShell, quotedScript,
		quotedShell, quotedScript,
	)
}

// buildIsolatedPOSIXArgsLauncher wraps `sh -c script _ "$@"` in a new session/
// process group when setsid, perl, or python3 is available. Positional arguments
// are forwarded strictly via "$@" with zero shell interpolation.
func buildIsolatedPOSIXArgsLauncher(script string) string {
	quotedScript := posixQuote(script)
	return fmt.Sprintf(
		`if command -v setsid >/dev/null 2>&1; then setsid sh -c %s _ "$@"; exit $?; `+
			`elif command -v perl >/dev/null 2>&1; then perl -e 'eval { require POSIX; POSIX::setsid(); }; exec { $ARGV[0] } @ARGV or exit 127' -- sh -c %s _ "$@"; exit $?; `+
			`elif command -v python3 >/dev/null 2>&1; then python3 -c 'import os,sys`+"\n"+`try:`+"\n"+` os.setsid()`+"\n"+`except Exception:`+"\n"+` pass`+"\n"+`os.execvp(sys.argv[1],sys.argv[1:])' sh -c %s _ "$@"; exit $?; `+
			`else exec sh -c %s _ "$@"; fi`,
		quotedScript,
		quotedScript,
		quotedScript,
		quotedScript,
	)
}

// buildPGIDWrappedCommand wraps command in a POSIX sh prologue that checks
// whether the shell truly owns its own process group (`pgid == $$`). If yes,
// it emits `PGID:$$`; otherwise (e.g. minimal host without setsid where PGID
// is shared with sshd) it emits `PID:$$` so cancellation never kills sshd or
// sibling channels. It then changes working directory if requested, exports
// ONLY the explicit envOverlay entries (never Core host env), and executes command.
func buildPGIDWrappedCommand(token, workDir string, envOverlay []string, command string) string {
	var sb strings.Builder
	sb.WriteString("__pi_pgid=$(ps -o pgid= -p $$ 2>/dev/null | tr -d '[:space:]')\n")
	sb.WriteString("if [ -z \"$__pi_pgid\" ] && [ -r \"/proc/$$/stat\" ]; then\n")
	sb.WriteString("  __pi_pgid=$(sed 's/^.*) //' \"/proc/$$/stat\" 2>/dev/null | cut -d' ' -f3)\n")
	sb.WriteString("fi\n")
	sb.WriteString("if [ \"$__pi_pgid\" = \"$$\" ]; then\n")
	sb.WriteString(fmt.Sprintf("  printf '%%s\\n' \"__PI_PGID_%s:PGID:$$__\" >&2\n", token))
	sb.WriteString("else\n")
	sb.WriteString(fmt.Sprintf("  printf '%%s\\n' \"__PI_PGID_%s:PID:$$__\" >&2\n", token))
	sb.WriteString("fi\n")
	if workDir != "" {
		sb.WriteString("cd ")
		sb.WriteString(posixQuote(workDir))
		sb.WriteString(" || exit $?\n")
	}
	for _, entry := range envOverlay {
		k, v, ok := SplitEnvEntry(entry)
		if !ok || !isValidPOSIXEnvKey(k) {
			continue
		}
		sb.WriteString("export ")
		sb.WriteString(k)
		sb.WriteString("=")
		sb.WriteString(posixQuote(v))
		sb.WriteByte('\n')
	}
	sb.WriteString(command)
	return sb.String()
}

func buildProcessKillCommand(target remoteProcessTarget) string {
	if target.id <= 1 {
		return ""
	}
	if target.isPGID {
		return fmt.Sprintf(
			"kill -TERM -%d 2>/dev/null || kill -TERM %d 2>/dev/null; sleep 0.2 2>/dev/null || sleep 1; kill -KILL -%d 2>/dev/null || kill -KILL %d 2>/dev/null; true",
			target.id, target.id, target.id, target.id,
		)
	}
	// PID-only mode: walk ps -e -o pid=,ppid= to terminate ONLY target.id and
	// its descendants. NEVER negative-PGID-kill a shared sshd process group!
	return fmt.Sprintf(`__pi_find_kids() {
  printf '%%s\n' "$__pi_table" | while read -r __pi_pid __pi_ppid; do
    case "$__pi_pid" in ''|*[!0-9]*) continue ;; esac
    if [ "$__pi_ppid" = "$1" ]; then
      printf '%%s ' "$__pi_pid"
    fi
  done
}
__pi_collect() {
  __pi_table=$(ps -e -o pid=,ppid= 2>/dev/null || ps -o pid,ppid 2>/dev/null || true)
  __pi_all="$1"
  __pi_frontier="$1"
  while [ -n "$__pi_frontier" ]; do
    __pi_next=""
    for __pi_p in $__pi_frontier; do
      __pi_kids=$(__pi_find_kids "$__pi_p")
      for __pi_k in $__pi_kids; do
        case " $__pi_all " in
          *" $__pi_k "*) ;;
          *)
            __pi_all="$__pi_all $__pi_k"
            __pi_next="$__pi_next $__pi_k"
            ;;
        esac
      done
    done
    __pi_frontier="$__pi_next"
  done
}
__pi_collect %d
kill -TERM $__pi_all 2>/dev/null || true
sleep 0.2 2>/dev/null || sleep 1
__pi_first="$__pi_all"
__pi_collect %d
kill -KILL $__pi_first $__pi_all 2>/dev/null || true
true`, target.id, target.id)
}

// pgidFilterWriter strips the single __PI_PGID_<token>:(PGID|PID):<id>__\n
// marker line from stderr while forwarding all other bytes straight through
// to sink (or discarding them when sink is nil, e.g. StdoutOnly).
type pgidFilterWriter struct {
	mu      sync.Mutex
	prefix  []byte
	tracker *remoteProcessTracker
	sink    OutputSink
	done    bool
	buf     []byte
}

func newPGIDFilterWriter(token string, tracker *remoteProcessTracker, sink OutputSink) *pgidFilterWriter {
	return &pgidFilterWriter{
		prefix:  []byte("__PI_PGID_" + token + ":"),
		tracker: tracker,
		sink:    sink,
	}
}

func (w *pgidFilterWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.done {
		if err := callOutputSink(w.sink, append([]byte(nil), p...)); err != nil {
			return 0, err
		}
		return len(p), nil
	}

	w.buf = append(w.buf, p...)
	// Check if buffered prefix can still match the marker.
	if len(w.buf) < len(w.prefix) {
		if bytes.HasPrefix(w.prefix, w.buf) {
			return len(p), nil
		}
		// Definitely not our marker: flush immediately.
		w.done = true
		out := w.buf
		w.buf = nil
		if err := callOutputSink(w.sink, out); err != nil {
			return 0, err
		}
		return len(p), nil
	}

	if !bytes.HasPrefix(w.buf, w.prefix) {
		w.done = true
		out := w.buf
		w.buf = nil
		if err := callOutputSink(w.sink, out); err != nil {
			return 0, err
		}
		return len(p), nil
	}

	nl := bytes.IndexByte(w.buf, '\n')
	if nl < 0 {
		if len(w.buf) > len(w.prefix)+48 {
			// Unexpectedly long line; not a valid marker.
			w.done = true
			out := w.buf
			w.buf = nil
			if err := callOutputSink(w.sink, out); err != nil {
				return 0, err
			}
		}
		return len(p), nil
	}

	line := bytes.TrimSuffix(w.buf[:nl], []byte("\r"))
	rest := w.buf[nl+1:]
	w.done = true
	w.buf = nil

	body := bytes.TrimPrefix(line, w.prefix)
	if bytes.HasSuffix(body, []byte("__")) {
		trimmed := string(bytes.TrimSuffix(body, []byte("__")))
		var isPGID bool
		var numStr string
		switch {
		case strings.HasPrefix(trimmed, "PGID:"):
			isPGID = true
			numStr = strings.TrimPrefix(trimmed, "PGID:")
		case strings.HasPrefix(trimmed, "PID:"):
			isPGID = false
			numStr = strings.TrimPrefix(trimmed, "PID:")
		}
		if numStr != "" {
			if parsed, err := strconv.ParseInt(strings.TrimSpace(numStr), 10, 64); err == nil && parsed > 0 {
				if w.tracker != nil {
					w.tracker.set(remoteProcessTarget{id: parsed, isPGID: isPGID})
				}
				if len(rest) > 0 {
					if err := callOutputSink(w.sink, append([]byte(nil), rest...)); err != nil {
						return 0, err
					}
				}
				return len(p), nil
			}
		}
	}

	// Marker did not parse cleanly; forward everything.
	full := append(append([]byte(nil), line...), '\n')
	full = append(full, rest...)
	if err := callOutputSink(w.sink, full); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *pgidFilterWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return nil
	}
	out := w.buf
	w.buf = nil
	w.done = true
	return callOutputSink(w.sink, out)
}

// shellRunFunc runs a POSIX shell script with optional stdin and captures stdout/stderr.
type shellRunFunc func(ctx context.Context, script string, stdin io.Reader, stdout io.Writer, stderr io.Writer) (ExitStatus, error)

// shellStreamReadFunc starts a POSIX shell script and returns a streaming stdout ReadCloser.
type shellStreamReadFunc func(ctx context.Context, script string) (io.ReadCloser, error)

// posixShellFileIO implements FileIO using POSIX sh commands over a remote
// shell transport (used by DockerDriver and as SFTP fallback in SSHDriver).
type posixShellFileIO struct {
	run        shellRunFunc
	streamRead shellStreamReadFunc
}

func (f *posixShellFileIO) runCapture(ctx context.Context, script string, stdin io.Reader) ([]byte, []byte, ExitStatus, error) {
	var stdout, stderr bytes.Buffer
	status, err := f.run(ctx, script, stdin, &stdout, &stderr)
	return stdout.Bytes(), stderr.Bytes(), status, err
}

func (f *posixShellFileIO) Stat(ctx context.Context, path string) (FileInfo, error) {
	return f.statInternal(ctx, path, true)
}

func (f *posixShellFileIO) Lstat(ctx context.Context, path string) (FileInfo, error) {
	return f.statInternal(ctx, path, false)
}

func (f *posixShellFileIO) statInternal(ctx context.Context, target string, follow bool) (FileInfo, error) {
	if target == "" {
		return FileInfo{}, fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	safe := posixSafePath(target)
	followFlag := "0"
	if follow {
		followFlag = "1"
	}
	script := fmt.Sprintf(`p=%s
follow=%s
if [ "$follow" = "1" ]; then
  if ! [ -e "$p" ]; then exit 44; fi
else
  if ! [ -e "$p" ] && ! [ -L "$p" ]; then exit 44; fi
fi
t="other"
if [ "$follow" = "0" ] && [ -L "$p" ]; then
  t="symlink"
elif [ -d "$p" ]; then
  t="dir"
elif [ -f "$p" ]; then
  t="regular"
elif [ -p "$p" ]; then
  t="fifo"
elif [ -S "$p" ]; then
  t="socket"
elif [ -b "$p" ]; then
  t="block"
elif [ -c "$p" ]; then
  t="char"
fi
if [ "$follow" = "1" ]; then
  out=$(stat -L -c '%%s %%Y %%a' "$p" 2>/dev/null) || out=$(stat -L -f '%%z %%m %%Lp' "$p" 2>/dev/null) || out="0 0 644"
else
  out=$(stat -c '%%s %%Y %%a' "$p" 2>/dev/null) || out=$(stat -f '%%z %%m %%Lp' "$p" 2>/dev/null) || out="0 0 644"
fi
printf '%%s %%s\n' "$t" "$out"
if [ "$t" = "symlink" ]; then
  readlink "$p" 2>/dev/null || true
fi`, posixQuote(safe), followFlag)

	stdout, stderr, status, err := f.runCapture(ctx, script, nil)
	if err != nil {
		return FileInfo{}, err
	}
	if status.HasCode && status.Code == 44 {
		return FileInfo{}, &os.PathError{Op: "stat", Path: target, Err: os.ErrNotExist}
	}
	if status.HasCode && status.Code != 0 {
		return FileInfo{}, mapShellError("stat", target, status.Code, string(stderr))
	}

	lines := strings.SplitN(strings.TrimRight(string(stdout), "\r\n"), "\n", 2)
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return FileInfo{}, fmt.Errorf("stat %q: empty output", target)
	}
	info, err := parseShellStatLine(target, lines[0])
	if err != nil {
		return FileInfo{}, err
	}
	if len(lines) > 1 && info.IsSymlink {
		info.Target = strings.TrimRight(lines[1], "\r\n")
	}
	return info, nil
}

func parseShellStatLine(p, line string) (FileInfo, error) {
	fields := strings.Fields(line)
	if len(fields) < 4 {
		return FileInfo{}, fmt.Errorf("parse stat output %q for %q", line, p)
	}
	typ := fields[0]
	size, _ := strconv.ParseInt(fields[1], 10, 64)
	mtimeSec, _ := strconv.ParseInt(fields[2], 10, 64)
	if strings.HasPrefix(typ, "hex:") {
		hexStr := strings.TrimPrefix(strings.TrimPrefix(typ, "hex:"), "0x")
		posixMode, err := strconv.ParseUint(hexStr, 16, 32)
		if err != nil {
			return FileInfo{}, fmt.Errorf("parse hex stat mode %q for %q: %w", typ, p, err)
		}
		mode := posixModeToFSMode(uint32(posixMode))
		return FileInfo{
			Name:      BasePath(PathStylePOSIX, p),
			Path:      CleanPath(PathStylePOSIX, p),
			Size:      size,
			Mode:      mode,
			ModTime:   time.Unix(mtimeSec, 0),
			IsDir:     mode.IsDir(),
			IsSymlink: mode&fs.ModeSymlink != 0,
			IsRegular: mode.IsRegular(),
		}, nil
	}
	permVal, _ := strconv.ParseUint(fields[3], 8, 32)
	mode := fs.FileMode(permVal & 0o777)

	info := FileInfo{
		Name:    BasePath(PathStylePOSIX, p),
		Path:    CleanPath(PathStylePOSIX, p),
		Size:    size,
		ModTime: time.Unix(mtimeSec, 0),
	}
	switch typ {
	case "dir":
		mode |= fs.ModeDir
		info.IsDir = true
	case "symlink":
		mode |= fs.ModeSymlink
		info.IsSymlink = true
	case "regular":
		info.IsRegular = true
	case "fifo":
		mode |= fs.ModeNamedPipe
	case "socket":
		mode |= fs.ModeSocket
	case "char":
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case "block":
		mode |= fs.ModeDevice
	}
	info.Mode = mode
	return info, nil
}

func (f *posixShellFileIO) Readlink(ctx context.Context, target string) (string, error) {
	if target == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	script := fmt.Sprintf("p=%s\nif ! [ -L \"$p\" ]; then exit 44; fi\nreadlink \"$p\"", posixQuote(posixSafePath(target)))
	stdout, stderr, status, err := f.runCapture(ctx, script, nil)
	if err != nil {
		return "", err
	}
	if status.HasCode && status.Code == 44 {
		return "", &os.PathError{Op: "readlink", Path: target, Err: os.ErrInvalid}
	}
	if status.HasCode && status.Code != 0 {
		return "", mapShellError("readlink", target, status.Code, string(stderr))
	}
	return strings.TrimRight(string(stdout), "\r\n"), nil
}

func (f *posixShellFileIO) Realpath(ctx context.Context, target string) (string, error) {
	if target == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	script := fmt.Sprintf(`p=%s
if ! [ -e "$p" ]; then exit 44; fi
realpath "$p" 2>/dev/null || readlink -f "$p" 2>/dev/null || (
  if [ -d "$p" ]; then
    cd "$p" && pwd -P
  else
    d=$(dirname "$p")
    b=$(basename "$p")
    cd "$d" && printf '%%s/%%s\n' "$(pwd -P)" "$b"
  fi
)`, posixQuote(posixSafePath(target)))

	stdout, stderr, status, err := f.runCapture(ctx, script, nil)
	if err != nil {
		return "", err
	}
	if status.HasCode && status.Code == 44 {
		return "", &os.PathError{Op: "realpath", Path: target, Err: os.ErrNotExist}
	}
	if status.HasCode && status.Code != 0 {
		return "", mapShellError("realpath", target, status.Code, string(stderr))
	}
	return CleanPath(PathStylePOSIX, strings.TrimRight(string(stdout), "\r\n")), nil
}

func (f *posixShellFileIO) ReadDir(ctx context.Context, target string) ([]DirEntry, error) {
	if target == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	script := fmt.Sprintf(`p=%s
if ! [ -e "$p" ]; then exit 44; fi
if ! [ -d "$p" ]; then exit 45; fi
cd "$p" || exit 46
__pi_stat_mode="none"
__pi_probe=$(stat -c '%%f' . 2>/dev/null)
case "$__pi_probe" in
  ''|*[!0-9a-fA-F]*)
    __pi_probe=$(stat -f '%%Xp' . 2>/dev/null)
    case "$__pi_probe" in
      ''|*[!0-9a-fA-F]*) ;;
      *) __pi_stat_mode="bsd" ;;
    esac
    ;;
  *) __pi_stat_mode="gnu" ;;
esac
__pi_flush_batch() {
  [ "$#" -eq 0 ] && return 0
  __pi_rc=1
  if [ "$__pi_stat_mode" = "gnu" ]; then
    __pi_out=$(stat -c '%%f %%s %%Y %%a' "$@" 2>/dev/null); __pi_rc=$?
  elif [ "$__pi_stat_mode" = "bsd" ]; then
    __pi_out=$(stat -f '%%Xp %%z %%m %%Lp' "$@" 2>/dev/null); __pi_rc=$?
  fi
  if [ "$__pi_rc" -eq 0 ] && [ -n "$__pi_out" ]; then
    __pi_old_ifs=$IFS
    IFS='
'
    set -f
    for __pi_line in $__pi_out; do
      [ "$#" -eq 0 ] && break
      printf 'hex:%%s\0%%s\0' "$__pi_line" "${1#./}"
      shift
    done
    set +f
    IFS=$__pi_old_ifs
    [ "$#" -eq 0 ] && return 0
  fi
  for __pi_p in "$@"; do
    __pi_name=${__pi_p#./}
    [ -e "$__pi_p" ] || [ -L "$__pi_p" ] || continue
    if [ -L "$__pi_p" ]; then __pi_t="symlink"
    elif [ -d "$__pi_p" ]; then __pi_t="dir"
    elif [ -f "$__pi_p" ]; then __pi_t="regular"
    elif [ -p "$__pi_p" ]; then __pi_t="fifo"
    elif [ -S "$__pi_p" ]; then __pi_t="socket"
    elif [ -b "$__pi_p" ]; then __pi_t="block"
    elif [ -c "$__pi_p" ]; then __pi_t="char"
    else __pi_t="other"
    fi
    if [ "$__pi_stat_mode" = "gnu" ]; then
      __pi_meta=$(stat -c '%%s %%Y %%a' "$__pi_p" 2>/dev/null) || __pi_meta="0 0 644"
    elif [ "$__pi_stat_mode" = "bsd" ]; then
      __pi_meta=$(stat -f '%%z %%m %%Lp' "$__pi_p" 2>/dev/null) || __pi_meta="0 0 644"
    else
      __pi_meta=$(stat -c '%%s %%Y %%a' "$__pi_p" 2>/dev/null) || __pi_meta=$(stat -f '%%z %%m %%Lp' "$__pi_p" 2>/dev/null) || __pi_meta="0 0 644"
    fi
    printf '%%s %%s\0%%s\0' "$__pi_t" "$__pi_meta" "$__pi_name"
  done
}
set --
__pi_count=0
for __pi_name in .* *; do
  [ "$__pi_name" = "." ] || [ "$__pi_name" = ".." ] && continue
  [ -e "$__pi_name" ] || [ -L "$__pi_name" ] || continue
  set -- "$@" "./$__pi_name"
  __pi_count=$((__pi_count + 1))
  if [ "$__pi_count" -ge 256 ]; then
    __pi_flush_batch "$@"
    set --
    __pi_count=0
  fi
done
if [ "$__pi_count" -gt 0 ]; then
  __pi_flush_batch "$@"
fi`, posixQuote(posixSafePath(target)))

	stdout, stderr, status, err := f.runCapture(ctx, script, nil)
	if err != nil {
		return nil, err
	}
	if status.HasCode && status.Code == 44 {
		return nil, &os.PathError{Op: "readdir", Path: target, Err: os.ErrNotExist}
	}
	if status.HasCode && status.Code == 45 {
		return nil, &os.PathError{Op: "readdir", Path: target, Err: errors.New("not a directory")}
	}
	if status.HasCode && status.Code != 0 {
		return nil, mapShellError("readdir", target, status.Code, string(stderr))
	}

	if len(stdout) == 0 {
		return []DirEntry{}, nil
	}
	parts := bytes.Split(stdout, []byte{0})
	// Trailing NUL produces an empty final element.
	entries := make([]DirEntry, 0, len(parts)/2)
	cleanDir := CleanPath(PathStylePOSIX, target)
	for i := 0; i+1 < len(parts); i += 2 {
		metaLine := string(parts[i])
		name := string(parts[i+1])
		if name == "" || name == "." || name == ".." {
			continue
		}
		fullPath := JoinPath(PathStylePOSIX, cleanDir, name)
		fi, parseErr := parseShellStatLine(fullPath, metaLine)
		if parseErr != nil {
			continue
		}
		entries = append(entries, DirEntry{
			Name:      name,
			Path:      fullPath,
			Size:      fi.Size,
			Mode:      fi.Mode,
			ModTime:   fi.ModTime,
			IsDir:     fi.IsDir,
			IsSymlink: fi.IsSymlink,
			IsRegular: fi.IsRegular,
		})
	}
	return entries, nil
}

func (f *posixShellFileIO) OpenRead(ctx context.Context, target string) (io.ReadCloser, FileInfo, error) {
	info, err := f.Stat(ctx, target)
	if err != nil {
		return nil, FileInfo{}, err
	}
	if !info.IsRegular {
		return nil, FileInfo{}, fmt.Errorf("%w: %s", ErrNotRegularFile, target)
	}
	script := fmt.Sprintf("exec cat %s", posixQuote(posixSafePath(target)))
	rc, err := f.streamRead(ctx, script)
	if err != nil {
		return nil, FileInfo{}, err
	}
	return rc, info, nil
}

func (f *posixShellFileIO) WriteAtomic(ctx context.Context, target string, r io.Reader, perm fs.FileMode, mode WriteMode) error {
	if target == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	if perm == 0 {
		perm = 0o644
	}
	octalPerm := fmt.Sprintf("%04o", perm.Perm())
	publish := `mv -f "$tmp" "$target" || exit 1
trap - EXIT`
	if mode == WriteCreate {
		publish = `if [ -e "$target" ] || [ -L "$target" ]; then exit 17; fi
ln "$tmp" "$target" || {
  if [ -e "$target" ] || [ -L "$target" ]; then exit 17; fi
  exit 1
}`
	}
	script := fmt.Sprintf(`target=%s
dir=$(dirname "$target")
tmp=$(mktemp "$dir/.pi-env-tmp.XXXXXX") || exit 1
trap 'rm -f "$tmp"' EXIT
cat > "$tmp" || exit 1
chmod %s "$tmp" || exit 1
%s`, posixQuote(posixSafePath(target)), octalPerm, publish)

	if r == nil {
		r = bytes.NewReader(nil)
	}
	_, stderr, status, err := f.runCapture(ctx, script, r)
	if err != nil {
		return err
	}
	if status.HasCode && status.Code == 17 {
		return fs.ErrExist
	}
	if status.HasCode && status.Code != 0 {
		return mapShellError("write", target, status.Code, string(stderr))
	}
	return nil
}

func (f *posixShellFileIO) MkdirAll(ctx context.Context, target string, perm fs.FileMode) error {
	if target == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	if perm == 0 {
		perm = 0o755
	}
	script := fmt.Sprintf(`p=%s; if [ -d "$p" ]; then exit 0; fi; mkdir -p "$p" && chmod %04o "$p"`, posixQuote(posixSafePath(target)), perm.Perm())
	_, stderr, status, err := f.runCapture(ctx, script, nil)
	if err != nil {
		return err
	}
	if status.HasCode && status.Code != 0 {
		return mapShellError("mkdir", target, status.Code, string(stderr))
	}
	return nil
}

func (f *posixShellFileIO) Remove(ctx context.Context, target string) error {
	if target == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	script := fmt.Sprintf(`p=%s
if ! [ -e "$p" ] && ! [ -L "$p" ]; then exit 44; fi
if [ -d "$p" ] && ! [ -L "$p" ]; then rmdir "$p"; else rm "$p"; fi`, posixQuote(posixSafePath(target)))
	_, stderr, status, err := f.runCapture(ctx, script, nil)
	if err != nil {
		return err
	}
	if status.HasCode && status.Code == 44 {
		return &os.PathError{Op: "remove", Path: target, Err: os.ErrNotExist}
	}
	if status.HasCode && status.Code != 0 {
		return mapShellError("remove", target, status.Code, string(stderr))
	}
	return nil
}

func (f *posixShellFileIO) RemoveAll(ctx context.Context, target string) error {
	if target == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	script := fmt.Sprintf("rm -rf %s", posixQuote(posixSafePath(target)))
	_, stderr, status, err := f.runCapture(ctx, script, nil)
	if err != nil {
		return err
	}
	if status.HasCode && status.Code != 0 {
		return mapShellError("removeall", target, status.Code, string(stderr))
	}
	return nil
}

func mapShellError(op, path string, code int, stderr string) error {
	msg := strings.TrimSpace(stderr)
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "no such file") || strings.Contains(lower, "not found"):
		return &os.PathError{Op: op, Path: path, Err: os.ErrNotExist}
	case strings.Contains(lower, "permission denied"):
		return fmt.Errorf("%w: %s %q: %s", ErrAccessDenied, op, path, msg)
	default:
		if msg == "" {
			msg = fmt.Sprintf("exit status %d", code)
		}
		return fmt.Errorf("%s %q: %s", op, path, msg)
	}
}
