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
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
)

const (
	remoteImageMemoryLimit = 8 * 1024 * 1024
	remoteImageMinSpoolCap = 64 * 1024 * 1024
)

func (s *FilesystemSuite) remoteFileIO() (env.FileIO, error) {
	if s.env == nil || s.env.FileIO() == nil {
		return nil, fmt.Errorf("%w: remote file IO is unavailable", env.ErrUnsupported)
	}
	return s.env.FileIO(), nil
}

func (s *FilesystemSuite) resolveRemoteToolPath(ctx context.Context, supplied string) (string, error) {
	if !utf8.ValidString(supplied) {
		return "", fmt.Errorf("%w: path must be valid UTF-8", ErrFilesystemPath)
	}
	if strings.IndexByte(supplied, 0) >= 0 {
		return "", fmt.Errorf("%w: path contains NUL", ErrFilesystemPath)
	}
	if strings.HasPrefix(supplied, "@") {
		supplied = strings.TrimPrefix(supplied, "@")
	}
	supplied = normalizeUnicodeSpaces(supplied)
	if supplied == "" {
		supplied = "."
	}
	resolved, err := env.ResolveEnvPath(ctx, s.env, s.workingDir, supplied)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return "", failure
		}
		return "", fmt.Errorf("%w: %w", ErrFilesystemPath, err)
	}
	return resolved, nil
}

func (s *FilesystemSuite) resolveRemoteReadPath(ctx context.Context, supplied string) (string, error) {
	resolved, err := s.resolveRemoteToolPath(ctx, supplied)
	if err != nil {
		return "", err
	}
	fio, err := s.remoteFileIO()
	if err != nil {
		return "", err
	}
	if _, statErr := fio.Lstat(ctx, resolved); statErr == nil {
		return resolved, nil
	} else if failure := contextFailure(ctx); failure != nil {
		return "", failure
	}
	variants := []string{
		screenshotAMPM.ReplaceAllString(resolved, narrowNoBreakSpace+"${1}."),
		resolvedNFD(resolved),
		strings.ReplaceAll(resolved, "'", "’"),
	}
	variants = append(variants, strings.ReplaceAll(resolvedNFD(resolved), "'", "’"))
	for _, candidate := range variants {
		if candidate == resolved {
			continue
		}
		if _, statErr := fio.Lstat(ctx, candidate); statErr == nil {
			return candidate, nil
		} else if failure := contextFailure(ctx); failure != nil {
			return "", failure
		}
	}
	return resolved, nil
}

func (s *FilesystemSuite) remoteMutationKey(ctx context.Context, target string) (string, string, error) {
	canonical, err := resolveRemoteMutationDestination(ctx, s.env, target)
	if err != nil {
		return "", "", err
	}
	pathKey := env.PathKey(s.env.PathStyle(), canonical)
	return formatMutationKey(s.envID(), pathKey), canonical, nil
}

func resolveRemoteMutationDestination(ctx context.Context, driver env.Driver, requested string) (string, error) {
	style := driver.PathStyle()
	fio := driver.FileIO()
	if fio == nil {
		return "", fmt.Errorf("%w: remote file IO is unavailable", env.ErrUnsupported)
	}
	current := env.CleanPath(style, requested)
	for depth := 0; depth < 255; depth++ {
		if err := contextFailure(ctx); err != nil {
			return "", err
		}
		info, err := fio.Lstat(ctx, current)
		if isRemoteNotExist(err) {
			return resolveRemoteMissingDestination(ctx, driver, current)
		}
		if err != nil {
			return "", fmt.Errorf("inspect destination: %w", err)
		}
		if !info.IsSymlink {
			if resolved, rpErr := fio.Realpath(ctx, current); rpErr == nil && resolved != "" {
				return env.CleanPath(style, resolved), nil
			}
			return env.CleanPath(style, current), nil
		}
		link := info.Target
		if link == "" {
			var readErr error
			link, readErr = fio.Readlink(ctx, current)
			if readErr != nil {
				return "", fmt.Errorf("%w: read destination symlink: %w", ErrFilesystemPath, readErr)
			}
		}
		if env.IsAbsPath(style, link) {
			current = env.CleanPath(style, link)
		} else {
			current = env.JoinPath(style, env.DirPath(style, current), link)
		}
	}
	return "", fmt.Errorf("%w: too many destination symlinks", ErrFilesystemPath)
}

