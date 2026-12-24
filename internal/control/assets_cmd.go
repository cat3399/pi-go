package control

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/artifact"
	"github.com/cat3399/pi-go/internal/tool"
)

const docsHelp = `Usage: pi-go docs <command> [args...]

Commands:
  list [subdir]                          List Core pi-go documentation files
  read <relpath> [--offset N] [--limit N]
                                         Read a Core documentation file (e.g. README.md or usage.md)
`

const artifactHelp = `Usage: pi-go artifact <command> [args...]

Commands:
  read <ref> [--offset N] [--limit N] [--json]
                                         Read a Core-stored bash/terminal overflow artifact
`

func executeDocs(ctx context.Context, deps Deps, args []string) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return docsHelp, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if deps.Assets == nil {
		return "", fmt.Errorf("Core documentation assets are not available")
	}
	switch args[0] {
	case "list":
		return executeDocsList(deps.Assets, args[1:])
	case "read":
		return executeDocsRead(deps.Assets, args[1:])
	default:
		return "", fmt.Errorf("unknown docs command %q (run `pi-go docs --help`)", args[0])
	}
}

func executeDocsList(assets CoreAssetAccess, args []string) (string, error) {
	fs := newSilentFlagSet("docs list")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go docs list [subdir]\n", nil
		}
		return "", err
	}
	if fs.NArg() > 1 {
		return "", fmt.Errorf("docs list accepts at most one [subdir] argument")
	}
	docsDir := strings.TrimSpace(assets.DocsDir())
	readmePath := strings.TrimSpace(assets.ReadmePath())

	subdir := ""
	if fs.NArg() == 1 {
		subdir = fs.Arg(0)
	}

	var items []string
	if subdir == "" {
		if readmePath != "" {
			if info, err := os.Stat(readmePath); err == nil && info.Mode().IsRegular() {
				items = append(items, "README.md")
			}
		}
		if docsDir != "" {
			entries, err := os.ReadDir(docsDir)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, ".") {
					continue
				}
				if entry.IsDir() {
					items = append(items, name+"/")
				} else {
					items = append(items, name)
				}
			}
		}
	} else {
		if docsDir == "" {
			return "", fmt.Errorf("Core docs directory is not configured")
		}
		rel := normalizeDocsSubdir(subdir)
		targetDir, err := resolveConfinedPath(docsDir, rel, true)
		if err != nil {
			return "", err
		}
		entries, err := os.ReadDir(targetDir)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			if entry.IsDir() {
				items = append(items, name+"/")
			} else {
				items = append(items, name)
			}
		}
	}
	sort.Strings(items)
	if len(items) == 0 {
		return "(no documentation files found)", nil
	}
	return strings.Join(items, "\n"), nil
}

