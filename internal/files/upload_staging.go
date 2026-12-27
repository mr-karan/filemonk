package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

const uploadBlockSize = storage.MultipartMinPartSize

// Every staged block has an immutable key. Only a lease-fenced database
// commit can make it part of the acknowledged prefix. Replacing a short tail
// coalesces arbitrary PATCH sizes without creating one object per tiny PATCH.
func (u *UploadSession) Stage(ctx context.Context, body io.Reader, length int64) error {
	upload, project, lease := u.IncompleteUpload, u.project, u.lease
	s := u.sessions
	if length > upload.SizeBytes-upload.OffsetBytes {
		return &UploadSessionError{Issue: UploadOversize, Message: "chunk exceeds file size"}
	}
	ctx, cancel := context.WithTimeout(ctx, uploadLeaseTTL-time.Second)
	defer cancel()
	backend := s.ops.deps.Storage.GetBackendForProject(project)
	hasher, err := checksumHasher(upload.ChecksumState)
	if err != nil {
		return &UploadSessionError{Issue: UploadFailed, Message: "failed to restore upload checksum", Cause: err}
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
			block, err := s.repo.GetBlock(ctx, upload.ID, base)
			if err != nil || block == nil || block.Size != tail {
				return &UploadSessionError{Issue: UploadFailed, Message: "staged upload prefix is unavailable", Cause: err}
			}
			if err := readUploadBlock(ctx, backend, block, buffer[:tail]); err != nil {
				return &UploadSessionError{Issue: UploadFailed, Message: "failed to read upload prefix", Cause: err}
			}
		}
		n, readErr := io.ReadFull(body, buffer[tail:])
		if n > 0 {
			block := repository.UploadBlock{
				StorageKey: storage.NewUploadBlockKey(upload.ID),
				Offset:     base, Size: tail + int64(n),
			}
			if err := s.repo.RegisterBlock(ctx, upload.ID, lease, block, project.StorageBackend); err != nil {
				if errors.Is(err, repository.ErrOffsetConflict) {
					return &UploadSessionError{Issue: UploadConflict, Message: "upload lease changed", Cause: err}
				}
				return &UploadSessionError{Issue: UploadFailed, Message: "failed to register upload bytes", Cause: err}
			}
			if err := backend.Put(ctx, block.StorageKey, bytes.NewReader(buffer[:block.Size]), block.Size, "application/octet-stream"); err != nil {
				return &UploadSessionError{Issue: UploadFailed, Message: "failed to stage upload bytes", Cause: err}
			}
			_, _ = hasher.Write(buffer[tail:block.Size])
			state, err := marshalChecksumState(hasher)
			if err != nil {
				return &UploadSessionError{Issue: UploadFailed, Message: "failed to save upload checksum", Cause: err}
			}
			if err := s.repo.CommitBlock(ctx, upload.ID, lease, upload.OffsetBytes, block, state); err != nil {
				if TerminalUploadError(err) {
					return err
				}
				if errors.Is(err, repository.ErrOffsetConflict) {
					return &UploadSessionError{Issue: UploadConflict, Message: "upload offset changed", Cause: err}
				}
				return &UploadSessionError{Issue: UploadFailed, Message: "failed to save upload progress", Cause: err}
			}
			upload.OffsetBytes = block.Offset + block.Size
			upload.ChecksumState = state
			upload.UpdatedAt = time.Now()
			received += int64(n)
		}
		if readErr != nil {
			if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				return &UploadSessionError{Issue: UploadInvalid, Message: "upload body interrupted; check the offset before resuming", Cause: readErr}
			}
			break
		}
	}
	if length >= 0 && received != length {
		return &UploadSessionError{Issue: UploadInvalid, Message: "upload body length mismatch"}
	}
	if upload.OffsetBytes == upload.SizeBytes {
		var extra [1]byte
		if n, err := body.Read(extra[:]); n > 0 || (err != nil && err != io.EOF) {
			return &UploadSessionError{Issue: UploadOversize, Message: "chunk exceeds file size", Cause: err}
		}
	}
	return nil
}

func checksumHasher(state []byte) (hash.Hash, error) {
	hasher := sha256.New()
	if len(state) == 0 {
		return hasher, nil
	}
	unmarshaler, ok := hasher.(encoding.BinaryUnmarshaler)
	if !ok {
		return nil, fmt.Errorf("hash state not supported")
	}
	if err := unmarshaler.UnmarshalBinary(state); err != nil {
		return nil, fmt.Errorf("failed to restore hash state: %w", err)
	}
	return hasher, nil
}

