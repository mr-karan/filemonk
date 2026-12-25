package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

// A release must reach browsers that cached the previous one, and a browser
// that already has this one must not download it again.
func TestStaticCaching(t *testing.T) {
	files := fstest.MapFS{
		"dist/icons.svg":              {Data: []byte("<svg/>")},
		"dist/icons.svg.gz":           {Data: []byte("compressed")},
		"dist/js/chunks/main-abcd.js": {Data: []byte("export{}")},
	}
	get := func(embedded bool, version, path, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/static/"+path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("If-None-Match", etag)
		res := httptest.NewRecorder()
		http.StripPrefix("/static/", staticHandler(files, embedded, version)).ServeHTTP(res, req)
		return res
	}
	const forever = "public, max-age=31536000, immutable"

	if got := get(true, "one", "js/chunks/main-abcd.js", "").Header().Get("Cache-Control"); got != forever {
		t.Errorf("chunk Cache-Control = %q, want %q", got, forever)
	}
	// A page from the next release can reach an instance still on this one.
	if got := get(true, "one", "js/chunks/main-next.js", ""); got.Code != http.StatusNotFound || got.Header().Get("Cache-Control") == forever {
		t.Errorf("missing chunk = %d with Cache-Control %q, want an uncached 404", got.Code, got.Header().Get("Cache-Control"))
	}

	first := get(true, "one", "icons.svg", "")
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || etag == "" || first.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("sprite = %d, ETag %q, Cache-Control %q; want one the browser revalidates", first.Code, etag, first.Header().Get("Cache-Control"))
	}
	if again := get(true, "one", "icons.svg", etag); again.Code != http.StatusNotModified || again.Body.Len() != 0 {
		t.Errorf("unchanged sprite = %d with %d bytes, want an empty 304", again.Code, again.Body.Len())
	}
	if next := get(true, "two", "icons.svg", etag); next.Code != http.StatusOK {
		t.Errorf("sprite after a release = %d, want 200", next.Code)
	}

	for _, path := range []string{"icons.svg", "icons.svg?v=dev", "js/chunks/main-abcd.js"} {
		dev := get(false, "one", path, etag)
		if dev.Code != http.StatusOK || dev.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("development %s = %d, Cache-Control %q; want 200, no-store", path, dev.Code, dev.Header().Get("Cache-Control"))
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	tests := []struct {
		header string
		want   bool
	}{
		{"gzip", true},
		{"br, gzip;q=0.8", true},
		{"*", true},
		{"gzip;q=0", false},
		{"gzip;q=0.0", false},
		{"gzip; q=0.000", false},
		{"*;q=1, gzip;q=0", false},
		{"gzip;q=0, *;q=1", false},
		{"*;q=0.4", true},
		{"gzip;q=bogus", false},
		{"br", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			if got := acceptsGzip(tt.header); got != tt.want {
				t.Fatalf("acceptsGzip(%q) = %v, want %v", tt.header, got, tt.want)
			}
		})
	}
}