func resolveRemoteMissingDestination(ctx context.Context, driver env.Driver, destination string) (string, error) {
	style := driver.PathStyle()
	fio := driver.FileIO()
	parent := env.DirPath(style, destination)
	remainder := env.BasePath(style, destination)
	for {
		if err := contextFailure(ctx); err != nil {
			return "", err
		}
		if parent == "" || parent == "." {
			return env.CleanPath(style, destination), nil
		}
		resolved, err := fio.Realpath(ctx, parent)
		if err == nil && resolved != "" {
			return env.JoinPath(style, resolved, remainder), nil
		}
		if err != nil && !isRemoteNotExist(err) {
			if _, statErr := fio.Stat(ctx, parent); statErr == nil {
				return env.JoinPath(style, parent, remainder), nil
			} else if !isRemoteNotExist(statErr) {
				if failure := contextFailure(ctx); failure != nil {
					return "", failure
				}
				return "", fmt.Errorf("%w: resolve destination parent: %w", ErrFilesystemPath, err)
			}
		}
		next := env.DirPath(style, parent)
		if next == parent || next == "" || next == "." {
			return env.CleanPath(style, destination), nil
		}
		remainder = env.JoinPath(style, env.BasePath(style, parent), remainder)
		parent = next
	}
}

func isRemoteNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist) || errors.Is(err, env.ErrNotFound)
}

func (s *FilesystemSuite) readRemote(ctx context.Context, input ReadInput) (ToolResult, error) {
	targetPath, err := s.resolveRemoteReadPath(ctx, input.Path)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}
	fio, err := s.remoteFileIO()
	if err != nil {
		return ToolResult{}, fmt.Errorf("read %s: %w", input.Path, err)
	}
	rc, info, err := fio.OpenRead(ctx, targetPath)
	if err != nil {
		if errors.Is(err, env.ErrNotRegularFile) {
			return ToolResult{}, fmt.Errorf("read %s: %w: %v", input.Path, ErrUnsupportedFilesystemFeature, err)
		}
		if failure := contextFailure(ctx); failure != nil || errors.Is(err, env.ErrInterrupted) {
			return readFailure(input.Path, ctx, err)
		}
		return ToolResult{}, fmt.Errorf("read %s: %w", input.Path, err)
	}
	if info.IsDir || !info.IsRegular {
		_ = rc.Close()
		return ToolResult{}, fmt.Errorf("read %s: %w: read only supports regular files (%s)", input.Path, ErrUnsupportedFilesystemFeature, info.Mode.Type())
	}

	stopCancellation := watchReadCancellation(ctx, rc)
	defer func() {
		stopCancellation()
		_ = rc.Close()
	}()

	prefix, prefixEOF, err := readPrefix(ctx, rc, imageSniffBytes)
	if err != nil {
		return readFailure(input.Path, ctx, err)
	}
	if mimeType := detectSupportedImageMIME(prefix); mimeType != "" {
		maxSpool := s.maxImagePixels * 8
		if maxSpool < remoteImageMinSpoolCap {
			maxSpool = remoteImageMinSpoolCap
		}
		handle, size, cleanup, spoolErr := spoolRemoteImageSource(ctx, prefix, prefixEOF, rc, info.Size, maxSpool)
		if cleanup != nil {
			defer cleanup()
		}
		if spoolErr != nil {
			if failure := contextFailure(ctx); failure != nil {
				return ToolResult{Text: operationErrorText(failure)}, failure
			}
			if errors.Is(spoolErr, errImageOutput) {
				return formatImageProcessError(mimeType, spoolErr), nil
			}
			return readFailure(input.Path, ctx, spoolErr)
		}
		processed, processErr := processReadImage(
			ctx, handle, size, mimeType, s.autoResizeImages,
			s.maxImagePixels, s.maxImageBytes,
		)
		if err := contextFailure(ctx); err != nil {
			return ToolResult{Text: operationErrorText(err)}, err
		}
		if processErr != nil {
			return formatImageProcessError(mimeType, processErr), nil
		}
		result, err := imageToolResult(processed)
		if err != nil {
			return ToolResult{}, err
		}
		if err := contextFailure(ctx); err != nil {
			return ToolResult{Text: operationErrorText(err)}, err
		}
		return result, nil
	}

	reader := io.MultiReader(bytes.NewReader(prefix), rc)
	state, err := streamReadText(ctx, reader, input, s.maxLines, s.maxBytes, s.maxTextUnits)
	if err != nil {
		return readFailure(input.Path, ctx, err)
	}
	return s.formatReadTextResult(ctx, input, state)
}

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

