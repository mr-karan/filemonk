// Package web renders the server-side HTML frontend.
//
// Templates live in ui/views (one file per page) and ui/partials (reusable
// fragments). Every file wraps its content in a {{ define }} block and they
// are parsed into a single template set, so any page can call any partial.
package web

import (
	"bytes"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/ui"
)

// Renderer parses and executes the page templates.
type Renderer struct {
	// baseURL is the externally reachable URL, used for absolute share links.
	baseURL string
	// assetVersion busts browser caches for /static assets across deploys.
	assetVersion string
	// settings supplies the live upload constraints handed to page scripts,
	// so the uploader chunks to a size the server currently accepts.
	settings *service.SettingsService

	mu  sync.RWMutex
	tpl *template.Template
}

// Limits mirrors the upload constraints enforced by the API.
type Limits struct {
	// ChunkSize is the largest body a single TUS PATCH may carry.
	ChunkSize int64 `json:"chunkSize"`
	// MaxFileSize is the largest single upload accepted.
	MaxFileSize int64 `json:"maxFileSize"`
}

// SharePolicy is the administrator's share-link policy, handed to the share
// dialog so it offers only what the server will accept.
type SharePolicy struct {
	LinksEnabled      bool `json:"linksEnabled"`
	RequirePassword   bool `json:"requirePassword"`
	MaxExpiryDays     int  `json:"maxExpiryDays"`
	DefaultExpiryDays int  `json:"defaultExpiryDays"`
	AllowUploadLinks  bool `json:"allowUploadLinks"`
}

type expiryOption struct {
	Value string
	Label string
}

func (p SharePolicy) DefaultExpiry() string {
	days := p.DefaultExpiryDays
	if days == 0 || (p.MaxExpiryDays > 0 && days > p.MaxExpiryDays) {
		days = p.MaxExpiryDays
	}
	if days == 0 {
		return ""
	}
	return strconv.Itoa(days)
}

func (p SharePolicy) ExpiryOptions() []expiryOption {
	days := map[int]struct{}{}
	for _, day := range []int{1, 7, 30, 90, p.DefaultExpiryDays, p.MaxExpiryDays} {
		if day > 0 && (p.MaxExpiryDays == 0 || day <= p.MaxExpiryDays) {
			days[day] = struct{}{}
		}
	}
	sorted := make([]int, 0, len(days))
	for day := range days {
		sorted = append(sorted, day)
	}
	sort.Ints(sorted)

	options := make([]expiryOption, 0, len(sorted)+1)
	if p.MaxExpiryDays == 0 {
		options = append(options, expiryOption{Label: "Never"})
	}
	for _, day := range sorted {
		label := "In " + Pluralize(day, "day", "days")
		var tags []string
		if day == p.DefaultExpiryDays {
			tags = append(tags, "default")
		}
		if day == p.MaxExpiryDays {
			tags = append(tags, "maximum")
		}
		if len(tags) > 0 {
			label += " (" + strings.Join(tags, ", ") + ")"
		}
		options = append(options, expiryOption{Value: strconv.Itoa(day), Label: label})
	}
	return options
}

// NewRenderer parses the template set. In development builds templates are
// re-parsed per request, so an error here is only fatal for embedded builds.
func NewRenderer(baseURL, assetVersion string, settings *service.SettingsService) (*Renderer, error) {
	r := &Renderer{baseURL: baseURL, assetVersion: assetVersion, settings: settings}

	tpl, err := r.parse()
	if err != nil {
		return nil, fmt.Errorf("failed to parse templates: %w", err)
	}
	r.tpl = tpl

	return r, nil
}

// parse builds the template set from ui/views and ui/partials.
func (r *Renderer) parse() (*template.Template, error) {
	paths, err := fs.Glob(ui.FS, "views/*.html")
	if err != nil {
		return nil, fmt.Errorf("failed to glob views: %w", err)
	}

	partials, err := fs.Glob(ui.FS, "partials/*.html")
	if err != nil {
		return nil, fmt.Errorf("failed to glob partials: %w", err)
	}

	paths = append(paths, partials...)
	if len(paths) == 0 {
		return nil, fmt.Errorf("no templates found in ui/views or ui/partials")
	}

	tpl, err := template.New("").Funcs(r.funcs()).ParseFS(ui.FS, paths...)
	if err != nil {
		return nil, fmt.Errorf("failed to parse template files: %w", err)
	}

	return tpl, nil
}

// templates returns the parsed set, reparsing first in development so that
// template edits are visible without restarting the server.
func (r *Renderer) templates() (*template.Template, error) {
	if ui.Embedded {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.tpl, nil
	}

	tpl, err := r.parse()
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	r.tpl = tpl
	r.mu.Unlock()

	return tpl, nil
}

// Render writes a page to w. The named template is the page's {{ define }}
// block, e.g. "page-projects".
func (r *Renderer) Render(w io.Writer, name string, data any) error {
	tpl, err := r.templates()
	if err != nil {
		return err
	}

	if err := tpl.ExecuteTemplate(w, name, data); err != nil {
		return fmt.Errorf("failed to execute template %q: %w", name, err)
	}

	return nil
}

// HTML renders a page to an HTTP response.
//
// Templates are buffered before writing so a mid-render error can still
// produce a clean 500 instead of a half-written page.
func (r *Renderer) HTML(w http.ResponseWriter, status int, name string, data any) error {
	var buf bytes.Buffer
	if err := r.Render(&buf, name, data); err != nil {
		return err
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, err := buf.WriteTo(w)

	return err
}
