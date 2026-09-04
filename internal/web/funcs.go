package web

import (
	"encoding/json"
	"fmt"
	"html/template"
	"path/filepath"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/service"
)

// funcs returns the function map available to every template.
func (r *Renderer) funcs() template.FuncMap {
	currentSettings := func() service.Settings {
		if r.settings == nil {
			return service.DefaultSettings()
		}
		return r.settings.Get()
	}
	return template.FuncMap{
		"BaseURL":      func() string { return r.baseURL },
		"AssetVersion": func() string { return r.assetVersion },
		// Limits, SharePolicy, and UploadPolicy are read per render so an administrator's
		// change reaches the next page load without a restart.
		"Limits": func() Limits {
			cfg := currentSettings()
			return Limits{ChunkSize: cfg.ChunkSizeBytes, MaxFileSize: cfg.MaxFileSizeBytes}
		},
		"SharePolicy": func() SharePolicy {
			cfg := currentSettings()
			return SharePolicy{
				LinksEnabled:      cfg.ShareLinksEnabled,
				RequirePassword:   cfg.ShareRequirePassword,
				MaxExpiryDays:     cfg.ShareMaxExpiryDays,
				DefaultExpiryDays: cfg.ShareDefaultExpiryDays,
				AllowUploadLinks:  cfg.ShareAllowUploadLinks,
			}
		},
		"UploadPolicy": func() service.UploadPolicy {
			if r.settings == nil {
				cfg := currentSettings()
				return service.UploadPolicy{
					AllowedExtensions:       append([]string(nil), cfg.AllowedFileExtensions...),
					AllowExtensionlessFiles: cfg.AllowExtensionlessFiles,
				}
			}
			return r.settings.UploadPolicy()
		},

		// Icon renders a reference into the sprite at /static/icons.svg.
		"Icon": func(name string) template.HTML {
			return template.HTML(fmt.Sprintf(
				`<svg class="icon" aria-hidden="true"><use href="/static/icons.svg#icon-%s"></use></svg>`,
				template.HTMLEscapeString(name),
			))
		},

		// IsNav marks the sidebar/topnav item matching the current page.
		"IsNav": func(current, id string) template.HTMLAttr {
			if current == id {
				return template.HTMLAttr(` aria-current="page"`)
			}
			return ""
		},

		// IsNavSection marks a nav item whose page has pages inside it.
		//
		// IsNav matches exactly, which is right for a leaf: /admin/users is
		// either where you are or it is not. But Settings is now a section —
		// "admin.settings.mail" is inside "admin.settings" — and an exact match
		// would leave the Settings tab unlit on every page it leads to, so the
		// row above would say you were nowhere.
		"IsNavSection": func(current, section string) template.HTMLAttr {
			if current == section || strings.HasPrefix(current, section+".") {
				return template.HTMLAttr(` aria-current="page"`)
			}
			return ""
		},

		// ToJSON emits a value for consumption by Alpine attributes.
		"ToJSON": func(v any) template.JS {
			b, err := json.Marshal(v)
			if err != nil {
				return template.JS("null")
			}
			return template.JS(b)
		},

		"FormatBytes":  FormatBytes,
		"NiceDate":     NiceDate,
		"NiceDateTime": NiceDateTime,
		"SortDate":     SortDate,
		"TimeAgo":      TimeAgo,
		"TimeUntil":    TimeUntil,
		"FileKind":     FileKind,
		"FileKindIcon": FileKindIcon,
		"Initials":     Initials,
		"Pluralize":    Pluralize,
		"HasPrefix":    strings.HasPrefix,
		"Title":        TitleCase,
		"Add":          func(a, b int) int { return a + b },
		"Sub":          func(a, b int) int { return a - b },
		"Default":      Default,

		// Dict builds a map so a partial can take named parameters:
		//   {{ template "entry-row" dict "Root" . "File" $f }}
		"dict": Dict,
	}
}

