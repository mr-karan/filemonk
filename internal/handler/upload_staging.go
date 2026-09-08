package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

const uploadBlockSize = int64(5 << 20)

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
		if size := h.maxFileSizeFor(r.Context(), project.ID); size > 0 {
			w.Header().Set("Tus-Max-Size", strconv.FormatInt(size, 10))
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *UploadHandler) serveUploadReceipt(w http.ResponseWriter, r *http.Request, id, projectID, userID uuid.UUID) bool {
	size, found, err := h.uploadRepo.CompletedSize(r.Context(), id, projectID, userID)
	if err != nil {
		InternalError(w, "failed to check upload completion")
		return true
	}
	if !found {
		return false
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(size, 10))
	w.Header().Set("Upload-Length", strconv.FormatInt(size, 10))
	fileID, err := h.uploadRepo.CompletedFileID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to read completed file")
		return true
	}
	w.Header().Set("X-File-Id", fileID.String())
	name, err := h.uploadRepo.CompletedFilename(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to read completed upload name")
		return true
	}
	w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(name)))
	if r.Method == http.MethodPatch {
		offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
		if err != nil || offset != size {
			http.Error(w, "offset mismatch", http.StatusConflict)
			return true
		}
		if r.Header.Get("Content-Type") != "application/offset+octet-stream" {
			http.Error(w, "invalid content type", http.StatusUnsupportedMediaType)
			return true
		}
		var extra [1]byte
		if n, err := r.Body.Read(extra[:]); n != 0 || (err != nil && err != io.EOF) {
			http.Error(w, "upload is already complete", http.StatusRequestEntityTooLarge)
			return true
		}
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	return true
}

// Every staged block has an immutable key. Only a lease-fenced database
// commit can make it part of the acknowledged prefix. Replacing a short tail
// coalesces arbitrary PATCH sizes without creating one object per tiny PATCH.
func (h *UploadHandler) uploadStaged(w http.ResponseWriter, r *http.Request, project *model.Project, upload *model.IncompleteUpload, lease uuid.UUID) {
	if r.ContentLength > upload.SizeBytes-upload.OffsetBytes {
		http.Error(w, "chunk exceeds file size", http.StatusRequestEntityTooLarge)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), uploadLeaseTTL-time.Second)
	defer cancel()
	backend := h.storageManager.GetBackendForProject(project)
	hasher, err := h.checksumHasher(upload.ChecksumState)
	if err != nil {
		InternalError(w, "failed to restore upload checksum")
		return
	}
	var received int64
	for upload.OffsetBytes < upload.SizeBytes {
		base := upload.OffsetBytes / uploadBlockSize * uploadBlockSize
		tail := upload.OffsetBytes - base
		buffer := make([]byte, min(uploadBlockSize, upload.SizeBytes-base))
		if tail > 0 {
			block, err := h.uploadRepo.GetBlock(ctx, upload.ID, base)
			if err != nil || block == nil || block.Size != tail {
				InternalError(w, "staged upload prefix is unavailable")
				return
			}
			if err := readUploadBlock(ctx, backend, block, buffer[:tail]); err != nil {
				InternalError(w, "failed to read upload prefix")
				return
			}
		}
		n, readErr := io.ReadFull(r.Body, buffer[tail:])
		if n > 0 {
			block := repository.UploadBlock{
				StorageKey: "uploads/" + upload.ID.String() + "/" + repository.NewUUID().String(),
				Offset:     base, Size: tail + int64(n),
			}
			if err := h.uploadRepo.RegisterBlock(ctx, upload.ID, lease, block, project.StorageBackend); err != nil {
				http.Error(w, "upload lease changed", http.StatusConflict)
				return
			}
			if err := backend.Put(ctx, block.StorageKey, bytes.NewReader(buffer[:block.Size]), block.Size, "application/octet-stream"); err != nil {
				InternalError(w, "failed to stage upload bytes")
				return
			}
			_, _ = hasher.Write(buffer[tail:block.Size])
			state, err := h.marshalChecksumState(hasher)
			if err != nil {
				InternalError(w, "failed to save upload checksum")
				return
			}
			if err := h.uploadRepo.CommitBlock(ctx, upload.ID, lease, upload.OffsetBytes, block, state); err != nil {
				http.Error(w, "upload offset changed", http.StatusConflict)
				return
			}
			upload.OffsetBytes = block.Offset + block.Size
			upload.ChecksumState = state
			upload.UpdatedAt = time.Now()
			received += int64(n)
		}
		if readErr != nil {
			if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				http.Error(w, "upload body interrupted; check the offset before resuming", http.StatusBadRequest)
				return
			}
			break
		}
	}
	if r.ContentLength >= 0 && received != r.ContentLength {
		http.Error(w, "upload body length mismatch", http.StatusBadRequest)
		return
	}
	if upload.OffsetBytes == upload.SizeBytes {
		var extra [1]byte
		if n, err := r.Body.Read(extra[:]); n > 0 || (err != nil && err != io.EOF) {
			http.Error(w, "chunk exceeds file size", http.StatusRequestEntityTooLarge)
			return
		}
		if err := h.publishStagedUpload(ctx, project, upload, lease, backend); err != nil {
			h.respondUploadPublicationError(w, err)
			return
		}
		w.Header().Set("X-File-Id", uploadResultFileID(upload).String())
		w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(upload.Filename)))
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(upload.OffsetBytes, 10))
	h.setUploadExpiry(w, upload)
	w.WriteHeader(http.StatusNoContent)
}

