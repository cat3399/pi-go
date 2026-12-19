package surfacewire

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"path/filepath"
	"strings"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
)

const (
	TextPreviewMaxBytes     int64 = 5 * 1024 * 1024
	ImagePreviewMaxBytes    int64 = 10 * 1024 * 1024
	DOCXPreviewMaxBytes     int64 = 10 * 1024 * 1024
	EmbeddedPreviewMaxBytes int64 = 32 * 1024 * 1024
)

var ErrPreviewTooLarge = errors.New("file too large for preview")

type FilePreview struct {
	EnvironmentID string `json:"environmentId,omitempty"`
	Path          string `json:"path"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	MIMEType      string `json:"mimeType"`
	Language      string `json:"language"`
	Size          int64  `json:"size"`
	Content       string `json:"content,omitempty"`
	SourceURL     string `json:"sourceUrl,omitempty"`
}

var fileLanguageByExtension = map[string]string{
	"ts": "typescript", "tsx": "typescript", "js": "javascript", "jsx": "javascript",
	"mjs": "javascript", "cjs": "javascript", "py": "python", "rb": "ruby",
	"go": "go", "rs": "rust", "java": "java", "kt": "kotlin", "swift": "swift",
	"c": "c", "cpp": "cpp", "h": "c", "hpp": "cpp", "cs": "csharp",
	"html": "html", "htm": "html", "css": "css", "scss": "css", "less": "css",
	"json": "json", "jsonl": "json", "yaml": "yaml", "yml": "yaml",
	"toml": "toml", "xml": "xml", "md": "markdown", "mdx": "markdown",
	"sh": "bash", "bash": "bash", "zsh": "bash", "fish": "bash",
	"sql": "sql", "graphql": "graphql", "gql": "graphql",
	"dockerfile": "dockerfile", "tf": "hcl", "hcl": "hcl",
	"env": "bash", "gitignore": "bash", "txt": "text", "pdf": "pdf", "docx": "word",
}

var imageMIMEByExtension = map[string]string{
	"png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg", "gif": "image/gif",
	"webp": "image/webp", "svg": "image/svg+xml", "bmp": "image/bmp", "ico": "image/x-icon", "avif": "image/avif",
}

var audioMIMEByExtension = map[string]string{
	"mp3": "audio/mpeg", "wav": "audio/wav", "ogg": "audio/ogg", "oga": "audio/ogg",
	"opus": "audio/ogg", "m4a": "audio/mp4", "aac": "audio/aac", "flac": "audio/flac",
	"weba": "audio/webm", "webm": "audio/webm",
}

var documentMIMEByExtension = map[string]string{
	"pdf":  "application/pdf",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
}

var downloadMIMEByExtension = map[string]string{
	"txt":   "text/plain; charset=utf-8",
	"log":   "text/plain; charset=utf-8",
	"md":    "text/markdown; charset=utf-8",
	"mdx":   "text/markdown; charset=utf-8",
	"csv":   "text/csv; charset=utf-8",
	"tsv":   "text/tab-separated-values; charset=utf-8",
	"json":  "application/json; charset=utf-8",
	"jsonl": "application/x-ndjson; charset=utf-8",
	"xml":   "application/xml; charset=utf-8",
	"html":  "text/html; charset=utf-8",
	"htm":   "text/html; charset=utf-8",
	"css":   "text/css; charset=utf-8",
	"js":    "text/javascript; charset=utf-8",
	"mjs":   "text/javascript; charset=utf-8",
	"cjs":   "text/javascript; charset=utf-8",
	"yaml":  "text/yaml; charset=utf-8",
	"yml":   "text/yaml; charset=utf-8",
	"toml":  "application/toml; charset=utf-8",
	"zip":   "application/zip",
	"gz":    "application/gzip",
	"tar":   "application/x-tar",
	"7z":    "application/x-7z-compressed",
	"rar":   "application/vnd.rar",
	"mp4":   "video/mp4",
	"mov":   "video/quicktime",
	"mkv":   "video/x-matroska",
	"doc":   "application/msword",
	"xls":   "application/vnd.ms-excel",
	"xlsx":  "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"ppt":   "application/vnd.ms-powerpoint",
	"pptx":  "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"apk":   "application/vnd.android.package-archive",
}

func fileBaseName(p string) string {
	trimmed := strings.TrimRight(p, `/\`)
	if trimmed == "" {
		return filepath.Base(p)
	}
	if idx := strings.LastIndexAny(trimmed, `/\`); idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

func FileExtension(path string) string {
	base := strings.ToLower(fileBaseName(path))
	return strings.TrimPrefix(filepath.Ext(base), ".")
}

func FileLanguage(path string) string {
	base := strings.ToLower(fileBaseName(path))
	if base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") {
		return "dockerfile"
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return "bash"
	}
	if base == "makefile" || base == "gnumakefile" {
		return "makefile"
	}
	if language := fileLanguageByExtension[FileExtension(path)]; language != "" {
		return language
	}
	return "text"
}

func ImageMIME(path string) string { return imageMIMEByExtension[FileExtension(path)] }

func AudioMIME(path string) string { return audioMIMEByExtension[FileExtension(path)] }

func DocumentMIME(path string) string { return documentMIMEByExtension[FileExtension(path)] }

func FileMIME(path string) string {
	if value := ImageMIME(path); value != "" {
		return value
	}
	if value := AudioMIME(path); value != "" {
		return value
	}
	if value := DocumentMIME(path); value != "" {
		return value
	}
	ext := FileExtension(path)
	if value := downloadMIMEByExtension[ext]; value != "" {
		return value
	}
	if _, isCode := fileLanguageByExtension[ext]; isCode {
		return "text/plain; charset=utf-8"
	}
	if ext != "" {
		if value := mime.TypeByExtension("." + ext); value != "" {
			return value
		}
	}
	return "application/octet-stream"
}

func PreviewFile(ctx context.Context, api application.API, requested string) (FilePreview, error) {
	return PreviewFileInEnv(ctx, api, env.LocalID, requested)
}

// PreviewFileInEnv previews a file on envID by streaming via api.OpenFileInEnv
// without ever opening host paths directly.
func PreviewFileInEnv(ctx context.Context, api application.API, envID, requested string) (FilePreview, error) {
	if api == nil {
		return FilePreview{}, errors.New("application API is required")
	}
	normEnv := env.NormalizeID(envID)
	reader, resource, err := api.OpenFileInEnv(ctx, normEnv, requested)
	if err != nil {
		return FilePreview{}, err
	}
	defer reader.Close()
	if !resource.IsFile {
		return FilePreview{}, application.ErrNotFile
	}

	preview := FilePreview{
		EnvironmentID: normEnv,
		Path:          resource.Path, Name: resource.Name, Language: FileLanguage(resource.Path),
		MIMEType: FileMIME(resource.Path), Size: resource.Size,
	}
	switch {
	case FileExtension(resource.Path) == "docx":
		if resource.Size > DOCXPreviewMaxBytes {
			return FilePreview{}, errors.New("DOCX too large for preview (>10MB)")
		}
		data, readErr := readLimitedPreviewBytes(reader, DOCXPreviewMaxBytes)
		if readErr != nil {
			if errors.Is(readErr, ErrPreviewTooLarge) {
				return FilePreview{}, errors.New("DOCX too large for preview (>10MB)")
			}
			return FilePreview{}, readErr
		}
		preview.Kind = "docx"
		preview.Size = int64(len(data))
		preview.Content, err = RenderDOCXPreviewBytes(data, resource.Name)
		return preview, err
	case DocumentMIME(resource.Path) == "application/pdf":
		preview.Kind = "pdf"
		preview.SourceURL, err = previewDataURLFromReader(reader, preview.MIMEType, EmbeddedPreviewMaxBytes)
		return preview, err
	case ImageMIME(resource.Path) != "":
		preview.Kind = "image"
		preview.SourceURL, err = previewDataURLFromReader(reader, preview.MIMEType, ImagePreviewMaxBytes)
		return preview, err
	case AudioMIME(resource.Path) != "":
		preview.Kind = "audio"
		preview.SourceURL, err = previewDataURLFromReader(reader, preview.MIMEType, EmbeddedPreviewMaxBytes)
		return preview, err
	default:
		preview.Kind = "text"
		preview.MIMEType = "text/plain"
		data, readErr := readLimitedPreviewBytes(reader, TextPreviewMaxBytes)
		if readErr != nil {
			return FilePreview{}, readErr
		}
		preview.Content = string(data)
		preview.Size = int64(len(data))
		return preview, nil
	}
}

func previewDataURLFromReader(r io.Reader, mimeType string, limit int64) (string, error) {
	data, err := readLimitedPreviewBytes(r, limit)
	if err != nil {
		return "", err
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func readLimitedPreviewBytes(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w (>%s)", ErrPreviewTooLarge, formatPreviewLimit(limit))
	}
	return data, nil
}

func formatPreviewLimit(limit int64) string {
	if limit < 1024*1024 {
		return fmt.Sprintf("%d KiB", limit/1024)
	}
	return fmt.Sprintf("%d MiB", limit/(1024*1024))
}
