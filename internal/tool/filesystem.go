package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
)

// FilesystemSuite is the production implementation of Pi's read/write/edit/
// grep/find/ls family. It owns path policy and mutation serialization, but no
// agent/session state or provider tool-call identifiers.
type FilesystemSuite struct {
	workingDir       string
	rawWorkingDir    string
	env              env.Driver
	envResolver      func(ctx context.Context) (env.Driver, error)
	envID            string
	maxLines         int
	maxBytes         int
	maxTextUnits     int64
	maxEditBytes     int64
	maxImagePixels   int64
	maxImageBytes    int
	autoResizeImages bool
	mutations        *mutationQueue
	openReadFile     func(string) (*os.File, error)
	openSearchFile   func(string) (*os.File, int64, error)
	readSearchDir    func(string) ([]os.DirEntry, error)
}

var builtInFileMutations = newMutationQueue()

func NewFilesystemSuite(options FilesystemOptions) (*FilesystemSuite, error) {
	options, err := options.validate()
	if err != nil {
		return nil, err
	}
	autoResizeImages := true
	if options.AutoResizeImages != nil {
		autoResizeImages = *options.AutoResizeImages
	}

	if options.EnvResolver == nil && options.Env == nil && env.NormalizeID(options.EnvID) != env.LocalID {
		return nil, fmt.Errorf("%w: missing driver for %q", env.ErrOffline, options.EnvID)
	}
	initialDriver := options.Env
	deferred := initialDriver == nil && options.EnvResolver != nil
	knownRemote := isRemoteEnv(initialDriver) ||
		(deferred && strings.TrimSpace(options.EnvID) != "" && env.NormalizeID(options.EnvID) != env.LocalID)

	var workingDir string
	switch {
	case knownRemote:
		workingDir = options.WorkingDir
		if initialDriver != nil {
			workingDir = env.CleanPath(initialDriver.PathStyle(), options.WorkingDir)
		}
	case deferred:
		workingDir = options.WorkingDir
	default:
		absDir, absErr := filepath.Abs(options.WorkingDir)
		if absErr != nil {
			return nil, fmt.Errorf("%w: resolve working directory: %w", ErrInvalidFilesystemOptions, absErr)
		}
		info, statErr := os.Stat(absDir)
		if statErr != nil {
			return nil, fmt.Errorf("%w: inspect working directory: %w", ErrInvalidFilesystemOptions, statErr)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: working directory is not a directory", ErrInvalidFilesystemOptions)
		}
		workingDir = filepath.Clean(absDir)
		if initialDriver == nil {
			initialDriver = env.NewLocalDriver(env.Config{
				ID:         env.LocalID,
				Driver:     env.DriverLocal,
				DefaultCWD: workingDir,
			})
		}
	}

	return &FilesystemSuite{
		workingDir:       workingDir,
		rawWorkingDir:    options.WorkingDir,
		env:              initialDriver,
		envResolver:      options.EnvResolver,
		envID:            strings.TrimSpace(options.EnvID),
		maxLines:         options.MaxLines,
		maxBytes:         options.MaxBytes,
		maxTextUnits:     options.MaxTextUnits,
		maxEditBytes:     DefaultMaxEditBytes,
		maxImagePixels:   options.MaxImagePixels,
		maxImageBytes:    options.MaxImageBytes,
		autoResizeImages: autoResizeImages,
		mutations:        builtInFileMutations,
		openSearchFile:   openBoundedRegularSearchFile,
		readSearchDir:    os.ReadDir,
	}, nil
}

func (s *FilesystemSuite) resolveDriver(ctx context.Context) (env.Driver, error) {
	if s == nil {
		return nil, errors.New("filesystem suite is nil")
	}
	return resolveToolDriver(ctx, s.env, s.envResolver, s.envID)
}

func (s *FilesystemSuite) workingDirForDriver(ctx context.Context, driver env.Driver) (string, error) {
	if target, ok := env.TargetFrom(ctx); ok && s.envResolver != nil && target.EnvironmentID == driver.ID() && target.CWD != "" {
		return env.CleanPath(driver.PathStyle(), target.CWD), nil
	}
	if isRemoteEnv(driver) {
		return env.CleanPath(driver.PathStyle(), s.rawWorkingDir), nil
	}
	if s.workingDir != "" && filepath.IsAbs(s.workingDir) {
		return s.workingDir, nil
	}
	absDir, err := filepath.Abs(s.rawWorkingDir)
	if err != nil {
		return "", fmt.Errorf("%w: resolve working directory: %w", ErrFilesystemPath, err)
	}
	return filepath.Clean(absDir), nil
}

