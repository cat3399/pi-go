package env

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"time"
)

// OutputSink receives incremental stdout/stderr byte chunks during Exec.
type OutputSink func([]byte) error

type ExecRequest struct {
	Command string
	// Args, when non-empty, executes Args[0] with Args[1:] directly as argv
	// without shell interpretation (takes precedence over Command, ShellPath,
	// and CommandPrefix).
	Args       []string
	WorkingDir string
	EnvOverlay []string
	// UnsetEnv lists environment variable names to remove from the base/inherited
	// and driver-configured environment before applying EnvOverlay.
	UnsetEnv       []string
	ShellPath      string
	CommandPrefix  string
	InheritHostEnv bool
	BaseEnv        []string
	// StdoutOnly, when true, delivers only stdout bytes to OutputSink and
	// discards stderr at the driver level without fragile shell redirection.
	StdoutOnly bool
}

type ExitStatus struct {
	Code    int  `json:"code"`
	HasCode bool `json:"hasCode"`
}

type FileInfo struct {
	Name      string      `json:"name"`
	Path      string      `json:"path"`
	Size      int64       `json:"size"`
	Mode      fs.FileMode `json:"mode"`
	ModTime   time.Time   `json:"modTime"`
	IsDir     bool        `json:"isDir"`
	IsSymlink bool        `json:"isSymlink"`
	IsRegular bool        `json:"isRegular"`
	Target    string      `json:"target,omitempty"`
}

type DirEntry struct {
	Name      string      `json:"name"`
	Path      string      `json:"path"`
	Size      int64       `json:"size"`
	Mode      fs.FileMode `json:"mode"`
	ModTime   time.Time   `json:"modTime"`
	IsDir     bool        `json:"isDir"`
	IsSymlink bool        `json:"isSymlink"`
	IsRegular bool        `json:"isRegular"`
}

// WriteCreate publishes a new file or returns fs.ErrExist without replacing
// a competing writer. WriteReplace explicitly permits replacement.
type WriteMode uint8

const (
	WriteCreate WriteMode = iota
	WriteReplace
)

type FileIO interface {
	Stat(ctx context.Context, path string) (FileInfo, error)
	Lstat(ctx context.Context, path string) (FileInfo, error)
	Readlink(ctx context.Context, path string) (string, error)
	Realpath(ctx context.Context, path string) (string, error)
	ReadDir(ctx context.Context, path string) ([]DirEntry, error)
	OpenRead(ctx context.Context, path string) (io.ReadCloser, FileInfo, error)
	WriteAtomic(ctx context.Context, path string, r io.Reader, perm fs.FileMode, mode WriteMode) error
	MkdirAll(ctx context.Context, path string, perm fs.FileMode) error
	Remove(ctx context.Context, path string) error
	RemoveAll(ctx context.Context, path string) error
}

type PTYOptions struct {
	WorkingDir string
	ShellPath  string
	EnvOverlay []string
	// UnsetEnv lists environment variable names to remove from the base/inherited
	// and driver-configured environment before applying EnvOverlay.
	UnsetEnv       []string
	InheritHostEnv bool
	BaseEnv        []string
	Cols           int
	Rows           int
}

type PTYSession interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
	Wait() (ExitStatus, error)
}

// FileSource permits project discovery without granting process or PTY access.
// A known, unavailable workspace retains its identity but has no FileIO.
type FileSource interface {
	ID() string
	Kind() DriverKind
	SnapshotInfo() Info
	PathStyle() PathStyle
	FileIO() FileIO
}

type Driver interface {
	FileSource
	Exec(ctx context.Context, req ExecRequest, sink OutputSink) (ExitStatus, error)
	OpenPTY(ctx context.Context, opts PTYOptions) (PTYSession, error)
	Ping(ctx context.Context) (Info, error)
	Close() error
}

// CopyFile streams a single regular file from src:srcPath to dst:dstPath through Core.
func CopyFile(ctx context.Context, src Driver, srcPath string, dst Driver, dstPath string) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	if src == nil || dst == nil || src.FileIO() == nil || dst.FileIO() == nil {
		return 0, fmt.Errorf("%w: file IO driver is nil", ErrUnsupported)
	}

	rc, info, err := src.FileIO().OpenRead(ctx, srcPath)
	if err != nil {
		return 0, err
	}
	defer rc.Close()

	dstStyle := dst.PathStyle()
	parent := DirPath(dstStyle, dstPath)
	if parent != "" && parent != "." && parent != CleanPath(dstStyle, dstPath) {
		if err := dst.FileIO().MkdirAll(ctx, parent, 0o755); err != nil {
			return 0, err
		}
	}

	perm := info.Mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	cr := &ctxCountingReader{ctx: ctx, r: rc}
	if err := dst.FileIO().WriteAtomic(ctx, dstPath, cr, perm, WriteReplace); err != nil {
		return cr.n, err
	}
	return cr.n, nil
}

