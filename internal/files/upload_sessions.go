package files

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	uploadLeaseTTL            = 5 * time.Minute
	expiredUploadCleanupBatch = 20
	defaultPublishWait        = 10 * time.Second
)

var (
	ErrUploadFolderID       = errors.New("invalid folder ID")
	ErrUploadConflictPolicy = errors.New("invalid conflict_policy")
	ErrUploadReplacementIDs = errors.New("replace_file_id and expected_revision_id must be UUIDs")
)

type UploadSessionIssue uint8

const (
	UploadInvalid UploadSessionIssue = iota
	UploadMissing
	UploadConflict
	UploadOversize
	UploadFailed
	UploadStateUnavailable
)

type UploadSessionError struct {
	Issue   UploadSessionIssue
	Message string
	Cause   error
}

func (e *UploadSessionError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Cause)
	}
	return e.Message
}

func (e *UploadSessionError) Unwrap() error { return e.Cause }

type UploadSessions struct {
	ops    *Operations
	repo   *repository.IncompleteUploadRepository
	ttl    time.Duration
	logger *slog.Logger

	// Only sessions created in this process have incremented its active gauge.
	active       sync.Map
	publications sync.Map
	// The commit of a failed publication may have succeeded with its reply lost.
	unconfirmed sync.Map
	background  sync.WaitGroup
	publishWait time.Duration
}

func NewUploadSessions(ops *Operations, repo *repository.IncompleteUploadRepository, ttl time.Duration, logger *slog.Logger) *UploadSessions {
	return &UploadSessions{ops: ops, repo: repo, ttl: ttl, logger: logger.With("component", "upload_sessions"), publishWait: defaultPublishWait}
}

// Wait drains publication after the HTTP listener has stopped.
func (s *UploadSessions) Wait() { s.background.Wait() }

// WithPublishWait changes how long requests wait for background publication.
func (s *UploadSessions) WithPublishWait(d time.Duration) { s.publishWait = d }

func (s *UploadSessions) ExpirationEnabled() bool { return s.ttl > 0 }

func (s *UploadSessions) CleanupExpiredUploads(ctx context.Context) (int, error) {
	receiptErr := s.repo.CleanupReceipts(ctx)
	if !s.ExpirationEnabled() {
		return 0, receiptErr
	}
	expired, err := s.repo.DeleteExpired(ctx, time.Now().Add(-s.ttl), expiredUploadCleanupBatch)
	for _, id := range expired {
		s.finish(id, "canceled")
	}
	return len(expired), errors.Join(receiptErr, err)
}

func (s *UploadSessions) finish(id uuid.UUID, result string) {
	s.unconfirmed.Delete(id)
	if _, loaded := s.active.LoadAndDelete(id); loaded {
		metrics.ActiveUploads.Dec()
	}
	metrics.UploadOperations.WithLabelValues("tus", result).Inc()
}

// SanitizeUploadName preserves the basename submitted by a multipart or
// resumable upload client and rejects names invalid for those entry points.
func SanitizeUploadName(name string) (string, error) {
	name = filepath.Base(name)
	if !ValidName(name) || strings.HasPrefix(name, "..") {
		return "", ErrInvalidName
	}
	return name, nil
}

type StartUploadSession struct {
	Size     int64
	Filename string
	MimeType string
	FolderID string
	// FolderPath names the folder instead of FolderID when it is not nil.
	FolderPath         *string
	CreateParents      bool
	TTLDays            string
	ClearTTL           bool
	ConflictPolicy     model.UploadConflictPolicy
	ReplaceFileID      string
	ExpectedRevisionID string
}

