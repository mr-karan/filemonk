package httpx

import (
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// A shorter body fits in one network packet either way.
const minGzipBytes = 1400

var gzipWriters = sync.Pool{New: func() any {
	gz, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed) // Fails only on an invalid level.
	return gz
}}

// gzipWriter tells WriteBody that the client accepts gzip. It compresses
// nothing itself, so downloads, ranges, and ZIP streams pass through unchanged.
type gzipWriter struct{ http.ResponseWriter }

func (w gzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ReadFrom keeps sendfile available to local file downloads.
func (w gzipWriter) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(w.ResponseWriter, src)
}

// Compress lets WriteBody and JSON answer with gzip.
func Compress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead && AcceptsGzip(r.Header.Get("Accept-Encoding")) {
			w = gzipWriter{w}
		}
		next.ServeHTTP(w, r)
	})
}

// WriteBody sends a complete generated body, compressed if the client accepts it.
func WriteBody(w http.ResponseWriter, status int, contentType string, body []byte) error {
	w.Header().Set("Content-Type", contentType)
	w.Header().Add("Vary", "Accept-Encoding")
	if _, ok := w.(gzipWriter); !ok || len(body) < minGzipBytes {
		w.WriteHeader(status)
		_, err := w.Write(body)
		return err
	}

	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(status)
	gz := gzipWriters.Get().(*gzip.Writer)
	gz.Reset(w)
	defer func() {
		gz.Reset(nil) // The pool must not keep the response alive.
		gzipWriters.Put(gz)
	}()
	if _, err := gz.Write(body); err != nil {
		return err
	}
	return gz.Close()
}

// AcceptsGzip parses an Accept-Encoding header.
func AcceptsGzip(header string) bool {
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
