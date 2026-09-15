package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

var ErrQuotaExceeded = errors.New("storage quota exceeded")
var ErrRevisionConflict = errors.New("file version changed; reload the file before replacing it")

func (r *ProjectRepository) CreateFileWithinQuota(ctx context.Context, projectID uuid.UUID, file *model.File, fileRepo *FileRepository) error {
	return r.createFileWithinQuota(ctx, projectID, file, fileRepo, nil, 0, nil, nil)
}

// CreateFileWithinQuotaChecked is CreateFileWithinQuota for a caller whose
// authority over the destination folder depends on where that folder sits.
//
// An upload is a write to its destination, and the body arrives between the
// permission check and this transaction, which is a window the caller controls
// entirely. destination runs against the folder as it stands under the lock.
func (r *ProjectRepository) CreateFileWithinQuotaChecked(ctx context.Context, projectID uuid.UUID, file *model.File, fileRepo *FileRepository, destination FolderMutationCheck) error {
	return r.createFileWithinQuota(ctx, projectID, file, fileRepo, nil, 0, destination, nil)
}

// PublishUpload turns a fully staged upload into a file. versionLimit applies
// when the upload replaces an existing file.
func (r *ProjectRepository) PublishUpload(ctx context.Context, projectID uuid.UUID, file *model.File, fileRepo *FileRepository, lease uuid.UUID, versionLimit int) error {
	return r.createFileWithinQuota(ctx, projectID, file, fileRepo, &lease, versionLimit, nil, nil)
}

// PublishUploadChecked is PublishUpload with the destination re-checked inside
// the transaction. A staged upload can sit for a long time before publication,
// so the tree it was authorized against is the one least likely to still be
// current. destination guards a new file, target guards a replacement.
func (r *ProjectRepository) PublishUploadChecked(ctx context.Context, projectID uuid.UUID, file *model.File, fileRepo *FileRepository, lease uuid.UUID, versionLimit int, destination FolderMutationCheck, target FileMutationCheck) error {
	return r.createFileWithinQuota(ctx, projectID, file, fileRepo, &lease, versionLimit, destination, target)
}

// lockProjectQuota takes the project row lock that serializes every write
// charging quota and returns the effective limit, nil when unlimited.
func lockProjectQuota(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) (*int64, error) {
	quota, err := sqlc.New(tx).LockProjectQuota(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("locking project quota: %w", err)
	}
	if quota == nil {
		return nil, nil
	}
	limit, ok := quota.(int64)
	if !ok {
		return nil, fmt.Errorf("unexpected quota type %T", quota)
	}
	return &limit, nil
}

// checkQuotaTx rejects incoming bytes that would take an already locked
// project past its limit.
func checkQuotaTx(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, limit *int64, incoming int64) error {
	if limit == nil {
		return nil
	}
	used, err := sqlc.New(tx).StorageUsedForProject(ctx, projectID)
	if err != nil {
		return fmt.Errorf("reading project storage usage: %w", err)
	}
	if incoming > *limit-used {
		return ErrQuotaExceeded
	}
	return nil
}

