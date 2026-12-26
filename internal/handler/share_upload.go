package handler

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

// This is a single bounded request rather than a resumable TUS session, on
// purpose. The resumable path keeps server-side session state keyed by an
// upload id; exposing that to unauthenticated callers would let anyone hold
// storage and database rows open. A drop is one request that either lands
// whole or leaves nothing behind.
//
// A drop link grants *write* only. It never lists or serves the folder, so
// people who submit a file cannot read what anyone else submitted.
func (h *ShareHandler) uploadToLink(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	if share.HasPassword && !h.validateSharePassword(w, r, share) {
		return
	}

	folder, err := h.tree.GetProjectFolder(r.Context(), share.ResourceID, share.ProjectID)
	if err != nil {
		InternalError(w, "failed to get folder")
		return
	}
	if folder == nil {
		NotFound(w, "share link not found")
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to resolve project")
		return
	}

	// The per-address limit covers callers using several links. The per-token
	// limit covers callers spreading requests across addresses.
	if !h.dropLimiter.Allow("token:"+share.Token) || !h.dropLimiter.Allow("addr:"+middleware.ClientIPFromContext(r.Context())) {
		TooManyRequests(w, "too many uploads, try again later")
		return
	}

	part, header, ok := multipartFile(w, r, h.operations.SharedUploadLimit(r.Context(), project.ID))
	if !ok {
		return
	}
	defer func() { _ = part.Close() }()

	name, err := files.SanitizeUploadName(header.Filename)
	if err != nil {
		BadRequest(w, "invalid filename")
		return
	}

	actor := linkActor(r, share)
	record, err := h.operations.Upload(r.Context(), actor, project, files.Upload{
		FolderID: folder.ID, Name: name, Size: header.Size, MimeType: header.Header.Get("Content-Type"), Body: part,
	})
	if err != nil {
		// A full quota is a 507, but not a fault in this instance.
		if classifyFileError(err).status == 0 {
			recordUploadFailure(r, "share_link", http.StatusInternalServerError)
		}
		writeJSONUploadError(w, err, "failed to upload file")
		return
	}
	h.mail.RecordFileDrop(r.Context(), share.ID, record.ID)
	metrics.UploadOperations.WithLabelValues("share_link", "completed").Inc()
	metrics.UploadBytesTotal.AddInt64(record.SizeBytes)
	Created(w, map[string]any{"name": record.Name, "size_bytes": record.SizeBytes})
}
