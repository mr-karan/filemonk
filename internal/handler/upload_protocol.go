package handler

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

const tusVersion = "1.0.0"

func (h *UploadHandler) tusProtocol(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.setTusHeaders(w)
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodOptions && r.Header.Get("Tus-Resumable") != tusVersion {
			http.Error(w, "unsupported TUS version", http.StatusPreconditionFailed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *UploadHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Tus-Max-Size")
	if project := middleware.GetProjectFromContext(r.Context()); project != nil {
		if size := h.sessions.ProjectSizeLimit(r.Context(), project.ID); size > 0 {
			w.Header().Set("Tus-Max-Size", strconv.FormatInt(size, 10))
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func serveUploadReceipt(w http.ResponseWriter, r *http.Request, receipt *repository.UploadReceipt) {
	size := receipt.SizeBytes
	w.Header().Set("Upload-Offset", strconv.FormatInt(size, 10))
	w.Header().Set("Upload-Length", strconv.FormatInt(size, 10))
	w.Header().Set("X-File-Id", receipt.FileID.String())
	w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(receipt.Filename)))
	if r.Method == http.MethodPatch {
		if !checkPatchHeaders(w, r, size) {
			return
		}
		var extra [1]byte
		if n, err := r.Body.Read(extra[:]); n != 0 || (err != nil && err != io.EOF) {
			http.Error(w, "upload is already complete", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
}

func checkPatchHeaders(w http.ResponseWriter, r *http.Request, expectedOffset int64) bool {
	offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset != expectedOffset {
		http.Error(w, "offset mismatch", http.StatusConflict)
		return false
	}
	if r.Header.Get("Content-Type") != "application/offset+octet-stream" {
		http.Error(w, "invalid content type", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

func respondUploadPublicationError(w http.ResponseWriter, r *http.Request, err error) {
	if files.TerminalUploadError(err) {
		w.Header().Set("Upload-Failed", "true")
	}
	if writeTUSPublicationError(w, err) {
		return
	}
	slog.ErrorContext(r.Context(), "failed to publish staged upload", "error", err)
	if _, counted := errors.AsType[*files.PublicationError](err); !counted {
		recordUploadFailure(r, "tus", http.StatusServiceUnavailable)
	}
	http.Error(w, "upload could not be published; resume to retry", http.StatusServiceUnavailable)
}

func (h *UploadHandler) setTusHeaders(w http.ResponseWriter) {
	w.Header().Set("Tus-Resumable", tusVersion)
	w.Header().Set("Tus-Version", tusVersion)
	if max := h.sessions.InstanceSizeLimit(); max > 0 {
		w.Header().Set("Tus-Max-Size", strconv.FormatInt(max, 10))
	}
	extensions := "creation,termination"
	if h.sessions.ExpirationEnabled() {
		extensions += ",expiration"
	}
	w.Header().Set("Tus-Extension", extensions)
}

func setUploadExpiry(w http.ResponseWriter, session *files.UploadSession) {
	if expiry := session.ExpiresAt(); !expiry.IsZero() {
		w.Header().Set("Upload-Expires", expiry.UTC().Format(http.TimeFormat))
	}
}

// setPublishedHeaders names the file an upload became. A nil file means the
// publication is still running; the client polls HEAD until these appear.
func setPublishedHeaders(w http.ResponseWriter, file *model.File) {
	if file == nil {
		return
	}
	w.Header().Set("X-File-Id", file.ID.String())
	w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(file.Name)))
}

func parseUploadMetadata(header string) (map[string]string, error) {
	metadata := make(map[string]string)
	if header == "" {
		return metadata, nil
	}
	if len(header) > 8192 {
		return nil, fmt.Errorf("upload metadata exceeds 8 KiB")
	}

	pairs := strings.Split(header, ",")
	for _, pair := range pairs {
		pair = strings.TrimSpace(pair)
		parts := strings.SplitN(pair, " ", 2)
		key := parts[0]
		if key == "" || strings.IndexFunc(key, func(r rune) bool { return r <= 32 || r >= 127 }) >= 0 {
			return nil, fmt.Errorf("invalid metadata key")
		}
		if _, exists := metadata[key]; exists {
			return nil, fmt.Errorf("duplicate metadata key")
		}
		encoded := ""
		if len(parts) == 2 {
			encoded = parts[1]
		}
		value, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("decoding upload metadata: %w", err)
		}

		metadata[key] = string(value)
	}

	return metadata, nil
}

func countUpload(r *http.Request, protocol string, file *model.File, err error) {
	switch {
	case err == nil:
		metrics.UploadOperations.WithLabelValues(protocol, "completed").Inc()
		metrics.UploadBytesTotal.AddInt64(file.SizeBytes)
	// A full quota is a 507, but not a fault in this instance.
	case classifyFileError(err).status == 0:
		recordUploadFailure(r, protocol, http.StatusInternalServerError)
	}
}

// Only 5xx. A 4xx is the client being told something true — a duplicate name, a
// bad offset, a file over the limit — and counting those as failures would make
// the rate track how often people make mistakes rather than whether this
// instance is working, which is the opposite of an alert. A client that leaves
// cancels the request, and the error that follows says nothing about either.
func recordUploadFailure(r *http.Request, protocol string, status int) {
	if status < 500 || r.Context().Err() != nil {
		return
	}
	metrics.UploadOperations.WithLabelValues(protocol, "failure").Inc()
}
