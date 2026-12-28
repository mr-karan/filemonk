package web

import (
	"fmt"
	"maps"
	"net/url"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/mr-karan/filemonk/internal/model"
)

type auditRow struct {
	*model.AuditLog
	Label        string
	ResourceName string
	ResourcePath string
	ResourceURL  string
	ActorName    string
	ActorEmail   string
	ActorURL     string
	ProjectURL   string
	ViaLabel     string
	Browser      string
	Timestamp    string
	Fields       []auditField
}

type auditField struct {
	Label string
	Value string
}

type auditTable struct {
	Rows    []auditRow
	RowHook string
}

func makeAuditTable(entries []*model.AuditLog, canSeeUsers, canBrowse bool, rowHook string) auditTable {
	rows := make([]auditRow, 0, len(entries))
	for _, entry := range entries {
		row := auditRow{
			AuditLog:  entry,
			Label:     model.AuditAction(entry.Action).Label(),
			Timestamp: entry.CreatedAt.UTC().Format(time.RFC3339Nano),
			Browser:   auditUserAgent(entry.UserAgent),
		}
		row.ResourceName, row.ResourcePath = auditResource(entry)
		row.ActorName = auditString(entry.Metadata, "actor_name")
		if row.ActorName == "" {
			row.ActorName = entry.Current.ActorName
		}
		row.ActorEmail = entry.Current.ActorEmail
		if strings.Contains(entry.ActorLabel, "@") {
			row.ActorEmail = entry.ActorLabel
		}
		if canSeeUsers && entry.Current.ActorEmail != "" {
			row.ActorURL = "/admin/users?q=" + url.QueryEscape(entry.Current.ActorEmail)
		}
		if entry.Current.ProjectSlug != "" {
			row.ProjectURL = "/p/" + url.PathEscape(entry.Current.ProjectSlug)
			if !canBrowse {
				row.ProjectURL += "/audit"
			} else if entry.Current.LocationID != "" {
				row.ResourceURL = row.ProjectURL + "/folders/" + entry.Current.LocationID
			} else if entry.ResourceType == "project" {
				row.ResourceURL = row.ProjectURL
			}
		}
		row.ViaLabel = auditViaLabel(auditVia(entry.Metadata))
		if entry.Action == string(model.AuditFileRevisionPurge) && entry.UserID == nil && entry.ActorLabel == "" {
			row.ActorName = "System"
			row.ViaLabel = "System"
		}
		if entry.Action == string(model.AuditShareRevoke) && entry.Metadata["link_id"] != nil {
			row.Label = "Share link revoked"
		}
		for _, key := range slices.Sorted(maps.Keys(entry.Metadata)) {
			switch key {
			case "name", "path", "via", "actor_name":
				continue
			}
			if unchangedAuditField(entry.Metadata, key) {
				continue
			}
			row.Fields = appendAuditField(row.Fields, auditFieldLabel(key), entry.Metadata[key], strings.HasSuffix(key, "_bytes"))
		}
		rows = append(rows, row)
	}
	return auditTable{Rows: rows, RowHook: rowHook}
}

func unchangedAuditField(metadata model.JSONB, key string) bool {
	var counterpart string
	if field, ok := strings.CutPrefix(key, "old_"); ok {
		counterpart = "new_" + field
	} else if field, ok := strings.CutPrefix(key, "new_"); ok {
		counterpart = "old_" + field
	} else {
		return false
	}
	value, ok := metadata[counterpart]
	return ok && reflect.DeepEqual(metadata[key], value)
}

