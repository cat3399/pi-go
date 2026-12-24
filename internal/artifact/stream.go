package artifact

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode/utf8"
)

// Decoder mirrors TextDecoder.decode(..., {stream:true}) closely
// enough to keep UTF-8 split across process chunks intact.
type Decoder struct {
	pending []byte
	started bool
}

func (d *Decoder) Decode(data []byte, final bool) string {
	combined := make([]byte, 0, len(d.pending)+len(data))
	combined = append(combined, d.pending...)
	combined = append(combined, data...)
	d.pending = nil
	var decoded strings.Builder
	for len(combined) > 0 {
		if !utf8.FullRune(combined) {
			if final {
				decoded.WriteRune(utf8.RuneError)
			} else {
				d.pending = bytes.Clone(combined)
			}
			break
		}
		value, width := utf8.DecodeRune(combined)
		combined = combined[width:]
		if !d.started {
			d.started = true
			if value == '\ufeff' {
				continue
			}
		}
		decoded.WriteRune(value)
	}
	return decoded.String()
}

// Stream decodes chunk boundaries once and keeps a bounded UTF-8 tail.
// Until output overflows, raw bytes are held only up to the display budget.
// With a nil store the caller gets a live stream without any archive.
type Stream struct {
	maxLines        int
	maxBytes        int
	maxRollingBytes int
	store           Factory

	decoder            Decoder
	maxSpillBytes      uint64
	tail               []byte
	tailAtLineBoundary bool

	pending                bytes.Buffer
	artifact               io.WriteCloser
	artifactPath           string
	artifactErr            error
	artifactComplete       bool
	totalRawBytes          uint64
	totalDecodedBytes      uint64
	completedLines         uint64
	currentLineBytes       uint64
	lastCompletedLineBytes uint64
	hasOpenLine            bool
	finished               bool
	closed                 bool
}

func NewStream(lines, size int, store Factory, spillLimit uint64) *Stream {
	return &Stream{maxLines: lines, maxBytes: size, maxRollingBytes: size * 2, tailAtLineBoundary: true, store: store, maxSpillBytes: spillLimit}
}

func (a *Stream) Append(data []byte) (string, error) {
	if a.finished || a.closed {
		return "", errors.New("output stream finished")
	}
	text := a.decoder.Decode(data, false)
	a.appendDecoded(text)
	previous := a.totalRawBytes
	a.totalRawBytes = saturatingAdd(previous, uint64(len(data)))
	if a.store == nil || a.artifactErr != nil {
		return text, a.artifactErr
	}
	if a.maxSpillBytes > 0 {
		if previous >= a.maxSpillBytes {
			data = nil
		} else if a.Capped() {
			data = data[:a.maxSpillBytes-previous]
		}
	}
	if a.artifact == nil && !a.Truncated() {
		_, _ = a.pending.Write(data)
		return text, nil
	}
	if err := a.Persist(); err != nil {
		return text, err
	}
	return text, a.write(data)
}

// Persist also supports callers whose raw output and displayed text differ.
func (a *Stream) Persist() error {
	if a.artifactErr != nil || a.artifact != nil || a.store == nil {
		return a.artifactErr
	}
	if a.closed {
		return io.ErrClosedPipe
	}
	a.artifact, a.artifactPath, a.artifactErr = a.store.Create()
	if a.artifactErr != nil {
		return a.artifactErr
	}
	err := a.write(a.pending.Bytes())
	a.pending = bytes.Buffer{}
	return err
}

func (a *Stream) write(data []byte) error {
	if err := writeAll(a.artifact, data); err != nil {
		a.artifactErr = fmt.Errorf("%w: write %s: %w", ErrArtifactIO, a.artifactPath, errors.Join(err, a.artifact.Close()))
		a.artifact = nil
	}
	return a.artifactErr
}

func (a *Stream) Finish() (string, error) {
	if a.finished {
		return "", a.artifactErr
	}
	a.finished = true
	trailing := a.decoder.Decode(nil, true)
	a.appendDecoded(trailing)
	if a.Truncated() {
		return trailing, a.Persist()
	}
	return trailing, a.artifactErr
}

func (a *Stream) Close() error {
	if a.closed {
		return a.artifactErr
	}
	a.closed = true
	if a.artifact == nil {
		return a.artifactErr
	}
	file := a.artifact
	a.artifact = nil
	if err := file.Close(); err != nil {
		failure := fmt.Errorf("%w: close %s: %w", ErrArtifactIO, a.artifactPath, err)
		a.artifactErr = failure
		a.artifactComplete = false
		return failure
	}
	a.artifactComplete = true
	return nil
}

func (a *Stream) Path() string   { return a.artifactPath }
func (a *Stream) Complete() bool { return a.artifactComplete && !a.Capped() }
func (a *Stream) Capped() bool   { return a.maxSpillBytes > 0 && a.totalRawBytes > a.maxSpillBytes }
func (a *Stream) Bytes() uint64  { return a.totalDecodedBytes }

// Tail discards the cut first line when a later complete line fits.
func (a *Stream) Tail() (string, bool) {
	if a.tailAtLineBoundary {
		return string(a.tail), false
	}
	if first := bytes.IndexByte(a.tail, '\n'); first >= 0 && first+1 < len(a.tail) {
		return string(a.tail[first+1:]), false
	}
	return strings.TrimSuffix(string(a.tail), "\n"), true
}

func (a *Stream) appendDecoded(text string) {
	if text == "" {
		return
	}
	decoded := []byte(text)
	a.totalDecodedBytes = saturatingAdd(a.totalDecodedBytes, uint64(len(decoded)))
	a.tail = append(a.tail, decoded...)
	if len(a.tail) > a.maxRollingBytes*2 {
		a.trimTail()
	}

	segmentStart := 0
	for index, value := range decoded {
		if value != '\n' {
			continue
		}
		lineBytes := uint64(index - segmentStart)
		if segmentStart == 0 {
			lineBytes = saturatingAdd(a.currentLineBytes, lineBytes)
		}
		a.lastCompletedLineBytes = lineBytes
		a.completedLines = saturatingAdd(a.completedLines, 1)
		a.currentLineBytes = 0
		a.hasOpenLine = false
		segmentStart = index + 1
	}
	if segmentStart < len(decoded) {
		a.currentLineBytes = saturatingAdd(a.currentLineBytes, uint64(len(decoded)-segmentStart))
		a.hasOpenLine = true
	}
}

func (a *Stream) trimTail() {
	if len(a.tail) <= a.maxRollingBytes {
		return
	}
	start := len(a.tail) - a.maxRollingBytes
	for start < len(a.tail) && !utf8.RuneStart(a.tail[start]) {
		start++
	}
	if start > 0 {
		a.tailAtLineBoundary = a.tail[start-1] == '\n'
	}
	a.tail = bytes.Clone(a.tail[start:])
}

func (a *Stream) TotalLines() uint64 {
	if a.hasOpenLine {
		return saturatingAdd(a.completedLines, 1)
	}
	return a.completedLines
}

func (a *Stream) LastLineBytes() uint64 {
	if a.hasOpenLine {
		return a.currentLineBytes
	}
	return a.lastCompletedLineBytes
}

func (a *Stream) Truncated() bool {
	return a.totalDecodedBytes > uint64(a.maxBytes) ||
		a.TotalLines() > uint64(a.maxLines)
}

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		if written <= 0 || written > len(data) {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

func saturatingAdd(value, delta uint64) uint64 {
	if math.MaxUint64-value < delta {
		return math.MaxUint64
	}
	return value + delta
}
