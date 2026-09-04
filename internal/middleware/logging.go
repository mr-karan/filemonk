package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mr-karan/filemonk/internal/metrics"
)

// traceIDKey identifies the trace ID in a request context. It uses the
// package's private contextKey type (see context.go), so it cannot collide
// with a key defined anywhere else.
const traceIDKey contextKey = "trace_id"

func GetTraceID(ctx context.Context) string {
	if id, ok := ctx.Value(traceIDKey).(string); ok {
		return id
	}
	return ""
}

type responseWriter struct {
	http.ResponseWriter
	status int
	size   int
}

const unmatchedRoute = "unmatched"

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseWriter) Write(b []byte) (int, error) {
	n, err := rw.ResponseWriter.Write(b)
	rw.size += n
	return n, err
}

func generateTraceID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func Logging(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			traceID := r.Header.Get("X-Trace-ID")
			if traceID == "" {
				traceID = generateTraceID()
			}

			ctx := context.WithValue(r.Context(), traceIDKey, traceID)
			r = r.WithContext(ctx)

			rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}

			next.ServeHTTP(rw, r)

			duration := time.Since(start)
			path := routePattern(r)

			method := metricMethod(r.Method)
			metrics.HTTPRequestsTotal.WithLabelValues(method, path, statusBucket(rw.status)).Inc()
			metrics.HTTPRequestDuration.WithLabelValues(method, path).Update(duration.Seconds())
			metrics.HTTPResponseSize.WithLabelValues(method, path).Update(float64(rw.size))

			logLevel := slog.LevelInfo
			if rw.status >= 500 {
				logLevel = slog.LevelError
			} else if rw.status >= 400 {
				logLevel = slog.LevelWarn
			}

			logger.Log(ctx, logLevel, "http request",
				"trace_id", traceID,
				"method", r.Method,
				"path", redactPath(r.URL.Path),
				"status", rw.status,
				"size", rw.size,
				"duration_ms", duration.Milliseconds(),
				"client_ip", clientIP(r),
				"user_agent", truncate(r.UserAgent(), 200),
			)
		})
	}
}

// metricMethod keeps a hostile request method from creating a new Prometheus
// time series. HTTP permits extension methods, but FileMonk only exposes this
// bounded set (including the WebDAV methods it registers).
func metricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions,
		"PROPFIND", "MKCOL", "MOVE", "COPY", "LOCK", "UNLOCK":
		return method
	default:
		return "OTHER"
	}
}

func routePattern(r *http.Request) string {
	if ctx := chi.RouteContext(r.Context()); ctx != nil {
		if pattern := ctx.RoutePattern(); pattern != "" {
			return pattern
		}
	}
	return unmatchedRoute
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !isHexDigit(c) {
			return false
		}
	}
	return true
}

// isHexDigit reports whether c is one of the characters a UUID is built from.
func isHexDigit(c rune) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func statusBucket(status int) string {
	switch {
	case status < 200:
		return "1xx"
	case status < 300:
		return "2xx"
	case status < 400:
		return "3xx"
	case status < 500:
		return "4xx"
	default:
		return "5xx"
	}
}

func redactPath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		lower := strings.ToLower(part)
		if strings.Contains(lower, "token") ||
			strings.Contains(lower, "password") ||
			strings.Contains(lower, "secret") ||
			strings.Contains(lower, "key") {
			if i+1 < len(parts) {
				parts[i+1] = "[REDACTED]"
			}
		}
		// Any long opaque-looking segment, not just 32 characters. A share
		// link's token is 32 random bytes base64url-encoded, which is 43
		// characters — so the exact-length test walked straight past the one
		// credential in this system that travels in a URL path. Anyone with
		// read access to the logs could replay it.
		if len(part) >= 20 && isBase64Like(part) && !isUUID(part) {
			parts[i] = "[TOKEN]"
		}
	}
	return strings.Join(parts, "/")
}

func isBase64Like(s string) bool {
	for _, c := range s {
		if !isBase64Rune(c) {
			return false
		}
	}
	return true
}

func isBase64Rune(c rune) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '='
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
