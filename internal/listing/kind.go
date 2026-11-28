package listing

import (
	"path/filepath"
	"strings"
)

// codeExts are extensions that read as source rather than plain text, so they
// get the code icon and accent instead of the generic document one.
var codeExts = map[string]bool{
	".go": true, ".js": true, ".ts": true, ".jsx": true, ".tsx": true,
	".py": true, ".rb": true, ".rs": true, ".java": true, ".c": true,
	".h": true, ".cpp": true, ".cs": true, ".php": true, ".sh": true,
	".sql": true, ".html": true, ".css": true, ".json": true, ".yaml": true,
	".yml": true, ".toml": true, ".xml": true, ".huml": true,
}

var archiveExts = map[string]bool{
	".zip": true, ".tar": true, ".gz": true, ".bz2": true, ".xz": true,
	".7z": true, ".rar": true, ".tgz": true,
}

// extKinds classifies by file extension. This is the fallback for the many
// files stored with a generic MIME type — uploads that arrive without a
// usable Content-Type all land as application/octet-stream.
var extKinds = map[string]string{
	".png": "image", ".jpg": "image", ".jpeg": "image", ".gif": "image",
	".webp": "image", ".svg": "image", ".avif": "image", ".bmp": "image",
	".ico": "image", ".heic": "image", ".tif": "image", ".tiff": "image",

	".mp4": "video", ".mov": "video", ".mkv": "video", ".webm": "video",
	".avi": "video", ".m4v": "video",

	".mp3": "audio", ".wav": "audio", ".flac": "audio", ".ogg": "audio",
	".m4a": "audio", ".aac": "audio",

	".pdf": "document", ".doc": "document", ".docx": "document",
	".xls": "document", ".xlsx": "document", ".ppt": "document",
	".pptx": "document", ".txt": "document", ".md": "document",
	".rtf": "document", ".odt": "document", ".csv": "document",
}

// FileKind classifies a file for iconography and colour.
//
// Extension is checked first: it is present and meaningful far more often
// than the stored MIME type, which is whatever the uploading client claimed.
// MIME is the fallback for extensionless or unusual names.
func FileKind(mimeType, name string) string {
	ext := strings.ToLower(filepath.Ext(name))

	switch {
	case archiveExts[ext]:
		return "archive"
	case codeExts[ext]:
		return "code"
	}

	if kind, ok := extKinds[ext]; ok {
		return kind
	}

	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return "image"
	case strings.HasPrefix(mimeType, "video/"):
		return "video"
	case strings.HasPrefix(mimeType, "audio/"):
		return "audio"
	case strings.HasPrefix(mimeType, "text/"),
		strings.Contains(mimeType, "pdf"),
		strings.Contains(mimeType, "document"),
		strings.Contains(mimeType, "spreadsheet"),
		strings.Contains(mimeType, "presentation"):
		return "document"
	case strings.Contains(mimeType, "zip"), strings.Contains(mimeType, "compressed"),
		strings.Contains(mimeType, "tar"):
		return "archive"
	default:
		return "generic"
	}
}

// FileKindIcon maps a kind from FileKind to a sprite icon name.
func FileKindIcon(kind string) string {
	switch kind {
	case "image":
		return "image"
	case "video":
		return "video"
	case "audio":
		return "music"
	case "document":
		return "file-text"
	case "archive":
		return "file-archive"
	case "code":
		return "file-code"
	case "folder":
		return "folder"
	default:
		return "file"
	}
}

var textPreviewExts = map[string]bool{
	"txt":      true,
	"md":       true,
	"markdown": true,
	"log":      true,
	"json":     true,
	"yaml":     true,
	"yml":      true,
	"csv":      true,
	"tsv":      true,
	"toml":     true,
	"ini":      true,
	"conf":     true,
	"cfg":      true,
	"env":      true,
	"xml":      true,
	"html":     true,
	"htm":      true,
	"css":      true,
	"js":       true,
	"mjs":      true,
	"cjs":      true,
	"ts":       true,
	"jsx":      true,
	"tsx":      true,
	"go":       true,
	"py":       true,
	"rb":       true,
	"rs":       true,
	"java":     true,
	"c":        true,
	"h":        true,
	"cpp":      true,
	"hpp":      true,
	"cs":       true,
	"sh":       true,
	"bash":     true,
	"fish":     true,
	"zsh":      true,
	"sql":      true,
	"lua":      true,
	"php":      true,
	"pl":       true,
	"vue":      true,
	"svelte":   true,
	"diff":     true,
	"patch":    true,
	"proto":    true,
	"graphql":  true,
}

var imagePreviewExts = map[string]bool{
	"jpg":  true,
	"jpeg": true,
	"png":  true,
	"gif":  true,
	"webp": true,
	"avif": true,
	"bmp":  true,
}

var videoPreviewExts = map[string]bool{
	"mp4":  true,
	"webm": true,
	"mov":  true,
	"m4v":  true,
	"ogv":  true,
}

var audioPreviewExts = map[string]bool{
	"mp3":  true,
	"wav":  true,
	"ogg":  true,
	"oga":  true,
	"m4a":  true,
	"flac": true,
	"aac":  true,
}

// PreviewKind distinguishes safe renderers from the broader icon categories.
func PreviewKind(name, mime string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if !strings.Contains(name, ".") {
		ext = strings.ToLower(name)
	}
	switch {
	case ext == "svg" || mime == "image/svg+xml":
		return "svg"
	case ext == "md" || ext == "markdown":
		return "markdown"
	case ext == "csv" || ext == "tsv" || ext == "json" || ext == "zip":
		return ext
	case ext == "pdf" || mime == "application/pdf":
		return "pdf"
	case imagePreviewExts[ext] || strings.HasPrefix(mime, "image/"):
		return "image"
	case videoPreviewExts[ext] || strings.HasPrefix(mime, "video/"):
		return "video"
	case audioPreviewExts[ext] || strings.HasPrefix(mime, "audio/"):
		return "audio"
	case textPreviewExts[ext] || strings.HasPrefix(mime, "text/") || mime == "application/json":
		return "text"
	default:
		return "none"
	}
}
