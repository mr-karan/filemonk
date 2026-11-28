package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

func newTestRequest(method, path string, body io.Reader, project *model.Project, user *model.User) *http.Request {
	r := httptest.NewRequest(method, path, body)
	ctx := r.Context()
	ctx = middleware.WithProject(ctx, project)
	ctx = middleware.WithUser(ctx, user)
	return r.WithContext(ctx)
}

func testProject() *model.Project {
	return &model.Project{
		ID:             uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"),
		Slug:           "test-project",
		Name:           "Test Project",
		StorageBackend: model.StorageBackendLocal,
	}
}

func testAdminUser() *model.User {
	return &model.User{
		ID:      uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"),
		Email:   "admin@example.com",
		Name:    "Admin",
		IsAdmin: true,
	}
}

// ─── Unit tests ───────────────────────────────────────────────────────────────

func TestWebDAVOptions(t *testing.T) {
	h := NewWebDAVHandler(nil, nil, nil)

	project := testProject()
	user := testAdminUser()
	r := newTestRequest("OPTIONS", "/dav/test-project/", http.NoBody, project, user)
	w := httptest.NewRecorder()

	h.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if w.Header().Get("DAV") != "1" {
		t.Errorf("expected DAV: 1, got %q", w.Header().Get("DAV"))
	}
	allow := w.Header().Get("Allow")
	for _, method := range []string{"PROPFIND", "PUT", "DELETE", "MKCOL", "MOVE", "COPY"} {
		if !strings.Contains(allow, method) {
			t.Errorf("Allow header missing %s: %q", method, allow)
		}
	}
}

func TestWebDAVMetricMethodIsBounded(t *testing.T) {
	h := NewWebDAVHandler(nil, nil, nil)
	other := metrics.WebDAVRequestsTotal.WithLabelValues("OTHER", "405")
	before := other.Get()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("UNLISTED", "/dav/test-project/", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
	if got := other.Get() - before; got != 1 {
		t.Fatalf("OTHER/405 request counter increment = %d, want 1", got)
	}
}

func TestWebDAVLockReturns501(t *testing.T) {
	h := NewWebDAVHandler(nil, nil, nil)

	project := testProject()
	user := testAdminUser()

	for _, method := range []string{"LOCK", "UNLOCK"} {
		r := newTestRequest(method, "/dav/test-project/file.txt", http.NoBody, project, user)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusNotImplemented {
			t.Errorf("%s: expected 501, got %d", method, w.Code)
		}
	}
}

func TestWebDAVPropfindInfinityForbidden(t *testing.T) {
	h := NewWebDAVHandler(nil, nil, nil)

	project := testProject()
	user := testAdminUser()

	r := newTestRequest("PROPFIND", "/dav/test-project/", http.NoBody, project, user)
	r.Header.Set("Depth", "infinity")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
}

func TestWebDAVRejectsInvalidDestination(t *testing.T) {
	h := NewWebDAVHandler(nil, nil, nil)
	for _, destination := range []string{
		"/dav/other-project/file.txt",
		"/dav/test-project-archive/file.txt",
		"/dav/test-project/file.txt?download=1",
		"/dav/test-project/file.txt#fragment",
		"/dav/test-project/file%ZZ",
		"relative/path",
		"",
	} {
		t.Run(destination, func(t *testing.T) {
			r := newTestRequest("MOVE", "/dav/test-project/old.txt", nil, testProject(), testAdminUser())
			r.Header.Set("Destination", destination)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestWebDAVNoProject(t *testing.T) {
	h := NewWebDAVHandler(nil, nil, nil)

	r := httptest.NewRequest("GET", "/dav/missing-project/", nil)
	ctx := middleware.WithUser(r.Context(), testAdminUser())
	r = r.WithContext(ctx)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", w.Code)
	}
}

func TestWebDAVNoUser(t *testing.T) {
	h := NewWebDAVHandler(nil, nil, nil)

	project := testProject()
	r := httptest.NewRequest("GET", "/dav/test-project/file.txt", nil)
	ctx := middleware.WithProject(r.Context(), project)
	r = r.WithContext(ctx)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
	if w.Header().Get("WWW-Authenticate") == "" {
		t.Error("expected WWW-Authenticate header")
	}
}
