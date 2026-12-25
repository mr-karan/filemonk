package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// TestGetRangeReadsOnlyWhatWasAskedFor covers the read path a mounted drive
// actually uses.
//
// Without ranged reads, a client seeking into a large file pulls every byte
// before it. macOS Finder reads a file's header to decide what it is, and a
// media player seeks constantly, so over WebDAV that is the difference between
// a mount that behaves like a disk and one that re-downloads the file each time
// it is touched.
func TestGetRangeReadsOnlyWhatWasAskedFor(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	ctx := context.Background()
	content := []byte("0123456789abcdefghij")

	if err := backend.Put(ctx, "ranges/file.bin", bytes.NewReader(content), int64(len(content)), "application/octet-stream"); err != nil {
		t.Fatalf("failed to store: %v", err)
	}

	cases := []struct {
		name   string
		offset int64
		length int64
		want   string
	}{
		{"a middle slice", 5, 5, "56789"},
		{"from an offset to the end", 15, 0, "fghij"},
		{"the first byte only", 0, 1, "0"},
		{"the whole object", 0, int64(len(content)), string(content)},
		{"the last byte", 19, 1, "j"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := backend.GetRange(ctx, "ranges/file.bin", tc.offset, tc.length)
			if err != nil {
				t.Fatalf("GetRange failed: %v", err)
			}
			defer func() { _ = r.Close() }()

			got, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("read failed: %v", err)
			}

			if string(got) != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("a missing object errors rather than returning nothing", func(t *testing.T) {
		if _, err := backend.GetRange(ctx, "ranges/absent.bin", 0, 5); err == nil {
			t.Error("reading a range of a missing object must fail, not return empty")
		}
	})
}

// TestRangeSeekerServesHTTPRanges checks the adapter end to end through
// http.ServeContent, which is what the WebDAV handler relies on.
//
// The point of the adapter is that ServeContent does the protocol — 206
// responses, Content-Range, If-Range, unsatisfiable ranges — instead of the
// handler reimplementing it.
func TestRangeSeekerServesHTTPRanges(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	ctx := context.Background()
	content := []byte("0123456789abcdefghij")

	if err := backend.Put(ctx, "ranges/served.bin", bytes.NewReader(content), int64(len(content)), "application/octet-stream"); err != nil {
		t.Fatalf("failed to store: %v", err)
	}

	serve := func(rangeHeader string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/served.bin", nil)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}

		seeker := NewRangeSeeker(ctx, backend, "ranges/served.bin", int64(len(content)))
		defer func() { _ = seeker.Close() }()

		w := httptest.NewRecorder()
		http.ServeContent(w, req, "served.bin", time.Now(), seeker)
		return w
	}

	t.Run("no Range header serves the whole file", func(t *testing.T) {
		got := serve("")
		if got.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", got.Code)
		}
		if got.Body.String() != string(content) {
			t.Errorf("body = %q, want the whole file", got.Body.String())
		}
	})

	t.Run("a range yields 206 and only those bytes", func(t *testing.T) {
		got := serve("bytes=5-9")
		if got.Code != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206 — without it a seeking client "+
				"re-downloads from byte zero", got.Code)
		}
		if got.Body.String() != "56789" {
			t.Errorf("body = %q, want %q", got.Body.String(), "56789")
		}
		if cr := got.Header().Get("Content-Range"); cr != "bytes 5-9/20" {
			t.Errorf("Content-Range = %q, want %q", cr, "bytes 5-9/20")
		}
	})

	t.Run("an open-ended range runs to the end", func(t *testing.T) {
		got := serve("bytes=15-")
		if got.Body.String() != "fghij" {
			t.Errorf("body = %q, want %q", got.Body.String(), "fghij")
		}
	})

	t.Run("a suffix range counts back from the end", func(t *testing.T) {
		got := serve("bytes=-3")
		if got.Body.String() != "hij" {
			t.Errorf("body = %q, want %q", got.Body.String(), "hij")
		}
	})

	t.Run("an unsatisfiable range is refused", func(t *testing.T) {
		if got := serve("bytes=999-1000"); got.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Errorf("status = %d, want 416", got.Code)
		}
	})
}

