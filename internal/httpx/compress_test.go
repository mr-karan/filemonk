package httpx

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestJSONCompressesOnlyForClientsThatAcceptIt(t *testing.T) {
	list := strings.Split(strings.Repeat("quarterly-report.pdf ", 5000), " ")
	respond := func(data any, encoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Encoding", encoding)
		res := httptest.NewRecorder()
		Compress(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			JSON(w, http.StatusOK, data)
		})).ServeHTTP(res, req)
		if got := res.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Errorf("Vary = %q", got)
		}
		return res
	}

	plain := respond(list, "identity")
	if got := plain.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("client without gzip got Content-Encoding %q", got)
	}
	packed := respond(list, "gzip")
	if packed.Header().Get("Content-Encoding") != "gzip" || packed.Body.Len()*10 > plain.Body.Len() {
		t.Fatalf("gzip client got %d of %d bytes, headers %v", packed.Body.Len(), plain.Body.Len(), packed.Header())
	}
	reader, err := gzip.NewReader(packed.Body)
	if err != nil {
		t.Fatal(err)
	}
	if unpacked, err := io.ReadAll(reader); err != nil || !bytes.Equal(unpacked, plain.Body.Bytes()) {
		t.Fatalf("unpacked body differs from the plain one: %v", err)
	}
	if got := respond("short", "gzip").Header().Get("Content-Encoding"); got != "" {
		t.Errorf("short body got Content-Encoding %q", got)
	}
}

// A stored .json file looks like an API reply, but its bytes and ranges must
// reach the client as they are.
func TestCompressLeavesFileDownloadsAlone(t *testing.T) {
	content := strings.Repeat(`{"a":1}`, 1000)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Range", "bytes=7-3506")
	res := httptest.NewRecorder()
	Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(io.ReaderFrom); !ok {
			t.Error("Compress hid io.ReaderFrom, which sendfile needs")
		}
		http.ServeContent(w, r, "data.json", time.Time{}, strings.NewReader(content))
	})).ServeHTTP(res, req)

	if res.Code != http.StatusPartialContent || res.Header().Get("Content-Encoding") != "" ||
		res.Header().Get("Content-Length") != "3500" || res.Body.String() != content[7:3507] {
		t.Fatalf("range = %d, %d bytes, headers %v", res.Code, res.Body.Len(), res.Header())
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
			if got := AcceptsGzip(tt.header); got != tt.want {
				t.Fatalf("AcceptsGzip(%q) = %v, want %v", tt.header, got, tt.want)
			}
		})
	}
}