func (s *FilesystemSuite) writeRemote(ctx context.Context, input WriteInput) (ToolResult, error) {
	fio, err := s.remoteFileIO()
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	targetPath, err := s.resolveRemoteToolPath(ctx, input.Path)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}
	key, canonicalPath, err := s.remoteMutationKey(ctx, targetPath)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}

	style := s.env.PathStyle()
	err = s.mutations.with(ctx, key, func() error {
		if err := contextFailure(ctx); err != nil {
			return err
		}
		// Resolve destination again under the mutation lock in case a symlink was created/updated.
		_, writeTarget, keyErr := s.remoteMutationKey(ctx, targetPath)
		if keyErr != nil {
			return keyErr
		}
		if writeTarget == "" {
			writeTarget = canonicalPath
		}
		for _, candidate := range []string{targetPath, writeTarget} {
			parent := env.DirPath(style, candidate)
			if parent != "" && parent != "." && parent != candidate {
				if mkErr := fio.MkdirAll(ctx, parent, 0o755); mkErr != nil {
					return fmt.Errorf("create parent directory: %w", mkErr)
				}
			}
		}
		if err := contextFailure(ctx); err != nil {
			return err
		}

		perm := fs.FileMode(0o644)
		if existing, statErr := fio.Stat(ctx, writeTarget); statErr == nil {
			if existing.IsDir {
				return fmt.Errorf("write file: %s is a directory", input.Path)
			}
			if existing.Mode.Perm() != 0 {
				perm = existing.Mode.Perm()
			}
		} else if !isRemoteNotExist(statErr) {
			if failure := contextFailure(ctx); failure != nil {
				return failure
			}
			return fmt.Errorf("inspect destination: %w", statErr)
		}

		if err := fio.WriteAtomic(ctx, writeTarget, strings.NewReader(input.Content), perm); err != nil {
			if failure := contextFailure(ctx); failure != nil {
				return failure
			}
			return fmt.Errorf("write file: %w", err)
		}
		if err := contextFailure(ctx); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	length := len(utf16.Encode([]rune(input.Content)))
	return ToolResult{Text: fmt.Sprintf("Successfully wrote %d bytes to %s", length, input.Path)}, nil
}

func (s *FilesystemSuite) editRemote(ctx context.Context, input EditInput) (ToolResult, error) {
	fio, err := s.remoteFileIO()
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	targetPath, err := s.resolveRemoteToolPath(ctx, input.Path)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}
	key, _, err := s.remoteMutationKey(ctx, targetPath)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}

	var outcome ToolResult
	err = s.mutations.with(ctx, key, func() error {
		currentKey, readPath, err := s.remoteMutationKey(ctx, targetPath)
		if err != nil {
			return err
		}
		if currentKey != key {
			return fmt.Errorf("%w: edit target changed before read", ErrFilesystemPath)
		}
		rc, info, err := fio.OpenRead(ctx, readPath)
		if err != nil {
			if errors.Is(err, env.ErrNotRegularFile) {
				return fmt.Errorf("could not edit file %s: %w: %v", input.Path, ErrUnsupportedFilesystemFeature, err)
			}
			if failure := contextFailure(ctx); failure != nil {
				return failure
			}
			return fmt.Errorf("could not edit file %s: %w", input.Path, err)
		}
		if info.IsDir || !info.IsRegular {
			_ = rc.Close()
			return fmt.Errorf("could not edit file %s: %w: not a regular file", input.Path, ErrUnsupportedFilesystemFeature)
		}

		stopCancellation := watchReadCancellation(ctx, rc)
		data, readErr := readAllWithContext(ctx, rc)
		stopCancellation()
		_ = rc.Close()
		if readErr != nil {
			if failure := contextFailure(ctx); failure != nil {
				return failure
			}
			return fmt.Errorf("could not edit file %s: %w", input.Path, readErr)
		}
		if err := contextFailure(ctx); err != nil {
			return err
		}

		before := strings.ToValidUTF8(string(data), "\ufffd")
		after, baseContent, newContent, edits, _, err := applyEditsDetailed(before, input.Edits, input.Path)
		if err != nil {
			return err
		}

		perm := info.Mode.Perm()
		if perm == 0 {
			perm = 0o644
		}
		if err := fio.WriteAtomic(ctx, readPath, strings.NewReader(after), perm); err != nil {
			if failure := contextFailure(ctx); failure != nil {
				return failure
			}
			return fmt.Errorf("write edited file: %w", err)
		}
		if err := contextFailure(ctx); err != nil {
			return err
		}

		diff, patch, firstChanged := makeEditDiff(input.Path, baseContent, newContent)
		outcome = ToolResult{
			Text: fmt.Sprintf("Successfully replaced %d block(s) in %s.", len(edits), input.Path),
			Details: map[string]any{
				"diff":             diff,
				"patch":            patch,
				"firstChangedLine": firstChanged,
			},
		}
		return nil
	})
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	return outcome, nil
}