func (s *FilesystemSuite) effectiveMaxEditBytes() int64 {
	if s != nil && s.maxEditBytes > 0 {
		return s.maxEditBytes
	}
	return DefaultMaxEditBytes
}

func (s *FilesystemSuite) WorkingDir() string {
	if s == nil {
		return ""
	}
	return s.workingDir
}

func (s *FilesystemSuite) Names() []string {
	return []string{ReadToolName, WriteToolName, EditToolName, GrepToolName, FindToolName, LsToolName}
}

func (s *FilesystemSuite) Supports(name string) bool {
	for _, candidate := range s.Names() {
		if name == candidate {
			return true
		}
	}
	return false
}

// ExecuteJSON is the registry dispatch boundary. Its decoders apply the same
// last-value and extra-property behavior as JavaScript JSON.parse plus
// TypeBox's default Object schemas.
func (s *FilesystemSuite) ExecuteJSON(ctx context.Context, name string, raw []byte) (ToolResult, error) {
	if s == nil {
		return ToolResult{Text: "Filesystem tools are not configured"}, errors.New("filesystem suite is nil")
	}
	if ctx == nil {
		return ToolResult{Text: "Filesystem operation cancelled"}, ErrOperationCancelled
	}
	if err := context.Cause(ctx); err != nil {
		return ToolResult{Text: "Filesystem operation cancelled"}, errors.Join(ErrOperationCancelled, err)
	}
	switch name {
	case ReadToolName:
		input, err := decodeReadInput(raw)
		if err != nil {
			return inputError(err)
		}
		return s.Read(ctx, input)
	case WriteToolName:
		input, err := decodeWriteInput(raw)
		if err != nil {
			return inputError(err)
		}
		return s.Write(ctx, input)
	case EditToolName:
		input, err := decodeEditInput(raw)
		if err != nil {
			return inputError(err)
		}
		return s.Edit(ctx, input)
	case GrepToolName:
		input, err := decodeGrepInput(raw)
		if err != nil {
			return inputError(err)
		}
		return s.Grep(ctx, input)
	case FindToolName:
		input, err := decodeFindInput(raw)
		if err != nil {
			return inputError(err)
		}
		return s.Find(ctx, input)
	case LsToolName:
		input, err := decodeLsInput(raw)
		if err != nil {
			return inputError(err)
		}
		return s.Ls(ctx, input)
	default:
		return ToolResult{Text: fmt.Sprintf("Tool %s not found", name)}, fmt.Errorf("%w: %s", ErrFilesystemToolNotFound, name)
	}
}

func inputError(err error) (ToolResult, error) { return ToolResult{Text: err.Error()}, err }

type ReadInput struct {
	Path   string
	Offset *int
	Limit  *int
}
type WriteInput struct{ Path, Content string }
type EditInput struct {
	Path  string
	Edits []Edit
}

// PrepareEditArguments is the pre-schema compatibility transform used by pi's
// edit definition. Some models serialize edits as a JSON string, while older
// calls provide top-level oldText/newText fields. The transform must run before
// JSON Schema validation because the advertised schema requires edits[].
func PrepareEditArguments(arguments any) any {
	object, ok := arguments.(map[string]any)
	if !ok || object == nil {
		return arguments
	}
	prepared := make(map[string]any, len(object))
	for key, value := range object {
		prepared[key] = value
	}
	if encoded, ok := prepared["edits"].(string); ok {
		var parsed any
		if json.Unmarshal([]byte(encoded), &parsed) == nil {
			if edits, ok := parsed.([]any); ok {
				prepared["edits"] = edits
			}
		}
	}
	oldText, hasOldText := prepared["oldText"].(string)
	newText, hasNewText := prepared["newText"].(string)
	if !hasOldText || !hasNewText {
		return prepared
	}
	edits, _ := prepared["edits"].([]any)
	edits = append(append([]any(nil), edits...), map[string]any{"oldText": oldText, "newText": newText})
	prepared["edits"] = edits
	delete(prepared, "oldText")
	delete(prepared, "newText")
	return prepared
}

func (s *FilesystemSuite) Read(ctx context.Context, input ReadInput) (ToolResult, error) {
	return s.read(ctx, input)
}

func isBinary(data []byte) bool {
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	return false
}

