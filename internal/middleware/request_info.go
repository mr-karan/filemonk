package middleware

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const minimumUploadBytesPerSecond int64 = 8 << 10

var errUploadTooSlow = errors.New("upload transfer rate is too slow")

const (
	// clientIPKey and userAgentKey use the package's private contextKey type
	// (see context.go), so they cannot collide with another package's keys.
	clientIPKey  contextKey = "client_ip"
	userAgentKey contextKey = "user_agent"
)

// RequestInfo attaches the client IP and user agent to the request context so
// the audit log can record who acted and from where.
//
// Mount this after RealIP, which resolves forwarded headers into RemoteAddr.
//
// RealIP trusts X-Forwarded-For only from configured proxies. Read RemoteAddr
// here so this middleware uses the address RealIP approved.
func RequestInfo(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := WithRequestInfo(r.Context(), clientIP(r), r.UserAgent())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// WithRequestInfo attaches captured request facts to ctx.
func WithRequestInfo(ctx context.Context, ip, userAgent string) context.Context {
	ctx = context.WithValue(ctx, clientIPKey, ip)
	return context.WithValue(ctx, userAgentKey, userAgent)
}

// ClientIPFromContext returns the recorded client IP, or "" if RequestInfo
// did not run. An empty value is deliberate: it stores as NULL rather than a
// plausible-looking placeholder that would hide a missing middleware.
func ClientIPFromContext(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey).(string)
	return ip
}

// UserAgentFromContext returns the recorded user agent, or "".
func UserAgentFromContext(ctx context.Context) string {
	ua, _ := ctx.Value(userAgentKey).(string)
	return ua
}

// clientIP reports the peer address, which RealIP may already have
// rewritten from a forwarded header. Nothing is re-parsed here: one place
// decides what the client's address is.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// RequestBodyLimit applies the instance-wide body limit to ordinary requests.
//
// Upload handlers apply project and protocol limits. This middleware skips TUS,
// WebDAV, share drops, and shared-folder uploads because a lower global limit
// would break resumability or override the configured upload limit. It limits
// every other request, including JSON and form bodies.
func RequestBodyLimit(maxBytes int64, readTimeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upload := uploadProtocolRequest(r)
			if maxBytes > 0 && !upload {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			if readTimeout > 0 {
				controller := http.NewResponseController(w)
				if err := controller.SetReadDeadline(time.Now().Add(readTimeout)); err == nil {
					defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
					if upload {
						r.Body = &uploadDeadlineBody{
							ReadCloser:  r.Body,
							controller:  controller,
							startedAt:   time.Now(),
							idleTimeout: readTimeout,
						}
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// uploadDeadlineBody renews the socket deadline when an upload makes progress
// and rejects sustained trickle uploads after one timeout-sized grace period.
// This lets large legitimate transfers outlive the ordinary body deadline
// without allowing a client to occupy a connection indefinitely.
type uploadDeadlineBody struct {
	io.ReadCloser
	controller  *http.ResponseController
	startedAt   time.Time
	idleTimeout time.Duration
	readBytes   int64
}

func (b *uploadDeadlineBody) Read(p []byte) (int, error) {
	_ = b.controller.SetReadDeadline(time.Now().Add(b.idleTimeout))
	n, err := b.ReadCloser.Read(p)
	b.readBytes += int64(n)

	elapsed := time.Since(b.startedAt)
	if elapsed > b.idleTimeout {
		required := int64((elapsed - b.idleTimeout).Seconds() * float64(minimumUploadBytesPerSecond))
		if b.readBytes < required {
			return n, errUploadTooSlow
		}
	}
	return n, err
}

func uploadProtocolRequest(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/dav/") {
		return true
	}
	// A shared-folder grantee uploads multipart data at this route. It has its
	// own project-derived limit in SharedHandler, so treating it as an ordinary
	// JSON request would silently impose the instance API limit instead.
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/shared/folders/") &&
		strings.HasSuffix(r.URL.Path, "/files") {
		return true
	}
	for _, segment := range strings.Split(strings.Trim(r.URL.Path, "/"), "/") {
		if segment == "upload" {
			return true
		}
	}
	return false
}
