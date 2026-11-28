package handler

import (
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
)

type downloadMode uint8

const (
	apiDownload downloadMode = iota
	linkDownload
	davDownload
)

func serveDownload(w http.ResponseWriter, r *http.Request, file *model.File, download *files.Download, mode downloadMode) {
	ctx := r.Context()
	record := func(entry string) bool {
		return writeDownloadRecordError(w, r, download.Record(ctx, entry))
	}
	if file != nil && serveArchive(w, r, file, download.Backend, record) {
		return
	}
	if mode != linkDownload && !record("") {
		return
	}
	if mode != davDownload && r.URL.Query().Get("preview") != "1" {
		if url := download.Redirect(ctx); url != "" {
			if mode != linkDownload || record("") {
				http.Redirect(w, r, url, http.StatusTemporaryRedirect)
			}
			return
		}
	}
	reader, err := download.Open(ctx, mode == davDownload)
	if err != nil {
		writeJSONFileError(w, err, "failed to get file")
		return
	}
	// Public links reserve the download after confirming the object is readable.
	if mode == linkDownload && !record("") {
		_ = reader.Close()
		return
	}
	if mode != davDownload && r.URL.Query().Get("preview") == "1" && download.Content.MimeType == "application/pdf" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": download.Content.Name}))
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Content-Security-Policy", "object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'self'; sandbox")
	}
	serveFileDownload(w, r, download.Content, reader)
}

func writeDownloadRecordError(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return true
	}
	if classifyFileError(err).status == 0 {
		slog.ErrorContext(r.Context(), "failed to record download", "trace_id", middleware.GetTraceID(r.Context()), "error", err)
	}
	writeJSONFileError(w, err, "failed to process download")
	return false
}

func serveFileDownload(w http.ResponseWriter, r *http.Request, file model.FileContent, reader io.ReadSeekCloser) {
	defer func() { _ = reader.Close() }()

	headers := w.Header()
	if headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", file.MimeType)
	}
	if headers.Get("Content-Disposition") == "" {
		headers.Set("Content-Disposition", storage.AttachmentDisposition(file.Name))
	}
	headers.Set("Content-Length", strconv.FormatInt(file.SizeBytes, 10))

	http.ServeContent(w, r, file.Name, file.UpdatedAt, reader)
}
