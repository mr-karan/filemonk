package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// PendingObjectDeletion is one object waiting out its grace period.
type PendingObjectDeletion struct {
	ID          uuid.UUID
	StorageKey  string
	Backend     model.StorageBackend
	Attempts    int
	DeleteAfter time.Time
}

// ObjectDeletionRepository queues object deletions instead of performing them.
//
// Deleting the bytes the moment a row goes is the obvious thing and it is wrong
// twice over: a backup taken before the purge cannot restore the file it still
// has a row for, and a process that stops mid-delete loses both the work and
// any record of what it was doing. Queuing makes the deletion durable and gives
// it a delay.
type ObjectDeletionRepository struct {
	db *DB
}

func NewObjectDeletionRepository(db *DB) *ObjectDeletionRepository {
	return &ObjectDeletionRepository{db: db}
}

// ObjectDeletionGrace is how long an unreferenced object is kept before its
// bytes are actually removed.
//
// It exists to cover a backup. backup.sh dumps the database and then mirrors
// the objects; an object deleted between those two steps was in the dump and is
// missing from the copy, so a restore hands back a file that lists and will not
// open. Holding the bytes for longer than a backup takes means a dump can
// always find what it references.
//
// Two hours is generous for the scale this is built for and cheap: it delays
// reclaiming space, it does not consume more of it. An instance whose backup
// runs longer than this should raise it — the failure it prevents is silent,
// and only shows up on the day someone needs the restore.
const ObjectDeletionGrace = 2 * time.Hour

// Enqueue records objects to delete once the grace period has passed.
//
// Duplicates are ignored rather than treated as an error: the same key can
// arrive twice from a retried purge, and deleting an absent object is harmless.
func (r *ObjectDeletionRepository) Enqueue(
	ctx context.Context,
	backend model.StorageBackend,
	keys []string,
) error {
	return r.EnqueueAt(ctx, backend, keys, time.Now().Add(ObjectDeletionGrace))
}

// EnqueueAt is Enqueue with an explicit due time, for tests that cannot wait
// out the grace period.
func (r *ObjectDeletionRepository) EnqueueAt(
	ctx context.Context,
	backend model.StorageBackend,
	keys []string,
	after time.Time,
) error {
	if len(keys) == 0 {
		return nil
	}

	if err := r.db.Queries.EnqueueObjectDeletions(ctx, sqlc.EnqueueObjectDeletionsParams{Column1: keys, StorageBackend: string(backend), DeleteAfter: after}); err != nil {
		return fmt.Errorf("failed to queue object deletions: %w", err)
	}

	return nil
}

// EnqueueAtTx adds deletion records to a caller-owned transaction. Project
// deletion uses this so the queue cannot be lost between cascading the rows
// and recording the keys.
func (r *ObjectDeletionRepository) EnqueueAtTx(
	ctx context.Context,
	tx pgx.Tx,
	backend model.StorageBackend,
	keys []string,
	after time.Time,
) error {
	if len(keys) == 0 {
		return nil
	}

	if err := sqlc.New(tx).EnqueueObjectDeletions(ctx, sqlc.EnqueueObjectDeletionsParams{Column1: keys, StorageBackend: string(backend), DeleteAfter: after}); err != nil {
		return fmt.Errorf("failed to queue object deletions: %w", err)
	}
	return nil
}

// Extend pushes a queued key's deadline out again while a long write to it is
// still in flight, so the reaper cannot claim an object the writer is about to
// publish. Only rows the reaper has never attempted are extended.
func (r *ObjectDeletionRepository) Extend(ctx context.Context, backend model.StorageBackend, key string) error {
	updated, err := r.db.Queries.ExtendObjectDeletion(ctx, sqlc.ExtendObjectDeletionParams{
		StorageBackend: string(backend), StorageKey: key, DeleteAfter: time.Now().Add(ObjectDeletionGrace),
	})
	if err != nil {
		return fmt.Errorf("failed to extend an object deletion: %w", err)
	}
	if updated != 1 {
		return fmt.Errorf("object %q is no longer eligible for publication", key)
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

// Due returns objects whose grace period has passed.
func (r *ObjectDeletionRepository) Due(ctx context.Context, cutoff time.Time, after *PendingObjectDeletion, limit int) ([]PendingObjectDeletion, error) {
	params := sqlc.ListDueObjectDeletionsParams{Cutoff: cutoff, BatchSize: int32(limit)}
	if after != nil {
		params.AfterDeleteAfter = database.TimeToTimestamptz(after.DeleteAfter)
		params.AfterID = database.UUIDToNullable(&after.ID)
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

// Done removes a queue entry after its object is gone.
func (r *ObjectDeletionRepository) Done(ctx context.Context, id uuid.UUID) error {
	if err := r.db.Queries.DeletePendingObjectDeletion(ctx, id); err != nil {
		return fmt.Errorf("failed to clear a pending object deletion: %w", err)
	}
	return nil
}

// Failed records an attempt that did not succeed and pushes the next one out.
//
// The row is kept. A storage outage must not turn into a permanently orphaned
// object, and the attempt count is what tells an operator that a key is stuck
// rather than merely waiting.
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
