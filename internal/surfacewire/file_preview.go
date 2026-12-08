package surfacewire

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"

	"github.com/cat3399/pi-go/internal/application"
)

const (
	TextPreviewMaxBytes     int64 = 5 * 1024 * 1024
	ImagePreviewMaxBytes    int64 = 10 * 1024 * 1024
	DOCXPreviewMaxBytes     int64 = 10 * 1024 * 1024
	EmbeddedPreviewMaxBytes int64 = 32 * 1024 * 1024
)

var ErrPreviewTooLarge = errors.New("file too large for preview")

type FilePreview struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	MIMEType  string `json:"mimeType"`
	Language  string `json:"language"`
	Size      int64  `json:"size"`
	Content   string `json:"content,omitempty"`
	SourceURL string `json:"sourceUrl,omitempty"`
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

func FileExtension(path string) string {
	base := strings.ToLower(filepath.Base(path))
	return strings.TrimPrefix(filepath.Ext(base), ".")
}

func FileLanguage(path string) string {
	base := strings.ToLower(filepath.Base(path))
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
	if api == nil {
		return FilePreview{}, errors.New("application API is required")
	}
	resource, err := api.ResolveFile(ctx, requested, "")
	if err != nil {
		return FilePreview{}, err
	}
	if !resource.IsFile {
		return FilePreview{}, application.ErrNotFile
	}

	preview := FilePreview{
		Path: resource.Path, Name: resource.Name, Language: FileLanguage(resource.Path),
		MIMEType: FileMIME(resource.Path), Size: resource.Size,
	}
	switch {
	case FileExtension(resource.Path) == "docx":
		if resource.Size > DOCXPreviewMaxBytes {
			return FilePreview{}, errors.New("DOCX too large for preview (>10MB)")
		}
		preview.Kind = "docx"
		preview.Content, err = RenderDOCXPreview(resource.Path, resource.Name)
		return preview, err
	case DocumentMIME(resource.Path) == "application/pdf":
		preview.Kind = "pdf"
		preview.SourceURL, err = previewDataURL(resource.Path, preview.MIMEType, EmbeddedPreviewMaxBytes)
		return preview, err
	case ImageMIME(resource.Path) != "":
		preview.Kind = "image"
		preview.SourceURL, err = previewDataURL(resource.Path, preview.MIMEType, ImagePreviewMaxBytes)
		return preview, err
	case AudioMIME(resource.Path) != "":
		preview.Kind = "audio"
		preview.SourceURL, err = previewDataURL(resource.Path, preview.MIMEType, EmbeddedPreviewMaxBytes)
		return preview, err
	default:
		preview.Kind = "text"
		preview.MIMEType = "text/plain"
		data, readErr := ReadTextPreview(resource.Path)
		if readErr != nil {
			return FilePreview{}, readErr
		}
		preview.Content = string(data)
		preview.Size = int64(len(data))
		return preview, nil
	}
}

// ReadTextPreview applies the same byte limit to HTTP and native previews,
// including files that grow between metadata lookup and the actual read.
func ReadTextPreview(path string) ([]byte, error) {
	return readPreviewBytes(path, TextPreviewMaxBytes)
}

func previewDataURL(path, mimeType string, limit int64) (string, error) {
	data, err := readPreviewBytes(path, limit)
	if err != nil {
		return "", err
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func readPreviewBytes(path string, limit int64) ([]byte, error) {
	handle, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	data, err := io.ReadAll(io.LimitReader(handle, limit+1))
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
