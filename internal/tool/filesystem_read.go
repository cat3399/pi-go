package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/fileio"
)

func (s *FilesystemSuite) read(ctx context.Context, input ReadInput) (ToolResult, error) {
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	if err := validFilesystemArgument("path", input.Path); err != nil {
		return inputError(err)
	}
	driver, err := s.resolveDriver(ctx)
	if err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	baseDir, err := s.workingDirForDriver(ctx, driver)
	if err != nil {
		return ToolResult{}, err
	}
	targetPath, err := resolveReadPathForDriver(ctx, driver, baseDir, input.Path)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}

	var (
		rc           io.ReadCloser
		declaredSize int64
	)
	if !isRemoteEnv(driver) && s.openReadFile != nil {
		// Honor package test seam for pending/cancellable local I/O verification.
		file, openErr := s.openReadFile(targetPath)
		if openErr != nil {
			return ToolResult{}, fmt.Errorf("read %s: %w", input.Path, openErr)
		}
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return ToolResult{}, fmt.Errorf("read %s: inspect opened file: %w", input.Path, statErr)
		}
		rc = file
		declaredSize = info.Size()
	} else {
		fio, fioErr := driverFileIO(driver)
		if fioErr != nil {
			return ToolResult{}, fmt.Errorf("read %s: %w", input.Path, fioErr)
		}
		opened, info, openErr := fio.OpenRead(ctx, targetPath)
		if openErr != nil {
			if errors.Is(openErr, env.ErrNotRegularFile) {
				return ToolResult{}, fmt.Errorf("read %s: %w: %v", input.Path, ErrUnsupportedFilesystemFeature, openErr)
			}
			if failure := contextFailure(ctx); failure != nil || errors.Is(openErr, env.ErrInterrupted) {
				return readFailure(input.Path, ctx, openErr)
			}
			return ToolResult{}, fmt.Errorf("read %s: %w", input.Path, openErr)
		}
		if info.IsDir || !info.IsRegular {
			_ = opened.Close()
			return ToolResult{}, fmt.Errorf("read %s: %w: read only supports regular files (%s)", input.Path, ErrUnsupportedFilesystemFeature, info.Mode.Type())
		}
		rc = opened
		declaredSize = info.Size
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
		var (
			handle   imageSourceHandle
			size     int64
			cleanup  func()
			spoolErr error
		)
		if seekable, ok := rc.(imageSourceHandle); ok {
			handle = seekable
			size = declaredSize
		} else {
			maxSpool := s.maxImagePixels * 8
			if maxSpool < remoteImageMinSpoolCap {
				maxSpool = remoteImageMinSpoolCap
			}
			handle, size, cleanup, spoolErr = spoolRemoteImageSource(ctx, prefix, prefixEOF, rc, declaredSize, maxSpool)
		}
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

func formatImageProcessError(mimeType string, processErr error) ToolResult {
	message := "[Image omitted: could not be resized below the inline image size limit.]"
	if errors.Is(processErr, errImageConversion) {
		message = "[Image omitted: could not be converted to a supported inline image format.]"
	} else if errors.Is(processErr, errImageSafety) {
		message = "[Image omitted: image dimensions exceed the safe in-process decode limit.]"
	} else if errors.Is(processErr, errImageOutput) {
		message = "[Image omitted: encoded image exceeds the inline image size limit.]"
	}
	return ToolResult{Text: fmt.Sprintf("Read image file [%s]\n%s", mimeType, message)}
}

func (s *FilesystemSuite) formatReadTextResult(ctx context.Context, input ReadInput, state streamedReadText) (ToolResult, error) {
	if state.start >= state.totalFileLines {
		return ToolResult{}, fmt.Errorf("%w: offset %d is beyond end of file (%d lines total)", ErrFilesystemPath, state.start+1, state.totalFileLines)
	}

	truncation := state.truncation()
	output := truncation.Content
	var details map[string]any
	if truncation.Truncated {
		details = map[string]any{"truncation": truncationDetails(truncation, s.maxLines, s.maxBytes)}
		if truncation.FirstLineLarge {
			output = fmt.Sprintf("[Line %d is %s, exceeds %s limit. Use bash: sed -n '%dp' %s | head -c %d]", state.start+1, formatSize(state.firstSelectedLineBytes), formatSize(s.maxBytes), state.start+1, input.Path, s.maxBytes)
		} else {
			end := state.start + truncation.OutputLines
			if truncation.TruncatedBy == "lines" {
				output += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. Use offset=%d to continue.]", state.start+1, end, state.totalFileLines, end+1)
			} else {
				output += fmt.Sprintf("\n\n[Showing lines %d-%d of %d (%s limit). Use offset=%d to continue.]", state.start+1, end, state.totalFileLines, formatSize(s.maxBytes), end+1)
			}
		}
	} else if state.userLimited {
		next := state.start + state.selectedLines + 1
		output += fmt.Sprintf("\n\n[%d more lines in file. Use offset=%d to continue.]", state.totalFileLines-(state.start+state.selectedLines), next)
	}
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	return ToolResult{Text: output, Details: details}, nil
}

