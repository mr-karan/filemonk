package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
)

func archiveFixture(t *testing.T, names ...string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, name := range names {
		entry, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, "contents of "+name); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestArchiveServing(t *testing.T) {
	backend, err := storage.NewLocalBackend(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	data := archiveFixture(t, "nested/notes.txt", "../unsafe.txt", "same.txt", "same.txt")
	file := &model.File{Name: "bundle.zip", StorageKey: "bundle", SizeBytes: int64(len(data))}
	if err := backend.Put(t.Context(), file.StorageKey, bytes.NewReader(data), file.SizeBytes, "application/zip"); err != nil {
		t.Fatal(err)
	}
	t.Run("listing does not admit a download and flags unsafe entries", func(t *testing.T) {
		rr := httptest.NewRecorder()
		serveArchive(rr, httptest.NewRequest(http.MethodGet, "/download?archive=list", nil), file, backend, func(string) bool {
			t.Fatal("listing consumed a download")
			return false
		})
		if rr.Code != http.StatusOK {
			t.Fatalf("listing failed: %d %s", rr.Code, rr.Body.String())
		}
		var result struct {
			Data struct {
				Entries []archiveEntry `json:"entries"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Data.Entries) != 4 || result.Data.Entries[1].Reason != "Unsafe entry path" {
			t.Fatalf("unexpected listing: %+v", result.Data.Entries)
		}
	})
	t.Run("member download preserves bytes and forces an attachment", func(t *testing.T) {
		rr := httptest.NewRecorder()
		admitted := ""
		serveArchive(rr, httptest.NewRequest(http.MethodGet, "/download?archive=entry&entry=0", nil), file, backend, func(name string) bool {
			admitted = name
			return true
		})
		if rr.Code != http.StatusOK || rr.Body.String() != "contents of nested/notes.txt" || admitted != "nested/notes.txt" {
			t.Fatalf("download failed: %d %q, admission=%q", rr.Code, rr.Body.String(), admitted)
		}
		if rr.Header().Get("Content-Type") != "application/octet-stream" || !strings.Contains(rr.Header().Get("Content-Disposition"), "notes.txt") || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("unsafe download headers: %v", rr.Header())
		}
	})
	for _, query := range []string{"archive=entry&entry=1", "archive=entry&entry=-1", "archive=entry&entry=99", "archive=entry&entry=../notes.txt", "archive=invalid"} {
		t.Run(query, func(t *testing.T) {
			rr := httptest.NewRecorder()
			serveArchive(rr, httptest.NewRequest(http.MethodGet, "/download?"+query, nil), file, backend, func(string) bool {
				t.Fatal("invalid entry consumed a download")
				return false
			})
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("expected rejection, got %d", rr.Code)
			}
		})
	}
	t.Run("admission refusal returns no member bytes", func(t *testing.T) {
		rr := httptest.NewRecorder()
		serveArchive(rr, httptest.NewRequest(http.MethodGet, "/download?archive=entry&entry=0", nil), file, backend, func(string) bool {
			NotFound(rr, "download limit reached")
			return false
		})
		if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "contents of") {
			t.Fatalf("admission bypass: %d %s", rr.Code, rr.Body.String())
		}
	})
	t.Run("CRC failure returns an error before admission", func(t *testing.T) {
		data[bytes.Index(data, []byte("contents of"))] ^= 1
		if err := backend.Put(t.Context(), file.StorageKey, bytes.NewReader(data), file.SizeBytes, "application/zip"); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		serveArchive(rr, httptest.NewRequest(http.MethodGet, "/download?archive=entry&entry=0", nil), file, backend, func(string) bool {
			t.Fatal("corrupt member consumed a download")
			return false
		})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("corrupt data accepted: %d", rr.Code)
		}
	})
}

func TestArchiveLimits(t *testing.T) {
	data := archiveFixture(t, "notes.txt")
	for _, tc := range []struct {
		name   string
		offset int
		value  uint32
	}{
		{"too many entries", 8, 1001 | 1001<<16},
		{"ZIP64", 12, 0xffffffff},
		{"oversized directory", 12, maxArchiveDirectory + 1},
		{"split archive", 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			corrupt := bytes.Clone(data)
			binary.LittleEndian.PutUint32(corrupt[len(corrupt)-22+tc.offset:], tc.value)
			if _, err := checkArchiveDirectory(bytes.NewReader(corrupt), int64(len(corrupt))); err == nil {
				t.Fatal("invalid directory accepted")
			}
		})
	}
	for _, header := range []zip.FileHeader{
		{Name: "/absolute.txt"}, {Name: "a\\b"}, {Name: "a/../b"}, {Name: "C:drive"},
		{Name: "control\x00"}, {Name: "encrypted", Flags: 1}, {Name: "method", Method: 99},
		{Name: "big", UncompressedSize64: maxArchiveMember + 1},
		{Name: "bomb", UncompressedSize64: 100000, CompressedSize64: 1},
	} {
		if archiveEntryReason(&zip.File{FileHeader: header}) == "" {
			t.Errorf("unsafe member accepted: %q", header.Name)
		}
	}
}

func TestArchiveRangeBudget(t *testing.T) {
	backend, err := storage.NewLocalBackend(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("data"), archiveReadBlock)
	if err := backend.Put(t.Context(), "archive", bytes.NewReader(content), int64(len(content)), "application/zip"); err != nil {
		t.Fatal(err)
	}
	reader := &archiveReaderAt{ctx: t.Context(), backend: backend, key: "archive", size: int64(len(content)), remaining: archiveReadBlock}
	buffer := make([]byte, 5)
	if _, err := reader.ReadAt(buffer, archiveReadBlock+3); err != nil {
		t.Fatal(err)
	}
	if string(buffer) != string(content[archiveReadBlock+3:archiveReadBlock+8]) {
		t.Fatal("range returned wrong bytes")
	}
	if _, err := reader.ReadAt(buffer, 0); err == nil {
		t.Fatal("read budget was ignored")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reader.ctx = ctx
	if _, err := reader.ReadAt(buffer, archiveReadBlock+3); err == nil {
		t.Fatal("cancelled read used cached bytes")
	}
}
