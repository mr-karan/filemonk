package handler

import (
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

func davValidator(resource *service.ResolveResult) (string, time.Time) {
	if resource.File != nil {
		return fileETag(resource.File), resource.File.UpdatedAt
	}
	if resource.Folder != nil {
		return folderETag(resource.Folder), resource.Folder.UpdatedAt
	}
	return "", time.Time{}
}

// RFC 9110 section 13.2.2 gives entity tags precedence over dates.
func httpPreconditionStatus(r *http.Request, tag string, modified time.Time) int {
	modified = modified.Truncate(time.Second)
	if match := r.Header.Values("If-Match"); len(match) > 0 {
		if !matchTags(strings.Join(match, ","), tag, false) {
			return http.StatusPreconditionFailed
		}
	} else if since, err := http.ParseTime(r.Header.Get("If-Unmodified-Since")); err == nil && modified.After(since) {
		return http.StatusPreconditionFailed
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if none := r.Header.Values("If-None-Match"); len(none) > 0 {
		if !matchTags(strings.Join(none, ","), tag, true) {
			return 0
		}
		if !read {
			return http.StatusPreconditionFailed
		}
		return http.StatusNotModified
	}
	if read && !modified.IsZero() {
		if since, err := http.ParseTime(r.Header.Get("If-Modified-Since")); err == nil && !modified.After(since) {
			return http.StatusNotModified
		}
	}
	return 0
}

// The outcome of a condition reveals whether the resource exists and which
// revision it holds, so a write that carries one needs read access as well.
// For a missing resource that is read access to its parent. A create-only
// write is the exception: it succeeds there, as it would with no condition.
func (h *WebDAVHandler) writeConditions(w http.ResponseWriter, r *http.Request, resource *service.ResolveResult, parent *model.Folder, destination *service.ResolveResult) bool {
	var conditional, beyondCreateOnly bool
	for _, name := range []string{"If", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		for _, value := range r.Header.Values(name) {
			conditional = true
			beyondCreateOnly = beyondCreateOnly || name != "If-None-Match" || strings.TrimSpace(value) != "*"
		}
	}
	readable := resource
	if resource.Kind == service.ResourceNotFound {
		conditional = beyondCreateOnly
		readable = &service.ResolveResult{Kind: service.ResourceFolder, Folder: parent}
	}
	if conditional {
		if err := h.requireRead(r, readable); err != nil {
			h.writeDAVFileError(w, r, err)
			return false
		}
	}
	return h.conditions(w, r, resource, destination)
}

func (h *WebDAVHandler) requireRead(r *http.Request, resource *service.ResolveResult) error {
	project := middleware.Project(r.Context())
	switch resource.Kind {
	case service.ResourceFile:
		return h.operations.ReadFile(r.Context(), davActor(r), project, resource.File.ID)
	case service.ResourceFolder, service.ResourceRoot:
		_, err := h.operations.ReadFolder(r.Context(), davActor(r), project, resource.Folder, false)
		return err
	}
	return nil
}

func (h *WebDAVHandler) conditions(w http.ResponseWriter, r *http.Request, resource, destination *service.ResolveResult) bool {
	tag, modified := davValidator(resource)
	if status := httpPreconditionStatus(r, tag, modified); status != 0 {
		if status == http.StatusNotModified {
			w.Header().Set("ETag", tag)
		}
		w.WriteHeader(status)
		return false
	}
	values := r.Header.Values("If")
	if len(values) == 0 {
		return true
	}
	ok, valid := parseDAVIf(values[0], tag, func(uri string) (string, bool) {
		return h.taggedETag(r, uri, tag, destination)
	})
	if len(values) != 1 || !valid {
		http.Error(w, "invalid If header", http.StatusBadRequest)
		return false
	}
	if !ok {
		http.Error(w, "precondition failed", http.StatusPreconditionFailed)
	}
	return ok
}

// Reuse the resolved source and destination so a tagged condition cannot
// observe a different revision from the one passed to the operation.
func (h *WebDAVHandler) taggedETag(r *http.Request, uri, tag string, destination *service.ResolveResult) (string, bool) {
	project := middleware.Project(r.Context())
	p, err := h.projectPath(r, project, uri)
	if err != nil {
		return "", false
	}
	if path.Clean(p) == path.Clean(h.resourcePath(r)) {
		return tag, true
	}
	var other *service.ResolveResult
	if destination != nil {
		dest, _ := h.destinationPath(r, project)
		if path.Clean(p) == path.Clean(dest) {
			other = destination
		}
	}
	if other == nil {
		other, err = h.pathResolver.Resolve(r.Context(), project, p, middleware.User(r.Context()).ID)
		if err != nil {
			return "", false
		}
	}
	// An unreadable resource must look the same as a missing one.
	if err := h.requireRead(r, other); err != nil {
		return "", authorization.IsDenied(err)
	}
	t, _ := davValidator(other)
	return t, true
}

// Commas are legal inside a quoted entity tag.
func matchTags(list, tag string, weak bool) bool {
	for {
		list = strings.TrimLeft(list, " \t,")
		if strings.HasPrefix(list, "*") {
			return tag != ""
		}
		candidate, rest := scanTag(list)
		if candidate == "" {
			return false
		}
		list = strings.TrimSpace(rest)
		if list != "" && list[0] != ',' {
			return false
		}
		if weak {
			if strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(tag, "W/") {
				return true
			}
		} else if candidate == tag && !strings.HasPrefix(tag, "W/") {
			return true
		}
	}
}

func scanTag(s string) (string, string) {
	raw := strings.TrimPrefix(s, "W/")
	if !strings.HasPrefix(raw, `"`) {
		return "", s
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] == '"' {
			rest := raw[i+1:]
			return s[:len(s)-len(rest)], rest
		}
		if raw[i] < 0x21 || raw[i] == 0x7f {
			break
		}
	}
	return "", s
}

// RFC 4918 section 10.4. A list is a conjunction. Lists, including
// differently tagged lists, are alternatives. Parse even after a match.
func parseDAVIf(value, tag string, resolve func(string) (string, bool)) (matched, valid bool) {
	s := strings.TrimSpace(value)
	tagged := strings.HasPrefix(s, "<")
	for s != "" {
		known := true
		if tagged {
			uri, rest, ok := cutCodedURL(s)
			if !ok {
				return false, false
			}
			tag, known = resolve(uri)
			s = rest
		}
		if !strings.HasPrefix(s, "(") {
			return false, false
		}
		for strings.HasPrefix(s, "(") {
			ok, rest, valid := davIfList(s[1:], tag)
			if !valid {
				return false, false
			}
			matched = matched || (known && ok)
			s = rest
		}
	}
	return matched, strings.TrimSpace(value) != ""
}

func cutCodedURL(s string) (string, string, bool) {
	s, open := strings.CutPrefix(s, "<")
	uri, rest, close := strings.Cut(s, ">")
	return uri, strings.TrimSpace(rest), open && close && uri != "" && !strings.ContainsAny(uri, "< \t")
}

func davIfList(s, tag string) (bool, string, bool) {
	matched := true
	s = strings.TrimSpace(s)
	for {
		rest, negated := strings.CutPrefix(s, "Not")
		s = strings.TrimSpace(rest)
		match := false
		switch {
		case strings.HasPrefix(s, "["):
			candidate, rest := scanTag(strings.TrimSpace(s[1:]))
			tail, ok := strings.CutPrefix(strings.TrimSpace(rest), "]")
			if candidate == "" || !ok {
				return false, "", false
			}
			match = candidate == tag && !strings.HasPrefix(tag, "W/")
			s = strings.TrimSpace(tail)
		case strings.HasPrefix(s, "<"):
			// FileMonk issues no state tokens.
			_, tail, ok := cutCodedURL(s)
			if !ok {
				return false, "", false
			}
			s = tail
		default:
			return false, "", false
		}
		matched = matched && (match != negated)
		if rest, done := strings.CutPrefix(s, ")"); done {
			return matched, strings.TrimSpace(rest), true
		}
	}
}