// TestRangeSeekerHandlesEdges covers the ways http.ServeContent drives a
// seeker, which is not how a hand-written caller would.
//
// ServeContent seeks to the end to size the content and then back to the start
// before serving, so the adapter has to survive that without issuing a request
// for bytes nobody wanted.
func TestRangeSeekerHandlesEdges(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	ctx := context.Background()
	content := []byte("0123456789")

	if err := backend.Put(ctx, "edges/file.bin", bytes.NewReader(content), int64(len(content)), "application/octet-stream"); err != nil {
		t.Fatalf("failed to store: %v", err)
	}

	t.Run("seek to end then back reads from the start", func(t *testing.T) {
		s := NewRangeSeeker(ctx, backend, "edges/file.bin", int64(len(content)))
		defer func() { _ = s.Close() }()

		end, err := s.Seek(0, io.SeekEnd)
		if err != nil {
			t.Fatalf("seek to end failed: %v", err)
		}
		if end != int64(len(content)) {
			t.Errorf("seek end = %d, want %d", end, len(content))
		}

		if _, err := s.Seek(0, io.SeekStart); err != nil {
			t.Fatalf("seek to start failed: %v", err)
		}

		got, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if string(got) != string(content) {
			t.Errorf("got %q, want %q", got, content)
		}
	})

	t.Run("reading at or past the end is EOF, not an error", func(t *testing.T) {
		s := NewRangeSeeker(ctx, backend, "edges/file.bin", int64(len(content)))
		defer func() { _ = s.Close() }()

		if _, err := s.Seek(int64(len(content)), io.SeekStart); err != nil {
			t.Fatalf("seek failed: %v", err)
		}

		buf := make([]byte, 4)
		if _, err := s.Read(buf); !errors.Is(err, io.EOF) {
			t.Errorf("read at end = %v, want io.EOF", err)
		}

		if _, err := s.Seek(999, io.SeekStart); err != nil {
			t.Fatalf("seek past end failed: %v", err)
		}
		if _, err := s.Read(buf); !errors.Is(err, io.EOF) {
			t.Errorf("read past end = %v, want io.EOF", err)
		}
	})

	t.Run("a zero-size object reads as empty", func(t *testing.T) {
		if err := backend.Put(ctx, "edges/empty.bin", bytes.NewReader(nil), 0, "application/octet-stream"); err != nil {
			t.Fatalf("failed to store empty: %v", err)
		}

		s := NewRangeSeeker(ctx, backend, "edges/empty.bin", 0)
		defer func() { _ = s.Close() }()

		got, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("seeking mid-read restarts from the new position", func(t *testing.T) {
		s := NewRangeSeeker(ctx, backend, "edges/file.bin", int64(len(content)))
		defer func() { _ = s.Close() }()

		buf := make([]byte, 3)
		if _, err := io.ReadFull(s, buf); err != nil {
			t.Fatalf("first read failed: %v", err)
		}
		if string(buf) != "012" {
			t.Fatalf("first read = %q, want %q", buf, "012")
		}

		// Jump backwards while a body is open. The open body describes the old
		// position and must not be read from again.
		if _, err := s.Seek(7, io.SeekStart); err != nil {
			t.Fatalf("seek failed: %v", err)
		}

		got, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("read after seek failed: %v", err)
		}
		if string(got) != "789" {
			t.Errorf("after seeking to 7 got %q, want %q", got, "789")
		}
	})

	t.Run("close is idempotent and a negative seek is refused", func(t *testing.T) {
		s := NewRangeSeeker(ctx, backend, "edges/file.bin", int64(len(content)))

		if err := s.Close(); err != nil {
			t.Errorf("first close: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Errorf("second close: %v", err)
		}

		if _, err := s.Seek(-1, io.SeekStart); err == nil {
			t.Error("a negative position should be refused")
		}
	})
}

// spyRangeReader records what was actually asked of storage.
//
// Every earlier range test asserted only on the bytes that came back, which is
// why a seeker that requested the whole rest of the object to serve five bytes
// passed all of them: the response was correct, the request behind it was not.
type spyRangeReader struct {
	inner    RangeReader
	requests []rangeRequest
}

type rangeRequest struct {
	offset int64
	length int64
}

func (s *spyRangeReader) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.requests = append(s.requests, rangeRequest{offset, length})
	return s.inner.GetRange(ctx, key, offset, length)
}

func (s *spyRangeReader) bytesRequested() int64 {
	var total int64
	for _, r := range s.requests {
		total += r.length
	}
	return total
}

// TestRangeSeekerDoesNotFetchTheWholeObject is the test that the visible
// behaviour cannot give you.
//
// Serving `Range: bytes=5-9` correctly is not enough — asking storage for
// everything from byte 5 to the end and then discarding it is invisible from
// the response, is billed, and on a large object is catastrophic. A one-byte
// read from a ten-gigabyte file must not move ten gigabytes.
func TestRangeSeekerDoesNotFetchTheWholeObject(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	ctx := context.Background()

	// Comfortably larger than one window, so "the whole suffix" and "one
	// window" are far apart.
	size := int64(rangeWindow) * 3
	content := bytes.Repeat([]byte("x"), int(size))

	if err := backend.Put(ctx, "spy/big.bin", bytes.NewReader(content), size, "application/octet-stream"); err != nil {
		t.Fatalf("failed to store: %v", err)
	}

	t.Run("a small ranged request stays small", func(t *testing.T) {
		spy := &spyRangeReader{inner: backend}

		req := httptest.NewRequest(http.MethodGet, "/big.bin", nil)
		req.Header.Set("Range", "bytes=5-9")

		seeker := NewRangeSeeker(ctx, spy, "spy/big.bin", size)
		defer func() { _ = seeker.Close() }()

		w := httptest.NewRecorder()
		http.ServeContent(w, req, "big.bin", time.Now(), seeker)

		if w.Code != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206", w.Code)
		}
		if w.Body.Len() != 5 {
			t.Fatalf("served %d bytes, want 5", w.Body.Len())
		}

		if got := spy.bytesRequested(); got > rangeWindow {
			t.Errorf("asked storage for %d bytes to serve 5 — the whole suffix "+
				"was requested and thrown away; on a large object this is the "+
				"entire file", got)
		}
	})

	t.Run("reading straight through still streams the whole object", func(t *testing.T) {
		spy := &spyRangeReader{inner: backend}

		seeker := NewRangeSeeker(ctx, spy, "spy/big.bin", size)
		defer func() { _ = seeker.Close() }()

		got, err := io.ReadAll(seeker)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}

		// Windowing must not truncate: a caller reading to the end gets every
		// byte, across as many requests as that takes.
		if int64(len(got)) != size {
			t.Fatalf("read %d bytes, want %d — windowing truncated the stream", len(got), size)
		}
		if !bytes.Equal(got, content) {
			t.Error("content did not survive windowed reading")
		}

		// And it did not do it one tiny request at a time.
		if len(spy.requests) > 8 {
			t.Errorf("took %d requests to stream %d bytes; the window is too small",
				len(spy.requests), size)
		}
	})

	t.Run("a seek does not re-request what it already holds", func(t *testing.T) {
		spy := &spyRangeReader{inner: backend}

		seeker := NewRangeSeeker(ctx, spy, "spy/big.bin", size)
		defer func() { _ = seeker.Close() }()

		// ServeContent's opening move: size the content, then go back.
		if _, err := seeker.Seek(0, io.SeekEnd); err != nil {
			t.Fatalf("seek failed: %v", err)
		}
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			t.Fatalf("seek failed: %v", err)
		}

		if len(spy.requests) != 0 {
			t.Errorf("sizing the content cost %d storage requests; it should cost none",
				len(spy.requests))
		}
	})
}