// Start returns the planned name even when quota or persistence fails, so
// callers can identify which name was selected for a keep-both upload.
func (s *UploadSessions) Start(ctx context.Context, actor Actor, project *model.Project, input StartUploadSession) (*UploadSession, string, error) {
	if err := s.CheckSize(ctx, actor, project.ID, input.Size); err != nil {
		return nil, "", err
	}
	policy := input.ConflictPolicy
	switch policy {
	case "":
		policy = model.UploadConflictError
	case model.UploadConflictError, model.UploadConflictSkip, model.UploadConflictKeepBoth, model.UploadConflictReplace:
	default:
		return nil, "", ErrUploadConflictPolicy
	}
	if input.Filename == "" {
		return nil, "", ErrMissingName
	}
	name, err := SanitizeUploadName(input.Filename)
	if err != nil {
		return nil, "", err
	}
	if err := s.ops.validateUploadType(name); err != nil {
		return nil, "", err
	}
	var folderID uuid.UUID
	var folderPath string
	var newFolders []string
	if input.FolderPath != nil {
		folder, missing, err := s.ops.Destination(ctx, actor, project, *input.FolderPath, input.CreateParents)
		if err != nil {
			return nil, "", err
		}
		folderID, folderPath, newFolders = folder.ID, folder.Path, missing
		if len(newFolders) > 0 {
			if _, err := s.ops.require(ctx, actor, authorization.FolderResource(project.ID, folderID), authorization.ActionFolderCreate); err != nil {
				return nil, "", err
			}
		}
	} else if folderID, err = s.destination(ctx, actor, project.ID, input.FolderID); err != nil {
		return nil, "", err
	}
	ttl, err := s.ops.ParseUploadTTL(project, input.TTLDays, input.ClearTTL)
	if err != nil {
		return nil, "", err
	}
	mimeType := input.MimeType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	upload := &model.IncompleteUpload{
		ID: repository.NewUUID(), ProjectID: project.ID, FolderID: folderID,
		Filename: name, SizeBytes: input.Size, MimeType: mimeType, TTLDays: ttl, ConflictPolicy: policy,
		StorageKey: storage.NewObjectKey(project.ID), UploadedBy: actor.Principal.ID,
	}
	plannedName := name
	switch policy {
	case model.UploadConflictReplace:
		if err := s.prepareReplacement(ctx, actor, upload, len(newFolders) > 0, input.ReplaceFileID, input.ExpectedRevisionID); err != nil {
			return nil, "", err
		}
	case model.UploadConflictSkip, model.UploadConflictKeepBoth:
		if len(newFolders) > 0 {
			break
		}
		plannedName, err = s.ops.deps.Tree.PlanUploadName(ctx, folderID, name, policy)
		if err != nil {
			return nil, "", err
		}
	}
	if err := s.repo.Create(ctx, upload, s.ops.deps.Settings.Get().FileVersionLimit); err != nil {
		if errors.Is(err, repository.ErrQuotaExceeded) || errors.Is(err, repository.ErrUserQuotaExceeded) || errors.Is(err, repository.ErrRevisionConflict) {
			return nil, plannedName, err
		}
		return nil, plannedName, &UploadSessionError{Issue: UploadStateUnavailable, Message: "failed to create upload", Cause: err}
	}
	// The new folders come after the quota check, so that a refused upload
	// leaves none behind.
	if len(newFolders) > 0 {
		folder, err := s.ops.makeFolders(ctx, actor, project, folderID, folderPath, newFolders)
		if err == nil {
			err = s.repo.SetFolder(ctx, upload.ID, folder.ID)
		}
		if err != nil {
			if cleanupErr := s.repo.Delete(ctx, upload.ID); cleanupErr != nil {
				s.logger.Error("failed to discard upload", "upload", upload.ID, "error", cleanupErr)
			}
			return nil, "", err
		}
		upload.FolderID = folder.ID
	}
	s.active.Store(upload.ID, struct{}{})
	metrics.UploadOperations.WithLabelValues("tus", "created").Inc()
	metrics.ActiveUploads.Inc()

	session := &UploadSession{IncompleteUpload: upload, sessions: s, project: project, actor: actor}
	if input.Size == 0 {
		session.lease, err = s.repo.AcquireLease(ctx, upload.ID, uploadLeaseTTL)
		if err != nil {
			return session, plannedName, &UploadSessionError{Issue: UploadFailed, Message: "failed to lock empty upload", Cause: err}
		}
	}
	return session, plannedName, nil
}

