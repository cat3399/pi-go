package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/surfacewire"
	"github.com/fsnotify/fsnotify"
)

const (
	imagePreviewMaxBytes  = surfacewire.ImagePreviewMaxBytes
	docxPreviewMaxBytes   = surfacewire.DOCXPreviewMaxBytes
	maxUploadFileBytes    = application.MaxUploadFileBytes
	maxUploadTotalBytes   = application.MaxUploadTotalBytes
	maxUploadRequestBytes = maxUploadTotalBytes + 1024*1024
)

var remoteFileWatchPollInterval = 2 * time.Second

var fileRequestTypes = map[string]struct{}{
	"list": {}, "read": {}, "download": {}, "meta": {}, "preview": {}, "embedded-preview": {}, "watch": {},
}

var byteRangePattern = regexp.MustCompile(`^bytes=(\d*)-(\d*)$`)

func handleFileGet(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		filePath, err := filePathFromRequest(request, envID)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		requestType := request.URL.Query().Get("type")
		if requestType == "" {
			requestType = "list"
		}
		if _, valid := fileRequestTypes[requestType]; !valid {
			writeAPIError(writer, http.StatusBadRequest, errors.New("Invalid file request type"))
			return
		}
		if requestType == "list" {
			var result application.FileList
			if envID == env.LocalID {
				result, err = api.ListFiles(request.Context(), filePath)
			} else {
				result, err = api.ListFilesInEnv(request.Context(), envID, filePath)
			}
			if err != nil {
				writeFileError(writer, err)
				return
			}
			writeJSON(writer, http.StatusOK, map[string]any{"entries": result.Entries, "path": result.Path})
			return
		}
		if requestType == "embedded-preview" {
			preview, err := surfacewire.PreviewFileInEnv(request.Context(), api, envID, filePath)
			if err != nil {
				writeFileError(writer, err)
				return
			}
			writer.Header().Set("Cache-Control", "no-store")
			writeJSON(writer, http.StatusOK, preview)
			return
		}
		switch requestType {
		case "read":
			reader, resource, err := api.OpenFileInEnv(request.Context(), envID, filePath)
			if err != nil {
				writeFileError(writer, err)
				return
			}
			defer reader.Close()
			if !resource.IsFile {
				writeAPIError(writer, http.StatusBadRequest, errors.New("Not a file"))
				return
			}
			handleFileRead(writer, request, reader, resource)
		case "download":
			reader, resource, err := api.OpenFileInEnv(request.Context(), envID, filePath)
			if err != nil {
				writeFileError(writer, err)
				return
			}
			defer reader.Close()
			if !resource.IsFile {
				writeAPIError(writer, http.StatusBadRequest, errors.New("Not a file"))
				return
			}
			streamOpenedFileResponse(writer, request, reader, resource, fileMIME(resource.Path), true)
		case "meta", "preview", "watch":
			resource, err := resolveFileInEnv(request.Context(), api, envID, filePath, request.URL.Query().Get("sessionId"))
			if err != nil {
				writeFileError(writer, err)
				return
			}
			if !resource.IsFile {
				writeAPIError(writer, http.StatusBadRequest, errors.New("Not a file"))
				return
			}
			switch requestType {
			case "meta":
				previewKind := any(nil)
				if extension := fileExtension(resource.Path); extension == "pdf" || extension == "docx" {
					previewKind = extension
				}
				mimeType := fileMIME(resource.Path)
				if mimeType == "application/octet-stream" {
					mimeType = "text/plain"
				}
				writeJSON(writer, http.StatusOK, map[string]any{
					"size": resource.Size, "language": fileLanguage(resource.Path), "mime": mimeType, "previewKind": previewKind,
				})
			case "preview":
				handleDocumentPreview(writer, request, api, envID, resource)
			case "watch":
				handleFileWatch(writer, request, api, envID, resource)
			}
		}
	}
}

func resolveFileInEnv(ctx context.Context, api application.API, envID, filePath, sessionID string) (application.FileResource, error) {
	if envID == env.LocalID {
		return api.ResolveFile(ctx, filePath, sessionID)
	}
	return api.ResolveFileInEnv(ctx, envID, filePath, sessionID)
}

func handleFileDelete(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		filePath, err := filePathFromRequest(request, envID)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		if envID == env.LocalID {
			err = api.DeleteFile(request.Context(), filePath)
		} else {
			err = api.DeleteFileInEnv(request.Context(), envID, filePath)
		}
		if err != nil {
			writeFileDeleteError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
	}
}

