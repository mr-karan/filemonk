package handler

import (
	"io"
	"net/http"
	"strconv"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
)

func serveDownload(w http.ResponseWriter, r *http.Request, file *model.File, download *files.Download) {
	if file != nil && serveArchive(w, r, file, download.Backend, func(entry string) bool {
		return download.Record(r.Context(), entry) == nil
	}) {
		return
	}
	_ = download.Record(r.Context(), "")
	if r.URL.Query().Get("preview") != "1" {
		if url := download.Redirect(r.Context()); url != "" {
			http.Redirect(w, r, url, http.StatusTemporaryRedirect)
			return
		}
	}
	reader, err := download.Open(r.Context(), false)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	serveFileDownload(w, r, download.Content, reader)
}

// serveFileDownload streams a file while preserving ServeContent's range and
// conditional-request handling. Storage readers used here must be seekable.
func serveFileDownload(w http.ResponseWriter, r *http.Request, file model.FileContent, reader io.ReadCloser) {
	defer func() { _ = reader.Close() }()

	w.Header().Set("Content-Type", file.MimeType)
	w.Header().Set("Content-Disposition", storage.AttachmentDisposition(file.Name))
	w.Header().Set("Content-Length", strconv.FormatInt(file.SizeBytes, 10))

	seeker, ok := reader.(io.ReadSeeker)
	if !ok {
		// S3 response bodies are sequential streams. Normal downloads use a
		// presigned redirect, but same-origin bounded previews deliberately proxy
		// through this handler and do not require range seeking.
		if r.URL.Query().Get("preview") == "1" {
			_, _ = io.Copy(w, reader)
			return
		}
		InternalError(w, "storage backend returned a non-seekable file")
		return
	}

	http.ServeContent(w, r, file.Name, file.UpdatedAt, seeker)
}