func (s *UploadSessions) destination(ctx context.Context, actor Actor, projectID uuid.UUID, rawID string) (uuid.UUID, error) {
	tree := s.ops.deps.Tree
	if rawID == "" {
		root, err := tree.GetRootFolder(ctx, projectID, actor.Principal.ID)
		if err != nil {
			return uuid.Nil, &UploadSessionError{Issue: UploadStateUnavailable, Message: "failed to get root folder", Cause: err}
		}
		return root.ID, nil
	}
	folderID, err := uuid.Parse(rawID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: %w", ErrUploadFolderID, err)
	}
	folder, err := tree.GetFolder(ctx, folderID)
	if err != nil {
		return uuid.Nil, &UploadSessionError{Issue: UploadStateUnavailable, Message: "failed to get folder", Cause: err}
	}
	if folder == nil || folder.ProjectID != projectID {
		return uuid.Nil, &UploadSessionError{Issue: UploadInvalid, Message: "invalid folder"}
	}
	return folderID, nil
}

// prepareReplacement finds the file by name when the client sends no
// replace_file_id. With nothing to replace, the upload makes a new file.
func (s *UploadSessions) prepareReplacement(ctx context.Context, actor Actor, upload *model.IncompleteUpload, inNewFolder bool, rawFileID, rawRevisionID string) error {
	var file *model.File
	var err error
	tree := s.ops.deps.Tree
	if rawFileID != "" {
		id, parseErr := uuid.Parse(rawFileID)
		if parseErr != nil {
			return ErrUploadReplacementIDs
		}
		file, err = tree.GetProjectFile(ctx, id, upload.ProjectID)
	} else if !inNewFolder {
		file, err = tree.GetByNameInFolder(ctx, upload.FolderID, upload.Filename)
	}
	if err != nil {
		return &UploadSessionError{Issue: UploadFailed, Message: "failed to get replacement target", Cause: err}
	}
	if file == nil && rawFileID == "" && rawRevisionID == "" {
		upload.ConflictPolicy = model.UploadConflictError
		return nil
	}
	if file == nil || inNewFolder || file.FolderID != upload.FolderID || file.Name != upload.Filename {
		return repository.ErrRevisionConflict
	}
	// Before the version is compared, so that only someone who may replace the
	// file learns which one is current.
	target, expected := file.ID, file.RevisionID
	upload.ReplaceFileID, upload.ExpectedRevisionID = &target, &expected
	if err := s.ops.authorizeReplacement(ctx, actor, upload.ProjectID, upload); err != nil {
		if errors.Is(err, ErrReplacementForbidden) {
			return err
		}
		return &UploadSessionError{Issue: UploadFailed, Message: "failed to authorize replacement", Cause: err}
	}
	if rawRevisionID != "" {
		if expected, err = uuid.Parse(rawRevisionID); err != nil {
			return ErrUploadReplacementIDs
		}
	}
	if file.RevisionID != expected {
		return repository.ErrRevisionConflict
	}
	return nil
}

func (s *UploadSessions) CheckSize(ctx context.Context, actor Actor, projectID uuid.UUID, size int64) error {
	return s.ops.validateSize(ctx, actor, projectID, size)
}

func (s *UploadSessions) ProjectSizeLimit(ctx context.Context, projectID uuid.UUID) int64 {
	return s.ops.deps.Limits.ForProject(ctx, projectID).MaxFileSizeBytes
}

func (s *UploadSessions) InstanceSizeLimit() int64 {
	return s.ops.deps.Settings.Get().MaxFileSizeBytes
}

type UploadSessionMode uint8

const (
	ReadUploadSession UploadSessionMode = iota
	WriteUploadSession
	CancelUploadSession
)

type UploadSession struct {
	*model.IncompleteUpload
	sessions *UploadSessions
	actor    Actor
	project  *model.Project
	lease    uuid.UUID
}

