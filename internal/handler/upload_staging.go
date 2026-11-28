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
	receipt, err := h.uploadRepo.CompletedUpload(r.Context(), id, projectID, userID)
	if err != nil {
		InternalError(w, "failed to check upload completion")
		return true
	}
	if receipt == nil {
		return false
	}
	size := receipt.SizeBytes
	w.Header().Set("Upload-Offset", strconv.FormatInt(size, 10))
	w.Header().Set("Upload-Length", strconv.FormatInt(size, 10))
	w.Header().Set("X-File-Id", receipt.FileID.String())
	w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(receipt.Filename)))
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
//
// The final chunk hands the lease to a publication and reports true; every
// other path leaves the lease with the caller.
func (h *UploadHandler) uploadStaged(w http.ResponseWriter, r *http.Request, project *model.Project, upload *model.IncompleteUpload, lease uuid.UUID) (handedOff bool) {
	if r.ContentLength > upload.SizeBytes-upload.OffsetBytes {
		http.Error(w, "chunk exceeds file size", http.StatusRequestEntityTooLarge)
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), uploadLeaseTTL-time.Second)
	defer cancel()
	backend := h.storageManager.GetBackendForProject(project)
	hasher, err := h.checksumHasher(upload.ChecksumState)
	if err != nil {
		InternalError(w, "failed to restore upload checksum")
		return false
	}
	var received int64
	var buffer []byte
	for upload.OffsetBytes < upload.SizeBytes {
		base := upload.OffsetBytes / uploadBlockSize * uploadBlockSize
		tail := upload.OffsetBytes - base
		size := min(uploadBlockSize, upload.SizeBytes-base)
		if buffer == nil {
			buffer = make([]byte, size)
		}
		buffer = buffer[:size]
		if tail > 0 {
			block, err := h.uploadRepo.GetBlock(ctx, upload.ID, base)
			if err != nil || block == nil || block.Size != tail {
				InternalError(w, "staged upload prefix is unavailable")
				return false
			}
			if err := readUploadBlock(ctx, backend, block, buffer[:tail]); err != nil {
				InternalError(w, "failed to read upload prefix")
				return false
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
				return false
			}
			if err := backend.Put(ctx, block.StorageKey, bytes.NewReader(buffer[:block.Size]), block.Size, "application/octet-stream"); err != nil {
				InternalError(w, "failed to stage upload bytes")
				return false
			}
			_, _ = hasher.Write(buffer[tail:block.Size])
			state, err := h.marshalChecksumState(hasher)
			if err != nil {
				InternalError(w, "failed to save upload checksum")
				return false
			}
			if err := h.uploadRepo.CommitBlock(ctx, upload.ID, lease, upload.OffsetBytes, block, state); err != nil {
				http.Error(w, "upload offset changed", http.StatusConflict)
				return false
			}
			upload.OffsetBytes = block.Offset + block.Size
			upload.ChecksumState = state
			upload.UpdatedAt = time.Now()
			received += int64(n)
		}
		if readErr != nil {
			if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				http.Error(w, "upload body interrupted; check the offset before resuming", http.StatusBadRequest)
				return false
			}
			break
		}
	}
	if r.ContentLength >= 0 && received != r.ContentLength {
		http.Error(w, "upload body length mismatch", http.StatusBadRequest)
		return false
	}
	if upload.OffsetBytes == upload.SizeBytes {
		var extra [1]byte
		if n, err := r.Body.Read(extra[:]); n > 0 || (err != nil && err != io.EOF) {
			http.Error(w, "chunk exceeds file size", http.StatusRequestEntityTooLarge)
			return false
		}
		file, err := h.awaitPublication(r, project, upload, lease, backend)
		handedOff = true
		if err != nil {
			h.respondUploadPublicationError(w, err)
			return true
		}
		setPublishedHeaders(w, file)
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(upload.OffsetBytes, 10))
	h.setUploadExpiry(w, upload)
	w.WriteHeader(http.StatusNoContent)
	return handedOff
}