func marshalChecksumState(hasher hash.Hash) ([]byte, error) {
	marshaler, ok := hasher.(encoding.BinaryMarshaler)
	if !ok {
		return nil, fmt.Errorf("hash state not supported")
	}
	return marshaler.MarshalBinary()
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

var ErrReplacementForbidden = errors.New("replacement requires upload and delete permissions")

func (o *Operations) authorizeReplacement(ctx context.Context, actor Actor, projectID uuid.UUID, upload *model.IncompleteUpload) error {
	if upload.ReplaceFileID == nil {
		return nil
	}
	_, err := o.require(ctx, actor, authorization.FileResource(projectID, *upload.ReplaceFileID), authorization.ActionFileUpload, authorization.ActionFileDelete)
	if authorization.IsDenied(err) {
		return ErrReplacementForbidden
	}
	return err
}

// TerminalUploadError reports whether the client must start a new upload.
func TerminalUploadError(err error) bool {
	_, capped := errors.AsType[*service.FileTTLCapError](err)
	return capped || authorization.IsDenied(err) || repository.IsUniqueViolation(err) ||
		errors.Is(err, ErrReplacementForbidden) || errors.Is(err, service.ErrFileTTLRange) ||
		errors.Is(err, repository.ErrFileNameNotAllowed) || errors.Is(err, repository.ErrProjectNotFound) ||
		errors.Is(err, repository.ErrUploadFolderGone) || errors.Is(err, repository.ErrUploadNameConflict) ||
		errors.Is(err, repository.ErrUploadSkipped) || errors.Is(err, repository.ErrRevisionConflict) ||
		errors.Is(err, repository.ErrQuotaExceeded) || errors.Is(err, repository.ErrUserQuotaExceeded)
}

func (s *UploadSessions) releaseFailedReservation(ctx context.Context, uploadID, lease uuid.UUID, err error) {
	if !TerminalUploadError(err) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.repo.ReleaseReservation(ctx, uploadID, lease); err != nil {
		s.logger.Error("failed to release upload reservation", "upload", uploadID, "error", err)
	}
}

func (s *UploadSessions) publishStaged(ctx context.Context, actor Actor, project *model.Project, upload *model.IncompleteUpload, lease uuid.UUID) (*model.File, error) {
	hasher, err := checksumHasher(upload.ChecksumState)
	if err != nil {
		return nil, err
	}
	checksum := hex.EncodeToString(hasher.Sum(nil))
	o := s.ops
	if err := o.deps.Limits.ValidateProjectTTLDays(project, upload.TTLDays); err != nil {
		return nil, err
	}
	if err := o.validateUploadType(upload.Filename); err != nil {
		return nil, err
	}
	if upload.ReplaceFileID == nil {
		if _, err := o.deps.Tree.PlanUploadName(ctx, upload.FolderID, upload.Filename, upload.ConflictPolicy); err != nil {
			return nil, err
		}
	}

	key := storage.NewObjectKey(project.ID)
	if err := s.repo.RegisterBlock(ctx, upload.ID, lease, repository.UploadBlock{
		StorageKey: key, Offset: upload.SizeBytes, Size: max(1, upload.SizeBytes),
	}, project.StorageBackend); err != nil {
		return nil, err
	}
	backend := o.deps.Storage.GetBackendForProject(project)
	body := &stagedUploadReader{ctx: ctx, repo: s.repo, backend: backend, upload: upload, lease: lease}
	verified := sha256.New()
	if err := backend.Put(ctx, key, io.TeeReader(body, verified), upload.SizeBytes, upload.MimeType); err != nil {
		return nil, fmt.Errorf("assembling staged upload: %w", err)
	}
	if hex.EncodeToString(verified.Sum(nil)) != checksum {
		return nil, errors.New("staged upload checksum mismatch")
	}
	var expiresAt *time.Time
	if upload.ReplaceFileID == nil {
		expiresAt, err = o.deps.Limits.ExpiresAt(ctx, project, upload.FolderID, upload.TTLDays)
	} else {
		expiresAt, err = o.deps.Limits.RevisionExpiresAt(project, upload.TTLDays)
	}
	if err != nil {
		return nil, err
	}
	file := &model.File{
		FolderID: upload.FolderID, Name: upload.Filename, SizeBytes: upload.SizeBytes,
		MimeType: upload.MimeType, StorageKey: key, ChecksumSHA256: checksum,
		Metadata: model.JSONB{}, UploadedBy: upload.UploadedBy,
		ExpiresAt: expiresAt,
	}
	target := fileCheck(actor, authorization.ActionFileUpload, authorization.ActionFileDelete)
	destination := folderCheck(actor, authorization.ActionFileUpload)
	actor.Via = "tus"
	audit := func(file *repository.FileWithPath) *model.AuditLog {
		return auditLog(actor, project, "", model.AuditFileUpload, authorization.FileResource(project.ID, file.ID),
			uploadAuditMetadata(file, upload.Filename, upload.ConflictPolicy, upload.ExpectedRevisionID))
	}
	err = o.deps.Tree.PublishUpload(ctx, project.ID, upload.ID, lease, file, o.deps.Settings.Get().FileVersionLimit, target, destination, actor.auditFacts(), audit)
	if upload.ReplaceFileID != nil && authorization.IsDenied(err) {
		return nil, ErrReplacementForbidden
	}
	if err != nil {
		return nil, err
	}
	s.finish(upload.ID, "completed")
	metrics.UploadBytesTotal.AddInt64(upload.SizeBytes)
	return file, nil
}

// Publication renews the lease as it reads blocks. A restarted process can
// take over a full session once the lease expires.
const publishTimeout = time.Hour

// PublicationError is a failure that background publication has counted. The
// request that started it may be gone by then.
type PublicationError struct{ err error }

func (e *PublicationError) Error() string { return e.err.Error() }
func (e *PublicationError) Unwrap() error { return e.err }

type publication struct {
	done chan struct{}
	file *model.File
	err  error
}

// Publish transfers the write lease to background publication. Readers can
// join a local publication or report progress while another process owns it.
// A nil file with no error means the client can check again later.
func (u *UploadSession) Publish(ctx context.Context) (*model.File, error) {
	s := u.sessions
	if u.lease == uuid.Nil {
		lease, err := s.repo.AcquireLease(ctx, u.ID, uploadLeaseTTL)
		switch {
		case errors.Is(err, repository.ErrUploadBusy):
			if running, ok := s.publications.Load(u.ID); ok {
				return s.waitPublication(ctx, running.(*publication))
			}
			return nil, nil
		case errors.Is(err, repository.ErrOffsetConflict):
			// A publication that finished after the session was read deleted it.
			receipt, receiptErr := s.receipt(ctx, u.actor, u.project.ID, u.ID)
			if receiptErr != nil {
				return nil, receiptErr
			}
			if receipt == nil {
				return nil, err
			}
			return &model.File{ID: receipt.FileID, Name: receipt.Filename}, nil
		case err != nil:
			return nil, err
		}
		u.lease = lease
	}
	if err := s.ops.authorizeReplacement(ctx, u.actor, u.project.ID, u.IncompleteUpload); err != nil {
		s.releaseFailedReservation(ctx, u.ID, u.lease, err)
		u.Release()
		return nil, err
	}
	lease := u.lease
	u.lease = uuid.Nil
	pub := &publication{done: make(chan struct{})}
	s.publications.Store(u.ID, pub)
	s.unconfirmed.Delete(u.ID)
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
		defer cancel()
		pub.file, pub.err = s.publishStaged(ctx, u.actor, u.project, u.IncompleteUpload, lease)
		if pub.err != nil {
			s.releaseFailedReservation(ctx, u.ID, lease, pub.err)
			s.logger.Debug("failed to publish staged upload", "upload", u.ID, "error", pub.err)
			if !TerminalUploadError(pub.err) && !errors.Is(pub.err, repository.ErrOffsetConflict) {
				metrics.UploadOperations.WithLabelValues("tus", "failure").Inc()
				pub.err = &PublicationError{pub.err}
				s.unconfirmed.Store(u.ID, struct{}{})
				_, _ = s.receipt(ctx, u.actor, u.project.ID, u.ID)
			}
		}
		_ = s.repo.ReleaseLease(context.Background(), u.ID, lease)
		close(pub.done)
		s.publications.CompareAndDelete(u.ID, pub)
	}()
	return s.waitPublication(ctx, pub)
}

func (s *UploadSessions) waitPublication(ctx context.Context, pub *publication) (*model.File, error) {
	timer := time.NewTimer(s.publishWait)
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