func truncationDetails(value FilesystemTruncation, maxLines, maxBytes int) map[string]any {
	return map[string]any{
		"content": value.Content, "truncated": value.Truncated, "truncatedBy": value.TruncatedBy,
		"totalLines": value.TotalLines, "totalBytes": value.TotalBytes,
		"outputLines": value.OutputLines, "outputBytes": value.OutputBytes,
		"lastLinePartial": false, "firstLineExceedsLimit": value.FirstLineLarge,
		"maxLines": maxLines, "maxBytes": maxBytes,
	}
}

func (s *FilesystemSuite) Write(ctx context.Context, input WriteInput) (ToolResult, error) {
	if err := contextFailure(ctx); err != nil {
		return ToolResult{Text: operationErrorText(err)}, err
	}
	if err := validFilesystemArgument("path", input.Path); err != nil {
		return inputError(err)
	}
	if err := validText("content", input.Content); err != nil {
		return inputError(err)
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
	key, canonicalPath, err := resolveMutationKeyForDriver(ctx, driver, targetPath)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return ToolResult{Text: operationErrorText(failure)}, failure
		}
		return ToolResult{}, err
	}

	style := driver.PathStyle()
	remote := isRemoteEnv(driver)
	err = s.mutations.with(ctx, key, func() error {
		if err := contextFailure(ctx); err != nil {
			return err
		}
		// Resolve destination again under the mutation lock in case a symlink was created/updated.
		_, writeTarget, keyErr := resolveMutationKeyForDriver(ctx, driver, targetPath)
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
		existingFound := false
		if existing, statErr := fio.Stat(ctx, writeTarget); statErr == nil {
			if existing.IsDir {
				return fmt.Errorf("write file: %s is a directory", input.Path)
			}
			existingFound = true
			if existing.Mode.Perm() != 0 {
				perm = existing.Mode.Perm()
			}
		} else if !isNotExistError(statErr) {
			if failure := contextFailure(ctx); failure != nil {
				return failure
			}
			return fmt.Errorf("inspect destination: %w", statErr)
		}

		// Atomic rename on POSIX can overwrite a read-only file in a writable
		// directory; preserve effective local write-permission checks without
		// truncating or modifying mtime when permission is denied.
		if !remote && existingFound {
			if permErr := checkLocalFileWritable(writeTarget); permErr != nil {
				return fmt.Errorf("write file: %w", permErr)
			}
		}

		if err := fio.WriteAtomic(ctx, writeTarget, strings.NewReader(input.Content), perm, env.WriteReplace); err != nil {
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
	// The upstream message labels JavaScript string.length as bytes. Preserve
	// that observable value, including UTF-16 surrogate-pair accounting.
	length := len(utf16.Encode([]rune(input.Content)))
	return ToolResult{Text: fmt.Sprintf("Successfully wrote %d bytes to %s", length, input.Path)}, nil
}

// checkLocalFileWritable opens an existing local file O_WRONLY without O_TRUNC
// or O_CREAT so the OS enforces effective permissions (e.g. 0444 or 0002 owner
// denial) without altering file contents or mtime.
func checkLocalFileWritable(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func operationErrorText(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOperationCancelled) {
		return "Filesystem operation cancelled"
	}
	return err.Error()
}

func contextFailure(ctx context.Context) error {
	if ctx == nil {
		return ErrOperationCancelled
	}
	if cause := context.Cause(ctx); cause != nil {
		return errors.Join(ErrOperationCancelled, cause)
	}
	return nil
}

func validText(name, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %s must be valid UTF-8", ErrInvalidFilesystemInput, name)
	}
	return nil
}

func validFilesystemArgument(name, value string) error {
	if err := validText(name, value); err != nil {
		return err
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("%w: %s contains NUL", ErrInvalidFilesystemInput, name)
	}
	return nil
}

// strictObject retains its historical name, but follows JavaScript JSON.parse
// and TypeBox Object semantics: duplicate names use the final value and
// undeclared properties are permitted unless the schema says otherwise.
func strictObject(raw []byte, _ map[string]struct{}) (map[string]json.RawMessage, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidFilesystemInput, err)
	}
	if values == nil {
		return nil, fmt.Errorf("%w: arguments must be an object", ErrInvalidFilesystemInput)
	}
	return values, nil
}

