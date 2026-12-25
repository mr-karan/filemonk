package files

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/storage"
)

func zipTestBackend(t *testing.T, get http.HandlerFunc) storage.Backend {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			get(w, r)
		}
	}))
	t.Cleanup(server.Close)
	backend, err := storage.NewS3Backend(t.Context(), storage.S3Config{
		Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket",
		AccessKeyID: "test", SecretAccessKey: "test", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestZIPReaderMatchesOpeningInTurn(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), maxZIPReadAheadSize/8)
	objects := []struct {
		key                    string
		recorded, stored, sent int
	}{
		{"first", 10, 10, 10},
		{"small", 11, 11, 11},
		{"empty", 0, 0, 0},
		{"grown", 12, 40, 40},
		{"shrunk", 40, 12, 12},
		{"interrupted", 40, 40, 12},
		{"interrupted-after-growing", 12, 40, 12},
		{"missing", 13, -1, 0},
		{"limit", maxZIPReadAheadSize, maxZIPReadAheadSize, maxZIPReadAheadSize},
		{"large", len(content), len(content), len(content)},
		{"last", 14, 14, 14},
	}
	backend := zipTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		for _, object := range objects {
			if object.key != path.Base(r.URL.Path) || object.stored < 0 {
				continue
			}
			w.Header().Set("Content-Length", strconv.Itoa(object.stored))
			_, _ = w.Write(content[:object.sent])
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	var archive ZIP
	for _, object := range objects {
		archive.Entries = append(archive.Entries, ZIPEntry{backend: backend, key: object.key, size: int64(object.recorded)})
	}

	read := func(body io.ReadCloser, err error) ([]byte, string) {
		if err != nil {
			return nil, "open failed"
		}
		defer func() { _ = body.Close() }()
		data, err := io.ReadAll(body)
		if err != nil {
			return data, err.Error()
		}
		return data, ""
	}
	reader := archive.Reader(t.Context())
	for i, entry := range archive.Entries {
		want, wantErr := read(entry.open(t.Context()))
		got, gotErr := read(reader.Open(i))
		if !bytes.Equal(got, want) || gotErr != wantErr {
			t.Errorf("%s: read %d bytes and error %q, want %d bytes and %q", entry.key, len(got), gotErr, len(want), wantErr)
		}
	}
	reader.Close()
	checkZIPBudgetReturned(t)
}

func TestZIPReaderStopsFetchesOnClose(t *testing.T) {
	started := make(chan struct{}, 100)
	var running atomic.Int32
	backend := zipTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if path.Base(r.URL.Path) == "0" {
			return
		}
		running.Add(1)
		defer running.Add(-1)
		started <- struct{}{}
		<-r.Context().Done()
	})
	var archive ZIP
	for i := range 100 {
		archive.Entries = append(archive.Entries, ZIPEntry{backend: backend, key: strconv.Itoa(i), size: 1})
	}
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	reader := archive.Reader(ctx)
	body, err := reader.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()

	opened := make(chan error, 1)
	go func() {
		_, err := reader.Open(1)
		opened <- err
	}()
	for range zipReadAhead {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("files were not fetched ahead")
		}
	}
	disconnect()
	if err := <-opened; err == nil {
		t.Error("a file opened after the client disconnected")
	}
	reader.Close()
	checkZIPBudgetReturned(t)
	for deadline := time.Now().Add(10 * time.Second); running.Load() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d requests are still running", running.Load())
		}
	}
	if extra := len(started); extra > 0 {
		t.Errorf("%d more files were fetched than the limit of %d", extra, zipReadAhead)
	}
}

func checkZIPBudgetReturned(t *testing.T) {
	t.Helper()
	if !zipReadAheadBudget.TryAcquire(zipReadAheadBudgetBytes) {
		t.Fatal("a closed reader still holds memory budget")
	}
	zipReadAheadBudget.Release(zipReadAheadBudgetBytes)
}
