package handler

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

// uploadToLink accepts an anonymous upload through a file-drop link.
//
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

	folder, err := h.tree.GetFolder(r.Context(), share.ResourceID)
	if err != nil || folder == nil {
		NotFound(w, "share link not found")
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to resolve project")
		return
	}

	// Throttle by token and by client address. A drop link is a standing
	// invitation to an unauthenticated internet; without a ceiling on the rate,
	// one link is enough to fill the project's storage as fast as the network
	// allows, and the per-file size limit does nothing about aggregate volume.
	//
	// Both keys are needed: per-token alone lets a caller spread load across
	// every link they can find, per-address alone is defeated by a botnet but
	// still raises the cost of the single-host case.
	if !h.dropLimiter.Allow("token:"+share.Token) || !h.dropLimiter.Allow("addr:"+middleware.ClientIPFromContext(r.Context())) {
		TooManyRequests(w, "too many uploads, try again later")
		return
	}

	part, header, ok := multipartFile(w, r, h.operations.SharedUploadLimit(r.Context(), project.ID))
	if !ok {
		return
	}
	defer func() { _ = part.Close() }()

	name, err := sanitizeFilename(header.Filename)
	if err != nil {
		BadRequest(w, "invalid filename")
		return
	}

	actor := requestActor(r, files.ResourceAccess)
	record, err := h.operations.Upload(r.Context(), actor, project, files.Upload{
		FolderID: folder.ID, Name: name, Size: header.Size, MimeType: header.Header.Get("Content-Type"), Body: part,
	}, share)
	if err != nil {
		writeJSONFileError(w, err, publicUploadErrors)
		return
	}
	metrics.UploadOperations.WithLabelValues("share_link", "completed").Inc()
	metrics.UploadBytesTotal.AddInt64(record.SizeBytes)
	Created(w, map[string]any{"name": record.Name, "size_bytes": record.SizeBytes})
}