// Dict builds a map from alternating key/value arguments.
func Dict(values ...any) (map[string]any, error) {
	if len(values)%2 != 0 {
		return nil, fmt.Errorf("dict requires an even number of arguments, got %d", len(values))
	}

	out := make(map[string]any, len(values)/2)
	for i := 0; i < len(values); i += 2 {
		key, ok := values[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict key at position %d is not a string", i)
		}
		out[key] = values[i+1]
	}

	return out, nil
}

// Default returns fallback when value is empty.
func Default(fallback, value string) string {
	if value == "" {
		return fallback
	}
	return value
}

// FormatBytes renders a byte count in binary units. Kept in sync with
// formatBytes() in ui/src/js/utils.js so server- and client-rendered sizes
// match.
func FormatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}

	units := []string{"KB", "MB", "GB", "TB", "PB"}
	size := float64(n) / 1024
	i := 0
	for size >= 1024 && i < len(units)-1 {
		size /= 1024
		i++
	}

	if size >= 10 || size == float64(int64(size)) {
		return fmt.Sprintf("%.0f %s", size, units[i])
	}

	return fmt.Sprintf("%.1f %s", size, units[i])
}

// NiceDate formats a date for list columns. Accepts time.Time or *time.Time.
func NiceDate(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}
	return t.Format("02 Jan 2006")
}

// SortDate renders a timestamp for a sort key rather than for reading: RFC3339
// in UTC, which orders correctly as a plain string, so the table component can
// compare two of them without parsing dates.
//
// A missing or zero time gives "", which the comparator treats as absent and
// keeps at the bottom in both directions. That is what puts "never signed in"
// below everyone who has.
func SortDate(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// NiceDateTime formats a timestamp for detail views.
func NiceDateTime(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}
	return t.Format("02 Jan 2006, 15:04")
}

// TimeAgo renders a coarse relative time ("3 hours ago"). Falls back to an
// absolute date beyond a month, where relative phrasing stops being useful.
func TimeAgo(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}

	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return Pluralize(int(d.Minutes()), "minute", "minutes") + " ago"
	case d < 24*time.Hour:
		return Pluralize(int(d.Hours()), "hour", "hours") + " ago"
	case d < 30*24*time.Hour:
		return Pluralize(int(d.Hours()/24), "day", "days") + " ago"
	default:
		return t.Format("02 Jan 2006")
	}
}

// TimeUntil renders a coarse time remaining ("in 3 days"). Past moments read
// as "any moment now": the reaper runs on a schedule, so an expired file may
// still be listed for a short while.
func TimeUntil(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}

	d := time.Until(t)
	switch {
	case d <= 0:
		return "any moment now"
	case d < time.Hour:
		return "in " + Pluralize(int(d.Minutes()), "minute", "minutes")
	case d < 24*time.Hour:
		return "in " + Pluralize(int(d.Hours()), "hour", "hours")
	case d < 30*24*time.Hour:
		return "in " + Pluralize(int(d.Hours()/24), "day", "days")
	default:
		return "on " + t.Format("02 Jan 2006")
	}
}

// Pluralize returns "1 file" / "3 files".
func Pluralize(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func asTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, !t.IsZero()
	case *time.Time:
		if t == nil {
			return time.Time{}, false
		}
		return *t, !t.IsZero()
	default:
		return time.Time{}, false
	}
}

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

// TitleCase uppercases the first letter of each word. Used for the ASCII
// role and status enums ("editor" -> "Editor"), not for user-supplied text.
func TitleCase(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		r := []rune(f)
		fields[i] = strings.ToUpper(string(r[0:1])) + string(r[1:])
	}
	return strings.Join(fields, " ")
}

// Initials returns up to two uppercase initials for an avatar fallback.
func Initials(name string) string {
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return "?"
	}

	out := string([]rune(fields[0])[0:1])
	if len(fields) > 1 {
		out += string([]rune(fields[len(fields)-1])[0:1])
	}

	return strings.ToUpper(out)
}