func handleFileRead(writer http.ResponseWriter, request *http.Request, reader io.ReadCloser, resource application.FileResource) {
	if mimeType := imageMIME(resource.Path); mimeType != "" {
		if resource.Size > imagePreviewMaxBytes {
			writeAPIError(writer, http.StatusRequestEntityTooLarge, errors.New("Image too large (>10MB)"))
			return
		}
		streamOpenedFileResponse(writer, request, reader, resource, mimeType, false)
		return
	}
	if mimeType := audioMIME(resource.Path); mimeType != "" {
		streamOpenedFileResponse(writer, request, reader, resource, mimeType, false)
		return
	}
	if mimeType := documentMIME(resource.Path); mimeType != "" {
		streamOpenedFileResponse(writer, request, reader, resource, mimeType, false)
		return
	}
	content, err := readLimitedPreviewBytes(reader, surfacewire.TextPreviewMaxBytes)
	if err != nil {
		writeFileError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"content": string(content), "language": fileLanguage(resource.Path), "size": len(content),
	})
}

func streamOpenedFileResponse(writer http.ResponseWriter, request *http.Request, reader io.ReadCloser, resource application.FileResource, contentType string, asDownload bool) {
	size := resource.Size
	if file, ok := reader.(*os.File); ok {
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			if err == nil {
				err = application.ErrNotFile
			}
			writeFileError(writer, err)
			return
		}
		size = info.Size()
	}
	disposition := "inline"
	if asDownload {
		disposition = "attachment"
	}
	writer.Header().Set("Content-Type", contentType)
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.Header().Set("Content-Disposition", contentDisposition(disposition, resource.Name))

	seeker, seekable := reader.(io.ReadSeeker)
	if !seekable {
		writer.WriteHeader(http.StatusOK)
		if request.Method != http.MethodHead {
			_, _ = io.Copy(writer, reader)
		}
		return
	}

	writer.Header().Set("Accept-Ranges", "bytes")
	rangeHeader := request.Header.Get("Range")
	if rangeHeader == "" {
		writer.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		writer.WriteHeader(http.StatusOK)
		if request.Method != http.MethodHead {
			_, _ = io.Copy(writer, reader)
		}
		return
	}
	start, end, valid := parseByteRange(rangeHeader, size)
	if !valid {
		writer.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		writer.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	length := end - start + 1
	writer.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	writer.WriteHeader(http.StatusPartialContent)
	if request.Method == http.MethodHead {
		return
	}
	if _, err := seeker.Seek(start, io.SeekStart); err == nil {
		_, _ = io.CopyN(writer, seeker, length)
	}
}

func readLimitedPreviewBytes(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w (>%s)", surfacewire.ErrPreviewTooLarge, formatPreviewLimit(limit))
	}
	return data, nil
}

func formatPreviewLimit(limit int64) string {
	if limit < 1024*1024 {
		return fmt.Sprintf("%d KiB", limit/1024)
	}
	return fmt.Sprintf("%d MiB", limit/(1024*1024))
}

