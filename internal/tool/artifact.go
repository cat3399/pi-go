package tool

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

type artifactFile interface {
	io.Writer
	Close() error
}

type artifactFactory interface {
	create() (artifactFile, string, error)
}

var (
	ErrArtifactSecurity = errors.New("secure bash output artifact unavailable")
	ErrArtifactIO       = errors.New("bash output artifact I/O failure")
)

type artifactStore struct {
	mu            sync.Mutex
	requestedRoot string
	root          string
}

func newArtifactStore(root string) (*artifactStore, error) {
	if root != "" {
		absolute, err := filepath.Abs(root)
		if err != nil {
			return nil, fmt.Errorf("%w: resolve artifact directory: %w", ErrInvalidBashOptions, err)
		}
		root = filepath.Clean(absolute)
	}
	return &artifactStore{requestedRoot: root}, nil
}

func (s *artifactStore) create() (artifactFile, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	root, err := s.ensureRootLocked()
	if err != nil {
		return nil, "", err
	}

	file, err := platformCreatePrivateTempFile(root, "pi-bash-", ".log")
	if err != nil {
		return nil, "", fmt.Errorf("%w: create file: %w", ErrArtifactIO, err)
	}
	path := file.Name()
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, "", fmt.Errorf("%w: inspect file %s: %w", ErrArtifactSecurity, path, err)
	}
	if err := validatePrivateArtifactFile(path, file, info); err != nil {
		_ = file.Close()
		return nil, "", fmt.Errorf("%w: %s: %w", ErrArtifactSecurity, path, err)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		_ = file.Close()
		return nil, "", fmt.Errorf("%w: resolve file path: %w", ErrArtifactIO, err)
	}
	if !utf8.ValidString(absolute) {
		_ = file.Close()
		return nil, "", fmt.Errorf("%w: artifact path is not valid UTF-8", ErrArtifactSecurity)
	}
	return file, filepath.Clean(absolute), nil
}

func (s *artifactStore) ensureRootLocked() (string, error) {
	if s.root != "" {
		return s.root, nil
	}

	if s.requestedRoot == "" {
		root, err := platformCreatePrivateTempDirectory("", "pi-go-output-")
		if err != nil {
			return "", fmt.Errorf("%w: create private directory: %w", ErrArtifactIO, err)
		}
		s.requestedRoot = root
	} else {
		info, err := os.Lstat(s.requestedRoot)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("%w: artifact directory must not be a symlink: %s", ErrArtifactSecurity, s.requestedRoot)
			}
		case errors.Is(err, os.ErrNotExist):
			parent := filepath.Dir(s.requestedRoot)
			parentInfo, parentErr := os.Stat(parent)
			if parentErr != nil {
				return "", fmt.Errorf("%w: artifact directory parent %s: %w", ErrArtifactIO, parent, parentErr)
			}
			if !parentInfo.IsDir() {
				return "", fmt.Errorf("%w: artifact directory parent is not a directory: %s", ErrArtifactIO, parent)
			}
			if err := platformCreatePrivateDirectory(s.requestedRoot); err != nil {
				return "", fmt.Errorf("%w: create directory %s: %w", ErrArtifactIO, s.requestedRoot, err)
			}
		default:
			return "", fmt.Errorf("%w: inspect directory %s: %w", ErrArtifactIO, s.requestedRoot, err)
		}
	}

	info, err := os.Lstat(s.requestedRoot)
	if err != nil {
		return "", fmt.Errorf("%w: inspect directory %s: %w", ErrArtifactSecurity, s.requestedRoot, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("%w: artifact path is not a private directory: %s", ErrArtifactSecurity, s.requestedRoot)
	}
	if err := validatePrivateArtifactDirectory(s.requestedRoot, info); err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrArtifactSecurity, s.requestedRoot, err)
	}
	s.root = s.requestedRoot
	return s.root, nil
}

var coreArtifactNamePattern = regexp.MustCompile(`^(pi-bash-[A-Za-z0-9._-]+|pi-control-[A-Za-z0-9._-]+|term_[A-Za-z0-9._-]+)\.log$`)

