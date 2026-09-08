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
	return r.createFileWithinQuota(ctx, projectID, file, fileRepo, nil)
}

func (r *ProjectRepository) PublishUpload(ctx context.Context, projectID uuid.UUID, file *model.File, fileRepo *FileRepository, lease uuid.UUID) error {
	return r.createFileWithinQuota(ctx, projectID, file, fileRepo, &lease)
}

func (r *ProjectRepository) checkQuotaTx(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, incoming int64) error {
	quota, err := r.db.Queries.WithTx(tx).LockProjectQuota(ctx, projectID)
	if err != nil {
		return fmt.Errorf("locking project quota: %w", err)
	}
	if quota == nil {
		return nil
	}
	limit, ok := quota.(int64)
	if !ok {
		return fmt.Errorf("unexpected quota type %T", quota)
	}
	used, err := r.db.Queries.WithTx(tx).StorageUsedForProject(ctx, projectID)
	if err != nil {
		return fmt.Errorf("reading project storage usage: %w", err)
	}
	if incoming > limit-used {
		return ErrQuotaExceeded
	}
	return nil
}

func (r *ProjectRepository) createFileWithinQuota(ctx context.Context, projectID uuid.UUID, file *model.File, fileRepo *FileRepository, lease *uuid.UUID) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning upload publication: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	uploadID := file.ID
	policy := model.UploadConflictError
	var target, expected *uuid.UUID
	if lease != nil {
		upload, err := r.db.Queries.WithTx(tx).LockCompletedUploadForPublication(ctx, sqlc.LockCompletedUploadForPublicationParams{ID: uploadID, LeaseToken: database.UUIDToNullable(lease)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrOffsetConflict
			}
			return fmt.Errorf("locking completed upload: %w", err)
		}
		policy = model.UploadConflictPolicy(upload.ConflictPolicy)
		target, expected = database.NullableToUUIDPtr(upload.ReplaceFileID), database.NullableToUUIDPtr(upload.ExpectedRevisionID)
	}
	if _, err := r.db.Queries.WithTx(tx).LockProjectQuota(ctx, projectID); err != nil {
		return fmt.Errorf("locking upload project: %w", err)
	}
	if target != nil {
		if err := r.replaceContentTx(ctx, tx, projectID, *target, *expected, file); err != nil {
			return err
		}
	} else {
		name, err := chooseUploadName(ctx, tx, file.FolderID, file.Name, policy)
		if err != nil {
			return err
		}
		file.Name = name
		if err := r.checkQuotaTx(ctx, tx, projectID, file.SizeBytes); err != nil {
			return err
		}
		if err := fileRepo.createTx(ctx, tx, file); err != nil {
			return err
		}
	}
	if lease != nil {
		if err := r.db.Queries.WithTx(tx).RecordUploadReceipt(ctx, sqlc.RecordUploadReceiptParams{ID: uploadID, ProjectID: projectID, UploadedBy: file.UploadedBy, SizeBytes: file.SizeBytes, Filename: file.Name, FileID: file.ID}); err != nil {
			return fmt.Errorf("recording upload completion: %w", err)
		}
		if _, err := r.db.Queries.WithTx(tx).DeleteIncompleteUpload(ctx, uploadID); err != nil {
			return fmt.Errorf("removing completed upload: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing upload: %w", err)
	}
	return nil
}

// ReplaceFileContentWithinQuota retains immutable generations and applies the
// version limit before charging quota. The expected revision fences stale writers.
func (r *ProjectRepository) ReplaceFileContentWithinQuota(ctx context.Context, projectID, fileID uuid.UUID, storageKey string, sizeBytes int64, mimeType, checksum string, uploadedBy, expected uuid.UUID) error {
	return r.replaceFileContentWithinQuota(ctx, projectID, fileID, storageKey, sizeBytes, mimeType, checksum, uploadedBy, expected, nil)
}

func (r *ProjectRepository) ReplaceFileByMove(ctx context.Context, projectID uuid.UUID, destination, source *model.File, key string, userID uuid.UUID) error {
	if source.ID == destination.ID {
		return ErrRevisionConflict
	}
	return r.replaceFileContentWithinQuota(ctx, projectID, destination.ID, key, source.SizeBytes, source.MimeType, source.ChecksumSHA256, userID, destination.RevisionID, source)
}

func (r *ProjectRepository) replaceFileContentWithinQuota(ctx context.Context, projectID, fileID uuid.UUID, storageKey string, sizeBytes int64, mimeType, checksum string, uploadedBy, expected uuid.UUID, source *model.File) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning content replacement: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := r.db.Queries.WithTx(tx).LockProjectQuota(ctx, projectID); err != nil {
		return fmt.Errorf("locking replacement project: %w", err)
	}
	if source != nil {
		rows, err := r.db.Queries.WithTx(tx).TrashRevisionMoveSource(ctx, sqlc.TrashRevisionMoveSourceParams{ID: source.ID, RevisionID: source.RevisionID, FolderID: source.FolderID, Name: source.Name, ProjectID: projectID, DeletedBy: database.UUIDToNullable(&uploadedBy)})
		if err != nil {
			return fmt.Errorf("trashing moved version source: %w", err)
		}
		if rows != 1 {
			return ErrRevisionConflict
		}
	}
	file := &model.File{StorageKey: storageKey, SizeBytes: sizeBytes, MimeType: mimeType, ChecksumSHA256: checksum, UploadedBy: uploadedBy}
	if err := r.replaceContentTx(ctx, tx, projectID, fileID, expected, file); err != nil {
		return err
	}
	cleared, err := r.db.Queries.WithTx(tx).CancelRevisionObjectCleanup(ctx, storageKey)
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

func (r *ProjectRepository) replaceContentTx(ctx context.Context, tx pgx.Tx, projectID, fileID, expected uuid.UUID, next *model.File) error {
	queries := r.db.Queries.WithTx(tx)
	current, err := queries.LockCurrentFileRevision(ctx, sqlc.LockCurrentFileRevisionParams{ID: fileID, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRevisionConflict
	}
	if err != nil {
		return fmt.Errorf("locking current version: %w", err)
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
	if err := queries.PruneFileRevisions(ctx, fileID); err != nil {
		return fmt.Errorf("pruning old versions: %w", err)
	}
	return r.checkQuotaTx(ctx, tx, projectID, 0)
}