func (r *ProjectRepository) createFileWithinQuota(ctx context.Context, projectID uuid.UUID, file *model.File, fileRepo *FileRepository, lease *uuid.UUID, versionLimit int, destination FolderMutationCheck, target FileMutationCheck) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning upload publication: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	queries := r.db.Queries.WithTx(tx)

	// Before the quota lock, always. Every path that places or moves an entry
	// takes this lock first, so the order across the whole system is advisory,
	// then quota, then rows, and two of them can never hold each other's next
	// lock.
	if err := queries.LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("locking project for upload: %w", err)
	}
	// Quota before the upload row, so the order stays advisory, quota, rows.
	limit, err := lockProjectQuota(ctx, tx, projectID)
	if err != nil {
		return err
	}

	uploadID := file.ID
	policy := model.UploadConflictError
	var replaceID, expected *uuid.UUID
	if lease != nil {
		upload, err := queries.LockCompletedUploadForPublication(ctx, sqlc.LockCompletedUploadForPublicationParams{ID: uploadID, LeaseToken: database.UUIDToNullable(lease)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrOffsetConflict
			}
			return fmt.Errorf("locking completed upload: %w", err)
		}
		policy = model.UploadConflictPolicy(upload.ConflictPolicy)
		replaceID, expected = database.NullableToUUIDPtr(upload.ReplaceFileID), database.NullableToUUIDPtr(upload.ExpectedRevisionID)
	}
	if replaceID != nil {
		if err := replaceContentTx(ctx, tx, projectID, *replaceID, *expected, file, limit, versionLimit, target); err != nil {
			return err
		}
	} else {
		// The folder row serializes name checks against the entry-name triggers,
		// so a folder created between the check and the insert cannot slip in.
		locked, err := queries.LockFolderForEntry(ctx, file.FolderID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUploadFolderGone
			}
			return fmt.Errorf("locking upload folder: %w", err)
		}

		if destination != nil {
			snapshot := FolderSnapshot{ID: file.FolderID, ProjectID: projectID, Path: locked.Path}
			if err := destination(ctx, snapshot, newTxAccess(r.db, tx)); err != nil {
				return err
			}
		}
		name, err := chooseUploadName(ctx, queries, file.FolderID, file.Name, policy)
		if err != nil {
			return err
		}
		file.Name = name
		if err := checkQuotaTx(ctx, tx, projectID, limit, file.SizeBytes); err != nil {
			return err
		}
		if err := fileRepo.createTx(ctx, tx, file); err != nil {
			return err
		}
	}
	if lease != nil {
		if err := queries.RecordUploadReceipt(ctx, sqlc.RecordUploadReceiptParams{ID: uploadID, ProjectID: projectID, UploadedBy: file.UploadedBy, SizeBytes: file.SizeBytes, Filename: file.Name, FileID: file.ID}); err != nil {
			return fmt.Errorf("recording upload completion: %w", err)
		}
		if _, err := queries.DeleteIncompleteUpload(ctx, uploadID); err != nil {
			return fmt.Errorf("removing completed upload: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing upload: %w", err)
	}
	return nil
}

// ReplaceFileContentWithinQuota publishes next as the file's current version
// and retains the previous one, keeping at most versionLimit versions. Only
// next's object fields are read; identity comes from the current row. The
// expected revision fences stale writers.
func (r *ProjectRepository) ReplaceFileContentWithinQuota(ctx context.Context, projectID, fileID uuid.UUID, next *model.File, expected uuid.UUID, versionLimit int) error {
	return r.replaceFileContentWithinQuota(ctx, projectID, fileID, next, expected, versionLimit, nil, nil, nil)
}

// ReplaceFileContentWithinQuotaChecked re-checks the caller's authority over
// the file being overwritten, inside the transaction that overwrites it.
func (r *ProjectRepository) ReplaceFileContentWithinQuotaChecked(ctx context.Context, projectID, fileID uuid.UUID, next *model.File, expected uuid.UUID, versionLimit int, target FileMutationCheck) error {
	return r.replaceFileContentWithinQuota(ctx, projectID, fileID, next, expected, versionLimit, nil, target, nil)
}

// ReplaceFileByMove publishes a copy of source as destination's next version
// and trashes source in the same transaction.
func (r *ProjectRepository) ReplaceFileByMove(ctx context.Context, projectID uuid.UUID, destination, source *model.File, key string, userID uuid.UUID, versionLimit int) error {
	return r.ReplaceFileByMoveChecked(ctx, projectID, destination, source, key, userID, versionLimit, nil, nil)
}

// ReplaceFileByMoveChecked re-checks the caller's authority over the
// destination file inside the transaction that replaces it.
func (r *ProjectRepository) ReplaceFileByMoveChecked(ctx context.Context, projectID uuid.UUID, destination, source *model.File, key string, userID uuid.UUID, versionLimit int, target, sourceCheck FileMutationCheck) error {
	next := &model.File{StorageKey: key, SizeBytes: source.SizeBytes, MimeType: source.MimeType, ChecksumSHA256: source.ChecksumSHA256, UploadedBy: userID}
	return r.replaceFileContentWithinQuota(ctx, projectID, destination.ID, next, destination.RevisionID, versionLimit, source, target, sourceCheck)
}

