package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/hexops/gotextdiff/myers"
	"golang.org/x/text/unicode/norm"
)

func (s *FilesystemSuite) Edit(ctx context.Context, input EditInput) (ToolResult, error) {
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	if err := validFilesystemArgument("path", input.Path); err != nil {
		return inputError(err)
	}
	if len(input.Edits) == 0 {
		return inputError(fmt.Errorf("%w: edits must contain at least one replacement", ErrInvalidFilesystemInput))
	}
	for index, edit := range input.Edits {
		if !utf8.ValidString(edit.OldText) || !utf8.ValidString(edit.NewText) {
			return inputError(fmt.Errorf("%w: edits[%d] must be valid UTF-8", ErrInvalidFilesystemInput, index))
		}
	}
	driver, err := s.resolveDriver(ctx)
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	fio, err := driverFileIO(driver)
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	baseDir, err := s.workingDirForDriver(ctx, driver)
	if err != nil {
		return ToolResult{}, err
	}
	targetPath, err := resolveToolPathForDriver(ctx, driver, baseDir, input.Path)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}
	key, _, err := resolveMutationKeyForDriver(ctx, driver, targetPath)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}

	remote := isRemoteEnv(driver)
	maxEditBytes := s.effectiveMaxEditBytes()

	var outcome ToolResult
	err = s.mutations.with(ctx, key, func() error {
		currentKey, readPath, err := resolveMutationKeyForDriver(ctx, driver, targetPath)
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
		if maxEditBytes > 0 && info.Size > maxEditBytes {
			_ = rc.Close()
			return fmt.Errorf("could not edit file %s: %w: file size %d exceeds %d byte edit limit", input.Path, ErrFilesystemReadTooLarge, info.Size, maxEditBytes)
		}

		stopCancellation := watchReadCancellation(ctx, rc)
		data, readErr := readBoundedWithContext(ctx, rc, maxEditBytes)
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
		before := strings.ToValidUTF8(string(data), "�")
		after, baseContent, newContent, edits, _, err := applyEditsDetailed(before, input.Edits, input.Path)
		if err != nil {
			return err
		}

		if !remote {
			if permErr := checkLocalFileWritable(readPath); permErr != nil {
				return fmt.Errorf("write edited file: %w", permErr)
			}
		}

		perm := info.Mode.Perm()
		if perm == 0 {
			perm = 0o644
		}
		if err := fio.WriteAtomic(ctx, readPath, strings.NewReader(after), perm, env.WriteReplace); err != nil {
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

func readBoundedWithContext(ctx context.Context, r io.Reader, maxBytes int64) ([]byte, error) {
	var out bytes.Buffer
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := contextFailure(ctx); err != nil {
			return nil, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if maxBytes > 0 && total > maxBytes {
				return nil, fmt.Errorf("%w: file exceeds %d byte edit limit", ErrFilesystemReadTooLarge, maxBytes)
			}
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

type resolvedEdit struct {
	index, start, length int
	replacement          string
}

func applyEdits(original string, edits []Edit, path string) (string, []resolvedEdit, bool, error) {
	result, _, _, resolved, fuzzy, err := applyEditsDetailed(original, edits, path)
	return result, resolved, fuzzy, err
}

func applyEditsDetailed(original string, edits []Edit, path string) (string, string, string, []resolvedEdit, bool, error) {
	bom, content := "", original
	if strings.HasPrefix(content, "\ufeff") {
		bom, content = "\ufeff", strings.TrimPrefix(content, "\ufeff")
	}
	ending := detectLineEnding(content)
	normalized := normalizeLF(content)
	normalizedEdits := make([]Edit, len(edits))
	for index, edit := range edits {
		normalizedEdits[index] = Edit{OldText: normalizeLF(edit.OldText), NewText: normalizeLF(edit.NewText)}
		if normalizedEdits[index].OldText == "" {
			return "", "", "", nil, false, emptyOldTextError(path, index, len(edits))
		}
	}

	usedFuzzy := false
	for _, edit := range normalizedEdits {
		_, _, fuzzy, found := fuzzyFindText(normalized, edit.OldText)
		usedFuzzy = usedFuzzy || found && fuzzy
	}
	replacementBase := normalized
	if usedFuzzy {
		replacementBase = fuzzyNormalize(normalized)
	}

	matched := make([]resolvedEdit, 0, len(edits))
	for index, edit := range normalizedEdits {
		start, length, _, found := fuzzyFindText(replacementBase, edit.OldText)
		if !found {
			return "", "", "", nil, false, notFoundEditError(path, index, len(edits))
		}
		occurrences := countFuzzyOccurrences(replacementBase, edit.OldText)
		if occurrences > 1 {
			return "", "", "", nil, false, duplicateEditError(path, index, len(edits), occurrences)
		}
		matched = append(matched, resolvedEdit{index: index, start: start, length: length, replacement: edit.NewText})
	}
	sort.Slice(matched, func(left, right int) bool { return matched[left].start < matched[right].start })
	for index := 1; index < len(matched); index++ {
		previous, current := matched[index-1], matched[index]
		if previous.start+previous.length > current.start {
			return "", "", "", nil, false, fmt.Errorf("%w: edits[%d] and edits[%d] overlap in %s. Merge them into one edit or target disjoint regions", ErrEditConflict, previous.index, current.index, path)
		}
	}
	newContent := applyResolvedEdits(replacementBase, matched, 0)
	if usedFuzzy {
		var err error
		newContent, err = applyEditsPreservingUnchangedLines(normalized, replacementBase, matched)
		if err != nil {
			return "", "", "", nil, false, err
		}
	}
	if newContent == normalized {
		if len(edits) == 1 {
			return "", "", "", nil, false, fmt.Errorf("%w: no changes made to %s. The replacement produced identical content. This might indicate an issue with special characters or the text not existing as expected", ErrEditConflict, path)
		}
		return "", "", "", nil, false, fmt.Errorf("%w: no changes made to %s. The replacements produced identical content", ErrEditConflict, path)
	}
	return bom + restoreLineEnding(newContent, ending), normalized, newContent, matched, usedFuzzy, nil
}

func normalizeLF(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
}
func detectLineEnding(value string) string {
	crlf := strings.Index(value, "\r\n")
	lf := strings.IndexByte(value, '\n')
	if lf >= 0 && crlf >= 0 && crlf < lf {
		return "\r\n"
	}
	return "\n"
}
func restoreLineEnding(value, ending string) string {
	if ending == "\r\n" {
		return strings.ReplaceAll(value, "\n", "\r\n")
	}
	return value
}

func fuzzyFindText(content, target string) (start, length int, fuzzy, found bool) {
	if index := strings.Index(content, target); index >= 0 {
		return index, len(target), false, true
	}
	normalizedContent, normalizedTarget := fuzzyNormalize(content), fuzzyNormalize(target)
	if index := strings.Index(normalizedContent, normalizedTarget); index >= 0 {
		return index, len(normalizedTarget), true, true
	}
	return -1, 0, false, false
}

func allOccurrences(content, target string) []int {
	if target == "" {
		return nil
	}
	var positions []int
	for from := 0; ; {
		index := strings.Index(content[from:], target)
		if index < 0 {
			return positions
		}
		index += from
		positions = append(positions, index)
		from = index + len(target)
	}
}

func fuzzyNormalize(value string) string {
	value = norm.NFKC.String(value)
	lines := strings.Split(value, "\n")
	for index, line := range lines {
		lines[index] = strings.TrimRightFunc(line, isJavaScriptTrimWhitespace)
	}
	value = strings.Join(lines, "\n")
	replacer := strings.NewReplacer(
		"‘", "'", "’", "'", "‚", "'", "‛", "'", "“", "\"", "”", "\"", "„", "\"", "‟", "\"",
		"‐", "-", "‑", "-", "‒", "-", "–", "-", "—", "-", "―", "-", "−", "-",
		"\u00a0", " ", "\u2002", " ", "\u2003", " ", "\u2004", " ", "\u2005", " ", "\u2006", " ",
		"\u2007", " ", "\u2008", " ", "\u2009", " ", "\u200a", " ", "\u202f", " ", "\u205f", " ", "\u3000", " ",
	)
	return replacer.Replace(value)
}

func isJavaScriptTrimWhitespace(r rune) bool {
	switch r {
	case '\u0009', '\u000a', '\u000b', '\u000c', '\u000d', '\u0020', '\u00a0', '\u1680',
		'\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	default:
		return r >= '\u2000' && r <= '\u200a'
	}
}

func countFuzzyOccurrences(content, target string) int {
	return len(allOccurrences(fuzzyNormalize(content), fuzzyNormalize(target)))
}

func notFoundEditError(path string, index, total int) error {
	if total == 1 {
		return fmt.Errorf("%w: could not find the exact text in %s. The old text must match exactly including all whitespace and newlines", ErrEditConflict, path)
	}
	return fmt.Errorf("%w: could not find edits[%d] in %s. The oldText must match exactly including all whitespace and newlines", ErrEditConflict, index, path)
}

func duplicateEditError(path string, index, total, occurrences int) error {
	if total == 1 {
		return fmt.Errorf("%w: found %d occurrences of the text in %s. The text must be unique. Please provide more context to make it unique", ErrEditConflict, occurrences, path)
	}
	return fmt.Errorf("%w: found %d occurrences of edits[%d] in %s. Each oldText must be unique. Please provide more context to make it unique", ErrEditConflict, occurrences, index, path)
}

func emptyOldTextError(path string, index, total int) error {
	if total == 1 {
		return fmt.Errorf("%w: oldText must not be empty in %s", ErrEditConflict, path)
	}
	return fmt.Errorf("%w: edits[%d].oldText must not be empty in %s", ErrEditConflict, index, path)
}

func applyResolvedEdits(content string, edits []resolvedEdit, offset int) string {
	result := content
	for index := len(edits) - 1; index >= 0; index-- {
		edit := edits[index]
		start := edit.start - offset
		result = result[:start] + edit.replacement + result[start+edit.length:]
	}
	return result
}

type editLineSpan struct{ start, end int }

func splitLinesWithEndings(content string) []string {
	if content == "" {
		return nil
	}
	var lines []string
	for len(content) > 0 {
		index := strings.IndexByte(content, '\n')
		if index < 0 {
			return append(lines, content)
		}
		lines = append(lines, content[:index+1])
		content = content[index+1:]
	}
	return lines
}

func editLineSpans(content string) []editLineSpan {
	lines := splitLinesWithEndings(content)
	spans := make([]editLineSpan, len(lines))
	offset := 0
	for index, line := range lines {
		spans[index] = editLineSpan{start: offset, end: offset + len(line)}
		offset += len(line)
	}
	return spans
}

func replacementLineRange(lines []editLineSpan, edit resolvedEdit) (int, int, error) {
	startLine := -1
	for index, line := range lines {
		if edit.start >= line.start && edit.start < line.end {
			startLine = index
			break
		}
	}
	if startLine < 0 {
		return 0, 0, fmt.Errorf("%w: replacement range is outside the base content", ErrEditConflict)
	}
	endOffset := edit.start + edit.length
	endLine := startLine
	for endLine < len(lines) && lines[endLine].end < endOffset {
		endLine++
	}
	if endLine >= len(lines) {
		return 0, 0, fmt.Errorf("%w: replacement range is outside the base content", ErrEditConflict)
	}
	return startLine, endLine + 1, nil
}

func applyEditsPreservingUnchangedLines(original, base string, edits []resolvedEdit) (string, error) {
	originalLines := splitLinesWithEndings(original)
	baseLines := editLineSpans(base)
	if len(originalLines) != len(baseLines) {
		return "", fmt.Errorf("%w: normalized content changed line count", ErrEditConflict)
	}
	type group struct {
		startLine, endLine int
		edits              []resolvedEdit
	}
	groups := make([]group, 0, len(edits))
	for _, edit := range edits {
		startLine, endLine, err := replacementLineRange(baseLines, edit)
		if err != nil {
			return "", err
		}
		if len(groups) > 0 && startLine < groups[len(groups)-1].endLine {
			current := &groups[len(groups)-1]
			current.endLine = maxInt(current.endLine, endLine)
			current.edits = append(current.edits, edit)
		} else {
			groups = append(groups, group{startLine: startLine, endLine: endLine, edits: []resolvedEdit{edit}})
		}
	}
	var out strings.Builder
	originalIndex := 0
	for _, group := range groups {
		for _, line := range originalLines[originalIndex:group.startLine] {
			out.WriteString(line)
		}
		startOffset := baseLines[group.startLine].start
		endOffset := baseLines[group.endLine-1].end
		out.WriteString(applyResolvedEdits(base[startOffset:endOffset], group.edits, startOffset))
		originalIndex = group.endLine
	}
	for _, line := range originalLines[originalIndex:] {
		out.WriteString(line)
	}
	return out.String(), nil
}

// FilePatch formats a before/after pair without reading or changing the file.
func FilePatch(path, before, after string) string {
	_, patch, _ := makeEditDiff(path, before, after)
	return patch
}

func makeEditDiff(path, before, after string) (display, patch string, firstChangedLine int) {
	operations := lineDiff(splitDiffLines(before), splitDiffLines(after))
	hunks := diffHunks(operations, 4)
	if len(hunks) == 0 {
		return "", fmt.Sprintf("--- %s\n+++ %s\n", path, path), 0
	}
	for index, operation := range operations {
		if operation.kind != ' ' {
			firstChangedLine = hunkLineStarts(operations, index).new
			break
		}
	}
	var patchBuilder strings.Builder
	fmt.Fprintf(&patchBuilder, "--- %s\n+++ %s\n", path, path)
	width := len(strconv.Itoa(1 + max(strings.Count(before, "\n"), strings.Count(after, "\n"))))
	omitted := fmt.Sprintf(" %*s ...", width, "")
	var displayLines []string
	for _, hunk := range hunks {
		starts := hunkLineStarts(operations, hunk.first)
		oldCount, newCount := hunkCounts(operations[hunk.first:hunk.last])
		oldStart, newStart := starts.old, starts.new
		if oldCount == 0 {
			oldStart--
		}
		if newCount == 0 {
			newStart--
		}
		fmt.Fprintf(&patchBuilder, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		if hunk.first > 0 {
			displayLines = append(displayLines, omitted)
		}
		oldLine, newLine := starts.old, starts.new
		for _, operation := range operations[hunk.first:hunk.last] {
			writePatchLine(&patchBuilder, operation.kind, operation.text)
			displayText := strings.TrimSuffix(operation.text, "\n")
			switch operation.kind {
			case '-':
				displayLines = append(displayLines, fmt.Sprintf("-%*d %s", width, oldLine, displayText))
				oldLine++
			case '+':
				displayLines = append(displayLines, fmt.Sprintf("+%*d %s", width, newLine, displayText))
				newLine++
			default:
				displayLines = append(displayLines, fmt.Sprintf(" %*d %s", width, oldLine, displayText))
				oldLine++
				newLine++
			}
		}
	}
	if hunks[len(hunks)-1].last < len(operations) {
		displayLines = append(displayLines, omitted)
	}
	return strings.Join(displayLines, "\n"), patchBuilder.String(), firstChangedLine
}

type lineDiffOperation struct {
	kind byte
	text string
}

type diffHunk struct{ first, last int }

func splitDiffLines(value string) []string {
	if value == "" {
		return nil
	}
	lines := make([]string, 0, strings.Count(value, "\n")+1)
	for len(value) > 0 {
		newline := strings.IndexByte(value, '\n')
		if newline < 0 {
			lines = append(lines, value)
			break
		}
		lines = append(lines, value[:newline+1])
		value = value[newline+1:]
	}
	return lines
}

func lineDiff(before, after []string) []lineDiffOperation {
	// Match the common prefix first, as jsdiff does. Keep unambiguous
	// unchanged file edges out of the Myers trace.
	start, oldEnd, newEnd := 0, len(before), len(after)
	for start < oldEnd && start < newEnd && before[start] == after[start] {
		start++
	}
	for start < oldEnd && start < newEnd && before[oldEnd-1] == after[newEnd-1] {
		oldEnd--
		newEnd--
	}
	// If the first row of the suffix also occurs in the changed region, fixing
	// it here can force the *last* of several equal matches instead of letting
	// Myers choose. Otherwise a shortest edit script must retain this suffix.
	if oldEnd < len(before) && (slices.Contains(before[start:oldEnd], before[oldEnd]) || slices.Contains(after[start:newEnd], before[oldEnd])) {
		oldEnd, newEnd = len(before), len(after)
	}
	old, next := before[start:oldEnd], after[start:newEnd]
	operations := make([]lineDiffOperation, 0, len(before)+len(next))
	emit := func(kind byte, lines []string) {
		for _, line := range lines {
			operations = append(operations, lineDiffOperation{kind: kind, text: line})
		}
	}
	emit(' ', before[:start])
	if !shareDiffLine(old, next) {
		// Nothing can align. Don't allocate a Myers trace for a bulk rewrite.
		emit('-', old)
		emit('+', next)
	} else {
		edits := myers.ComputeEdits("", strings.Join(old, ""), strings.Join(next, ""))
		cursor := 0
		for _, edit := range edits {
			// Myers spans are 1-based, half-open line ranges in the old text.
			first, end := edit.Span.Start().Line()-1, edit.Span.End().Line()-1
			emit(' ', old[cursor:first])
			emit('-', old[first:end])
			emit('+', splitDiffLines(edit.NewText))
			cursor = end
		}
		emit(' ', old[cursor:])
	}
	emit(' ', before[oldEnd:])
	return operations
}

func shareDiffLine(a, b []string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(a) == 0 {
		return false
	}
	lines := make(map[string]struct{}, len(a))
	for _, line := range a {
		lines[line] = struct{}{}
	}
	for _, line := range b {
		if _, ok := lines[line]; ok {
			return true
		}
	}
	return false
}

func diffHunks(operations []lineDiffOperation, contextLines int) []diffHunk {
	var changed []int
	for index, operation := range operations {
		if operation.kind != ' ' {
			changed = append(changed, index)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	start := maxInt(0, changed[0]-contextLines)
	lastChange := changed[0]
	var hunks []diffHunk
	for _, change := range changed[1:] {
		if change-lastChange > contextLines*2+1 {
			hunks = append(hunks, diffHunk{first: start, last: minInt(len(operations), lastChange+contextLines+1)})
			start = maxInt(0, change-contextLines)
		}
		lastChange = change
	}
	hunks = append(hunks, diffHunk{first: start, last: minInt(len(operations), lastChange+contextLines+1)})
	return hunks
}

type lineStarts struct{ old, new int }

func hunkLineStarts(operations []lineDiffOperation, limit int) lineStarts {
	starts := lineStarts{old: 1, new: 1}
	for _, operation := range operations[:limit] {
		if operation.kind != '+' {
			starts.old++
		}
		if operation.kind != '-' {
			starts.new++
		}
	}
	return starts
}

func hunkCounts(operations []lineDiffOperation) (old, new int) {
	for _, operation := range operations {
		if operation.kind != '+' {
			old++
		}
		if operation.kind != '-' {
			new++
		}
	}
	return old, new
}

func writePatchLine(builder *strings.Builder, kind byte, text string) {
	builder.WriteByte(kind)
	builder.WriteString(text)
	if strings.HasSuffix(text, "\n") {
		return
	}
	builder.WriteString("\n\\ No newline at end of file\n")
}

func maxInt(left, right int) int {
	if left > right {
		return left
	}
	return right
}