func (h *UploadHandler) respondUploadPublicationError(w http.ResponseWriter, err error) {
	switch {
	case respondReplacementError(w, err):
	case errors.Is(err, errReplacementForbidden):
		Forbidden(w, err.Error())
	case errors.Is(err, repository.ErrUploadSkipped):
		UploadNameConflict(w, model.UploadConflictSkip)
	case isDuplicateError(err):
		UploadNameConflict(w, model.UploadConflictError)
	case errors.Is(err, repository.ErrOffsetConflict):
		http.Error(w, "upload lease changed; check the offset before resuming", http.StatusConflict)
	case errors.Is(err, repository.ErrUploadFolderGone):
		http.Error(w, "the destination folder no longer exists", http.StatusConflict)
	default:
		recordUploadFailure("tus", http.StatusServiceUnavailable)
		http.Error(w, "upload could not be published; resume to retry", http.StatusServiceUnavailable)
	}
}

// expectedPublicationError reports whether err is an outcome the client is
// told about and can act on, as opposed to a failure worth an operator's log.
func expectedPublicationError(err error) bool {
	for _, known := range []error{repository.ErrRevisionConflict, errReplacementForbidden, repository.ErrUploadSkipped,
		repository.ErrQuotaExceeded, repository.ErrOffsetConflict, repository.ErrUploadFolderGone} {
		if errors.Is(err, known) {
			return true
		}
	}
	return isDuplicateError(err)
}

// defaultPublishWait bounds how long a request waits for publication before
// answering with the offset alone and leaving the assembly to finish in the
// background. It sits under the browser's HEAD budget so polling never times
// out.
const defaultPublishWait = 10 * time.Second

// WithPublishWait shortens how long requests wait on a publication. Tests use
// it to reach the hand-off path without holding a real upload open for it.
func (h *UploadHandler) WithPublishWait(d time.Duration) *UploadHandler {
	h.publishWait = d
	return h
}

// publishTimeout bounds one background assembly. The lease is renewed per
// block, so a process that dies part-way leaves the upload to the next HEAD.
const publishTimeout = time.Hour

// publication is one background assembly of a completed upload.
type publication struct {
	done chan struct{}
	file *model.File
	err  error
}

// publish assembles and publishes a fully staged upload in the background.
// It owns the lease from here: the goroutine releases it when done. Only one
// publication per upload runs in this process; the lease keeps other
// processes out.
func (h *UploadHandler) publish(ctx context.Context, project *model.Project, upload *model.IncompleteUpload, lease uuid.UUID, backend storage.Backend) *publication {
	pub := &publication{done: make(chan struct{})}
	h.publications.Store(upload.ID, pub)
	h.background.Add(1)
	go func() {
		defer h.background.Done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
		defer cancel()
		pub.file, pub.err = h.publishStagedUpload(ctx, project, upload, lease, backend)
		if pub.err != nil && !expectedPublicationError(pub.err) {
			h.logger.Error("failed to publish staged upload", "upload", upload.ID, "error", pub.err)
		}
		_ = h.uploadRepo.ReleaseLease(context.Background(), upload.ID, lease)
		close(pub.done)
		h.publications.Delete(upload.ID)
	}()
	return pub
}

// awaitPublication starts publishing a fully staged upload and waits up to
// publishWait for it. A nil file with a nil error means it is still running.
func (h *UploadHandler) awaitPublication(r *http.Request, project *model.Project, upload *model.IncompleteUpload, lease uuid.UUID, backend storage.Backend) (*model.File, error) {
	// Authorize the replacement before handing the lease to the background worker.
	if err := h.authorizeReplacement(r.Context(), project, upload); err != nil {
		_ = h.uploadRepo.ReleaseLease(context.Background(), upload.ID, lease)
		return nil, err
	}
	return h.waitPublication(r.Context(), h.publish(r.Context(), project, upload, lease, backend))
}

// joinPublication publishes a complete upload from HEAD, or waits on the
// publication another request already started in this process. When another
// process holds the lease it reports still running and the client polls.
func (h *UploadHandler) joinPublication(r *http.Request, project *model.Project, upload *model.IncompleteUpload) (*model.File, error) {
	lease, err := h.uploadRepo.AcquireLease(r.Context(), upload.ID, uploadLeaseTTL)
	switch {
	case err == nil:
		return h.awaitPublication(r, project, upload, lease, h.storageManager.GetBackendForProject(project))
	case errors.Is(err, repository.ErrUploadBusy):
		if running, ok := h.publications.Load(upload.ID); ok {
			return h.waitPublication(r.Context(), running.(*publication))
		}
		return nil, nil
	default:
		return nil, err
	}
}

