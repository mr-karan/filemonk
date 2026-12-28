package web

import (
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/service"
)

func (r *Renderer) funcs() template.FuncMap {
	return template.FuncMap{
		"BaseURL":      func() string { return r.baseURL },
		"AssetVersion": func() string { return r.assetVersion },
		"Version":      func() string { return r.version },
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
		"UploadPolicy":      r.settings.UploadPolicy,
		"MaxFileTTLDays":    func() int { return r.settings.Get().MaxTTLDays },
		"FileExpiryOptions": fileExpiryOptions,
		"SearchOptions":     func(field string) []selectOption { return searchOptions[field] },
		"CanKeepFileExpiry": func(at *time.Time, capDays int) bool {
			return at != nil && (capDays == 0 || !at.After(time.Now().UTC().AddDate(0, 0, capDays)))
		},
		"UploadAccept": func(p service.UploadPolicy) string { return strings.Join(p.AllowedExtensions, ",") },
		"UploadHint":   uploadHint,
		"DefaultRole":  defaultRole,

		"Icon": func(name string) template.HTML {
			return template.HTML(fmt.Sprintf(
				`<svg class="icon" aria-hidden="true"><use href="/static/icons.svg#icon-%s"></use></svg>`,
				template.HTMLEscapeString(name),
			))
		},

		"IsNav": func(current, id string) template.HTMLAttr {
			if current == id {
				return template.HTMLAttr(` aria-current="page"`)
			}
			return ""
		},

		"IsNavSection": func(current, section string) template.HTMLAttr {
			if current == section || strings.HasPrefix(current, section+".") {
				return template.HTMLAttr(` aria-current="page"`)
			}
			return ""
		},

		"ToJSON": func(v any) template.JS {
			b, err := json.Marshal(v)
			if err != nil {
				return template.JS("null")
			}
			return template.JS(b)
		},

		"FormatBytes":  FormatBytes,
		"Count":        Count,
		"Percent":      Percent,
		"QuotaInput":   quotaInput,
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

func Default(fallback, value string) string {
	if value == "" {
		return fallback
	}
	return value
}

type storageQuotaInput struct {
	Value int64
	Unit  string
}

func quotaInput(bytes int64) storageQuotaInput {
	for _, unit := range []storageQuotaInput{{1 << 40, "TiB"}, {1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if bytes >= unit.Value && bytes%unit.Value == 0 {
			return storageQuotaInput{bytes / unit.Value, unit.Unit}
		}
	}
	if bytes == 0 {
		return storageQuotaInput{0, "GiB"}
	}
	return storageQuotaInput{bytes, "B"}
}

// FormatBytes mirrors formatBytes in ui/src/js/utils.js so both displays agree.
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

// Count writes a whole number with separators, and with its noun if given:
//
//	{{ Count .Files "file" "files" }}
func Count(n int64, noun ...string) string {
	digits := strconv.FormatInt(n, 10)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	if len(noun) != 2 {
		return digits
	}
	if n == 1 {
		return digits + " " + noun[0]
	}
	return digits + " " + noun[1]
}

func Percent(p float64) string {
	switch {
	case p <= 0:
		return "0%"
	case p < 0.1:
		return "<0.1%"
	case p < 9.95:
		return strconv.FormatFloat(math.Round(p*10)/10, 'f', -1, 64) + "%"
	default:
		return strconv.FormatFloat(p, 'f', 0, 64) + "%"
	}
}

// NiceDate formats a date for list columns. Accepts time.Time or *time.Time.
func NiceDate(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}
	return t.Format("02 Jan 2006")
}

// SortDate produces UTC keys that the client table can sort lexicographically.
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

func fileExpiryOptions(capDays int) []selectOption {
	options := []selectOption{}
	for _, days := range []int{1, 7, 30, 90, 365} {
		if capDays > 0 && days >= capDays {
			break
		}
		label := Pluralize(days, "day", "days")
		if days == 365 {
			label = "1 year"
		}
		options = append(options, selectOption{Value: fmt.Sprint(days), Label: label})
	}
	if capDays > 0 {
		options = append(options, selectOption{Value: fmt.Sprint(capDays), Label: Pluralize(capDays, "day", "days")})
	}
	return options
}
