package web

import (
	"encoding/json"
	"fmt"
	"html/template"
	"path/filepath"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/service"
)

// funcs returns the function map available to every template.
func (r *Renderer) funcs() template.FuncMap {
	return template.FuncMap{
		"BaseURL":      func() string { return r.baseURL },
		"AssetVersion": func() string { return r.assetVersion },
		// Limits, SharePolicy, and UploadPolicy are read per render so an administrator's
		// change reaches the next page load without a restart.
		"Limits": func() Limits {
			cfg := r.settings.Get()
			return Limits{ChunkSize: cfg.ChunkSizeBytes, MaxFileSize: cfg.MaxFileSizeBytes}
		},
		"SharePolicy": func() SharePolicy {
			cfg := r.settings.Get()
			return SharePolicy{
				LinksEnabled:      cfg.ShareLinksEnabled,
				RequirePassword:   cfg.ShareRequirePassword,
				MaxExpiryDays:     cfg.ShareMaxExpiryDays,
				DefaultExpiryDays: cfg.ShareDefaultExpiryDays,
				AllowUploadLinks:  cfg.ShareAllowUploadLinks,
			}
		},
		"UploadPolicy": r.settings.UploadPolicy,
		"UploadAccept": func(p service.UploadPolicy) string { return strings.Join(p.AllowedExtensions, ",") },
		"UploadHint":   uploadHint,
		"RoleValue":    roleValue,
		"DefaultRole":  defaultRole,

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
		"FileKind":     listing.FileKind,
		"FileKindIcon": listing.FileKindIcon,
		"PreviewKind":  listing.PreviewKind,
		"PreviewMeta":  previewMeta,
		"Initials":     Initials,
		"Pluralize":    Pluralize,
		"Title":        TitleCase,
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

func uploadHint(p service.UploadPolicy) string {
	if len(p.AllowedExtensions) == 0 {
		return ""
	}
	visible := p.AllowedExtensions[:min(len(p.AllowedExtensions), 8)]
	names := make([]string, 0, len(visible))
	for _, ext := range visible {
		names = append(names, strings.ToUpper(strings.TrimPrefix(ext, ".")))
	}
	message := "Allowed file types: " + strings.Join(names, ", ")
	if remaining := len(p.AllowedExtensions) - len(visible); remaining > 0 {
		message += fmt.Sprintf(" and %d more", remaining)
	}
	return message
}

func previewMeta(entry listing.Entry) string {
	fileType := entry.MimeType
	if fileType == "" {
		fileType = strings.ToLower(filepath.Ext(entry.Name))
		if fileType == "" {
			fileType = "unknown type"
		}
	}
	parts := []string{FormatBytes(entry.Size), fileType}
	if modified := NiceDateTime(entry.Modified); modified != "" {
		parts = append(parts, modified)
	}
	return strings.Join(parts, " · ")
}
