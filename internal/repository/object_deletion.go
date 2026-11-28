package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type PendingObjectDeletion struct {
	ID          uuid.UUID
	StorageKey  string
	Backend     model.StorageBackend
	Attempts    int
	DeleteAfter time.Time
}

// ObjectDeletionRepository retains bytes for backups and records cleanup work
// that must survive a process crash.
type ObjectDeletionRepository struct {
	db *DB
}

func NewObjectDeletionRepository(db *DB) *ObjectDeletionRepository {
	return &ObjectDeletionRepository{db: db}
}

// Grace gives database-registered writers the time available between refreshes.
func (r *ObjectDeletionRepository) Grace(ctx context.Context) (time.Duration, error) {
	seconds, err := r.db.Queries.ObjectDeletionGraceSeconds(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to read object deletion grace: %w", err)
	}
	return time.Duration(seconds) * time.Second, nil
}

// Enqueue grants the objects time to survive a backup or finish publication.
// Retries leave any existing deadline in place.
func (r *ObjectDeletionRepository) Enqueue(ctx context.Context, backend model.StorageBackend, keys []string) error {
	return enqueueObjectDeletions(ctx, r.db.Queries, backend, keys, pgtype.Timestamptz{})
}

func (r *ObjectDeletionRepository) EnqueueAt(ctx context.Context, backend model.StorageBackend, keys []string, after time.Time) error {
	return enqueueObjectDeletions(ctx, r.db.Queries, backend, keys, pgtype.Timestamptz{Time: after, Valid: true})
}

func enqueueObjectDeletions(ctx context.Context, q *sqlc.Queries, backend model.StorageBackend, keys []string, after pgtype.Timestamptz) error {
	if len(keys) == 0 {
		return nil
	}
	if err := q.EnqueueObjectDeletions(ctx, sqlc.EnqueueObjectDeletionsParams{StorageKeys: keys, StorageBackend: string(backend), DeleteAfter: after}); err != nil {
		return fmt.Errorf("failed to queue object deletions: %w", err)
	}
	return nil
}

// Extend pushes a queued key's deadline out again while a long write to it is
// still in flight, so the reaper cannot claim an object the writer is about to
// publish. Only rows the reaper has never attempted are extended.
func (r *ObjectDeletionRepository) Extend(ctx context.Context, backend model.StorageBackend, key string) error {
	updated, err := r.db.Queries.ExtendObjectDeletion(ctx, sqlc.ExtendObjectDeletionParams{
		StorageBackend: string(backend), StorageKey: key,
	})
	if err != nil {
		return fmt.Errorf("failed to extend an object deletion: %w", err)
	}
	if updated != 1 {
		return fmt.Errorf("%w: %q", errObjectNotPublishable, key)
	}
	return nil
}

func claimObjectForPublication(ctx context.Context, queries *sqlc.Queries, projectID uuid.UUID, key string) error {
	cleared, err := queries.ClaimObjectForPublication(ctx, sqlc.ClaimObjectForPublicationParams{ProjectID: projectID, StorageKey: key})
	if err != nil {
		return fmt.Errorf("claiming object for publication: %w", err)
	}
	if cleared != 1 {
		return ErrRevisionConflict
	}
	return nil
}

func (r *ObjectDeletionRepository) Due(ctx context.Context, cutoff time.Time, after *PendingObjectDeletion, limit int) ([]PendingObjectDeletion, error) {
	params := sqlc.ListDueObjectDeletionsParams{Cutoff: cutoff, BatchSize: int32(limit)}
	if after != nil {
		params.AfterDeleteAfter = TimeToTimestamptz(after.DeleteAfter)
		params.AfterID = UUIDToNullable(&after.ID)
	}
	rows, err := r.db.Queries.ListDueObjectDeletions(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to list due object deletions: %w", err)
	}
	var out []PendingObjectDeletion
	for _, row := range rows {
		out = append(out, PendingObjectDeletion{
			ID: row.ID, StorageKey: row.StorageKey, Backend: model.StorageBackend(row.StorageBackend),
			Attempts: int(row.Attempts), DeleteAfter: row.DeleteAfter,
		})
	}
	return out, nil
}

func (r *ObjectDeletionRepository) Done(ctx context.Context, id uuid.UUID) error {
	if err := r.db.Queries.DeletePendingObjectDeletion(ctx, id); err != nil {
		return fmt.Errorf("failed to clear a pending object deletion: %w", err)
	}
	return nil
}

// Failed keeps the object eligible for retry after a storage outage. Operators
// can use the attempt count to identify keys that repeatedly fail.
func (r *ObjectDeletionRepository) Failed(ctx context.Context, id uuid.UUID, cause string, retryAfter time.Time) error {
	if err := r.db.Queries.FailPendingObjectDeletion(ctx, sqlc.FailPendingObjectDeletionParams{ID: id, LastError: &cause, DeleteAfter: retryAfter}); err != nil {
		return fmt.Errorf("failed to record a deletion failure: %w", err)
	}
	return nil
}

// Pending counts what is waiting, for the metric an operator alerts on.
func (r *ObjectDeletionRepository) Pending(ctx context.Context) (int, error) {
	n, err := r.db.Queries.CountPendingObjectDeletions(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to count pending object deletions: %w", err)
	}
	return int(n), nil
}