// TestOpenSeekableReusesTheOpenObject counts the requests S3 receives, because
// the response is the same however many times the object is fetched.
func TestOpenSeekableReusesTheOpenObject(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), 3*rangeWindow/16)

	var ranges []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			ranges = append(ranges, r.Header.Get("Range"))
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
	}))
	defer server.Close()

	backend, err := NewS3Backend(t.Context(), S3Config{
		Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket",
		AccessKeyID: "test", SecretAccessKey: "test", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, rangeHeader string
		want              []byte
		wantRanges        []string
	}{
		{"a full download is one request", "", content, []string{""}},
		{"a range leaves the open body for one window", "bytes=5-9", content[5:10], []string{"", "bytes=5-8388612"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges = nil
			reader, err := OpenSeekable(t.Context(), backend, "file.bin", int64(len(content)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close() }()

			req := httptest.NewRequest(http.MethodGet, "/file.bin", nil)
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			w := httptest.NewRecorder()
			http.ServeContent(w, req, "file.bin", time.Time{}, reader)

			if !bytes.Equal(w.Body.Bytes(), tc.want) {
				t.Errorf("served %d bytes that differ from the %d expected", w.Body.Len(), len(tc.want))
			}
			if !slices.Equal(ranges, tc.wantRanges) {
				t.Errorf("S3 received GETs with ranges %q, want %q", ranges, tc.wantRanges)
			}
		})
	}
}