func parseByteRange(value string, size int64) (int64, int64, bool) {
	match := byteRangePattern.FindStringSubmatch(value)
	if match == nil {
		return 0, 0, false
	}
	start, end := int64(0), size-1
	var err error
	if match[1] != "" {
		start, err = strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return 0, 0, false
		}
	}
	if match[2] != "" {
		end, err = strconv.ParseInt(match[2], 10, 64)
		if err != nil {
			return 0, 0, false
		}
	}
	if match[1] == "" && match[2] != "" {
		suffixLength := end
		start = max(size-suffixLength, 0)
		end = size - 1
	}
	if start < 0 || end < start || start >= size {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

func handleDocumentPreview(writer http.ResponseWriter, request *http.Request, api application.API, envID string, resource application.FileResource) {
	if fileExtension(resource.Path) != "docx" {
		writeAPIError(writer, http.StatusBadRequest, errors.New("Preview not available for this file type"))
		return
	}
	if resource.Size > docxPreviewMaxBytes {
		writeAPIError(writer, http.StatusRequestEntityTooLarge, errors.New("DOCX too large for preview (>10MB)"))
		return
	}
	reader, opened, err := api.OpenFileInEnv(request.Context(), envID, resource.Path)
	if err != nil {
		writeFileError(writer, err)
		return
	}
	defer reader.Close()
	if !opened.IsFile {
		writeAPIError(writer, http.StatusBadRequest, errors.New("Not a file"))
		return
	}
	data, err := readLimitedPreviewBytes(reader, docxPreviewMaxBytes)
	if err != nil {
		if errors.Is(err, surfacewire.ErrPreviewTooLarge) {
			writeAPIError(writer, http.StatusRequestEntityTooLarge, errors.New("DOCX too large for preview (>10MB)"))
			return
		}
		writeFileError(writer, err)
		return
	}
	html, err := renderDOCXPreviewBytes(data, opened.Name)
	if err != nil {
		writeAPIError(writer, http.StatusInternalServerError, err)
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(writer, html)
}

func handleFileWatch(writer http.ResponseWriter, request *http.Request, api application.API, envID string, resource application.FileResource) {
	flusher, ok := writer.(http.Flusher)
	if !ok {
		writeAPIError(writer, http.StatusInternalServerError, errors.New("streaming is unavailable"))
		return
	}
	if envID != env.LocalID {
		handleRemoteFileWatch(writer, request, flusher, api, envID, resource)
		return
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		writeAPIError(writer, http.StatusInternalServerError, err)
		return
	}
	defer watcher.Close()
	if err := watcher.Add(resource.Path); err != nil {
		writeAPIError(writer, http.StatusInternalServerError, errors.New("Failed to watch file"))
		return
	}
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("Cache-Control", "no-cache, no-transform")
	writer.Header().Set("Connection", "keep-alive")
	writer.Header().Set("X-Accel-Buffering", "no")
	writeNamedSSE(writer, "connected", map[string]any{"filePath": resource.Path})
	flusher.Flush()
	lastModified, lastSize := resource.Modified, resource.Size
	for {
		select {
		case <-request.Context().Done():
			return
		case _, open := <-watcher.Errors:
			if !open {
				return
			}
			return
		case _, open := <-watcher.Events:
			if !open {
				return
			}
			current, statErr := api.ResolveFile(request.Context(), resource.Path, "")
			if statErr != nil {
				writeNamedSSE(writer, "change", map[string]any{"mtime": isoTime(time.Now()), "size": 0})
				flusher.Flush()
				continue
			}
			if current.Modified.Equal(lastModified) && current.Size == lastSize {
				continue
			}
			lastModified, lastSize = current.Modified, current.Size
			writeNamedSSE(writer, "change", map[string]any{"mtime": isoTime(lastModified), "size": lastSize})
			flusher.Flush()
		}
	}
}

func handleRemoteFileWatch(writer http.ResponseWriter, request *http.Request, flusher http.Flusher, api application.API, envID string, resource application.FileResource) {
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("Cache-Control", "no-cache, no-transform")
	writer.Header().Set("Connection", "keep-alive")
	writer.Header().Set("X-Accel-Buffering", "no")
	writeNamedSSE(writer, "connected", map[string]any{"filePath": resource.Path})
	flusher.Flush()

	interval := remoteFileWatchPollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastModified, lastSize := resource.Modified, resource.Size
	lastExisted := true
	for {
		select {
		case <-request.Context().Done():
			return
		case <-ticker.C:
			current, statErr := api.ResolveFileInEnv(request.Context(), envID, resource.Path, "")
			if statErr != nil {
				if errors.Is(statErr, os.ErrNotExist) {
					if lastExisted {
						lastExisted = false
						lastModified = time.Time{}
						lastSize = 0
						writeNamedSSE(writer, "change", map[string]any{"mtime": isoTime(time.Now()), "size": 0})
						flusher.Flush()
					}
					continue
				}
				if request.Context().Err() != nil {
					return
				}
				continue
			}
			if !lastExisted || !current.Modified.Equal(lastModified) || current.Size != lastSize {
				lastExisted = true
				lastModified, lastSize = current.Modified, current.Size
				writeNamedSSE(writer, "change", map[string]any{"mtime": isoTime(lastModified), "size": lastSize})
				flusher.Flush()
			}
		}
	}
}

func writeNamedSSE(writer io.Writer, event string, value any) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event, encoded)
}