func executeDocsRead(assets CoreAssetAccess, args []string) (string, error) {
	fs := newSilentFlagSet("docs read")
	offset := fs.Int("offset", 1, "1-indexed starting line")
	limit := fs.Int("limit", tool.DefaultFilesystemMaxLines, "maximum lines to read")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go docs read <relpath> [--offset N] [--limit N]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 1 {
		return "", fmt.Errorf("docs read requires <relpath>")
	}
	relpath := strings.TrimSpace(fs.Arg(0))
	if err := validateRelativeAssetPath(relpath); err != nil {
		return "", err
	}

	var targetPath string
	cleaned := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(relpath, `\`, "/")))
	readmePath := strings.TrimSpace(assets.ReadmePath())
	docsDir := strings.TrimSpace(assets.DocsDir())

	if cleaned == "README.md" && readmePath != "" {
		resolved, err := resolveRegularFilePath(readmePath)
		if err != nil {
			return "", err
		}
		targetPath = resolved
	} else {
		if docsDir == "" {
			return "", fmt.Errorf("Core docs directory is not configured")
		}
		candidate := cleaned
		resolved, err := resolveConfinedPath(docsDir, candidate, false)
		if err != nil && strings.HasPrefix(candidate, "docs/") {
			stripped := strings.TrimPrefix(candidate, "docs/")
			if validateRelativeAssetPath(stripped) == nil {
				if alt, altErr := resolveConfinedPath(docsDir, stripped, false); altErr == nil {
					resolved, err = alt, nil
				}
			}
		}
		if err != nil {
			return "", err
		}
		targetPath = resolved
	}
	return readBoundedTextFile(targetPath, *offset, *limit, fmt.Sprintf("pi-go docs read %s", relpath))
}

func normalizeDocsSubdir(subdir string) string {
	trimmed := strings.TrimSpace(subdir)
	normalized := strings.ReplaceAll(trimmed, `\`, "/")
	if normalized == "docs" || normalized == "docs/" {
		return "."
	}
	if strings.HasPrefix(normalized, "docs/") {
		return strings.TrimPrefix(normalized, "docs/")
	}
	return normalized
}

func executeArtifact(ctx context.Context, deps Deps, args []string) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return artifactHelp, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if args[0] != "read" {
		return "", fmt.Errorf("unknown artifact command %q (run `pi-go artifact --help`)", args[0])
	}
	fs := newSilentFlagSet("artifact read")
	offset := fs.Int("offset", 1, "1-indexed starting line")
	limit := fs.Int("limit", tool.DefaultFilesystemMaxLines, "maximum lines to read")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := parseInterleavedFlags(fs, args[1:]); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go artifact read <ref> [--offset N] [--limit N] [--json]\n", nil
		}
		return "", err
	}
	if fs.NArg() != 1 {
		return "", fmt.Errorf("artifact read requires <ref>")
	}
	artifactDir := ""
	if deps.Assets != nil {
		artifactDir = deps.Assets.ArtifactDir()
	}
	page, err := artifact.ReadPage(artifactDir, fs.Arg(0), *offset, *limit)
	if err != nil {
		return "", err
	}
	if *jsonOut {
		return formatJSON(page)
	}
	if page.TotalBytes == 0 {
		return "(empty artifact)", nil
	}
	out := page.Content
	if page.HasMore {
		endLine := page.NextOffset - 1
		out += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. Continue with: pi-go artifact read %s --offset %d]",
			page.Offset, endLine, page.TotalLines, page.Ref, page.NextOffset)
	}
	return out, nil
}

func validateRelativeAssetPath(relpath string) error {
	if relpath == "" || !utf8.ValidString(relpath) || strings.IndexByte(relpath, 0) >= 0 {
		return fmt.Errorf("invalid relative path %q", relpath)
	}
	if filepath.IsAbs(relpath) || strings.HasPrefix(relpath, "/") || strings.HasPrefix(relpath, `\`) {
		return fmt.Errorf("path %q must be relative", relpath)
	}
	normalized := strings.ReplaceAll(relpath, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return fmt.Errorf("path traversal is not allowed: %q", relpath)
		}
	}
	return nil
}

func resolveConfinedPath(rootDir, relpath string, wantDir bool) (string, error) {
	if relpath != "." {
		if err := validateRelativeAssetPath(relpath); err != nil {
			return "", err
		}
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	realRoot := filepath.Clean(absRoot)
	if eval, evalErr := filepath.EvalSymlinks(realRoot); evalErr == nil {
		realRoot = filepath.Clean(eval)
	}

	candidate := filepath.Join(realRoot, filepath.FromSlash(strings.ReplaceAll(relpath, `\`, "/")))
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	realCandidate = filepath.Clean(realCandidate)

	rel, err := filepath.Rel(realRoot, realCandidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes allowed root", relpath)
	}
	info, err := os.Stat(realCandidate)
	if err != nil {
		return "", err
	}
	if wantDir {
		if !info.IsDir() {
			return "", fmt.Errorf("%q is not a directory", relpath)
		}
		return realCandidate, nil
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", relpath)
	}
	return realCandidate, nil
}

func resolveRegularFilePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", path)
	}
	return filepath.Clean(real), nil
}

func readBoundedTextFile(path string, offset, limit int, continueCmd string) (string, error) {
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 {
		limit = tool.DefaultFilesystemMaxLines
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	reader := bufio.NewReaderSize(file, 32*1024)
	maxBytes := tool.DefaultFilesystemMaxBytes
	var (
		lines         []string
		outputBytes   int
		totalLines    int
		byteTruncated bool
	)
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			totalLines++
			trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			if totalLines >= offset && len(lines) < limit && !byteTruncated {
				text := strings.ToValidUTF8(trimmed, "\ufffd")
				sep := 0
				if len(lines) > 0 {
					sep = 1
				}
				if outputBytes+sep+len(text) > maxBytes {
					byteTruncated = true
					if len(lines) == 0 {
						prefix := truncateUTF8Bytes(text, maxBytes)
						lines = append(lines, prefix)
						outputBytes = len(prefix)
					}
				} else {
					lines = append(lines, text)
					outputBytes += sep + len(text)
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	if totalLines == 0 {
		return "(empty file)", nil
	}
	if offset > totalLines {
		return "", fmt.Errorf("offset %d is beyond end of file (%d lines total)", offset, totalLines)
	}
	result := strings.Join(lines, "\n")
	endLine := offset + len(lines) - 1
	if endLine < totalLines {
		result += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. Continue with: %s --offset %d]",
			offset, endLine, totalLines, continueCmd, endLine+1)
	}
	return result, nil
}
