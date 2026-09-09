package handler

import (
	"errors"
	"net/http"
	"path"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

// revisionStorageKey names the object a restore or copy publishes as a
// file's next version.
func revisionStorageKey(project *model.Project) string {
	return path.Join(project.ID.String(), "revisions", repository.NewUUID().String())
}

// respondReplacementError writes the JSON response for a content replacement
// the repository refused, and reports whether err was such a refusal.
func respondReplacementError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, repository.ErrRevisionConflict):
		w.Header().Set("Upload-Conflict", "revision_conflict")
		JSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "revision_conflict"})
	case errors.Is(err, repository.ErrQuotaExceeded):
		Error(w, http.StatusInsufficientStorage, "storage quota exceeded")
	default:
		return false
	}
	return true
}

// redirectOrStream hands the client a presigned URL when the backend can
// expire one. Local files stream through the handler because their URL may
// be permanent; previews always stream so they stay same-origin.
func redirectOrStream(w http.ResponseWriter, r *http.Request, backend storage.Backend, file *model.File) {
	if r.URL.Query().Get("preview") != "1" && storage.CanExpirePresignedURLs(backend) {
		if url, err := backend.GetPresignedURL(r.Context(), file.StorageKey, file.Name, sharePresignTTL); err == nil {
			http.Redirect(w, r, url, http.StatusTemporaryRedirect)
			return
		}
	}
	reader, err := backend.Get(r.Context(), file.StorageKey)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	serveFileDownload(w, r, file, reader)
}