func requiredString(values map[string]json.RawMessage, name string) (string, error) {
	raw, ok := values[name]
	if !ok {
		return "", fmt.Errorf("%w: %s is required", ErrInvalidFilesystemInput, name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("%w: %s must be a string", ErrInvalidFilesystemInput, name)
	}
	return value, validText(name, value)
}

func optionalString(values map[string]json.RawMessage, name string) (*string, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%w: %s must be a string", ErrInvalidFilesystemInput, name)
	}
	if err := validText(name, value); err != nil {
		return nil, err
	}
	return &value, nil
}

func optionalInt(values map[string]json.RawMessage, name string) (*int, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return nil, fmt.Errorf("%w: %s must be a number", ErrInvalidFilesystemInput, name)
	}
	value64, err := strconv.ParseFloat(number.String(), 64)
	if err != nil || math.IsNaN(value64) || math.IsInf(value64, 0) || value64 > float64(int(^uint(0)>>1)) || value64 < -float64(int(^uint(0)>>1))-1 {
		return nil, fmt.Errorf("%w: %s must be a finite number", ErrInvalidFilesystemInput, name)
	}
	value := int(math.Trunc(value64))
	return &value, nil
}

func optionalBool(values map[string]json.RawMessage, name string) (*bool, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%w: %s must be a boolean", ErrInvalidFilesystemInput, name)
	}
	return &value, nil
}

func decodeReadInput(raw []byte) (ReadInput, error) {
	values, err := strictObject(raw, fields("path", "offset", "limit"))
	if err != nil {
		return ReadInput{}, err
	}
	path, err := requiredString(values, "path")
	if err != nil {
		return ReadInput{}, err
	}
	offset, err := optionalInt(values, "offset")
	if err != nil {
		return ReadInput{}, err
	}
	limit, err := optionalInt(values, "limit")
	if err != nil {
		return ReadInput{}, err
	}
	return ReadInput{Path: path, Offset: offset, Limit: limit}, nil
}

func decodeWriteInput(raw []byte) (WriteInput, error) {
	values, err := strictObject(raw, fields("path", "content"))
	if err != nil {
		return WriteInput{}, err
	}
	path, err := requiredString(values, "path")
	if err != nil {
		return WriteInput{}, err
	}
	content, err := requiredString(values, "content")
	if err != nil {
		return WriteInput{}, err
	}
	return WriteInput{Path: path, Content: content}, nil
}

func decodeEditInput(raw []byte) (EditInput, error) {
	values, err := strictObject(raw, fields("path", "edits", "oldText", "newText"))
	if err != nil {
		return EditInput{}, err
	}
	path, err := requiredString(values, "path")
	if err != nil {
		return EditInput{}, err
	}
	var encoded []json.RawMessage
	if rawEdits, ok := values["edits"]; ok {
		if len(rawEdits) > 0 && rawEdits[0] == '"' {
			var stringified string
			if err := json.Unmarshal(rawEdits, &stringified); err == nil {
				rawEdits = []byte(stringified)
			}
		}
		if err := json.Unmarshal(rawEdits, &encoded); err != nil {
			return EditInput{}, fmt.Errorf("%w: edits must be an array", ErrInvalidFilesystemInput)
		}
	}
	edits := make([]Edit, 0, len(encoded))
	for index, rawEdit := range encoded {
		values, err := strictObject(rawEdit, fields("oldText", "newText"))
		if err != nil {
			return EditInput{}, fmt.Errorf("edits[%d]: %w", index, err)
		}
		oldText, err := requiredString(values, "oldText")
		if err != nil {
			return EditInput{}, err
		}
		newText, err := requiredString(values, "newText")
		if err != nil {
			return EditInput{}, err
		}
		edits = append(edits, Edit{oldText, newText})
	}
	if _, hasOld := values["oldText"]; hasOld {
		oldText, oldErr := requiredString(values, "oldText")
		newText, newErr := requiredString(values, "newText")
		if oldErr != nil {
			return EditInput{}, oldErr
		}
		if newErr != nil {
			return EditInput{}, newErr
		}
		edits = append(edits, Edit{OldText: oldText, NewText: newText})
	}
	if len(edits) == 0 {
		return EditInput{}, fmt.Errorf("%w: edits must contain at least one replacement", ErrInvalidFilesystemInput)
	}
	return EditInput{Path: path, Edits: edits}, nil
}

func fields(names ...string) map[string]struct{} {
	result := make(map[string]struct{}, len(names))
	for _, name := range names {
		result[name] = struct{}{}
	}
	return result
}
