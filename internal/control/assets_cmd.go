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

	"github.com/cat3399/pi-go/internal/tool"
)

const docsHelp = `Usage: pi-go docs <command> [args...]

Commands:
  list [subdir]                          List Core pi-go documentation files
  read <relpath> [--offset N] [--limit N]
                                         Read a Core documentation file (e.g. README.md or usage.md)
`

const skillHelp = `Usage: pi-go skill <command> [args...]

Commands:
  list                                   List Core global skills
  read <name> [relpath] [--offset N] [--limit N]
                                         Read a Core global skill's SKILL.md or a supporting file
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
		return "", fmt.Errorf("unknown docs command %q (run `pi docs --help`)", args[0])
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
	return readBoundedTextFile(targetPath, *offset, *limit, fmt.Sprintf("pi docs read %s", relpath))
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

type coreSkillEntry struct {
	Name        string
	Description string
	Path        string
	BaseDir     string
	Standalone  bool
}

func executeSkill(ctx context.Context, deps Deps, args []string) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return skillHelp, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if deps.Assets == nil {
		return "", fmt.Errorf("Core skill assets are not available")
	}
	switch args[0] {
	case "list":
		return executeSkillList(deps.Assets, args[1:])
	case "read":
		return executeSkillRead(deps.Assets, args[1:])
	default:
		return "", fmt.Errorf("unknown skill command %q (run `pi skill --help`)", args[0])
	}
}

func executeSkillList(assets CoreAssetAccess, args []string) (string, error) {
	fs := newSilentFlagSet("skill list")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go skill list\n", nil
		}
		return "", err
	}
	if fs.NArg() != 0 {
		return "", fmt.Errorf("skill list takes no positional arguments")
	}
	skills := discoverCoreSkills(assets.AgentDir())
	if len(skills) == 0 {
		return "(no Core global skills found)", nil
	}
	var out strings.Builder
	for i, sk := range skills {
		if i > 0 {
			out.WriteByte('\n')
		}
		if sk.Description != "" {
			fmt.Fprintf(&out, "%s\t%s", sk.Name, sk.Description)
		} else {
			out.WriteString(sk.Name)
		}
	}
	return out.String(), nil
}

func executeSkillRead(assets CoreAssetAccess, args []string) (string, error) {
	fs := newSilentFlagSet("skill read")
	offset := fs.Int("offset", 1, "1-indexed starting line")
	limit := fs.Int("limit", tool.DefaultFilesystemMaxLines, "maximum lines to read")
	if err := parseInterleavedFlags(fs, args); err != nil {
		if isHelpErr(err) {
			return "Usage: pi-go skill read <name> [relpath] [--offset N] [--limit N]\n", nil
		}
		return "", err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return "", fmt.Errorf("skill read requires <name> [relpath]")
	}
	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		return "", fmt.Errorf("skill name is required")
	}
	skills := discoverCoreSkills(assets.AgentDir())
	var found *coreSkillEntry
	for i := range skills {
		if skills[i].Name == name {
			found = &skills[i]
			break
		}
	}
	if found == nil {
		return "", fmt.Errorf("Core skill %q not found", name)
	}

	var targetPath string
	continueHint := fmt.Sprintf("pi skill read %s", name)
	if fs.NArg() == 1 || strings.TrimSpace(fs.Arg(1)) == "" {
		resolved, err := resolveRegularFilePath(found.Path)
		if err != nil {
			return "", err
		}
		targetPath = resolved
	} else {
		relpath := strings.TrimSpace(fs.Arg(1))
		if err := validateRelativeAssetPath(relpath); err != nil {
			return "", err
		}
		if found.Standalone {
			if filepath.Base(found.Path) != filepath.Clean(relpath) {
				return "", fmt.Errorf("path %q escapes standalone skill %q", relpath, name)
			}
			resolved, err := resolveRegularFilePath(found.Path)
			if err != nil {
				return "", err
			}
			targetPath = resolved
		} else {
			resolved, err := resolveConfinedPath(found.BaseDir, relpath, false)
			if err != nil {
				return "", err
			}
			targetPath = resolved
		}
		continueHint = fmt.Sprintf("pi skill read %s %s", name, relpath)
	}
	return readBoundedTextFile(targetPath, *offset, *limit, continueHint)
}

func discoverCoreSkills(agentDir string) []coreSkillEntry {
	type rootSpec struct {
		dir              string
		includeRootFiles bool
	}
	var roots []rootSpec
	seenRoots := map[string]struct{}{}
	addRoot := func(dir string, includeRootFiles bool) {
		if strings.TrimSpace(dir) == "" {
			return
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return
		}
		canonical := filepath.Clean(abs)
		if real, err := filepath.EvalSymlinks(canonical); err == nil {
			canonical = filepath.Clean(real)
		}
		if _, dup := seenRoots[canonical]; dup {
			return
		}
		seenRoots[canonical] = struct{}{}
		roots = append(roots, rootSpec{dir: canonical, includeRootFiles: includeRootFiles})
	}
	if strings.TrimSpace(agentDir) != "" {
		addRoot(filepath.Join(agentDir, "skills"), true)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		addRoot(filepath.Join(home, ".agents", "skills"), false)
	}

	byName := map[string]struct{}{}
	seenFiles := map[string]struct{}{}
	var out []coreSkillEntry
	for _, root := range roots {
		info, err := os.Stat(root.dir)
		if err != nil || !info.IsDir() {
			continue
		}
		visitedDirs := map[string]struct{}{}
		found := scanCoreSkillDir(root.dir, root.includeRootFiles, visitedDirs)
		for _, item := range found {
			realFile := item.Path
			if eval, err := filepath.EvalSymlinks(item.Path); err == nil {
				realFile = filepath.Clean(eval)
			}
			if _, dup := seenFiles[realFile]; dup {
				continue
			}
			if _, dup := byName[item.Name]; dup {
				continue
			}
			seenFiles[realFile] = struct{}{}
			byName[item.Name] = struct{}{}
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func scanCoreSkillDir(dir string, includeRootFiles bool, visited map[string]struct{}) []coreSkillEntry {
	realDir := dir
	if eval, err := filepath.EvalSymlinks(dir); err == nil {
		realDir = filepath.Clean(eval)
	}
	if _, seen := visited[realDir]; seen {
		return nil
	}
	visited[realDir] = struct{}{}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.Name() == "SKILL.md" {
			path := filepath.Join(dir, "SKILL.md")
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				if sk, ok := parseCoreSkillFile(path, false); ok {
					return []coreSkillEntry{sk}
				}
				return nil
			}
		}
	}
	var out []coreSkillEntry
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" {
			continue
		}
		full := filepath.Join(dir, name)
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		if info.IsDir() {
			out = append(out, scanCoreSkillDir(full, false, visited)...)
			continue
		}
		if includeRootFiles && info.Mode().IsRegular() && strings.HasSuffix(name, ".md") {
			if sk, ok := parseCoreSkillFile(full, true); ok {
				out = append(out, sk)
			}
		}
	}
	return out
}

func parseCoreSkillFile(path string, standalone bool) (coreSkillEntry, bool) {
	f, err := os.Open(path)
	if err != nil {
		return coreSkillEntry{}, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 128<<10))
	if err != nil {
		return coreSkillEntry{}, false
	}
	name, desc := parseSimpleFrontmatter(string(raw))
	if name == "" {
		if standalone {
			name = strings.TrimSuffix(filepath.Base(path), ".md")
		} else {
			name = filepath.Base(filepath.Dir(path))
		}
	}
	if name == "" {
		return coreSkillEntry{}, false
	}
	return coreSkillEntry{
		Name:        name,
		Description: desc,
		Path:        path,
		BaseDir:     filepath.Dir(path),
		Standalone:  standalone,
	}, true
}

func parseSimpleFrontmatter(raw string) (name, description string) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return "", ""
	}
	rest := normalized[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", ""
	}
	for _, line := range strings.Split(rest[:end], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		val = strings.Trim(val, `"'`)
		switch key {
		case "name":
			if name == "" {
				name = val
			}
		case "description":
			if description == "" {
				description = val
			}
		}
	}
	return name, description
}

func executeArtifact(ctx context.Context, deps Deps, args []string) (string, error) {
	if len(args) == 0 || isHelpArg(args[0]) {
		return artifactHelp, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if args[0] != "read" {
		return "", fmt.Errorf("unknown artifact command %q (run `pi artifact --help`)", args[0])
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
	page, err := tool.ReadCoreArtifact(artifactDir, fs.Arg(0), *offset, *limit)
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
		out += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. Continue with: pi artifact read %s --offset %d]",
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