func (s *UploadSessions) Claim(ctx context.Context, actor Actor, project *model.Project, id uuid.UUID, mode UploadSessionMode) (*UploadSession, *repository.UploadReceipt, error) {
	upload, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, nil, &UploadSessionError{Issue: UploadStateUnavailable, Message: "failed to get upload", Cause: err}
	}
	if upload == nil && mode != CancelUploadSession {
		receipt, err := s.receipt(ctx, actor, project.ID, id)
		if receipt != nil || err != nil {
			return nil, receipt, err
		}
	}
	if !ownsUpload(upload, project.ID, actor.Principal.ID) {
		return nil, nil, &UploadSessionError{Issue: UploadMissing, Message: "upload not found"}
	}
	session := &UploadSession{IncompleteUpload: upload, sessions: s, project: project, actor: actor}
	if mode == ReadUploadSession && !session.expired() {
		return session, nil, nil
	}
	session.lease, err = s.repo.AcquireLease(ctx, id, uploadLeaseTTL)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrUploadBusy):
			return nil, nil, &UploadSessionError{Issue: UploadConflict, Message: "another request is writing to this upload", Cause: err}
		case errors.Is(err, repository.ErrOffsetConflict):
			// A publication that finished after the row was read deleted it.
			if mode != CancelUploadSession {
				receipt, err := s.receipt(ctx, actor, project.ID, id)
				if receipt != nil || err != nil {
					return nil, receipt, err
				}
			}
			return nil, nil, &UploadSessionError{Issue: UploadMissing, Message: "upload not found", Cause: err}
		default:
			return nil, nil, &UploadSessionError{Issue: UploadStateUnavailable, Message: "failed to lock upload", Cause: err}
		}
	}
	upload, err = s.repo.GetByID(ctx, id)
	if err != nil {
		session.Release()
		return nil, nil, &UploadSessionError{Issue: UploadStateUnavailable, Message: "failed to get upload", Cause: err}
	}
	if !ownsUpload(upload, project.ID, actor.Principal.ID) {
		session.Release()
		return nil, nil, &UploadSessionError{Issue: UploadMissing, Message: "upload not found"}
	}
	session.IncompleteUpload = upload
	if mode != CancelUploadSession && session.expired() {
		session.Discard(ctx)
		session.Release()
		return nil, nil, &UploadSessionError{Issue: UploadMissing, Message: "upload expired"}
	}
	return session, nil, nil
}

func (s *UploadSessions) receipt(ctx context.Context, actor Actor, projectID, id uuid.UUID) (*repository.UploadReceipt, error) {
	receipt, err := s.repo.CompletedUpload(ctx, id, projectID, actor.Principal.ID)
	if err != nil {
		return nil, &UploadSessionError{Issue: UploadFailed, Message: "failed to check upload completion", Cause: err}
	}
	if receipt != nil {
		if _, uncounted := s.unconfirmed.LoadAndDelete(id); uncounted {
			s.finish(id, "completed")
			metrics.UploadBytesTotal.AddInt64(receipt.SizeBytes)
		}
	}
	return receipt, nil
}

func ownsUpload(upload *model.IncompleteUpload, projectID, userID uuid.UUID) bool {
	return upload != nil && upload.ProjectID == projectID && upload.UploadedBy == userID
}

func (u *UploadSession) expired() bool {
	return u.sessions.ExpirationEnabled() && time.Since(u.UpdatedAt) > u.sessions.ttl
}

func (u *UploadSession) ExpiresAt() time.Time {
	if u.sessions.ExpirationEnabled() && u.OffsetBytes < u.SizeBytes {
		return u.UpdatedAt.Add(u.sessions.ttl)
	}
	return time.Time{}
}

func (u *UploadSession) Release() {
	if u.lease != uuid.Nil {
		_ = u.sessions.repo.ReleaseLease(context.Background(), u.ID, u.lease)
		u.lease = uuid.Nil
	}
}

func (u *UploadSession) CheckType() error {
	return u.sessions.ops.validateUploadType(u.Filename)
}

func (u *UploadSession) Discard(ctx context.Context) {
	if err := u.sessions.repo.Delete(ctx, u.ID); err != nil {
		u.sessions.logger.Error("failed to discard upload", "upload", u.ID, "error", err)
		return
	}
	u.sessions.finish(u.ID, "canceled")
}
