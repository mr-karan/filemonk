package web

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/mr-karan/filemonk/internal/middleware"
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
	data.View = View{Title: data.Heading}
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
			"This page does not exist, or you do not have access to it.")
	case errors.Is(err, errForbidden):
		s.errorPage(w, r, http.StatusForbidden, "Not allowed",
			"You do not have permission to view this.")
	default:
		s.deps.Logger.Error("page failed", "path", middleware.RedactPath(r.URL.Path), "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong",
			"The page could not be loaded. Try again in a moment.")
	}
}

func (s *Server) NotFoundPage(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound, "Not found",
		"This page does not exist.")
}

// staticHandler serves dist/ under root. An embedded build can cache it;
// development builds must not, since dist/ is rebuilt in place.
func staticHandler(root fs.FS, embedded bool, version string) http.Handler {
	dist, err := fs.Sub(root, "dist")
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "static assets unavailable", http.StatusInternalServerError)
		})
	}

	files := http.FileServer(http.FS(dist))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A URL is safe to cache forever only if the next release changes it:
		// templates add ?v=, and build.mjs puts a content hash in chunk names.
		// The rest, such as the icon sprite, revalidate. Embedded files have no
		// modification time, so without the ETag they would be sent in full. It
		// is weak because the gzip and plain variants share it.
		switch {
		case !embedded:
			w.Header().Set("Cache-Control", "no-store")
		case r.URL.Query().Get("v") != "" || strings.HasPrefix(r.URL.Path, "js/chunks/"):
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		default:
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("ETag", `W/"`+version+`"`)
		}

		// Production builds contain precompressed variants. Static assets are
		// immutable and small enough to serve directly; selecting a prepared file
		// avoids recompressing the same bytes on every request.
		if embedded {
			w.Header().Set("Vary", "Accept-Encoding")
		}
		if embedded && acceptsGzip(r.Header.Get("Accept-Encoding")) && r.Header.Get("Range") == "" {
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