func auditString(metadata model.JSONB, keys ...string) string {
	for _, key := range keys {
		if value, ok := metadata[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func auditResource(entry *model.AuditLog) (name, resourcePath string) {
	name = auditString(entry.Metadata, "name", "new_name", "restored_as", "file_name", "folder_name", "location_name", "email")
	resourcePath = auditString(entry.Metadata, "path", "new_path", "to", "original_path")
	if resourcePath != "" && !strings.HasPrefix(resourcePath, "/") {
		resourcePath = ""
	}
	if name == "" && resourcePath != "" && resourcePath != "/" {
		name = path.Base(resourcePath)
	}
	if name == "" {
		name = entry.Current.ResourceName
	}
	if resourcePath == "" && name == entry.Current.ResourceName {
		resourcePath = entry.Current.ResourcePath
	}
	return name, resourcePath
}

func auditVia(metadata model.JSONB) string {
	return auditString(metadata, "via", "uploaded_via")
}

func auditViaLabel(via string) string {
	switch via {
	case "api":
		return "API"
	case "mcp":
		return "Agent"
	case "system":
		return "System"
	case "tus":
		return "Resumable upload"
	case "webdav":
		return "WebDAV"
	case "web":
		return "Web"
	case "share_link":
		return "Share link"
	case "share_grant":
		return "Share grant"
	default:
		return via
	}
}

func auditFieldLabel(key string) string {
	switch key {
	case "size_bytes":
		return "Size"
	case "entry_count":
		return "Entry count"
	case "expires_at":
		return "Expires at"
	case "link_expires_at":
		return "Link expires at"
	case "zip":
		return "ZIP"
	}
	label := strings.NewReplacer("_", " ", ".", " ", "-", " ").Replace(key)
	runes := []rune(label)
	if len(runes) > 0 {
		runes[0] = unicode.ToUpper(runes[0])
	}
	return strings.ReplaceAll(string(runes), " id", " ID")
}

func appendAuditField(fields []auditField, label string, value any, size bool) []auditField {
	switch value := value.(type) {
	case nil:
		return append(fields, auditField{label, "—"})
	case bool:
		if value {
			return append(fields, auditField{label, "Yes"})
		}
		return append(fields, auditField{label, "No"})
	case float64:
		if size {
			return append(fields, auditField{label, FormatBytes(int64(value))})
		}
	case []any:
		if len(value) == 0 {
			return append(fields, auditField{label, "—"})
		}
		values := make([]string, 0, len(value))
		for i, item := range value {
			if text, ok := item.(string); ok {
				values = append(values, text)
			} else {
				fields = appendAuditField(fields, fmt.Sprintf("%s %d", label, i+1), item, false)
			}
		}
		if len(values) > 0 {
			fields = append(fields, auditField{label, strings.Join(values, ", ")})
		}
		return fields
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(value)) {
			fields = appendAuditField(fields, label+" · "+auditFieldLabel(key), value[key], false)
		}
		if len(value) == 0 {
			fields = append(fields, auditField{label, "—"})
		}
		return fields
	}
	return append(fields, auditField{label, fmt.Sprint(value)})
}

func auditUserAgent(raw string) string {
	if raw == "" {
		return ""
	}
	browser, os := "Unknown client", ""
	switch {
	case strings.Contains(raw, "Edg/") || strings.Contains(raw, "EdgA/") || strings.Contains(raw, "EdgiOS/"):
		browser = "Edge"
	case strings.Contains(raw, "OPR/"):
		browser = "Opera"
	case strings.Contains(raw, "Firefox/") || strings.Contains(raw, "FxiOS/"):
		browser = "Firefox"
	case strings.Contains(raw, "Chrome/") || strings.Contains(raw, "CriOS/"):
		browser = "Chrome"
	case strings.Contains(raw, "Safari/"):
		browser = "Safari"
	case strings.HasPrefix(raw, "curl/"):
		browser = "curl"
	}
	switch {
	case strings.Contains(raw, "Android"):
		os = "Android"
	case strings.Contains(raw, "iPhone") || strings.Contains(raw, "iPad"):
		os = "iOS"
	case strings.Contains(raw, "Windows"):
		os = "Windows"
	case strings.Contains(raw, "Macintosh"):
		os = "macOS"
	case strings.Contains(raw, "CrOS"):
		os = "ChromeOS"
	case strings.Contains(raw, "Linux"):
		os = "Linux"
	}
	if os == "" {
		return browser
	}
	return browser + " · " + os
}
