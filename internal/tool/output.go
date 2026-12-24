package tool

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/artifact"
)

const (
	DefaultMaxOutputLines = artifact.DefaultMaxLines
	DefaultMaxOutputBytes = artifact.DefaultMaxBytes
)

type outputSnapshot struct {
	content          string
	truncation       Truncation
	fullOutputPath   string
	lastLineBytes    uint64
	artifactComplete bool
}

type outputAccumulator struct {
	*artifact.Stream
	maxBytes, maxLines int
}

func newOutputAccumulator(maxLines, maxBytes int, store artifactFactory) (*outputAccumulator, error) {
	if maxLines <= 0 {
		return nil, fmt.Errorf("%w: max output lines must be greater than zero", ErrInvalidBashOptions)
	}
	if maxBytes <= 0 || maxBytes > math.MaxInt/4 {
		return nil, fmt.Errorf("%w: max output bytes is outside the supported range", ErrInvalidBashOptions)
	}
	if store == nil {
		return nil, fmt.Errorf("%w: artifact store is required", ErrInvalidBashOptions)
	}
	return &outputAccumulator{Stream: artifact.NewStream(maxLines, maxBytes, store, 0), maxBytes: maxBytes, maxLines: maxLines}, nil
}

func (a *outputAccumulator) append(data []byte) error { _, err := a.Append(data); return err }
func (a *outputAccumulator) finish() error            { _, err := a.Finish(); return err }
func (a *outputAccumulator) close() error             { return a.Close() }

func (a *outputAccumulator) snapshot() outputSnapshot {
	content, _ := a.Tail()
	tail := truncateOutputTail(content, a.maxLines, a.maxBytes)
	truncated := a.TotalLines() > uint64(a.maxLines) || a.Bytes() > uint64(a.maxBytes)
	if truncated {
		tail.truncated = true
		if tail.truncatedBy == 0 {
			if a.Bytes() > uint64(a.maxBytes) {
				tail.truncatedBy = TruncatedByBytes
			} else {
				tail.truncatedBy = TruncatedByLines
			}
		}
	}
	tail.totalLines = a.TotalLines()
	tail.totalBytes = a.Bytes()
	tail.maxLines = a.maxLines
	tail.maxBytes = a.maxBytes

	return outputSnapshot{
		content:          tailContent(content, a.maxLines, a.maxBytes),
		truncation:       tail,
		fullOutputPath:   a.Path(),
		lastLineBytes:    a.LastLineBytes(),
		artifactComplete: a.Path() != "" && a.Complete(),
	}
}

func truncateOutputTail(content string, maxLines, maxBytes int) Truncation {
	lines := splitOutputLines(content)
	totalBytes := len([]byte(content))
	if len(lines) <= maxLines && totalBytes <= maxBytes {
		return Truncation{
			totalLines:  uint64(len(lines)),
			totalBytes:  uint64(totalBytes),
			outputLines: uint64(len(lines)),
			outputBytes: uint64(totalBytes),
			maxLines:    maxLines,
			maxBytes:    maxBytes,
		}
	}

	output := make([]string, 0, min(len(lines), maxLines))
	outputBytes := 0
	truncatedBy := TruncatedByLines
	lastLinePartial := false
	for index := len(lines) - 1; index >= 0 && len(output) < maxLines; index-- {
		line := lines[index]
		lineBytes := len([]byte(line))
		if len(output) > 0 {
			lineBytes++
		}
		if outputBytes+lineBytes > maxBytes {
			truncatedBy = TruncatedByBytes
			if len(output) == 0 {
				partial := utf8Tail(line, maxBytes)
				output = append(output, partial)
				outputBytes = len([]byte(partial))
				lastLinePartial = true
			}
			break
		}
		output = append(output, line)
		outputBytes += lineBytes
	}
	if len(output) >= maxLines && outputBytes <= maxBytes {
		truncatedBy = TruncatedByLines
	}
	reverseStrings(output)
	joined := strings.Join(output, "\n")
	return Truncation{
		truncated:       true,
		truncatedBy:     truncatedBy,
		totalLines:      uint64(len(lines)),
		totalBytes:      uint64(totalBytes),
		outputLines:     uint64(len(output)),
		outputBytes:     uint64(len([]byte(joined))),
		lastLinePartial: lastLinePartial,
		maxLines:        maxLines,
		maxBytes:        maxBytes,
	}
}

func tailContent(content string, maxLines, maxBytes int) string {
	lines := splitOutputLines(content)
	if len(lines) <= maxLines && len([]byte(content)) <= maxBytes {
		return content
	}
	output := make([]string, 0, min(len(lines), maxLines))
	outputBytes := 0
	for index := len(lines) - 1; index >= 0 && len(output) < maxLines; index-- {
		line := lines[index]
		lineBytes := len([]byte(line))
		if len(output) > 0 {
			lineBytes++
		}
		if outputBytes+lineBytes > maxBytes {
			if len(output) == 0 {
				output = append(output, utf8Tail(line, maxBytes))
			}
			break
		}
		output = append(output, line)
		outputBytes += lineBytes
	}
	reverseStrings(output)
	return strings.Join(output, "\n")
}

func splitOutputLines(content string) []string {
	if content == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	if strings.HasSuffix(content, "\n") {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func utf8Tail(text string, maxBytes int) string {
	data := []byte(text)
	if len(data) <= maxBytes {
		return text
	}
	start := len(data) - maxBytes
	for start < len(data) && !utf8.RuneStart(data[start]) {
		start++
	}
	return string(data[start:])
}

func reverseStrings(values []string) {
	for left, right := 0, len(values)-1; left < right; left, right = left+1, right-1 {
		values[left], values[right] = values[right], values[left]
	}
}

func saturatingAdd(value, delta uint64) uint64 {
	if math.MaxUint64-value < delta {
		return math.MaxUint64
	}
	return value + delta
}
