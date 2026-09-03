package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/model"
)

// ErrQuotaExceeded means the file would take the project past its storage
// quota.
var ErrQuotaExceeded = errors.New("storage quota exceeded")

// projectQuotaForUpdateSQL locks a project row and resolves the storage quota
// in force for it, in that order and in one statement.
//
// Same resolution as ResolveLimits — project override, then the most
// restrictive of its teams — because there must be exactly one answer to "what
// is this project's quota"; a second copy of the rule is a second answer
// waiting to drift from the first.
const projectQuotaForUpdateSQL = `
	SELECT COALESCE(p.storage_quota_bytes, t.storage_quota_bytes)
	FROM projects p` + teamLimitsSQL + `
	WHERE p.id = $1
	FOR UPDATE OF p`

// CreateFileWithinQuota publishes a file row only if the project has room for
// it, deciding both under one lock.
//
// Checking the quota and then inserting are two statements, and between them
// any number of other uploads can do the same thing. Every one of them reads
// the same "used" total, every one concludes there is room, and every one
// commits — so a project with a 1 GiB quota and thirty simultaneous 2 GiB
// anonymous drops accepts all sixty gigabytes. The check reads as enforcement
// and is closer to a suggestion.
//
// Locking the project row first serializes the read-decide-write for a project
// against every other quota-consuming write to it. The lock is held only for
// the row insert — the bytes are already in object storage by this point — so
// the serialization costs a database round trip, not an upload.
//
// This is the anonymous path's protection in particular. An authenticated user
// exceeding a quota is a conversation; an unauthenticated one is a bill.
//
// The quota itself is resolved here, inside the transaction, rather than taken
// from anything cached. A project's limit can come from the team that owns it
// or from any team granted access to it, and those move: a cached figure is
// fine for showing a number on a page and is not what an insert may trust,
// because a lock around a stale number guarantees nothing.
func (r *ProjectRepository) CreateFileWithinQuota(
	ctx context.Context,
	projectID uuid.UUID,
	file *model.File,
	fileRepo *FileRepository,
) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin quota transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// One statement: it takes the row lock and resolves the effective quota
	// under it, so the figure the decision uses cannot have been read before
	// the lock was held. FOR UPDATE OF p because the teams joined alongside are
	// being read, not claimed.
	var quota *int64
	err = tx.QueryRow(ctx, projectQuotaForUpdateSQL, projectID).Scan(&quota)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("project not found")
		}
		return fmt.Errorf("failed to lock project: %w", err)
	}

	if quota != nil {
		var used int64
		err = tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(f.size_bytes), 0)
			FROM files f
			JOIN folders fo ON f.folder_id = fo.id
			WHERE fo.project_id = $1 AND f.deleted_at IS NULL`, projectID,
		).Scan(&used)
		if err != nil {
			// A quota that cannot be read is not a quota that has been met.
			return fmt.Errorf("failed to read storage used: %w", err)
		}

		if used+file.SizeBytes > *quota {
			return ErrQuotaExceeded
		}
	}

	if err := fileRepo.createTx(ctx, tx, file); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit file: %w", err)
	}

	return nil
}

// ReplaceFileContentWithinQuota repoints a file at new bytes, but only if the
// project has room for the difference — the same lock, the same resolution and
// the same refusal as CreateFileWithinQuota.
//
// WebDAV PUT over an existing name is the one write that changes a project's
// storage without creating a row, and it went through UpdateContent, which does
// no accounting at all. So the entrance that moves the largest files — a
// mounted drive — could take a project arbitrarily far past its quota by
// replacing a small file with a large one, repeatedly, and every page would
// keep reporting the quota as enforced.
//
// Only the delta is charged: replacing 1 MiB with 3 MiB needs 2 MiB of room,
// and shrinking a file always fits.
func (r *ProjectRepository) ReplaceFileContentWithinQuota(
	ctx context.Context,
	projectID, fileID uuid.UUID,
	storageKey string,
	sizeBytes int64,
	mimeType, checksum string,
	supersededBy uuid.UUID,
) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin quota transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var quota *int64
	if err := tx.QueryRow(ctx, projectQuotaForUpdateSQL, projectID).Scan(&quota); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("project not found")
		}
		return fmt.Errorf("failed to lock project: %w", err)
	}

	// The row is locked too, so the size this charges against cannot be the
	// size some other writer has already replaced. The rest of the old row is
	// read here as well, because it is about to be archived.
	var (
		currentSize     int64
		currentKey      string
		currentMime     string
		currentChecksum string
		folderID        uuid.UUID
		name            string
		uploadedBy      uuid.UUID
	)
	err = tx.QueryRow(ctx, `
		SELECT f.size_bytes, f.storage_key, f.mime_type, f.checksum_sha256,
		       f.folder_id, f.name, f.uploaded_by
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		WHERE f.id = $1 AND fo.project_id = $2 AND f.deleted_at IS NULL
		FOR UPDATE OF f`, fileID, projectID).Scan(
		&currentSize, &currentKey, &currentMime, &currentChecksum,
		&folderID, &name, &uploadedBy,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("file not found")
		}
		return fmt.Errorf("failed to lock file: %w", err)
	}

	if quota != nil && sizeBytes > currentSize {
		var used int64
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(f.size_bytes), 0)
			FROM files f
			JOIN folders fo ON f.folder_id = fo.id
			WHERE fo.project_id = $1 AND f.deleted_at IS NULL`, projectID,
		).Scan(&used); err != nil {
			return fmt.Errorf("failed to read storage used: %w", err)
		}

		if used-currentSize+sizeBytes > *quota {
			return ErrQuotaExceeded
		}
	}

	// The version being replaced is archived as a trashed row rather than
	// destroyed.
	//
	// Saving over a file from a mounted drive was the one deletion in the
	// system with no undo: the old object was removed the instant the row was
	// repointed. That is the workflow this server is bought for — someone's
	// editor writes a truncated file, or the wrong document lands on the right
	// name — and the answer was "the bytes are gone".
	//
	// A trashed row is the whole mechanism, reused: it shows on the trash page,
	// restore gives it a free name beside the current version, the retention
	// sweep purges it on the same schedule as anything else, and because the
	// quota only counts live rows it does not eat into anyone's allowance. The
	// live-name unique index ignores trashed rows, so the archived copy can
	// keep the name it had.
	//
	// It does cost storage until retention expires: a file saved repeatedly
	// over a drive keeps one archived version per save for the retention
	// window. That is the price of the undo, and it is the same price the trash
	// already charges for ordinary deletes.
	if _, err := tx.Exec(ctx, `
		INSERT INTO files (
			id, folder_id, name, size_bytes, mime_type, storage_key,
			checksum_sha256, metadata, uploaded_by, deleted_at, deleted_by
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW(), $10)`,
		uuid.New(), folderID, name, currentSize, currentMime, currentKey,
		currentChecksum, model.JSONB{"superseded": true}, uploadedBy, supersededBy,
	); err != nil {
		return fmt.Errorf("failed to archive the replaced version: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE files
		SET storage_key = $2, size_bytes = $3, mime_type = $4,
		    checksum_sha256 = $5, updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL`,
		fileID, storageKey, sizeBytes, mimeType, checksum)
	if err != nil {
		return fmt.Errorf("failed to update file content: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("file not found")
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit content replacement: %w", err)
	}

	return nil
}
