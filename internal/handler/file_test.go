package handler

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/model"
)

func TestIsValidFileName(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		want     bool
	}{
		{"valid simple name", "document.pdf", true},
		{"valid with spaces", "my document.pdf", true},
		{"valid with dots", "file.backup.tar.gz", true},
		{"valid unicode", "文件.txt", true},
		{"valid with dashes and underscores", "my-file_v2.txt", true},
		{"empty string", "", false},
		{"too long", string(make([]byte, 256)), false},
		{"contains forward slash", "path/to/file.txt", false},
		{"contains backslash", "path\\to\\file.txt", false},
		{"contains null byte", "file\x00.txt", false},
		{"only single dot", ".", false},
		{"only double dot", "..", false},
		{"hidden file is valid", ".gitignore", true},
		{"ends with dot", "file.", true},
		{"starts with dot and has content", ".hidden", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := files.ValidName(tt.filename)
			if got != tt.want {
				t.Errorf("files.ValidName(%q) = %v, want %v", tt.filename, got, tt.want)
			}
		})
	}
}

func TestValidFileUpdateForMode(t *testing.T) {
	name := "renamed.txt"
	folderID := uuid.New()
	expiresAt := time.Now().Add(time.Hour)
	tests := []struct {
		name string
		req  UpdateFileRequest
		mode fileUpdateMode
		want bool
	}{
		{name: "rename", req: UpdateFileRequest{Name: &name}, mode: fileUpdateName, want: true},
		{name: "rename rejects metadata", req: UpdateFileRequest{Name: &name, ExpiresAt: &expiresAt}, mode: fileUpdateName},
		{name: "move", req: UpdateFileRequest{FolderID: &folderID}, mode: fileUpdateMove, want: true},
		{name: "metadata", req: UpdateFileRequest{ExpiresAt: &expiresAt}, mode: fileUpdateMetadata, want: true},
		{name: "metadata rejects move", req: UpdateFileRequest{FolderID: &folderID, ClearTTL: true}, mode: fileUpdateMetadata},
		{name: "empty legacy update", req: UpdateFileRequest{}, mode: fileUpdateAll},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validFileUpdateForMode(tt.req, tt.mode); got != tt.want {
				t.Fatalf("validFileUpdateForMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFileJSONOmitsStorageKey(t *testing.T) {
	w := httptest.NewRecorder()
	Success(w, &model.File{StorageKey: "private/project/file.txt"})

	if strings.Contains(w.Body.String(), "storage_key") {
		t.Fatalf("file API response exposed storage_key: %s", w.Body.String())
	}
}

type readSeekCloser struct {
	*bytes.Reader
}

func (readSeekCloser) Close() error { return nil }

func TestServeFileDownloadPreservesRangesAndHeaders(t *testing.T) {
	file := &model.File{
		Name:      "report.txt",
		MimeType:  "text/plain",
		SizeBytes: 6,
		UpdatedAt: time.Unix(1700000000, 0),
	}
	r := httptest.NewRequest(http.MethodGet, "/download", nil)
	r.Header.Set("Range", "bytes=1-3")
	w := httptest.NewRecorder()

	serveFileDownload(w, r, file.Content(), readSeekCloser{bytes.NewReader([]byte("abcdef"))})

	if w.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusPartialContent)
	}
	if got := w.Body.String(); got != "bcd" {
		t.Errorf("body = %q, want %q", got, "bcd")
	}
	if got := w.Header().Get("Content-Type"); got != "text/plain" {
		t.Errorf("Content-Type = %q, want %q", got, "text/plain")
	}
	if got := w.Header().Get("Content-Disposition"); !strings.Contains(got, "report.txt") {
		t.Errorf("Content-Disposition = %q, want the filename", got)
	}
	if got := w.Header().Get("Content-Range"); got != "bytes 1-3/6" {
		t.Errorf("Content-Range = %q, want %q", got, "bytes 1-3/6")
	}
}

func TestServeFileDownloadRejectsNonSeekableReader(t *testing.T) {
	file := &model.File{Name: "report.txt", SizeBytes: 7}
	r := httptest.NewRequest(http.MethodGet, "/download", nil)
	w := httptest.NewRecorder()

	serveFileDownload(w, r, file.Content(), io.NopCloser(strings.NewReader("content")))

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(w.Body.String(), "non-seekable") {
		t.Errorf("error body = %q, want a controlled non-seekable error", w.Body.String())
	}
}
