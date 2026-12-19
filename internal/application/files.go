package application

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/env"
)

var (
	ErrNotFile               = errors.New("not a file")
	ErrUploadConflict        = errors.New("one or more files already exist")
	ErrInvalidFileName       = errors.New("invalid file name")
	ErrDirectoryNotEmpty     = errors.New("directory is not empty")
	ErrProtectedResourceRoot = errors.New("cannot delete a workspace root")
)

const (
	MaxUploadFileBytes  int64 = 25 * 1024 * 1024
	MaxUploadTotalBytes int64 = 100 * 1024 * 1024
)

var ignoredFileNames = map[string]struct{}{
	"node_modules": {}, ".git": {}, ".next": {}, "dist": {}, "build": {}, "__pycache__": {},
	".turbo": {}, ".cache": {}, "coverage": {}, ".pytest_cache": {}, ".mypy_cache": {},
	"target": {}, "vendor": {}, ".DS_Store": {},
}

var ignoredFileSuffixes = []string{".pyc"}

type FileResource struct {
	Path     string
	Name     string
	Size     int64
	Modified time.Time
	IsFile   bool
	IsDir    bool
}

type FileEntry struct {
	Name     string `json:"name"`
	IsDir    bool   `json:"isDir"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

type FileList struct {
	Path    string
	Entries []FileEntry
}

type UploadTargetInspection struct {
	Conflicts      []string `json:"conflicts"`
	NonReplaceable []string `json:"nonReplaceable"`
}

type UploadConflictStrategy string

const (
	UploadConflictError     UploadConflictStrategy = "error"
	UploadConflictOverwrite UploadConflictStrategy = "overwrite"
	UploadConflictSkip      UploadConflictStrategy = "skip"
)

type UploadFile struct {
	Name string
	Data []byte
}

type UploadFileError struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

type UploadResult struct {
	Uploaded   []string
	Skipped    []string
	Errors     []UploadFileError
	Inspection UploadTargetInspection
}

// ResolveFile resolves an operator-selected file using the host's filesystem
// permissions. Conversation text is not an authority for file access. The last
// parameter remains accepted for existing API callers.
func (s *Service) ResolveFile(ctx context.Context, target, ref string) (FileResource, error) {
	return s.ResolveFileInEnv(ctx, env.LocalID, target, ref)
}

func (s *Service) ResolveFileInEnv(ctx context.Context, envID, target, _ string) (FileResource, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return FileResource{}, err
	}
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return FileResource{}, err
		}
	}
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		target = strings.TrimSpace(target)
		if target == "" || !filepath.IsAbs(target) {
			return FileResource{}, ErrResourceAccessDenied
		}
		resolved, err := filepath.EvalSymlinks(filepath.Clean(target))
		if err != nil {
			return FileResource{}, err
		}
		return statFileResource(resolved)
	}
	if s == nil || s.envs == nil {
		return FileResource{}, errors.New("environment manager is unavailable")
	}
	driver, err := s.envs.Acquire(ctx, normID)
	if err != nil {
		return FileResource{}, err
	}
	fio := driver.FileIO()
	if fio == nil {
		return FileResource{}, env.ErrUnsupported
	}
	style := driver.PathStyle()
	target = strings.TrimSpace(target)
	if target == "" || !env.IsAbsPath(style, target) {
		return FileResource{}, ErrResourceAccessDenied
	}
	cleaned := env.CleanPath(style, target)
	resolved, err := fio.Realpath(ctx, cleaned)
	if errors.Is(err, env.ErrUnsupported) {
		resolved = cleaned
	} else if err != nil {
		return FileResource{}, err
	}
	resolved = env.CleanPath(style, resolved)
	info, err := fio.Stat(ctx, resolved)
	if err != nil {
		return FileResource{}, err
	}
	return fileResourceFromEnv(style, resolved, info), nil
}

// OpenFileInEnv opens a regular file on envID for reading without exposing host
// os.Open to callers. For non-local environments it streams via Driver.FileIO().
func (s *Service) OpenFileInEnv(ctx context.Context, envID, target string) (io.ReadCloser, FileResource, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, FileResource{}, err
	}
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return nil, FileResource{}, err
		}
	}
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		res, err := s.ResolveFileInEnv(ctx, env.LocalID, target, "")
		if err != nil {
			return nil, FileResource{}, err
		}
		if !res.IsFile {
			return nil, FileResource{}, ErrNotFile
		}
		file, err := os.Open(res.Path)
		if err != nil {
			return nil, FileResource{}, err
		}
		return file, res, nil
	}
	if s == nil || s.envs == nil {
		return nil, FileResource{}, errors.New("environment manager is unavailable")
	}
	driver, err := s.envs.Acquire(ctx, normID)
	if err != nil {
		return nil, FileResource{}, err
	}
	fio := driver.FileIO()
	if fio == nil {
		return nil, FileResource{}, env.ErrUnsupported
	}
	style := driver.PathStyle()
	target = strings.TrimSpace(target)
	if target == "" || !env.IsAbsPath(style, target) {
		return nil, FileResource{}, ErrResourceAccessDenied
	}
	cleaned := env.CleanPath(style, target)
	resolved, err := fio.Realpath(ctx, cleaned)
	if errors.Is(err, env.ErrUnsupported) {
		resolved = cleaned
	} else if err != nil {
		return nil, FileResource{}, err
	}
	resolved = env.CleanPath(style, resolved)
	rc, info, err := fio.OpenRead(ctx, resolved)
	if err != nil {
		if errors.Is(err, env.ErrNotRegularFile) {
			return nil, FileResource{}, ErrNotFile
		}
		return nil, FileResource{}, err
	}
	if info.IsDir || (!info.IsRegular && info.Mode != 0) {
		_ = rc.Close()
		return nil, FileResource{}, ErrNotFile
	}
	res := fileResourceFromEnv(style, resolved, info)
	res.IsFile = true
	return rc, res, nil
}

func fileResourceFromEnv(style env.PathStyle, resolved string, info env.FileInfo) FileResource {
	name := info.Name
	if name == "" {
		name = env.BasePath(style, resolved)
	}
	return FileResource{
		Path:     resolved,
		Name:     name,
		Size:     info.Size,
		Modified: info.ModTime,
		IsFile:   info.IsRegular,
		IsDir:    info.IsDir,
	}
}

// Directory browsing and mutations retain their workspace-root scope.
func (s *Service) workspaceResource(ctx context.Context, target string) (FileResource, error) {
	if err := normalizeContext(ctx).Err(); err != nil {
		return FileResource{}, err
	}
	resolved, err := s.authorizeResourcePath(target, true)
	if err != nil {
		return FileResource{}, err
	}
	return statFileResource(resolved)
}

func statFileResource(resolved string) (FileResource, error) {
	info, err := os.Stat(resolved)
	if err != nil {
		return FileResource{}, err
	}
	return FileResource{
		Path: resolved, Name: info.Name(), Size: info.Size(), Modified: info.ModTime(),
		IsFile: info.Mode().IsRegular(), IsDir: info.IsDir(),
	}, nil
}

func (s *Service) ListFiles(ctx context.Context, target string) (FileList, error) {
	return s.ListFilesInEnv(ctx, env.LocalID, target)
}

func (s *Service) ListFilesInEnv(ctx context.Context, envID, target string) (FileList, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return FileList{}, err
		}
	}
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		resource, err := s.workspaceResource(ctx, target)
		if err != nil {
			return FileList{}, err
		}
		if !resource.IsDir {
			return FileList{}, ErrPathNotDirectory
		}
		dirEntries, err := os.ReadDir(resource.Path)
		if err != nil {
			return FileList{}, err
		}
		entries := make([]FileEntry, 0, len(dirEntries))
		for _, entry := range dirEntries {
			if ignoredFileName(entry.Name()) {
				continue
			}
			isDirectory, include := resolveDirectoryEntry(filepath.Join(resource.Path, entry.Name()), entry)
			if !include {
				continue
			}
			entries = append(entries, FileEntry{Name: entry.Name(), IsDir: isDirectory, Size: 0, Modified: ""})
		}
		sortFileEntries(entries)
		return FileList{Path: resource.Path, Entries: entries}, nil
	}

	driver, resolved, err := s.authorizeResourcePathInEnv(ctx, normID, target, true)
	if err != nil {
		return FileList{}, err
	}
	fio := driver.FileIO()
	style := driver.PathStyle()
	info, err := fio.Stat(ctx, resolved)
	if err != nil {
		return FileList{}, err
	}
	if !info.IsDir {
		return FileList{}, ErrPathNotDirectory
	}
	// Single bulk ReadDir call: zero N+1 remote Stat calls.
	dirEntries, err := fio.ReadDir(ctx, resolved)
	if err != nil {
		return FileList{}, err
	}
	entries := make([]FileEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if entry.Name == "" || entry.Name == "." || entry.Name == ".." || ignoredFileName(entry.Name) {
			continue
		}
		isDir := entry.IsDir
		include := entry.IsDir || entry.IsRegular
		if !include && entry.IsSymlink {
			if targetInfo, statErr := fio.Stat(ctx, env.JoinPath(style, resolved, entry.Name)); statErr == nil {
				isDir = targetInfo.IsDir
				include = targetInfo.IsDir || targetInfo.IsRegular
			}
		}
		if !include {
			continue
		}
		modified := ""
		if !entry.ModTime.IsZero() {
			modified = entry.ModTime.UTC().Format(time.RFC3339)
		}
		entries = append(entries, FileEntry{Name: entry.Name, IsDir: isDir, Size: entry.Size, Modified: modified})
	}
	sortFileEntries(entries)
	return FileList{Path: resolved, Entries: entries}, nil
}

func sortFileEntries(entries []FileEntry) {
	sort.SliceStable(entries, func(left, right int) bool {
		if entries[left].IsDir != entries[right].IsDir {
			return entries[left].IsDir
		}
		leftName, rightName := strings.ToLower(entries[left].Name), strings.ToLower(entries[right].Name)
		if leftName == rightName {
			return entries[left].Name < entries[right].Name
		}
		return leftName < rightName
	})
}

// DeleteFile removes one file-system entry from an authorized resource root.
// Directories must be empty; recursive removal is intentionally not part of
// this API. Resolving the parent separately ensures that deleting a symbolic
// link removes the link itself rather than its target.
func (s *Service) DeleteFile(ctx context.Context, target string) error {
	return s.DeleteFileInEnv(ctx, env.LocalID, target)
}

func (s *Service) DeleteFileInEnv(ctx context.Context, envID, target string) error {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return err
		}
	}
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		target = strings.TrimSpace(target)
		if target == "" || !filepath.IsAbs(target) {
			return ErrResourceAccessDenied
		}
		target = filepath.Clean(target)
		parent := filepath.Dir(target)
		if parent == target {
			return ErrResourceAccessDenied
		}
		name := filepath.Base(target)
		if err := validateUploadFileNames([]string{name}); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		s.resourceMu.Lock()
		defer s.resourceMu.Unlock()
		resolvedParent, err := s.authorizeResourcePath(parent, true)
		if err != nil {
			return err
		}
		parentInfo, err := os.Stat(resolvedParent)
		if err != nil {
			return err
		}
		if !parentInfo.IsDir() {
			return ErrPathNotDirectory
		}
		destination := filepath.Join(resolvedParent, name)
		roots, err := s.resourceRoots()
		if err != nil {
			return err
		}
		for _, root := range roots {
			if sameResourcePath(root, target) || sameResourcePath(root, destination) {
				return ErrProtectedResourceRoot
			}
		}
		info, err := os.Lstat(destination)
		if err != nil {
			return err
		}
		if info.IsDir() {
			entries, readErr := os.ReadDir(destination)
			if readErr != nil {
				return readErr
			}
			if len(entries) != 0 {
				return ErrDirectoryNotEmpty
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return os.Remove(destination)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.envs == nil {
		return errors.New("environment manager is unavailable")
	}
	driver, err := s.envs.Acquire(ctx, normID)
	if err != nil {
		return err
	}
	fio := driver.FileIO()
	if fio == nil {
		return env.ErrUnsupported
	}
	style := driver.PathStyle()
	target = strings.TrimSpace(target)
	if target == "" || !env.IsAbsPath(style, target) {
		return ErrResourceAccessDenied
	}
	target = env.CleanPath(style, target)
	parent := env.DirPath(style, target)
	if parent == target {
		return ErrResourceAccessDenied
	}
	name := env.BasePath(style, target)
	if err := validateUploadFileNames([]string{name}); err != nil {
		return err
	}

	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	_, resolvedParent, err := s.authorizeResourcePathInEnv(ctx, normID, parent, true)
	if err != nil {
		return err
	}
	parentInfo, err := fio.Stat(ctx, resolvedParent)
	if err != nil {
		return err
	}
	if !parentInfo.IsDir {
		return ErrPathNotDirectory
	}
	destination := env.JoinPath(style, resolvedParent, name)
	roots, err := s.resourceRootsInEnv(normID, style)
	if err != nil {
		return err
	}
	targetKey := env.PathKey(style, target)
	destKey := env.PathKey(style, destination)
	for _, root := range roots {
		rootKey := env.PathKey(style, root)
		if rootKey == targetKey || rootKey == destKey {
			return ErrProtectedResourceRoot
		}
	}
	info, err := fio.Lstat(ctx, destination)
	if errors.Is(err, env.ErrUnsupported) {
		info, err = fio.Stat(ctx, destination)
	}
	if err != nil {
		return err
	}
	if info.IsDir && !info.IsSymlink {
		entries, readErr := fio.ReadDir(ctx, destination)
		if readErr != nil {
			return readErr
		}
		if len(entries) != 0 {
			return ErrDirectoryNotEmpty
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fio.Remove(ctx, destination)
}

func sameResourcePath(left, right string) bool {
	relative, err := filepath.Rel(filepath.Clean(left), filepath.Clean(right))
	return err == nil && relative == "."
}

func ignoredFileName(name string) bool {
	if _, ignored := ignoredFileNames[name]; ignored {
		return true
	}
	for _, suffix := range ignoredFileSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func resolveDirectoryEntry(path string, entry os.DirEntry) (bool, bool) {
	if entry.IsDir() {
		return true, true
	}
	if entry.Type().IsRegular() {
		return false, true
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, false
	}
	return info.IsDir(), info.IsDir() || info.Mode().IsRegular()
}

func (s *Service) InspectUploadTargets(ctx context.Context, directory string, fileNames []string) (UploadTargetInspection, error) {
	return s.InspectUploadTargetsInEnv(ctx, env.LocalID, directory, fileNames)
}

func (s *Service) InspectUploadTargetsInEnv(ctx context.Context, envID, directory string, fileNames []string) (UploadTargetInspection, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return UploadTargetInspection{}, err
		}
	}
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		resource, err := s.workspaceResource(ctx, directory)
		if err != nil {
			return UploadTargetInspection{}, err
		}
		if !resource.IsDir {
			return UploadTargetInspection{}, ErrPathNotDirectory
		}
		if err := validateUploadFileNames(fileNames); err != nil {
			return UploadTargetInspection{}, err
		}
		return inspectUploadTargets(resource.Path, fileNames)
	}
	driver, resolved, err := s.authorizeResourcePathInEnv(ctx, normID, directory, true)
	if err != nil {
		return UploadTargetInspection{}, err
	}
	fio := driver.FileIO()
	info, err := fio.Stat(ctx, resolved)
	if err != nil {
		return UploadTargetInspection{}, err
	}
	if !info.IsDir {
		return UploadTargetInspection{}, ErrPathNotDirectory
	}
	if err := validateUploadFileNames(fileNames); err != nil {
		return UploadTargetInspection{}, err
	}
	return inspectUploadTargetsRemote(ctx, fio, driver.PathStyle(), resolved, fileNames)
}

func (s *Service) SaveUploads(ctx context.Context, directory string, files []UploadFile, strategy UploadConflictStrategy) (UploadResult, error) {
	return s.SaveUploadsInEnv(ctx, env.LocalID, directory, files, strategy)
}

func (s *Service) SaveUploadsInEnv(ctx context.Context, envID, directory string, files []UploadFile, strategy UploadConflictStrategy) (UploadResult, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return UploadResult{}, err
		}
	}
	if strategy != UploadConflictError && strategy != UploadConflictOverwrite && strategy != UploadConflictSkip {
		return UploadResult{}, errors.New("invalid conflict strategy")
	}
	fileNames := make([]string, len(files))
	for index, file := range files {
		fileNames[index] = file.Name
	}
	if err := validateUploadFileNames(fileNames); err != nil {
		return UploadResult{}, err
	}

	normID := env.NormalizeID(envID)
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	if normID == env.LocalID {
		resource, err := s.workspaceResource(ctx, directory)
		if err != nil {
			return UploadResult{}, err
		}
		if !resource.IsDir {
			return UploadResult{}, ErrPathNotDirectory
		}
		inspection, err := inspectUploadTargets(resource.Path, fileNames)
		if err != nil {
			return UploadResult{}, err
		}
		result := UploadResult{
			Uploaded: []string{}, Skipped: []string{}, Errors: []UploadFileError{}, Inspection: inspection,
		}
		if strategy == UploadConflictError && len(inspection.Conflicts) != 0 {
			return result, ErrUploadConflict
		}
		conflicts := stringSet(inspection.Conflicts)
		nonReplaceable := stringSet(inspection.NonReplaceable)
		for _, file := range files {
			destination := filepath.Join(resource.Path, file.Name)
			if _, exists := conflicts[file.Name]; exists && strategy == UploadConflictSkip {
				result.Skipped = append(result.Skipped, file.Name)
				continue
			}
			if _, exists := conflicts[file.Name]; exists {
				if _, blocked := nonReplaceable[file.Name]; blocked {
					result.Errors = append(result.Errors, UploadFileError{Name: file.Name, Error: "Cannot replace a directory or symbolic link"})
					continue
				}
				if err := os.Remove(destination); err != nil {
					result.Errors = append(result.Errors, UploadFileError{Name: file.Name, Error: err.Error()})
					continue
				}
			}
			handle, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
			if err == nil {
				_, err = handle.Write(file.Data)
				if closeErr := handle.Close(); err == nil {
					err = closeErr
				}
			}
			if err != nil {
				result.Errors = append(result.Errors, UploadFileError{Name: file.Name, Error: err.Error()})
				continue
			}
			result.Uploaded = append(result.Uploaded, file.Name)
		}
		return result, nil
	}

	driver, resolved, err := s.authorizeResourcePathInEnv(ctx, normID, directory, true)
	if err != nil {
		return UploadResult{}, err
	}
	fio := driver.FileIO()
	style := driver.PathStyle()
	info, err := fio.Stat(ctx, resolved)
	if err != nil {
		return UploadResult{}, err
	}
	if !info.IsDir {
		return UploadResult{}, ErrPathNotDirectory
	}
	inspection, err := inspectUploadTargetsRemote(ctx, fio, style, resolved, fileNames)
	if err != nil {
		return UploadResult{}, err
	}
	result := UploadResult{
		Uploaded: []string{}, Skipped: []string{}, Errors: []UploadFileError{}, Inspection: inspection,
	}
	if strategy == UploadConflictError && len(inspection.Conflicts) != 0 {
		return result, ErrUploadConflict
	}
	conflicts := stringSet(inspection.Conflicts)
	nonReplaceable := stringSet(inspection.NonReplaceable)
	for _, file := range files {
		destination := env.JoinPath(style, resolved, file.Name)
		if _, exists := conflicts[file.Name]; exists && strategy == UploadConflictSkip {
			result.Skipped = append(result.Skipped, file.Name)
			continue
		}
		if _, exists := conflicts[file.Name]; exists {
			if _, blocked := nonReplaceable[file.Name]; blocked {
				result.Errors = append(result.Errors, UploadFileError{Name: file.Name, Error: "Cannot replace a directory or symbolic link"})
				continue
			}
		}
		if err := fio.WriteAtomic(ctx, destination, bytes.NewReader(file.Data), 0o644); err != nil {
			result.Errors = append(result.Errors, UploadFileError{Name: file.Name, Error: err.Error()})
			continue
		}
		result.Uploaded = append(result.Uploaded, file.Name)
	}
	return result, nil
}

func inspectUploadTargetsRemote(ctx context.Context, fio env.FileIO, style env.PathStyle, directory string, fileNames []string) (UploadTargetInspection, error) {
	result := UploadTargetInspection{Conflicts: []string{}, NonReplaceable: []string{}}
	entries, err := fio.ReadDir(ctx, directory)
	if err != nil {
		return UploadTargetInspection{}, err
	}
	byName := make(map[string]env.DirEntry, len(entries))
	for _, entry := range entries {
		key := entry.Name
		if style == env.PathStyleWindows {
			key = strings.ToLower(key)
		}
		byName[key] = entry
	}
	for _, name := range fileNames {
		lookup := name
		if style == env.PathStyleWindows {
			lookup = strings.ToLower(lookup)
		}
		entry, exists := byName[lookup]
		if !exists {
			continue
		}
		result.Conflicts = append(result.Conflicts, name)
		if !entry.IsRegular || entry.IsSymlink {
			result.NonReplaceable = append(result.NonReplaceable, name)
		}
	}
	return result, nil
}

func validateUploadFileNames(fileNames []string) error {
	if len(fileNames) == 0 {
		return fmt.Errorf("%w: No files selected", ErrInvalidFileName)
	}
	seen := make(map[string]struct{}, len(fileNames))
	for _, name := range fileNames {
		switch {
		case name == "", name == ".", name == "..", strings.ContainsRune(name, '\x00'):
			label := name
			if label == "" {
				label = "(empty)"
			}
			return fmt.Errorf("%w: Invalid file name: %s", ErrInvalidFileName, label)
		case strings.ContainsAny(name, `/\\`), filepath.Base(name) != name:
			return fmt.Errorf("%w: File names must not contain a path: %s", ErrInvalidFileName, name)
		}
		if _, duplicate := seen[name]; duplicate {
			return fmt.Errorf("%w: Duplicate file name in upload: %s", ErrInvalidFileName, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func inspectUploadTargets(directory string, fileNames []string) (UploadTargetInspection, error) {
	result := UploadTargetInspection{Conflicts: []string{}, NonReplaceable: []string{}}
	for _, name := range fileNames {
		info, err := os.Lstat(filepath.Join(directory, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return UploadTargetInspection{}, err
		}
		result.Conflicts = append(result.Conflicts, name)
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			result.NonReplaceable = append(result.NonReplaceable, name)
		}
	}
	return result, nil
}

func stringSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}
