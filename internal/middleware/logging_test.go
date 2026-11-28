package middleware

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	vm "github.com/VictoriaMetrics/metrics"
	"github.com/go-chi/chi/v5"
)

func TestLoggingUsesBoundedRouteLabels(t *testing.T) {
	const token = "share-token-with-more-than-enough-entropy-1234567890"

	r := chi.NewRouter()
	r.Use(Logging(slog.New(slog.NewTextHandler(io.Discard, nil))))
	r.Get("/share/{token}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/share/"+token, nil)
	r.ServeHTTP(httptest.NewRecorder(), req)

	var buf bytes.Buffer
	vm.WritePrometheus(&buf, false)
	out := buf.String()
	want := `filemonk_http_requests_total{method="GET",path="/share/{token}",status="2xx"}`
	if !strings.Contains(out, want) {
		t.Fatalf("metrics did not use the route pattern %q", want)
	}
	if strings.Contains(out, token) {
		t.Fatalf("metrics contain the raw share token")
	}

	const webdavPath = "/dav/project/folders/a/random-file-name"
	r.Get("/dav/{slug}/*", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, webdavPath, nil))

	buf.Reset()
	vm.WritePrometheus(&buf, false)
	out = buf.String()
	if !strings.Contains(out, `filemonk_http_requests_total{method="GET",path="/dav/{slug}/*",status="2xx"}`) {
		t.Fatalf("metrics did not use the WebDAV route pattern")
	}
	if strings.Contains(out, webdavPath) {
		t.Fatalf("metrics contain the raw WebDAV path")
	}

	const random404 = "/not-found/opaque-404-value-987654321"
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, random404, nil))

	buf.Reset()
	vm.WritePrometheus(&buf, false)
	out = buf.String()
	if !strings.Contains(out, `filemonk_http_requests_total{method="GET",path="unmatched",status="4xx"}`) {
		t.Fatalf("metrics did not use the unmatched-route fallback")
	}
	if strings.Contains(out, random404) {
		t.Fatalf("metrics contain the raw unmatched path")
	}
}

func TestLoggingBoundsUnknownMethodMetricLabels(t *testing.T) {
	r := chi.NewRouter()
	r.Use(Logging(slog.New(slog.NewTextHandler(io.Discard, nil))))
	r.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	req := httptest.NewRequest("ATTACKER-METHOD", "/", nil)
	r.ServeHTTP(httptest.NewRecorder(), req)

	var buf bytes.Buffer
	vm.WritePrometheus(&buf, false)
	if !strings.Contains(buf.String(), `filemonk_http_requests_total{method="OTHER",path="unmatched",status="4xx"}`) {
		t.Fatalf("unknown method did not use the bounded OTHER label: %s", buf.String())
	}
	if strings.Contains(buf.String(), "ATTACKER-METHOD") {
		t.Fatal("raw unknown request method was emitted as a metric label")
	}
}

func TestLoggingPreservesStreamingAndReadDeadlines(t *testing.T) {
	recorder := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	handler := Logging(slog.New(slog.DiscardHandler))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("logging writer hid http.Flusher")
		} else {
			flusher.Flush()
		}
		if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil {
			t.Errorf("logging writer hid read deadlines: %v", err)
		}
	}))
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if !recorder.Flushed {
		t.Error("flush did not reach the underlying writer")
	}
}
