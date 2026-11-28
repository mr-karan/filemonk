package storage

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/metrics"
)

func TestLocalBackendMetrics(t *testing.T) {
	handler := metrics.Handler(func() metrics.DBPoolStats { return metrics.DBPoolStats{} })
	scrape := func() string {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return res.Body.String()
	}
	readMetric := func(body, series string) int64 {
		for line := range strings.SplitSeq(body, "\n") {
			if value, ok := strings.CutPrefix(line, series+" "); ok {
				var n int64
				if _, err := fmt.Sscan(value, &n); err != nil {
					t.Fatal(err)
				}
				return n
			}
		}
		return 0
	}
	before := scrape()
	ctx := t.Context()

	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Put(ctx, "metrics.txt", strings.NewReader("abcdef"), -1, ""); err != nil {
		t.Fatal(err)
	}

	file, err := backend.Get(ctx, "metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	seeker, ok := file.(io.ReadSeekCloser)
	if !ok {
		t.Fatal("a local object must remain seekable")
	}
	if _, err := seeker.Seek(4, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, file); n != 2 || err != nil {
		t.Fatalf("copied %d bytes, want 2: %v", n, err)
	}
	part, err := backend.GetRange(ctx, "metrics.txt", 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = part.Close() }()
	if _, err := io.ReadFull(part, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	if missing, err := backend.Get(ctx, "missing.txt"); err == nil {
		_ = missing.Close()
		t.Fatal("expected GET to fail for a missing file")
	}

	after := scrape()
	for series, want := range map[string]int64{
		`filemonk_storage_bytes_transferred_total{backend="local",direction="upload"}`:             6,
		`filemonk_storage_bytes_transferred_total{backend="local",direction="download"}`:           3,
		`filemonk_storage_operation_errors_total{backend="local",operation="get"}`:                 1,
		`filemonk_storage_operation_duration_seconds_count{backend="local",operation="get_range"}`: 1,
	} {
		if got := readMetric(after, series) - readMetric(before, series); got != want {
			t.Errorf("%s increased by %d, want %d", series, got, want)
		}
	}
}