func readAllWithContext(ctx context.Context, r io.Reader) ([]byte, error) {
	var out bytes.Buffer
	buf := make([]byte, 32*1024)
	for {
		if err := contextFailure(ctx); err != nil {
			return nil, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
}

func (s *FilesystemSuite) lsRemote(ctx context.Context, input LsInput, rootInput string) (ToolResult, error) {
	fio, err := s.remoteFileIO()
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	root, err := s.resolveRemoteToolPath(ctx, rootInput)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}
	info, err := fio.Stat(ctx, root)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, fmt.Errorf("path not found: %s", root)
	}
	if !info.IsDir {
		return ToolResult{}, fmt.Errorf("not a directory: %s", root)
	}
	limit := DefaultLsEntries
	if input.Limit != nil {
		limit = *input.Limit
	}
	entries, err := fio.ReadDir(ctx, root)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, fmt.Errorf("cannot read directory: %w", err)
	}
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}

	sort.Slice(entries, func(left, right int) bool {
		l, r := strings.ToLower(entries[left].Name), strings.ToLower(entries[right].Name)
		if l == r {
			return entries[left].Name < entries[right].Name
		}
		return l < r
	})

	style := s.env.PathStyle()
	result := make([]string, 0, maxInt(0, minInt(limit, len(entries))))
	more := false
	for _, entry := range entries {
		if err := contextFailure(ctx); err != nil {
			return ToolResult{Text: operationErrorText(err)}, err
		}
		if len(result) >= limit {
			more = true
			break
		}
		name := entry.Name
		isDir := entry.IsDir
		if entry.IsSymlink {
			targetInfo, statErr := fio.Stat(ctx, env.JoinPath(style, root, name))
			if statErr != nil {
				if failure := contextFailure(ctx); failure != nil {
					return ToolResult{Text: operationErrorText(failure)}, failure
				}
				continue
			}
			isDir = targetInfo.IsDir
		}
		if isDir {
			name += "/"
		}
		result = append(result, name)
	}
	if len(result) == 0 {
		return ToolResult{Text: "(empty directory)"}, nil
	}
	return s.searchResult(result, more, limit, "entries"), nil
}

