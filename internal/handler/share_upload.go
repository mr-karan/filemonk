package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"time"

	"fmt"
	"github.com/go-chi/chi/v5"

	"github.com/google/uuid"

	"errors"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// UploadToLink accepts an anonymous upload through a file-drop link.
//
// This is a single bounded request rather than a resumable TUS session, on
// purpose. The resumable path keeps server-side session state keyed by an
// upload id; exposing that to unauthenticated callers would let anyone hold
// storage and database rows open. A drop is one request that either lands
// whole or leaves nothing behind.
//
// A drop link grants *write* only. It never lists or serves the folder, so
// people who submit a file cannot read what anyone else submitted.
func (h *ShareHandler) UploadToLink(w http.ResponseWriter, r *http.Request) {
	if !h.settings.Get().ShareAllowUploadLinks {
		NotFound(w, "share link not found")
		return
	}

	token := chi.URLParam(r, "token")

	share, err := h.shareRepo.GetByToken(r.Context(), token)
	if err != nil {
		InternalError(w, "failed to get share link")
		return
	}

	// One response for every reason a drop is unavailable, so the endpoint
	// can't be used to discover which tokens exist.
	if share == nil || !share.IsActive || !share.AllowUpload ||
		share.ResourceType != model.ResourceTypeFolder ||
		(share.ExpiresAt != nil && time.Now().After(*share.ExpiresAt)) {
		NotFound(w, "share link not found")
		return
	}

	if share.HasPassword && !h.validateSharePassword(w, r, share) {
		return
	}

	folder, err := h.folderRepo.GetByID(r.Context(), share.ResourceID)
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
	if !h.dropLimiter.Allow("token:"+token) || !h.dropLimiter.Allow("addr:"+middleware.ClientIPFromContext(r.Context())) {
		TooManyRequests(w, "too many uploads, try again later")
		return
	}

	// A zero MaxFileSizeBytes means "no limit", which is a reasonable thing for
	// an admin to say about people who have logged in. It is not a reasonable
	// thing to extend to anonymous callers, who used to get no MaxBytesReader
	// at all and could therefore stream until the disk filled. Anonymous drops
	// always have a ceiling.
	maxSize := h.limits.ForProject(r.Context(), project.ID).MaxFileSizeBytes
	if maxSize <= 0 || maxSize > maxAnonymousDropBytes {
		maxSize = maxAnonymousDropBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSize+1<<20)

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		BadRequest(w, "invalid upload")
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		BadRequest(w, "file is required")
		return
	}
	defer func() { _ = file.Close() }()

	if header.Size > maxSize {
		Error(w, http.StatusRequestEntityTooLarge, "file too large")
		return
	}

	name, err := sanitizeFilename(header.Filename)
	if err != nil {
		BadRequest(w, "invalid filename")
		return
	}
	policy := h.settings.UploadPolicy()
	if !policy.Allows(name) {
		FileTypeNotAllowed(w, name, policy)
		return
	}

	// An early rejection so a caller who is obviously over the line does not
	// get to stream gigabytes first. The binding check happens under a lock at
	// publish time, below.
	if project.StorageQuotaBytes != nil {
		used, err := h.projectRepo.GetStorageUsed(r.Context(), project.ID)
		if err != nil {
			// A quota that cannot be read is not a quota that has been met.
			// This used to admit the upload on error, which turned a database
			// hiccup into an unlimited-storage window for anonymous callers.
			InternalError(w, "failed to check storage quota")
			return
		}
		if used+header.Size > *project.StorageQuotaBytes {
			Error(w, http.StatusInsufficientStorage, "storage quota exceeded")
			return
		}
	}

	fileID := uuid.New()
	storageKey := buildStorageKey(project.ID, folder.Path, fileID.String(), name)

	hasher := sha256.New()
	backend := h.storageManager.GetBackendForProject(project)

	if err := backend.Put(r.Context(), storageKey, io.TeeReader(file, hasher), header.Size, header.Header.Get("Content-Type")); err != nil {
		InternalError(w, "failed to store file")
		return
	}

	record := &model.File{
		ID:             fileID,
		FolderID:       folder.ID,
		Name:           name,
		SizeBytes:      header.Size,
		MimeType:       header.Header.Get("Content-Type"),
		StorageKey:     storageKey,
		ChecksumSHA256: hex.EncodeToString(hasher.Sum(nil)),
		Metadata:       model.JSONB{"uploaded_via": "share_link"},
		// Attributed to whoever created the link: the uploader is anonymous,
		// but the file still needs an owner who can be held accountable.
		UploadedBy: share.CreatedBy,
		ExpiresAt:  h.limits.ExpiresAt(r.Context(), folder.ProjectID, folder.ID, nil),
	}

	// Publishing decides the quota under a lock on the project rather than
	// trusting the check above. Two anonymous drops that both read the same
	// "used" total would otherwise both conclude there was room and both
	// commit, and the endpoint needs no credentials to reach.
	//
	// The link is re-read there too. It was checked at the door, before a body
	// of the uploader's choosing arrived, and it can be revoked or expire in
	// between. An anonymous drop has no principal to re-authorize, so the link
	// is the authority and it is the thing to look at again.
	if err := h.projectRepo.CreateFileWithinQuotaChecked(r.Context(), project.ID, record, h.fileRepo,
		UploadLinkStillUsable(share.ID)); err != nil {
		// Don't leave an orphaned object behind if the row can't be written.
		_ = backend.Delete(context.Background(), storageKey)

		switch {
		case errors.Is(err, ErrShareLinkNoLongerUsable):
			NotFound(w, "share link not found")
		case errors.Is(err, repository.ErrQuotaExceeded):
			Error(w, http.StatusInsufficientStorage, "storage quota exceeded")
		case isDuplicateError(err):
			UploadNameConflict(w, model.UploadConflictError)
		default:
			InternalError(w, "failed to record upload")
		}
		return
	}

	metrics.UploadOperations.WithLabelValues("share_link", "completed").Inc()
	metrics.UploadBytesTotal.AddInt64(record.SizeBytes)

	h.auditService.LogWithRequest(r, &service.AuditEntry{
		// No UserID: the uploader is anonymous by design.
		ActorLabel:   "anonymous via share link",
		Action:       "share.upload",
		ResourceType: "file",
		ResourceID:   record.ID,
		ProjectID:    project.ID,
		ProjectLabel: project.Name,
		Metadata:     model.JSONB{"name": record.Name, "size_bytes": record.SizeBytes},
	})

	Created(w, map[string]any{"name": record.Name, "size_bytes": record.SizeBytes})
}

// maxAnonymousDropBytes caps a single anonymous submission when the instance
// has no file size limit configured. Large enough not to interfere with the
// documents a drop link is for, small enough that one request cannot be a
// denial-of-service on its own.
const maxAnonymousDropBytes = 2 << 30 // 2 GiB
// ErrShareLinkNoLongerUsable means the upload link stopped being valid while
// the upload it authorized was still in flight.
var ErrShareLinkNoLongerUsable = errors.New("share link is no longer usable")

// UploadLinkStillUsable re-reads the link inside the publication transaction.
func UploadLinkStillUsable(linkID uuid.UUID) repository.FolderMutationCheck {
	return func(ctx context.Context, folder repository.FolderSnapshot, access repository.TxAccess) error {
		usable, err := access.ShareLinkUsableForUpload(ctx, linkID, folder.ID)
		if err != nil {
			return fmt.Errorf("re-reading upload link: %w", err)
		}
		if !usable {
			return ErrShareLinkNoLongerUsable
		}
		return nil
	}
}