func handleFileUpload(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		directory, err := filePathFromRequest(request, envID)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		requestType := request.URL.Query().Get("type")
		if requestType == "" {
			requestType = "upload"
		}
		if requestType == "upload-check" {
			handleUploadCheck(writer, request, api, envID, directory)
			return
		}
		if requestType != "upload" {
			writeAPIError(writer, http.StatusBadRequest, errors.New("Invalid upload request type"))
			return
		}
		strategy := application.UploadConflictStrategy(request.URL.Query().Get("conflict"))
		if strategy == "" {
			strategy = application.UploadConflictError
		}
		if strategy != application.UploadConflictError && strategy != application.UploadConflictOverwrite && strategy != application.UploadConflictSkip {
			writeAPIError(writer, http.StatusBadRequest, errors.New("Invalid conflict strategy"))
			return
		}
		files, ok := readMultipartUploads(writer, request)
		if !ok {
			return
		}
		var result application.UploadResult
		if envID == env.LocalID {
			result, err = api.SaveUploads(request.Context(), directory, files, strategy)
		} else {
			result, err = api.SaveUploadsInEnv(request.Context(), envID, directory, files, strategy)
		}
		if errors.Is(err, application.ErrUploadConflict) {
			writeJSON(writer, http.StatusConflict, map[string]any{
				"error": "One or more files already exist", "conflicts": result.Inspection.Conflicts, "nonReplaceable": result.Inspection.NonReplaceable,
			})
			return
		}
		if err != nil {
			writeUploadError(writer, err)
			return
		}
		status := http.StatusOK
		if len(result.Errors) != 0 {
			status = http.StatusMultiStatus
		}
		writeJSON(writer, status, map[string]any{"uploaded": result.Uploaded, "skipped": result.Skipped, "errors": result.Errors})
	}
}

func handleUploadCheck(writer http.ResponseWriter, request *http.Request, api application.API, envID, directory string) {
	body, err := readRequestBody(writer, request)
	if err != nil {
		writeRequestBodyError(writer, err)
		return
	}
	var input struct {
		FileNames []string `json:"fileNames"`
	}
	if err := json.Unmarshal(body, &input); err != nil || input.FileNames == nil {
		writeAPIError(writer, http.StatusBadRequest, errors.New("fileNames must be an array of strings"))
		return
	}
	var inspection application.UploadTargetInspection
	if envID == env.LocalID {
		inspection, err = api.InspectUploadTargets(request.Context(), directory, input.FileNames)
	} else {
		inspection, err = api.InspectUploadTargetsInEnv(request.Context(), envID, directory, input.FileNames)
	}
	if err != nil {
		writeUploadError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, inspection)
}

func readMultipartUploads(writer http.ResponseWriter, request *http.Request) ([]application.UploadFile, bool) {
	request.Body = http.MaxBytesReader(writer, request.Body, maxUploadRequestBytes)
	if err := request.ParseMultipartForm(32 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || strings.Contains(err.Error(), "request body too large") {
			writeAPIError(writer, http.StatusRequestEntityTooLarge, errors.New("Uploads must total 100MB or less"))
		} else {
			writeAPIError(writer, http.StatusBadRequest, err)
		}
		return nil, false
	}
	if request.MultipartForm != nil {
		defer request.MultipartForm.RemoveAll()
	}
	if request.MultipartForm == nil {
		writeAPIError(writer, http.StatusBadRequest, errors.New("multipart form is required"))
		return nil, false
	}
	headers := request.MultipartForm.File["files"]
	var total int64
	for _, header := range headers {
		if header.Size > maxUploadFileBytes {
			writeAPIError(writer, http.StatusRequestEntityTooLarge, errors.New("Each upload must be 25MB or smaller"))
			return nil, false
		}
		total += header.Size
	}
	if total > maxUploadTotalBytes {
		writeAPIError(writer, http.StatusRequestEntityTooLarge, errors.New("Uploads must total 100MB or less"))
		return nil, false
	}
	files := make([]application.UploadFile, 0, len(headers))
	for _, header := range headers {
		data, err := readMultipartFile(header)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return nil, false
		}
		files = append(files, application.UploadFile{Name: header.Filename, Data: data})
	}
	return files, true
}

func readMultipartFile(header *multipart.FileHeader) ([]byte, error) {
	file, err := header.Open()
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxUploadFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxUploadFileBytes {
		return nil, errors.New("Each upload must be 25MB or smaller")
	}
	return data, nil
}

func writeUploadError(writer http.ResponseWriter, err error) {
	if writeEnvironmentErrorIfMatched(writer, err) {
		return
	}
	switch {
	case errors.Is(err, application.ErrResourceAccessDenied):
		writeAPIError(writer, http.StatusForbidden, errors.New("Access denied"))
	case errors.Is(err, os.ErrNotExist):
		writeAPIError(writer, http.StatusNotFound, errors.New("Upload directory not found"))
	case errors.Is(err, application.ErrPathNotDirectory):
		writeAPIError(writer, http.StatusBadRequest, errors.New("Upload target is not a directory"))
	case errors.Is(err, application.ErrInvalidFileName):
		message := strings.TrimPrefix(err.Error(), application.ErrInvalidFileName.Error()+": ")
		writeAPIError(writer, http.StatusBadRequest, errors.New(message))
	default:
		writeAPIError(writer, http.StatusInternalServerError, err)
	}
}