func (h *UploadHandler) waitPublication(ctx context.Context, pub *publication) (*model.File, error) {
	timer := time.NewTimer(h.publishWait)
	defer timer.Stop()
	select {
	case <-pub.done:
		return pub.file, pub.err
	case <-timer.C:
		return nil, nil
	case <-ctx.Done():
		return nil, nil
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
	buffer  []byte
	pending bytes.Reader
}

func (r *stagedUploadReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.pending.Len() == 0 {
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
		if r.buffer == nil {
			r.buffer = make([]byte, block.Size)
		}
		buffer := r.buffer[:block.Size]
		if err := readUploadBlock(r.ctx, r.backend, block, buffer); err != nil {
			return 0, err
		}
		r.pending.Reset(buffer)
		r.offset += block.Size
	}
	return r.pending.Read(p)
}

// publishStagedUpload assembles the staged blocks into the final object and
// publishes it as a file. Refusals the database would raise anyway are checked
// first, so a doomed upload is not assembled again on every retry.
func (h *UploadHandler) publishStagedUpload(ctx context.Context, project *model.Project, upload *model.IncompleteUpload, lease uuid.UUID, backend storage.Backend) (*model.File, error) {
	if !h.settings.UploadPolicy().Allows(upload.Filename) {
		return nil, fmt.Errorf("upload filename is no longer allowed")
	}
	if upload.ReplaceFileID == nil {
		if _, err := h.projectRepo.PlanUploadName(ctx, upload.FolderID, upload.Filename, upload.ConflictPolicy); err != nil {
			return nil, err
		}
	}
	if err := h.checkUploadQuota(ctx, project, upload); err != nil {
		return nil, err
	}
	hasher, err := h.checksumHasher(upload.ChecksumState)
	if err != nil {
		return nil, err
	}
	checksum := hex.EncodeToString(hasher.Sum(nil))
	finalKey := path.Join(path.Dir(upload.StorageKey), repository.NewUUID().String(), path.Base(upload.StorageKey))
	if err := h.uploadRepo.RegisterBlock(ctx, upload.ID, lease, repository.UploadBlock{
		StorageKey: finalKey, Offset: upload.SizeBytes, Size: max(1, upload.SizeBytes),
	}, project.StorageBackend); err != nil {
		return nil, err
	}
	reader := &stagedUploadReader{ctx: ctx, repo: h.uploadRepo, backend: backend, upload: upload, lease: lease}
	verified := sha256.New()
	if err := backend.Put(ctx, finalKey, io.TeeReader(reader, verified), upload.SizeBytes, upload.MimeType); err != nil {
		return nil, fmt.Errorf("assembling staged upload: %w", err)
	}
	if hex.EncodeToString(verified.Sum(nil)) != checksum {
		return nil, fmt.Errorf("staged upload checksum mismatch")
	}
	file := &model.File{
		ID: upload.ID, FolderID: upload.FolderID, Name: upload.Filename, SizeBytes: upload.SizeBytes,
		MimeType: upload.MimeType, StorageKey: finalKey, ChecksumSHA256: checksum,
		Metadata: model.JSONB{}, UploadedBy: upload.UploadedBy,
		ExpiresAt: h.limits.ExpiresAt(ctx, project.ID, upload.FolderID, upload.TTLDays),
	}
	principal := middleware.PrincipalFromUser(middleware.GetUserFromContext(ctx))
	target := authorization.AllFileMutationChecks(
		h.authorizer.FileMutationCheck(principal, authorization.ActionFileUpload),
		h.authorizer.FileMutationCheck(principal, authorization.ActionFileDelete),
	)
	if err := h.projectRepo.PublishUpload(ctx, project.ID, file, h.fileRepo, lease, h.settings.Get().FileVersionLimit, target); err != nil {
		if _, denied := errors.AsType[*authorization.DeniedError](err); denied {
			return nil, errReplacementForbidden
		}
		return nil, err
	}
	h.metrics.completed(upload.ID, upload.SizeBytes)
	h.metrics.forget(upload.ID)
	h.auditService.Log(ctx, &service.AuditEntry{
		UserID: &upload.UploadedBy, Action: "file.upload", ResourceType: "file", ResourceID: file.ID,
		ProjectID: project.ID, Metadata: model.JSONB{"name": file.Name, "original_name": upload.Filename, "conflict_policy": upload.ConflictPolicy, "size_bytes": upload.SizeBytes, "revision_id": file.RevisionID},
	})
	return file, nil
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