func (h *UploadHandler) respondUploadPublicationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, repository.ErrRevisionConflict):
		w.Header().Set("Upload-Conflict", "revision_conflict")
		JSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "revision_conflict"})
	case errors.Is(err, errReplacementForbidden):
		Forbidden(w, err.Error())
	case errors.Is(err, repository.ErrUploadSkipped):
		UploadNameConflict(w, model.UploadConflictSkip)
	case errors.Is(err, repository.ErrQuotaExceeded):
		http.Error(w, "storage quota exceeded", http.StatusInsufficientStorage)
	case isDuplicateError(err), errors.Is(err, repository.ErrUploadNameConflict):
		UploadNameConflict(w, model.UploadConflictError)
	case errors.Is(err, repository.ErrOffsetConflict):
		http.Error(w, "upload lease changed; check the offset before resuming", http.StatusConflict)
	default:
		recordUploadFailure("tus", http.StatusServiceUnavailable)
		h.logger.Error("failed to publish staged upload", "error", err)
		http.Error(w, "upload could not be published; resume to retry", http.StatusServiceUnavailable)
	}
}

func readUploadBlock(ctx context.Context, backend storage.Backend, block *repository.UploadBlock, buffer []byte) error {
	reader, err := backend.Get(ctx, block.StorageKey)
	if err != nil {
		return fmt.Errorf("opening staged block: %w", err)
	}
	_, readErr := io.ReadFull(reader, buffer)
	if err := errors.Join(readErr, reader.Close()); err != nil {
		return fmt.Errorf("reading staged block: %w", err)
	}
	return nil
}

type stagedUploadReader struct {
	ctx     context.Context
	repo    *repository.IncompleteUploadRepository
	backend storage.Backend
	upload  *model.IncompleteUpload
	lease   uuid.UUID
	offset  int64
	buffer  *bytes.Reader
}

func (r *stagedUploadReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.buffer == nil || r.buffer.Len() == 0 {
		if r.offset == r.upload.SizeBytes {
			return 0, io.EOF
		}
		if err := r.repo.RenewLease(r.ctx, r.upload.ID, r.lease, uploadLeaseTTL); err != nil {
			return 0, err
		}
		block, err := r.repo.GetBlock(r.ctx, r.upload.ID, r.offset)
		if err != nil {
			return 0, err
		}
		if block == nil || block.Size != min(uploadBlockSize, r.upload.SizeBytes-r.offset) {
			return 0, fmt.Errorf("staged upload block is missing or incomplete")
		}
		buffer := make([]byte, block.Size)
		if err := readUploadBlock(r.ctx, r.backend, block, buffer); err != nil {
			return 0, err
		}
		r.buffer = bytes.NewReader(buffer)
		r.offset += block.Size
	}
	return r.buffer.Read(p)
}