func writeFileDeleteError(writer http.ResponseWriter, err error) {
	if writeEnvironmentErrorIfMatched(writer, err) {
		return
	}
	switch {
	case errors.Is(err, application.ErrResourceAccessDenied):
		writeAPIError(writer, http.StatusForbidden, errors.New("Access denied"))
	case errors.Is(err, os.ErrNotExist):
		writeAPIError(writer, http.StatusNotFound, errors.New("File or directory not found"))
	case errors.Is(err, application.ErrDirectoryNotEmpty):
		writeAPIError(writer, http.StatusConflict, errors.New("Directory is not empty"))
	case errors.Is(err, application.ErrProtectedResourceRoot):
		writeAPIError(writer, http.StatusConflict, errors.New("Workspace roots cannot be deleted"))
	case errors.Is(err, application.ErrInvalidFileName), errors.Is(err, application.ErrPathNotDirectory):
		writeAPIError(writer, http.StatusBadRequest, err)
	default:
		writeAPIError(writer, http.StatusInternalServerError, err)
	}
}

func writeFileError(writer http.ResponseWriter, err error) {
	if writeEnvironmentErrorIfMatched(writer, err) {
		return
	}
	switch {
	case errors.Is(err, surfacewire.ErrPreviewTooLarge):
		writeAPIError(writer, http.StatusRequestEntityTooLarge, err)
	case errors.Is(err, application.ErrResourceAccessDenied):
		writeAPIError(writer, http.StatusForbidden, errors.New("Access denied"))
	case errors.Is(err, os.ErrNotExist):
		writeAPIError(writer, http.StatusNotFound, errors.New("Not found"))
	case errors.Is(err, application.ErrPathNotDirectory):
		writeAPIError(writer, http.StatusBadRequest, errors.New("Not a directory"))
	case errors.Is(err, application.ErrNotFile):
		writeAPIError(writer, http.StatusBadRequest, errors.New("Not a file"))
	default:
		writeAPIError(writer, http.StatusInternalServerError, err)
	}
}

func filePathFromRequest(request *http.Request, envID string) (string, error) {
	if rawWildcard := request.PathValue("path"); rawWildcard != "" {
		return filePathFromWildcardForEnv(rawWildcard, envID), nil
	}
	if queryPath := strings.TrimSpace(request.URL.Query().Get("path")); queryPath != "" {
		return queryPath, nil
	}
	return "", errors.New("path is required")
}

func filePathFromWildcardForEnv(value, envID string) string {
	if env.NormalizeID(envID) == env.LocalID {
		return filePathFromWildcard(value)
	}
	if windowsAbsolutePath.MatchString(value) || strings.HasPrefix(value, `\\`) {
		return value
	}
	slashed := strings.ReplaceAll(value, `\`, "/")
	if windowsAbsolutePath.MatchString(slashed) {
		return slashed
	}
	return "/" + strings.TrimLeft(slashed, "/")
}

func filePathFromWildcard(value string) string {
	value = strings.ReplaceAll(value, "\\", "/")
	if filepath.IsAbs(filepath.FromSlash(value)) || windowsAbsolutePath.MatchString(value) {
		return filepath.FromSlash(value)
	}
	return filepath.FromSlash("/" + strings.TrimLeft(value, "/"))
}

func fileExtension(path string) string {
	return surfacewire.FileExtension(path)
}

func fileLanguage(path string) string {
	return surfacewire.FileLanguage(path)
}

func imageMIME(path string) string    { return surfacewire.ImageMIME(path) }
func audioMIME(path string) string    { return surfacewire.AudioMIME(path) }
func documentMIME(path string) string { return surfacewire.DocumentMIME(path) }

func fileMIME(path string) string {
	return surfacewire.FileMIME(path)
}

func contentDisposition(disposition, fileName string) string {
	var fallback strings.Builder
	for _, character := range fileName {
		if character < 0x20 || character > 0x7e || strings.ContainsRune("\"\\;\r\n", character) {
			fallback.WriteByte('_')
		} else {
			fallback.WriteRune(character)
		}
	}
	if fallback.Len() == 0 {
		fallback.WriteString("download")
	}
	encoded := strings.ReplaceAll(url.QueryEscape(fileName), "+", "%20")
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, disposition, fallback.String(), encoded)
}

func isoTime(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000Z")
}
