package middleware

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
)

const minimumUploadBytesPerSecond int64 = 8 << 10

var errUploadTooSlow = errors.New("upload transfer rate is too slow")

const requestFactsKey contextKey = "request_facts"

// RequestInfo captures the client address after RealIP has applied the trusted
// proxy rules.
func RequestInfo(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		via := "web"
		if strings.HasPrefix(r.URL.Path, "/api/") {
			via = "api"
			_, sessionErr := r.Cookie(SessionCookie)
			_, refreshErr := r.Cookie(RefreshCookie)
			if r.Header.Get("Authorization") == "" && (sessionErr == nil || refreshErr == nil) {
				via = "web"
			}
		}
		if r.URL.Path == MCPPath || strings.HasPrefix(r.URL.Path, MCPPath+"/") {
			via = "mcp"
		}
		facts := model.RequestFacts{IPAddress: clientIP(r), UserAgent: r.UserAgent(), Via: via}
		ctx := context.WithValue(r.Context(), requestFactsKey, facts)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ClientIPFromContext returns the recorded client IP, or "" if RequestInfo
// did not run.
func ClientIPFromContext(ctx context.Context) string {
	facts, _ := ctx.Value(requestFactsKey).(model.RequestFacts)
	return facts.IPAddress
}

// RequestFacts captures the resolved user and project alongside the request's
// client information for calls that cross the transport boundary.
func RequestFacts(ctx context.Context) model.RequestFacts {
	facts, _ := ctx.Value(requestFactsKey).(model.RequestFacts)
	if user := GetUserFromContext(ctx); user != nil {
		id := user.ID
		facts.UserID = &id
		facts.ActorLabel = user.Email
		facts.ActorName = user.Name
	}
	if pat := patScope(ctx); pat != nil {
		if pat.App != "" {
			facts.ConnectionID, facts.Client = pat.ID, pat.App
		} else {
			facts.TokenID = pat.ID
		}
	}
	if project := GetProjectFromContext(ctx); project != nil {
		facts.ProjectID = project.ID
		facts.ProjectLabel = project.Name
	}
	return facts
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

func RequestBodyLimit(maxBytes int64, readTimeout time.Duration) func(http.Handler) http.Handler {
	return bodyReadPolicy(maxBytes, readTimeout, false)
}

// UploadReadTimeout applies idle and minimum-rate deadlines. Upload handlers
// set their own protocol and project size limits.
func UploadReadTimeout(readTimeout time.Duration) func(http.Handler) http.Handler {
	return bodyReadPolicy(0, readTimeout, true)
}

func bodyReadPolicy(maxBytes int64, readTimeout time.Duration, streaming bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hasBody := r.Body != nil && r.Body != http.NoBody
			if maxBytes > 0 {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			if readTimeout > 0 && hasBody {
				controller := http.NewResponseController(w)
				if err := controller.SetReadDeadline(time.Now().Add(readTimeout)); err == nil {
					defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
					if streaming {
						r.Body = &uploadDeadlineBody{
							ReadCloser:  r.Body,
							controller:  controller,
							startedAt:   time.Now(),
							idleTimeout: readTimeout,
						}
					} else {
						r.Body = &deadlineBody{ReadCloser: r.Body, controller: controller}
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// deadlineBody lifts the socket deadline at the end of the body. The server keeps
// reading the connection to notice a client that leaves, and a deadline there
// would cancel the request while its response is still being sent.
type deadlineBody struct {
	io.ReadCloser
	controller *http.ResponseController
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		_ = b.controller.SetReadDeadline(time.Time{})
	}
	return n, err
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
	if errors.Is(err, io.EOF) {
		_ = b.controller.SetReadDeadline(time.Time{})
	}

	elapsed := time.Since(b.startedAt)
	if elapsed > b.idleTimeout {
		required := int64((elapsed - b.idleTimeout).Seconds() * float64(minimumUploadBytesPerSecond))
		if b.readBytes < required {
			return n, errUploadTooSlow
		}
	}
	return n, err
}