func (s *FilesystemSuite) findRemote(ctx context.Context, input FindInput, rootInput string) (ToolResult, error) {
	root, err := s.resolveRemoteToolPath(ctx, rootInput)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}
	style := s.env.PathStyle()
	if fio := s.env.FileIO(); fio != nil {
		info, statErr := fio.Stat(ctx, root)
		if statErr != nil {
			if failure := contextFailure(ctx); failure != nil {
				return ToolResult{Text: operationErrorText(failure)}, failure
			}
			return ToolResult{}, fmt.Errorf("path not found: %s", root)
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

	cmd := buildRemoteFindCommand(style)

	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()

	var (
		mu          sync.Mutex
		results     []string
		seen        = make(map[string]struct{})
		more        bool
		stoppedSelf bool
		pending     []byte
		mode        string
	)
	processLine := func(rawLine string) {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" {
			return
		}
		if mode == "" && strings.HasPrefix(line, "__PI_FIND_MODE__:") {
			mode = strings.TrimSpace(strings.TrimPrefix(line, "__PI_FIND_MODE__:"))
			return
		}
		if stoppedSelf {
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

		if len(results) >= limit {
			more = true
			stoppedSelf = true
			cancelExec()
			return
		}
		results = append(results, display)
		if len(results) >= limit {
			more = true
			stoppedSelf = true
			cancelExec()
		}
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

	_, execErr := s.env.Exec(execCtx, env.ExecRequest{
		Command:        cmd,
		WorkingDir:     root,
		InheritHostEnv: false,
		BaseEnv:        nil,
		EnvOverlay:     nil,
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

	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	if execErr != nil && !wasStoppedSelf {
		return ToolResult{Text: operationErrorText(execErr)}, fmt.Errorf("remote find failed: %w", execErr)
	}
	if len(collected) == 0 {
		return ToolResult{Text: "No files found matching pattern"}, nil
	}
	sort.Strings(collected)
	return s.searchResult(collected, reachedLimit, limit, "results"), nil
}

func (s *FilesystemSuite) grepRemote(ctx context.Context, input GrepInput, rootInput string) (ToolResult, error) {
	root, err := s.resolveRemoteToolPath(ctx, rootInput)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}

	style := s.env.PathStyle()
	isDir := true
	if fio := s.env.FileIO(); fio != nil {
		info, statErr := fio.Stat(ctx, root)
		if statErr != nil {
			if failure := contextFailure(ctx); failure != nil {
				return ToolResult{Text: operationErrorText(failure)}, failure
			}
			return ToolResult{}, fmt.Errorf("path not found: %s", root)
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

	cmd := buildRemoteGrepCommand(style, remoteGrepSpec{
		pattern:      input.Pattern,
		target:       targetArg,
		isDir:        isDir,
		globPattern:  globPattern,
		ignoreCase:   ignoreCase,
		literal:      literal,
		contextLines: contextLines,
		limit:        limit,
	})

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

	status, execErr := s.env.Exec(execCtx, env.ExecRequest{
		Command:        cmd,
		WorkingDir:     execDir,
		InheritHostEnv: false,
		BaseEnv:        nil,
		EnvOverlay:     nil,
	}, sink)

	mu.Lock()
	if len(pending) > 0 && !parser.stoppedSelf {
		parser.consumeLine(string(pending))
		pending = nil
	}
	wasStoppedSelf := parser.stoppedSelf
	matches := parser.matches
	more := parser.more
	linesTruncated := parser.linesTruncated
	output := parser.output
	mu.Unlock()

	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	if execErr != nil && !wasStoppedSelf {
		return ToolResult{Text: operationErrorText(execErr)}, fmt.Errorf("remote grep failed: %w", execErr)
	}
	if !wasStoppedSelf && status.HasCode && status.Code > 1 && matches == 0 {
		return ToolResult{}, fmt.Errorf("remote grep failed with exit code %d", status.Code)
	}
	if matches == 0 {
		return ToolResult{Text: "No matches found"}, nil
	}
	return s.grepResult(output, more, limit, linesTruncated), nil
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

func buildRemoteFindCommand(style env.PathStyle) string {
	if style == env.PathStyleWindows {
		args := []string{"rg", "--files", "--sort=path", "--color=never", "--hidden", "--no-require-git", "--no-messages", "--glob", "!.git", "--glob", "!.git/**", "--", "."}
		return "echo __PI_FIND_MODE__:rg&& " + joinWindowsCmdArgs(args)
	}

	// Do not pass the user's find pattern as rg --glob because ripgrep's
	// positive --glob overrides .gitignore rules. rg --files still prunes
	// ignored trees (.git, node_modules, build outputs, etc.) on the target
	// host before streaming non-ignored paths for exact Pi glob filtering.
	const rgCommon = " --color=never --hidden --no-messages --glob '!.git' --glob '!.git/**' -- ."

	var sb strings.Builder
	sb.WriteString("if command -v rg >/dev/null 2>&1; then\n")
	sb.WriteString("  printf '__PI_FIND_MODE__:rg\\n'\n")
	sb.WriteString("  rg --files --sort=path --no-require-git")
	sb.WriteString(rgCommon)
	sb.WriteString("\n  st=$?\n")
	sb.WriteString("  if [ \"$st\" -eq 2 ]; then\n")
	sb.WriteString("    rg --files")
	sb.WriteString(rgCommon)
	sb.WriteString("\n    st=$?\n")
	sb.WriteString("  fi\n")
	sb.WriteString("  [ \"$st\" -eq 0 ] || [ \"$st\" -eq 1 ] && exit 0\n")
	sb.WriteString("  exit \"$st\"\n")
	sb.WriteString("else\n")
	sb.WriteString("  printf '__PI_FIND_MODE__:find\\n'\n")
	sb.WriteString("  find . -name .git -prune -o \\( -type d -exec printf 'D:%s\\n' {} + -o -print \\) 2>/dev/null\n")
	sb.WriteString("  exit 0\n")
	sb.WriteString("fi")
	return sb.String()
}

func buildRemoteGrepCommand(style env.PathStyle, spec remoteGrepSpec) string {
	if style == env.PathStyleWindows {
		args := []string{"rg", "--json", "--sort=path", "--hidden", "--color=never", "--no-messages", "--no-require-git"}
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
		return "echo __PI_GREP_MODE__:rg&& " + joinWindowsCmdArgs(args)
	}

	var rgFlags strings.Builder
	rgFlags.WriteString(" --hidden --color=never --no-messages")
	if spec.ignoreCase {
		rgFlags.WriteString(" -i")
	}
	if spec.literal {
		rgFlags.WriteString(" -F")
	}
	if spec.contextLines > 0 {
		rgFlags.WriteString(" -C ")
		rgFlags.WriteString(strconv.Itoa(spec.contextLines))
	}
	if spec.globPattern != "" {
		rgFlags.WriteString(" ")
		rgFlags.WriteString(posixShellQuote("--glob=" + spec.globPattern))
	}
	rgFlags.WriteString(" --glob '!.git' --glob '!.git/**'")
	rgFlags.WriteString(" -m ")
	rgFlags.WriteString(strconv.Itoa(spec.limit + 1))
	rgFlags.WriteString(" -- ")
	rgFlags.WriteString(posixShellQuote(spec.pattern))
	rgFlags.WriteString(" ")
	rgFlags.WriteString(posixShellQuote(spec.target))

	var grepFlags strings.Builder
	grepFlags.WriteString(" -n -I")
	if spec.isDir {
		grepFlags.WriteString(" -H")
	}
	if spec.literal {
		grepFlags.WriteString(" -F")
	} else {
		grepFlags.WriteString(" -E")
	}
	if spec.ignoreCase {
		grepFlags.WriteString(" -i")
	}
	if spec.contextLines > 0 {
		grepFlags.WriteString(" -C ")
		grepFlags.WriteString(strconv.Itoa(spec.contextLines))
	}
	grepFlags.WriteString(" -e ")
	grepFlags.WriteString(posixShellQuote(spec.pattern))

	var sb strings.Builder
	sb.WriteString("if command -v rg >/dev/null 2>&1; then\n")
	sb.WriteString("  printf '__PI_GREP_MODE__:rg\\n'\n")
	sb.WriteString("  rg --json --sort=path --no-require-git")
	sb.WriteString(rgFlags.String())
	sb.WriteString("\n  st=$?\n")
	sb.WriteString("  if [ \"$st\" -eq 2 ]; then\n")
	sb.WriteString("    rg --json")
	sb.WriteString(rgFlags.String())
	sb.WriteString("\n    st=$?\n")
	sb.WriteString("  fi\n")
	sb.WriteString("  [ \"$st\" -eq 0 ] || [ \"$st\" -eq 1 ] && exit 0\n")
	sb.WriteString("  exit \"$st\"\n")
	sb.WriteString("else\n")
	sb.WriteString("  printf '__PI_GREP_MODE__:grep\\n'\n")
	if spec.isDir {
		sb.WriteString("  find . -name .git -prune -o -type f")
		if isSimpleFindNameGlob(spec.globPattern) {
			sb.WriteString(" -name ")
			sb.WriteString(posixShellQuote(spec.globPattern))
		}
		sb.WriteString(" -exec grep")
		sb.WriteString(grepFlags.String())
		sb.WriteString(" {} + 2>/dev/null\n")
		sb.WriteString("  exit 0\n")
	} else {
		sb.WriteString("  grep")
		sb.WriteString(grepFlags.String())
		sb.WriteString(" -- ")
		sb.WriteString(posixShellQuote(spec.target))
		sb.WriteString(" 2>/dev/null\n")
		sb.WriteString("  st=$?\n")
		sb.WriteString("  [ \"$st\" -eq 0 ] || [ \"$st\" -eq 1 ] && exit 0\n")
		sb.WriteString("  exit \"$st\"\n")
	}
	sb.WriteString("fi")
	return sb.String()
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
		if strings.HasPrefix(line, "__PI_GREP_MODE__:") {
			p.mode = strings.TrimSpace(strings.TrimPrefix(line, "__PI_GREP_MODE__:"))
			return
		}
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
	case "begin", "end", "summary":
		if p.matches >= p.limit {
			p.stop()
		}
		return
	case "match", "context":
	default:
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
	if line == "" {
		return
	}
	if line == "--" {
		if p.matches >= p.limit {
			p.stop()
		}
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
		if !isMatch && p.contextLines > 0 && displayPath == p.lastMatchFile && lineNum > p.lastMatchLine && lineNum <= p.lastMatchLine+p.contextLines {
			p.emitFormattedLine(displayPath, lineNum, text, false)
			if lineNum == p.lastMatchLine+p.contextLines {
				p.stop()
			}
			return
		}
		p.stop()
		return
	}

	if isMatch {
		p.matches++
		p.lastMatchFile = displayPath
		p.lastMatchLine = lineNum
		p.emitFormattedLine(displayPath, lineNum, text, true)
		if p.matches >= p.limit {
			p.more = true
			if p.contextLines == 0 {
				p.stop()
			}
		}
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

func posixShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func joinWindowsCmdArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = `"` + strings.ReplaceAll(a, `"`, `\"`) + `"`
	}
	return strings.Join(quoted, " ")
}