func (h *UploadHandler) publishStagedUpload(ctx context.Context, project *model.Project, upload *model.IncompleteUpload, lease uuid.UUID, backend storage.Backend) error {
	if err := h.authorizeReplacement(ctx, project, upload); err != nil {
		return err
	}
	requestedName := upload.Filename
	if !h.settings.UploadPolicy().Allows(upload.Filename) {
		return fmt.Errorf("upload filename is no longer allowed")
	}
	hasher, err := h.checksumHasher(upload.ChecksumState)
	if err != nil {
		return err
	}
	checksum := hex.EncodeToString(hasher.Sum(nil))
	finalKey := path.Join(path.Dir(upload.StorageKey), repository.NewUUID().String(), path.Base(upload.StorageKey))
	if err := h.uploadRepo.RegisterBlock(ctx, upload.ID, lease, repository.UploadBlock{
		StorageKey: finalKey, Offset: upload.SizeBytes, Size: max(1, upload.SizeBytes),
	}, project.StorageBackend); err != nil {
		return err
	}
	reader := &stagedUploadReader{ctx: ctx, repo: h.uploadRepo, backend: backend, upload: upload, lease: lease}
	verified := sha256.New()
	if err := backend.Put(ctx, finalKey, io.TeeReader(reader, verified), upload.SizeBytes, upload.MimeType); err != nil {
		return fmt.Errorf("assembling staged upload: %w", err)
	}
	if hex.EncodeToString(verified.Sum(nil)) != checksum {
		return fmt.Errorf("staged upload checksum mismatch")
	}
	if err := h.authorizeReplacement(ctx, project, upload); err != nil {
		return err
	}
	file := &model.File{
		ID: upload.ID, FolderID: upload.FolderID, Name: upload.Filename, SizeBytes: upload.SizeBytes,
		MimeType: upload.MimeType, StorageKey: finalKey, ChecksumSHA256: checksum,
		Metadata: model.JSONB{}, UploadedBy: upload.UploadedBy,
		ExpiresAt: h.limits.ExpiresAt(ctx, project.ID, upload.FolderID, upload.TTLDays),
	}
	if err := h.projectRepo.PublishUpload(ctx, project.ID, file, h.fileRepo, lease); err != nil {
		return err
	}
	upload.Filename = file.Name
	h.metrics.completed(upload.ID, upload.SizeBytes)
	h.metrics.forget(upload.ID)
	h.auditService.Log(ctx, &service.AuditEntry{
		UserID: &upload.UploadedBy, Action: "file.upload", ResourceType: "file", ResourceID: file.ID,
		ProjectID: project.ID, Metadata: model.JSONB{"name": upload.Filename, "original_name": requestedName, "conflict_policy": upload.ConflictPolicy, "size_bytes": upload.SizeBytes, "revision_id": file.RevisionID},
	})
	return nil
}

var errReplacementForbidden = errors.New("replacement requires upload and delete permissions")

func (h *UploadHandler) authorizeReplacement(ctx context.Context, project *model.Project, upload *model.IncompleteUpload) error {
	if upload.ReplaceFileID == nil {
		return nil
	}
	user := middleware.GetUserFromContext(ctx)
	if user == nil {
		return errReplacementForbidden
	}
	for _, action := range []authorization.Action{authorization.ActionFileUpload, authorization.ActionFileDelete} {
		decision, err := h.authorizer.Authorize(ctx, middleware.PrincipalFromUser(user), action, authorization.ProjectResource(project.ID))
		if err != nil {
			return fmt.Errorf("checking replacement permission: %w", err)
		}
		if !decision.Allow {
			return errReplacementForbidden
		}
	}
	return nil
}

func uploadResultFileID(upload *model.IncompleteUpload) uuid.UUID {
	if upload.ReplaceFileID != nil {
		return *upload.ReplaceFileID
	}
	return upload.ID
}
