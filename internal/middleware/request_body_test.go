package middleware

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (r *deadlineRecorder) SetReadDeadline(deadline time.Time) error {
	r.deadlines = append(r.deadlines, deadline)
	return nil
}

func TestRequestBodyLimitScopesUploadProtocolsOut(t *testing.T) {
	read := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
	h := chi.NewRouter()
	h.With(RequestBodyLimit(4, time.Second)).Post("/api/v1/projects", read)
	uploads := h.With(UploadReadTimeout(time.Second))
	uploads.Post("/api/v1/projects/{slug}/upload/{id}", read)
	uploads.Post("/api/v1/s/{token}/upload", read)
	uploads.Post("/api/v1/shared/folders/{id}/files", read)
	uploads.Post("/dav/{slug}/*", read)

	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{name: "ordinary", path: "/api/v1/projects", want: http.StatusRequestEntityTooLarge},
		{name: "tus", path: "/api/v1/projects/demo/upload/123", want: http.StatusOK},
		{name: "share drop", path: "/api/v1/s/token/upload", want: http.StatusOK},
		{name: "shared folder", path: "/api/v1/shared/folders/00000000-0000-0000-0000-000000000000/files", want: http.StatusOK},
		{name: "webdav", path: "/dav/demo/file.txt", want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("12345"))
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d", rr.Code, tc.want)
			}
		})
	}
}

func TestRequestBodyLimitAppliesStreamingUploadDeadlines(t *testing.T) {
	read := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})

	ordinary := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	RequestBodyLimit(4, time.Second)(read).ServeHTTP(ordinary, httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader("1")))
	if len(ordinary.deadlines) != 2 || ordinary.deadlines[0].IsZero() || !ordinary.deadlines[1].IsZero() {
		t.Fatalf("ordinary deadlines = %v, want initial deadline followed by clear", ordinary.deadlines)
	}

	upload := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	UploadReadTimeout(time.Second)(read).ServeHTTP(upload, httptest.NewRequest(http.MethodPost, "/api/v1/projects/demo/upload/123", strings.NewReader("12345")))
	if len(upload.deadlines) < 3 || upload.deadlines[0].IsZero() || !upload.deadlines[len(upload.deadlines)-1].IsZero() {
		t.Fatalf("upload deadlines = %v, want initial, renewed, and cleared deadlines", upload.deadlines)
	}
}

func TestUploadDeadlineBodyRejectsSustainedTrickle(t *testing.T) {
	recorder := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	body := &uploadDeadlineBody{
		ReadCloser:  io.NopCloser(strings.NewReader("x")),
		controller:  http.NewResponseController(recorder),
		startedAt:   time.Now().Add(-2 * time.Second),
		idleTimeout: time.Second,
	}

	_, err := body.Read(make([]byte, 1))
	if !errors.Is(err, errUploadTooSlow) {
		t.Fatalf("Read error = %v, want %v", err, errUploadTooSlow)
	}
}