// WriteCoreArtifact safely writes a Core-stored overflow artifact file (e.g.,
// for control tool output) under artifactDir (or a private temp directory when
// artifactDir is empty) and returns its absolute path.
func WriteCoreArtifact(artifactDir, prefix string, data []byte) (string, error) {
	if prefix == "" {
		prefix = "pi-control-"
	}
	store, err := newArtifactStore(artifactDir)
	if err != nil {
		return "", err
	}
	root, err := store.ensureRootLocked()
	if err != nil {
		return "", err
	}
	file, err := platformCreatePrivateTempFile(root, prefix, ".log")
	if err != nil {
		return "", fmt.Errorf("%w: create file: %w", ErrArtifactIO, err)
	}
	path := file.Name()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("%w: write file: %w", ErrArtifactIO, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("%w: close file: %w", ErrArtifactIO, err)
	}
	return path, nil
}

// CoreArtifactPage is one bounded, 1-indexed line page from a Core-stored bash
// or terminal overflow artifact.
type CoreArtifactPage struct {
	Ref        string `json:"ref"`
	Path       string `json:"path"`
	Content    string `json:"content"`
	Offset     int    `json:"offset"`
	Limit      int    `json:"limit"`
	TotalLines int    `json:"totalLines"`
	TotalBytes int64  `json:"totalBytes"`
	HasMore    bool   `json:"hasMore"`
	NextOffset int    `json:"nextOffset,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// ReadCoreArtifact safely reads a 1-indexed line page from a Core-stored bash
// or terminal overflow artifact file. It rejects symlinks, path traversal, and
// non-artifact filenames so Core control tools can let models inspect overflow
// logs when operating in a remote environment.
func ReadCoreArtifact(artifactDir, ref string, offset, limit int) (CoreArtifactPage, error) {
	if strings.TrimSpace(ref) == "" {
		return CoreArtifactPage{}, fmt.Errorf("%w: artifact reference is required", ErrArtifactSecurity)
	}
	if !utf8.ValidString(ref) || strings.IndexByte(ref, 0) >= 0 {
		return CoreArtifactPage{}, fmt.Errorf("%w: invalid artifact reference", ErrArtifactSecurity)
	}
	if artifactDir != "" && (!utf8.ValidString(artifactDir) || strings.IndexByte(artifactDir, 0) >= 0) {
		return CoreArtifactPage{}, fmt.Errorf("%w: invalid artifact directory", ErrArtifactSecurity)
	}
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 {
		limit = DefaultFilesystemMaxLines
	}

	resolvedPath, err := resolveCoreArtifactPath(artifactDir, ref)
	if err != nil {
		return CoreArtifactPage{}, err
	}
	file, err := openRegularReadFile(resolvedPath)
	if err != nil {
		return CoreArtifactPage{}, fmt.Errorf("%w: open artifact: %w", ErrArtifactIO, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return CoreArtifactPage{}, fmt.Errorf("%w: inspect artifact: %w", ErrArtifactIO, err)
	}
	totalBytes := info.Size()
	if totalBytes == 0 {
		return CoreArtifactPage{
			Ref:        filepath.Base(resolvedPath),
			Path:       resolvedPath,
			Offset:     offset,
			Limit:      limit,
			TotalLines: 0,
			TotalBytes: 0,
		}, nil
	}

	page, err := readCoreArtifactLines(file, offset, limit, DefaultFilesystemMaxBytes)
	if err != nil {
		return CoreArtifactPage{}, err
	}
	page.Ref = filepath.Base(resolvedPath)
	page.Path = resolvedPath
	page.TotalBytes = totalBytes
	return page, nil
}

func resolveCoreArtifactPath(artifactDir, ref string) (string, error) {
	var candidate string
	var allowedRoot string
	requireTempSubdir := false

	if artifactDir != "" {
		absRoot, err := filepath.Abs(artifactDir)
		if err != nil {
			return "", fmt.Errorf("%w: resolve artifact directory: %w", ErrArtifactSecurity, err)
		}
		allowedRoot = filepath.Clean(absRoot)
		if filepath.IsAbs(ref) {
			candidate = filepath.Clean(ref)
		} else {
			if strings.ContainsAny(ref, `/\`) || ref == "." || ref == ".." {
				return "", fmt.Errorf("%w: artifact reference must be a filename or absolute path", ErrArtifactSecurity)
			}
			candidate = filepath.Join(allowedRoot, ref)
		}
	} else {
		if !filepath.IsAbs(ref) {
			return "", fmt.Errorf("%w: artifact directory is required for relative reference %q", ErrArtifactSecurity, ref)
		}
		absTemp, err := filepath.Abs(os.TempDir())
		if err != nil {
			return "", fmt.Errorf("%w: resolve temp directory: %w", ErrArtifactSecurity, err)
		}
		allowedRoot = filepath.Clean(absTemp)
		candidate = filepath.Clean(ref)
		requireTempSubdir = true
	}

	base := filepath.Base(candidate)
	if !coreArtifactNamePattern.MatchString(base) {
		return "", fmt.Errorf("%w: unsupported artifact filename %q", ErrArtifactSecurity, base)
	}

	linfo, err := os.Lstat(candidate)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: artifact must be a regular non-symlink file", ErrArtifactSecurity)
	}

	realRoot := allowedRoot
	if resolvedRoot, err := filepath.EvalSymlinks(allowedRoot); err == nil {
		realRoot = filepath.Clean(resolvedRoot)
	}
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("%w: resolve artifact path: %w", ErrArtifactSecurity, err)
	}
	realCandidate = filepath.Clean(realCandidate)

	rel, err := filepath.Rel(realRoot, realCandidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: artifact path escapes allowed root", ErrArtifactSecurity)
	}
	if requireTempSubdir {
		parent := filepath.Dir(realCandidate)
		if parent != realRoot {
			parentBase := filepath.Base(parent)
			if !strings.HasPrefix(parentBase, "pi-go-output-") && !strings.HasPrefix(parentBase, "pi-terminal-") {
				return "", fmt.Errorf("%w: artifact path is outside Core artifact directories", ErrArtifactSecurity)
			}
		}
	}
	return realCandidate, nil
}

func readCoreArtifactLines(r io.Reader, offset, limit, maxBytes int) (CoreArtifactPage, error) {
	reader := bufio.NewReaderSize(r, 32*1024)
	var (
		lines         []string
		outputBytes   int
		totalLines    int
		byteTruncated bool
		lineBuf       []byte
	)

	flushLine := func(raw []byte) {
		totalLines++
		if totalLines < offset || len(lines) >= limit || byteTruncated {
			return
		}
		if len(raw) > 0 && raw[len(raw)-1] == '\r' {
			raw = raw[:len(raw)-1]
		}
		text := strings.ToValidUTF8(string(raw), "\ufffd")
		sep := 0
		if len(lines) > 0 {
			sep = 1
		}
		if outputBytes+sep+len(text) > maxBytes {
			byteTruncated = true
			if len(lines) == 0 {
				truncated := utf8Prefix(text, maxBytes)
				lines = append(lines, truncated)
				outputBytes = len(truncated)
			}
			return
		}
		lines = append(lines, text)
		outputBytes += sep + len(text)
	}

	collecting := func() bool {
		return totalLines+1 >= offset && len(lines) < limit && !byteTruncated
	}

	lineOverflow := false
	hasBytesInCurrentLine := false
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(chunk) > 0 {
			hasNewline := chunk[len(chunk)-1] == '\n'
			content := chunk
			if hasNewline {
				content = chunk[:len(chunk)-1]
			}
			if len(content) > 0 {
				hasBytesInCurrentLine = true
			}
			if collecting() && !lineOverflow {
				// Retain slightly above maxBytes so we detect line overflow cleanly
				// without buffering multi-megabyte single lines.
				capLimit := maxBytes + 4
				if len(lineBuf)+len(content) <= capLimit {
					lineBuf = append(lineBuf, content...)
				} else {
					remaining := capLimit - len(lineBuf)
					if remaining > 0 {
						lineBuf = append(lineBuf, content[:remaining]...)
					}
					lineOverflow = true
				}
			}
			if hasNewline {
				flushLine(lineBuf)
				lineBuf = lineBuf[:0]
				lineOverflow = false
				hasBytesInCurrentLine = false
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if hasBytesInCurrentLine {
				flushLine(lineBuf)
			}
			break
		}
		if err != nil {
			return CoreArtifactPage{}, fmt.Errorf("%w: read artifact: %w", ErrArtifactIO, err)
		}
	}

	if totalLines > 0 && offset > totalLines {
		return CoreArtifactPage{}, fmt.Errorf("%w: offset %d is beyond end of file (%d lines total)", ErrFilesystemPath, offset, totalLines)
	}

	endLine := offset + len(lines) - 1
	hasMore := totalLines > 0 && endLine < totalLines
	nextOffset := 0
	if hasMore {
		nextOffset = endLine + 1
	}

	return CoreArtifactPage{
		Content:    strings.Join(lines, "\n"),
		Offset:     offset,
		Limit:      limit,
		TotalLines: totalLines,
		HasMore:    hasMore,
		NextOffset: nextOffset,
		Truncated:  byteTruncated,
	}, nil
}

func utf8Prefix(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}