// CopyPath copies a single regular file or recursively copies a directory tree
// from src:srcPath to dst:dstPath streaming through Core.
func CopyPath(ctx context.Context, src Driver, srcPath string, dst Driver, dstPath string) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	if src == nil || dst == nil || src.FileIO() == nil || dst.FileIO() == nil {
		return 0, fmt.Errorf("%w: file IO driver is nil", ErrUnsupported)
	}
	info, err := src.FileIO().Stat(ctx, srcPath)
	if err != nil {
		return 0, err
	}
	if !info.IsDir {
		if !info.IsRegular {
			return 0, fmt.Errorf("%w: %s", ErrNotRegularFile, srcPath)
		}
		return CopyFile(ctx, src, srcPath, dst, dstPath)
	}

	visited := make(map[string]struct{})
	if realRoot, err := src.FileIO().Realpath(ctx, srcPath); err == nil {
		visited[PathKey(src.PathStyle(), realRoot)] = struct{}{}
	}
	return copyDirRecursive(ctx, src, srcPath, info.Mode.Perm(), dst, dstPath, visited)
}

func copyDirRecursive(
	ctx context.Context,
	src Driver,
	srcDir string,
	dirPerm fs.FileMode,
	dst Driver,
	dstDir string,
	visited map[string]struct{},
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	if dirPerm == 0 {
		dirPerm = 0o755
	}
	if err := dst.FileIO().MkdirAll(ctx, dstDir, dirPerm); err != nil {
		return 0, err
	}
	entries, err := src.FileIO().ReadDir(ctx, srcDir)
	if err != nil {
		return 0, err
	}
	var total int64
	srcStyle := src.PathStyle()
	dstStyle := dst.PathStyle()
	for _, entry := range entries {
		if entry.Name == "" || entry.Name == "." || entry.Name == ".." {
			continue
		}
		childSrc := JoinPath(srcStyle, srcDir, entry.Name)
		childDst := JoinPath(dstStyle, dstDir, entry.Name)

		isDir := entry.IsDir
		isRegular := entry.IsRegular
		perm := entry.Mode.Perm()

		if entry.IsSymlink {
			targetInfo, statErr := src.FileIO().Stat(ctx, childSrc)
			if statErr != nil {
				continue
			}
			isDir = targetInfo.IsDir
			isRegular = targetInfo.IsRegular
			perm = targetInfo.Mode.Perm()
			if isDir {
				if realChild, rpErr := src.FileIO().Realpath(ctx, childSrc); rpErr == nil {
					key := PathKey(srcStyle, realChild)
					if _, seen := visited[key]; seen {
						continue
					}
					visited[key] = struct{}{}
				}
			}
		}

		if isDir {
			n, err := copyDirRecursive(ctx, src, childSrc, perm, dst, childDst, visited)
			total += n
			if err != nil {
				return total, err
			}
		} else if isRegular {
			n, err := CopyFile(ctx, src, childSrc, dst, childDst)
			total += n
			if err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

// ResolveEnvPath resolves target relative to base using d's PathStyle and HomeDir
// for tilde expansion, without consulting the Core host filesystem.
func ResolveEnvPath(ctx context.Context, d Driver, base, target string) (string, error) {
	style := LocalPathStyle()
	var info Info
	if d != nil {
		style = d.PathStyle()
		info = d.SnapshotInfo()
	}

	if target == "" {
		if base != "" {
			return CleanPath(style, base), nil
		}
		if info.DefaultCWD != "" {
			return CleanPath(style, info.DefaultCWD), nil
		}
		if info.HomeDir != "" {
			return CleanPath(style, info.HomeDir), nil
		}
		return ".", nil
	}

	if target == "~" || strings.HasPrefix(target, "~/") || (style == PathStyleWindows && strings.HasPrefix(target, `~\`)) {
		home := info.HomeDir
		if home == "" && d != nil && ctx != nil {
			if probed, err := d.Ping(ctx); err == nil && probed.HomeDir != "" {
				home = probed.HomeDir
			}
		}
		if home == "" {
			return "", fmt.Errorf("%w: home directory is unknown for environment %q", ErrInvalidConfig, info.ID)
		}
		if target == "~" {
			return CleanPath(style, home), nil
		}
		return JoinPath(style, home, target[2:]), nil
	}

	if IsAbsPath(style, target) {
		return CleanPath(style, target), nil
	}

	effectiveBase := base
	if effectiveBase == "" {
		effectiveBase = info.DefaultCWD
	}
	if effectiveBase == "" {
		effectiveBase = info.HomeDir
	}
	if effectiveBase == "" {
		return CleanPath(style, target), nil
	}
	return JoinPath(style, effectiveBase, target), nil
}

type ctxCountingReader struct {
	ctx context.Context
	r   io.Reader
	n   int64
}

func (c *ctxCountingReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// shellOptions resolves request overrides before driver defaults. Worker
// forwards these fields separately and the executing host applies the prefix.
func (r ExecRequest) shellOptions(shell, prefix string) (string, string) {
	if len(r.Args) > 0 {
		return "", ""
	}
	if r.ShellPath != "" {
		shell = r.ShellPath
	}
	if r.CommandPrefix != "" {
		prefix = r.CommandPrefix
	}
	return shell, prefix
}

func prependCommandPrefix(prefix, cmd string) string {
	if prefix == "" {
		return cmd
	}
	return prefix + "\n" + cmd
}

// mergeEnvOverlays produces a deterministic K=V slice from config map and request
// overlay ONLY (never includes Core host os.Environ()).
func mergeEnvOverlays(cfgEnv map[string]string, overlay []string, foldCase bool) []string {
	return mergeEnvOverlaysWithUnset(cfgEnv, nil, overlay, foldCase)
}

// mergeEnvOverlaysWithUnset produces a deterministic K=V slice from cfgEnv
// (scrubbed of any keys in unsetEnv) overlaid with overlay (never includes Core host os.Environ()).
func mergeEnvOverlaysWithUnset(cfgEnv map[string]string, unsetEnv []string, overlay []string, foldCase bool) []string {
	if len(cfgEnv) == 0 && len(overlay) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cfgEnv))
	for k := range cfgEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	combined := make([]string, 0, len(keys)+len(overlay))
	for _, k := range keys {
		combined = append(combined, k+"="+cfgEnv[k])
	}
	if len(unsetEnv) > 0 && len(combined) > 0 {
		combined = filterUnsetEnv(combined, unsetEnv, foldCase)
	}
	combined = append(combined, overlay...)
	return dedupeEnv(combined, foldCase)
}

func filterUnsetEnv(entries []string, unsetEnv []string, foldCase bool) []string {
	if len(entries) == 0 || len(unsetEnv) == 0 {
		return entries
	}
	drop := make(map[string]struct{}, len(unsetEnv))
	for _, name := range unsetEnv {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if foldCase {
			name = strings.ToLower(name)
		}
		drop[name] = struct{}{}
	}
	if len(drop) == 0 {
		return entries
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		k, _, ok := SplitEnvEntry(entry)
		if !ok {
			continue
		}
		lookup := k
		if foldCase {
			lookup = strings.ToLower(k)
		}
		if _, remove := drop[lookup]; remove {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func dedupeEnv(entries []string, foldCase bool) []string {
	if len(entries) == 0 {
		return nil
	}
	type item struct {
		key   string
		entry string
	}
	index := make(map[string]int, len(entries))
	items := make([]item, 0, len(entries))
	for _, entry := range entries {
		k, _, ok := SplitEnvEntry(entry)
		if !ok {
			continue
		}
		lookup := k
		if foldCase {
			lookup = strings.ToLower(k)
		}
		if pos, exists := index[lookup]; exists {
			items[pos].entry = entry
		} else {
			index[lookup] = len(items)
			items = append(items, item{key: k, entry: entry})
		}
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.entry
	}
	return out
}

func SplitEnvEntry(entry string) (string, string, bool) {
	if entry == "" {
		return "", "", false
	}
	start := 0
	if entry[0] == '=' {
		start = 1
	}
	idx := strings.IndexByte(entry[start:], '=')
	if idx < 0 {
		return "", "", false
	}
	idx += start
	return entry[:idx], entry[idx+1:], true
}

func callOutputSink(sink OutputSink, data []byte) (err error) {
	if sink == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("output sink panicked: %v", r)
		}
	}()
	return sink(data)
}

func interruptedErr(ctx context.Context) error {
	cause := context.Cause(ctx)
	if cause == nil {
		cause = ctx.Err()
	}
	if cause == nil {
		return ErrInterrupted
	}
	if errors.Is(cause, ErrInterrupted) {
		return cause
	}
	return fmt.Errorf("%w: %w", ErrInterrupted, cause)
}

func normalizeArch(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "x86_64", "amd64", "x64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "armv7l", "armv6l", "arm":
		return "arm"
	case "i386", "i686", "x86", "386":
		return "386"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeOS(raw string) (string, PathStyle) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(lower, "darwin"):
		return "darwin", PathStylePOSIX
	case strings.HasPrefix(lower, "linux"):
		return "linux", PathStylePOSIX
	case strings.HasPrefix(lower, "freebsd"):
		return "freebsd", PathStylePOSIX
	case strings.HasPrefix(lower, "openbsd"):
		return "openbsd", PathStylePOSIX
	case strings.HasPrefix(lower, "netbsd"):
		return "netbsd", PathStylePOSIX
	case strings.HasPrefix(lower, "mingw"), strings.HasPrefix(lower, "msys"), strings.HasPrefix(lower, "cygwin"), strings.HasPrefix(lower, "windows"):
		return "windows", PathStyleWindows
	default:
		return lower, PathStylePOSIX
	}
}