func (r *ProjectRepository) replaceFileContentWithinQuota(ctx context.Context, projectID, fileID uuid.UUID, next *model.File, expected uuid.UUID, versionLimit int, source *model.File, target, sourceCheck FileMutationCheck) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning content replacement: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	queries := r.db.Queries.WithTx(tx)

	// Advisory lock before the quota lock, the order every entry-placing path
	// takes.
	if err := queries.LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("locking project for content replacement: %w", err)
	}

	limit, err := lockProjectQuota(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if source != nil {
		// A MOVE deletes its source, so the source needs the same treatment the
		// destination gets. The fence below pins id, revision, folder and name,
		// which catches a source that changed but not one whose folder moved
		// out of the caller's reach while the object was being copied.
		if sourceCheck != nil {
			folderID, err := queries.LockFileForTrash(ctx, source.ID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrRevisionConflict
				}
				return fmt.Errorf("locking move source: %w", err)
			}
			owner, err := queries.GetFolderProject(ctx, folderID)
			if err != nil || owner != projectID {
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("resolving move source project: %w", err)
				}
				return ErrRevisionConflict
			}
			snapshot := FileSnapshot{ID: source.ID, ProjectID: projectID, FolderID: folderID}
			if err := sourceCheck(ctx, snapshot, newTxAccessTx(tx)); err != nil {
				return err
			}
		}

		rows, err := queries.TrashRevisionMoveSource(ctx, sqlc.TrashRevisionMoveSourceParams{ID: source.ID, RevisionID: source.RevisionID, FolderID: source.FolderID, Name: source.Name, ProjectID: projectID, DeletedBy: database.UUIDToNullable(&next.UploadedBy)})
		if err != nil {
			return fmt.Errorf("trashing moved version source: %w", err)
		}
		if rows != 1 {
			return ErrRevisionConflict
		}
	}
	if err := replaceContentTx(ctx, tx, projectID, fileID, expected, next, limit, versionLimit, target); err != nil {
		return err
	}
	cleared, err := queries.CancelRevisionObjectCleanup(ctx, next.StorageKey)
	if err != nil {
		return fmt.Errorf("claiming replacement object: %w", err)
	}
	if cleared != 1 {
		return ErrRevisionConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing content replacement: %w", err)
	}
	return nil
}

func replaceContentTx(ctx context.Context, tx pgx.Tx, projectID, fileID, expected uuid.UUID, next *model.File, limit *int64, versionLimit int, target FileMutationCheck) error {
	queries := sqlc.New(tx)
	current, err := queries.LockCurrentFileRevision(ctx, sqlc.LockCurrentFileRevisionParams{ID: fileID, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRevisionConflict
	}
	if err != nil {
		return fmt.Errorf("locking current version: %w", err)
	}
	// Authority first, then the concurrency fence. Overwriting is a write to the
	// file that is already there, so it needs the same authority as deleting it,
	// and the fence says nothing about a file that moved out of the caller's
	// reach while their bytes were arriving.
	//
	// Order matters for what the caller is told as much as for correctness: a
	// caller who may not touch this file should hear that, not "the version
	// changed", which would answer a question they were never entitled to ask.
	if target != nil {
		snapshot := FileSnapshot{ID: fileID, ProjectID: projectID, FolderID: current.FolderID}
		if err := target(ctx, snapshot, newTxAccessTx(tx)); err != nil {
			return err
		}
	}

	if current.RevisionID != expected {
		return ErrRevisionConflict
	}
	if next.FolderID != uuid.Nil && (next.FolderID != current.FolderID || next.Name != current.Name) {
		return ErrRevisionConflict
	}
	if err := queries.RetainCurrentFileRevision(ctx, fileID); err != nil {
		return fmt.Errorf("retaining previous version: %w", err)
	}
	next.ID, next.Name, next.FolderID, next.RevisionID = fileID, current.Name, current.FolderID, NewUUID()
	published, err := queries.PublishFileRevision(ctx, sqlc.PublishFileRevisionParams{ID: fileID, StorageKey: next.StorageKey, SizeBytes: next.SizeBytes, MimeType: next.MimeType, ChecksumSha256: next.ChecksumSHA256, UploadedBy: next.UploadedBy, RevisionID: next.RevisionID})
	if err != nil {
		return fmt.Errorf("publishing new version: %w", err)
	}
	next.RevisionNumber, next.ContentCreatedAt = published.RevisionNumber, published.ContentCreatedAt
	if err := queries.RecordFileRevisionCreation(ctx, sqlc.RecordFileRevisionCreationParams{ID: NewUUID(), FileID: fileID}); err != nil {
		return fmt.Errorf("recording version creation: %w", err)
	}
	if err := queries.PruneFileRevisions(ctx, sqlc.PruneFileRevisionsParams{FileID: fileID, Retained: int64(max(0, versionLimit-1))}); err != nil {
		return fmt.Errorf("pruning old versions: %w", err)
	}
	return checkQuotaTx(ctx, tx, projectID, limit, 0)
}
