package web

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/mr-karan/filemonk/ui"
)

var (
	errUnauthorized = errors.New("unauthorized")
	errForbidden    = errors.New("forbidden")
	errNotFound     = errors.New("not found")
)

type errorView struct {
	View
	Status  int
	Heading string
	Detail  string
	BackURL string
}

func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int, heading, detail string) {
	s.renderErrorPage(w, r, errorView{Status: status, Heading: heading, Detail: detail})
}

func (s *Server) ZIPErrorPage(w http.ResponseWriter, r *http.Request, message, backURL string) {
	s.renderErrorPage(w, r, errorView{
		Status: http.StatusUnprocessableEntity, Heading: "ZIP download unavailable",
		Detail: message, BackURL: backURL,
	})
}

func (s *Server) renderErrorPage(w http.ResponseWriter, r *http.Request, data errorView) {
	data.View = s.page(r, data.Heading, "")
	if err := s.renderer.HTML(w, data.Status, "page-error", data); err != nil {
		s.deps.Logger.Error("failed to render error page", "error", err)
		http.Error(w, data.Heading, data.Status)
	}
}

func (s *Server) handleError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errUnauthorized):
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	case errors.Is(err, errNotFound):
		s.errorPage(w, r, http.StatusNotFound, "Not found",
			"That page doesn't exist, or you don't have access to it.")
	case errors.Is(err, errForbidden):
		s.errorPage(w, r, http.StatusForbidden, "Not allowed",
			"You don't have permission to view this.")
	default:
		s.deps.Logger.Error("page failed", "path", r.URL.Path, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong",
			"The page couldn't be loaded. Try again, and check the server logs if it persists.")
	}
}

func (s *Server) NotFoundPage(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound, "Not found",
		"That page doesn't exist. Check the address, or head back to your projects.")
}

// staticHandler serves ui/dist. Fingerprinted asset URLs carry ?v=, so
// content can be cached hard in embedded builds; development builds must not
// cache, since dist/ is rebuilt in place.
func (s *Server) staticHandler() http.Handler {
	dist, err := fs.Sub(ui.FS, "dist")
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "static assets unavailable", http.StatusInternalServerError)
		})
	}

	files := http.FileServer(http.FS(dist))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only fingerprinted URLs are safe to cache forever. The icon sprite is
		// also referenced from Alpine-generated markup without a version query,
		// and must not become immutable across deployments.
		if ui.Embedded && r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else if ui.Embedded {
			w.Header().Set("Cache-Control", "no-cache")
		} else {
			w.Header().Set("Cache-Control", "no-store")
		}

		// Production builds contain precompressed variants. Static assets are
		// immutable and small enough to serve directly; selecting a prepared file
		// avoids recompressing the same bytes on every request.
		if ui.Embedded {
			w.Header().Set("Vary", "Accept-Encoding")
		}
		if ui.Embedded && acceptsGzip(r.Header.Get("Accept-Encoding")) && r.Header.Get("Range") == "" {
			compressedPath := strings.TrimPrefix(r.URL.Path, "/") + ".gz"
			if _, err := fs.Stat(dist, compressedPath); err == nil {
				clone := r.Clone(r.Context())
				urlCopy := *r.URL
				urlCopy.Path = r.URL.Path + ".gz"
				clone.URL = &urlCopy
				w.Header().Set("Content-Encoding", "gzip")
				if contentType := mime.TypeByExtension(path.Ext(r.URL.Path)); contentType != "" {
					w.Header().Set("Content-Type", contentType)
				}
				files.ServeHTTP(w, clone)
				return
			}
		}

		files.ServeHTTP(w, r)
	})
}

func acceptsGzip(header string) bool {
	var wildcard *bool
	for _, value := range strings.Split(header, ",") {
		parts := strings.Split(strings.TrimSpace(value), ";")
		encoding := strings.ToLower(strings.TrimSpace(parts[0]))
		if encoding != "gzip" && encoding != "*" {
			continue
		}
		quality := 1.0
		for _, parameter := range parts[1:] {
			name, raw, found := strings.Cut(strings.TrimSpace(parameter), "=")
			if !found || !strings.EqualFold(strings.TrimSpace(name), "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if err != nil || parsed < 0 || parsed > 1 {
				quality = 0
			} else {
				quality = parsed
			}
			break
		}
		allowed := quality > 0
		if encoding == "gzip" {
			// An explicit gzip preference overrides a wildcard, regardless of
			// their order in the header.
			return allowed
		}
		wildcard = &allowed
	}
	return wildcard != nil && *wildcard
}