func watchReadCancellation(ctx context.Context, file io.Closer) func() {
	if ctx == nil || ctx.Done() == nil {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			_ = file.Close()
		case <-stop:
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

func readPrefix(ctx context.Context, reader io.Reader, maximum int) ([]byte, bool, error) {
	buffer := make([]byte, 32*1024)
	prefix := make([]byte, 0, maximum)
	for len(prefix) < maximum {
		if err := contextFailure(ctx); err != nil {
			return nil, false, err
		}
		want := minInt(len(buffer), maximum-len(prefix))
		count, err := reader.Read(buffer[:want])
		if count > 0 {
			prefix = append(prefix, buffer[:count]...)
		}
		if errors.Is(err, io.EOF) {
			return prefix, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		if count == 0 {
			return nil, false, io.ErrNoProgress
		}
	}
	return prefix, false, nil
}

func readFailure(path string, ctx context.Context, err error) (ToolResult, error) {
	if cause := context.Cause(ctx); cause != nil || errors.Is(err, ErrOperationCancelled) {
		if cause == nil {
			cause = err
		}
		failure := errors.Join(ErrOperationCancelled, cause)
		return ToolResult{Text: operationErrorText(failure)}, failure
	}
	return ToolResult{}, fmt.Errorf("read %s: %w", path, err)
}

type streamedReadText struct {
	start, lineLimit, maxLines, maxBytes  int
	hasLineLimit                          bool
	totalFileLines, selectedLines         int
	selectedBytes, firstSelectedLineBytes int
	outputLines, outputBytes              int
	output                                []string
	truncatedBy                           string
	firstLineLarge                        bool
	userLimited                           bool

	current          []byte
	currentLineBytes int
	pendingUTF8      []byte
	decodedUnits     int64
	maxTextUnits     int64
	tooLarge         bool
}

func streamReadText(ctx context.Context, reader io.Reader, input ReadInput, maxLines, maxBytes int, maxTextUnits int64) (streamedReadText, error) {
	state := streamedReadText{maxLines: maxLines, maxBytes: maxBytes, maxTextUnits: maxTextUnits}
	if input.Offset != nil {
		state.start = maxInt(0, *input.Offset-1)
	}
	if input.Limit != nil {
		state.hasLineLimit = true
		state.lineLimit = maxInt(0, *input.Limit)
	}
	buffer := make([]byte, 32*1024)
	for {
		if err := contextFailure(ctx); err != nil {
			return streamedReadText{}, err
		}
		count, err := reader.Read(buffer)
		if count > 0 {
			state.decode(buffer[:count], false)
			if state.tooLarge {
				return streamedReadText{}, fmt.Errorf("%w: decoded text exceeds %d UTF-16 units", ErrFilesystemReadTooLarge, maxTextUnits)
			}
		}
		if errors.Is(err, io.EOF) {
			state.decode(nil, true)
			if state.tooLarge {
				return streamedReadText{}, fmt.Errorf("%w: decoded text exceeds %d UTF-16 units", ErrFilesystemReadTooLarge, maxTextUnits)
			}
			state.finishLine()
			state.userLimited = state.hasLineLimit && state.totalFileLines-state.start > state.lineLimit
			return state, nil
		}
		if err != nil {
			return streamedReadText{}, err
		}
		if count == 0 {
			return streamedReadText{}, io.ErrNoProgress
		}
	}
}

func (s *streamedReadText) decode(raw []byte, final bool) {
	combined := make([]byte, 0, len(s.pendingUTF8)+len(raw))
	combined = append(combined, s.pendingUTF8...)
	combined = append(combined, raw...)
	s.pendingUTF8 = nil
	for len(combined) > 0 {
		if !utf8.FullRune(combined) {
			if final {
				s.appendDecodedRune(utf8.RuneError)
			} else {
				s.pendingUTF8 = append([]byte(nil), combined...)
			}
			return
		}
		runeValue, width := utf8.DecodeRune(combined)
		combined = combined[width:]
		s.appendDecodedRune(runeValue)
		if s.tooLarge {
			return
		}
	}
}

func (s *streamedReadText) appendDecodedRune(value rune) {
	units := int64(1)
	if value > 0xffff {
		units = 2
	}
	if s.decodedUnits > s.maxTextUnits-units {
		s.tooLarge = true
		return
	}
	s.decodedUnits += units
	s.appendDecoded([]byte(string(value)))
}

func (s *streamedReadText) appendDecoded(decoded []byte) {
	for _, value := range decoded {
		if value == '\n' {
			s.finishLine()
			continue
		}
		s.currentLineBytes++
		if len(s.current) <= s.maxBytes {
			s.current = append(s.current, value)
		}
	}
}

func (s *streamedReadText) finishLine() {
	lineIndex := s.totalFileLines
	s.totalFileLines++
	selected := lineIndex >= s.start && (!s.hasLineLimit || s.selectedLines < s.lineLimit)
	if selected {
		if s.selectedLines == 0 {
			s.firstSelectedLineBytes = s.currentLineBytes
		} else {
			s.selectedBytes++
		}
		s.selectedBytes += s.currentLineBytes
		s.selectedLines++
		if s.truncatedBy == "" {
			separator := 0
			if s.outputLines > 0 {
				separator = 1
			}
			switch {
			case s.outputLines == 0 && s.currentLineBytes > s.maxBytes:
				s.truncatedBy = "bytes"
				s.firstLineLarge = true
			case s.outputLines >= s.maxLines:
				s.truncatedBy = "lines"
			case s.outputBytes+separator+s.currentLineBytes > s.maxBytes:
				s.truncatedBy = "bytes"
			default:
				s.output = append(s.output, string(s.current))
				s.outputLines++
				s.outputBytes += separator + s.currentLineBytes
			}
		}
	}
	s.current = s.current[:0]
	s.currentLineBytes = 0
}

func (s streamedReadText) truncation() FilesystemTruncation {
	return FilesystemTruncation{
		Content: strings.Join(s.output, "\n"), Truncated: s.truncatedBy != "", TruncatedBy: s.truncatedBy,
		TotalLines: s.selectedLines, TotalBytes: s.selectedBytes, OutputLines: s.outputLines,
		OutputBytes: s.outputBytes, FirstLineLarge: s.firstLineLarge,
	}
}

func openRegularReadFile(path string) (*os.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	f, err := fileio.OpenRegular(path, info)
	if errors.Is(err, fileio.ErrNotRegular) {
		return nil, fmt.Errorf("%w: %w", ErrUnsupportedFilesystemFeature, err)
	}
	return f, err
}
