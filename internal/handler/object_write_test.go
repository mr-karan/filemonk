package handler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type publishingObjectDB struct {
	sqlc.DBTX
	claimed   <-chan struct{}
	committed <-chan struct{}
}

func (db publishingObjectDB) Exec(ctx context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	select {
	case <-db.claimed:
		select {
		case <-db.committed:
			return pgconn.NewCommandTag("UPDATE 0"), nil
		case <-ctx.Done():
			return pgconn.CommandTag{}, ctx.Err()
		}
	default:
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}
}

func TestObjectWriteKeepsPublicationContextLiveAfterClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		claimed := make(chan struct{})
		committed := make(chan struct{})
		db := &repository.DB{Queries: sqlc.New(publishingObjectDB{claimed: claimed, committed: committed})}
		deletions := repository.NewObjectDeletionRepository(db)

		err := writeAndPublishObject(t.Context(), deletions, model.StorageBackendLocal, "object",
			func(context.Context) error { return nil },
			func(ctx context.Context) error {
				close(claimed)
				// A refresh started here blocks on the claim. When commit
				// releases the lock, the queue row no longer exists.
				time.Sleep(repository.ObjectDeletionGrace / 4)
				synctest.Wait()
				close(committed)
				synctest.Wait()
				return ctx.Err()
			})
		if err != nil {
			t.Fatalf("publication lost its live context after the claim committed: %v", err)
		}
	})
}
