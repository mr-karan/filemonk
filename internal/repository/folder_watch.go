package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

// MaxFolderWatches is how many folders one person can watch.
const MaxFolderWatches = 100

var (
	ErrFolderWatchLimit    = errors.New("person watches the most folders allowed")
	ErrFolderWatchNotFound = errors.New("folder is not watched")
)

type FolderWatchRepository struct{ db *DB }

func NewFolderWatchRepository(db *DB) *FolderWatchRepository { return &FolderWatchRepository{db: db} }

type FolderWatch = sqlc.ListFolderWatchesRow

func (r *FolderWatchRepository) List(ctx context.Context, userID uuid.UUID) ([]FolderWatch, error) {
	rows, err := r.db.Queries.ListFolderWatches(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("listing folder watches: %w", err)
	}
	return rows, nil
}

func (r *FolderWatchRepository) FolderIDs(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	ids, err := r.db.Queries.ListWatchedFolderIDs(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("listing watched folders: %w", err)
	}
	return ids, nil
}

// Watch starts with the files that arrive from now on. For a folder the person
// already watches it only changes whether subfolders are included.
func (r *FolderWatchRepository) Watch(ctx context.Context, userID, projectID, folderID uuid.UUID, includeSubfolders bool) error {
	return r.change(ctx, userID, func(q *sqlc.Queries) error {
		changed, err := q.SetFolderWatchScope(ctx, sqlc.SetFolderWatchScopeParams{UserID: userID, FolderID: folderID, IncludeSubfolders: includeSubfolders})
		if err != nil {
			return fmt.Errorf("changing folder watch: %w", err)
		}
		if changed > 0 {
			return nil
		}
		watched, err := q.ListWatchedFolderIDs(ctx, userID)
		if err != nil {
			return fmt.Errorf("counting folder watches: %w", err)
		}
		if len(watched) >= MaxFolderWatches {
			return ErrFolderWatchLimit
		}
		err = q.CreateFolderWatch(ctx, sqlc.CreateFolderWatchParams{
			ID: NewUUID(), UserID: userID, ProjectID: projectID, FolderID: folderID, IncludeSubfolders: includeSubfolders,
		})
		if matchesPostgresError(err, pgForeignKeyViolation, "") {
			return ErrEntryNotFound
		}
		if err != nil {
			return fmt.Errorf("creating folder watch: %w", err)
		}
		// The new row remembers the last email from here on.
		if err := q.DeleteReplacedFolderWatches(ctx, sqlc.DeleteReplacedFolderWatchesParams{UserID: userID, ProjectID: projectID}); err != nil {
			return fmt.Errorf("removing stopped folder watches: %w", err)
		}
		return nil
	})
}

func (r *FolderWatchRepository) Stop(ctx context.Context, userID, folderID uuid.UUID) error {
	return r.change(ctx, userID, func(q *sqlc.Queries) error {
		stopped, err := q.StopFolderWatch(ctx, sqlc.StopFolderWatchParams{UserID: userID, FolderID: folderID})
		if err != nil {
			return fmt.Errorf("stopping folder watch: %w", err)
		}
		if stopped == 0 {
			return ErrFolderWatchNotFound
		}
		return nil
	})
}

func (r *FolderWatchRepository) RemoveStopped(ctx context.Context) error {
	if err := r.db.Queries.DeleteStoppedFolderWatches(ctx); err != nil {
		return fmt.Errorf("removing stopped folder watches: %w", err)
	}
	return nil
}

// DueFolderWatchEmail names a person and a project with new files, and the
// attempts made so far to send that email.
type DueFolderWatchEmail = sqlc.DueFolderWatchEmailsRow

func (r *FolderWatchRepository) Due(ctx context.Context) ([]DueFolderWatchEmail, error) {
	rows, err := r.db.Queries.DueFolderWatchEmails(ctx)
	if err != nil {
		return nil, fmt.Errorf("finding new files in watched folders: %w", err)
	}
	return rows, nil
}

type FolderWatchClaim struct {
	FolderIDs   []uuid.UUID
	ProjectSlug string
	// Cutoff is the arrival time of the last file the email covers.
	Cutoff time.Time
}

// Claim counts an attempt and sets the time of the next one before anything is
// sent. It returns no folders if another server has already claimed the email.
func (r *FolderWatchRepository) Claim(ctx context.Context, due DueFolderWatchEmail) (FolderWatchClaim, error) {
	var claim FolderWatchClaim
	err := r.change(ctx, due.UserID, func(q *sqlc.Queries) error {
		rows, err := q.ClaimFolderWatchEmail(ctx, sqlc.ClaimFolderWatchEmailParams(due))
		if err != nil {
			return fmt.Errorf("claiming a folder watch email: %w", err)
		}
		for _, row := range rows {
			claim.FolderIDs = append(claim.FolderIDs, row.FolderID)
			claim.ProjectSlug, claim.Cutoff = row.ProjectSlug, row.Cutoff
		}
		return nil
	})
	return claim, err
}

// Settle marks the files up to the cutoff as seen, whether or not an email was sent.
func (r *FolderWatchRepository) Settle(ctx context.Context, due DueFolderWatchEmail, cutoff time.Time, sent bool) error {
	return r.change(ctx, due.UserID, func(q *sqlc.Queries) error {
		err := q.SettleFolderWatchEmail(ctx, sqlc.SettleFolderWatchEmailParams{UserID: due.UserID, ProjectID: due.ProjectID, Cutoff: cutoff, Sent: sent})
		if err != nil {
			return fmt.Errorf("recording a folder watch email: %w", err)
		}
		return nil
	})
}

// Recipient returns pgx.ErrNoRows for an account that is not active or has
// turned optional emails off.
func (r *FolderWatchRepository) Recipient(ctx context.Context, userID uuid.UUID) (sqlc.FolderWatchRecipientRow, error) {
	return r.db.Queries.FolderWatchRecipient(ctx, userID)
}

type NewWatchedFiles = sqlc.ListNewWatchedFilesRow

func (r *FolderWatchRepository) NewFiles(ctx context.Context, due DueFolderWatchEmail, folderIDs []uuid.UUID, cutoff time.Time) ([]NewWatchedFiles, error) {
	rows, err := r.db.Queries.ListNewWatchedFiles(ctx, sqlc.ListNewWatchedFilesParams{UserID: due.UserID, ProjectID: due.ProjectID, FolderIds: folderIDs, Cutoff: cutoff})
	if err != nil {
		return nil, fmt.Errorf("listing new files in watched folders: %w", err)
	}
	return rows, nil
}

func (r *FolderWatchRepository) change(ctx context.Context, userID uuid.UUID, change func(*sqlc.Queries) error) error {
	_, err := changeWithEvent(ctx, r.db, nil, func(q *sqlc.Queries) (struct{}, error) {
		if err := q.LockWatcher(ctx, userID); err != nil {
			return struct{}{}, fmt.Errorf("locking folder watches: %w", err)
		}
		return struct{}{}, change(q)
	})
	return err
}
