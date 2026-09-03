package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestBodyLimitScopesUploadProtocolsOut(t *testing.T) {
	h := RequestBodyLimit(4)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))

	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{name: "ordinary", path: "/api/v1/projects", want: http.StatusRequestEntityTooLarge},
		{name: "tus", path: "/api/v1/projects/demo/upload/123", want: http.StatusOK},
		{name: "share drop", path: "/api/v1/s/token/upload", want: http.StatusOK},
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
