package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

var ErrQuotaExceeded = errors.New("storage quota exceeded")
var ErrUserQuotaExceeded = errors.New("user storage quota exceeded")

type quotaCharge struct {
	userID uuid.UUID
	bytes  int64
}

type uploadReservation struct {
	objectKey *string
	uploadID  *uuid.UUID
}

func (m *projectMutation) lockQuotaOwners(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	if err := m.q.LockUserStorageQuotas(ctx, ids); err != nil {
		return fmt.Errorf("locking user storage quotas: %w", err)
	}
	return nil
}

func (m *projectMutation) userQuotaRemaining(ctx context.Context, userID uuid.UUID, reservation uploadReservation) (int64, bool, error) {
	quota, err := m.q.UserStorageQuota(ctx, userID)
	if err != nil || quota == 0 {
		return 0, false, err
	}
	used, err := m.q.UserStorageCommittedAndReserved(ctx, sqlc.UserStorageCommittedAndReservedParams{
		UserID: userID, ObjectKey: reservation.objectKey, UploadID: UUIDToNullable(reservation.uploadID),
	})
	if err != nil {
		return 0, false, fmt.Errorf("reading user storage usage: %w", err)
	}
	return quota - used, true, nil
}

func (m *projectMutation) projectQuotaRemaining(ctx context.Context, reservation uploadReservation) (int64, bool, error) {
	if m.quota == 0 {
		return 0, false, nil
	}
	used, err := m.q.ProjectStorageCommittedAndReserved(ctx, sqlc.ProjectStorageCommittedAndReservedParams{
		ProjectID: m.projectID, ObjectKey: reservation.objectKey, VersionLimit: int32(m.versionLimit), UploadID: UUIDToNullable(reservation.uploadID),
	})
	if err != nil {
		return 0, false, fmt.Errorf("reading project storage usage: %w", err)
	}
	return m.quota - used, true, nil
}

func quotaShortfall(incoming, remaining int64, limited bool) uint64 {
	if !limited || incoming <= 0 || incoming <= remaining {
		return 0
	}
	// Unsigned subtraction also handles negative remaining capacity.
	return uint64(incoming) - uint64(remaining)
}

func (m *projectMutation) checkStorageQuotas(ctx context.Context, charges []quotaCharge, projectBytes int64, reservation uploadReservation) error {
	var userShortfall uint64
	for _, charge := range charges {
		if charge.bytes <= 0 {
			continue
		}
		left, limited, err := m.userQuotaRemaining(ctx, charge.userID, reservation)
		if err != nil {
			return err
		}
		userShortfall = max(userShortfall, quotaShortfall(charge.bytes, left, limited))
	}
	if projectBytes > 0 {
		left, limited, err := m.projectQuotaRemaining(ctx, reservation)
		if err != nil {
			return err
		}
		if quotaShortfall(projectBytes, left, limited) > userShortfall {
			return ErrQuotaExceeded
		}
	}
	if userShortfall > 0 {
		return ErrUserQuotaExceeded
	}
	return nil
}

type RevisionReservation struct {
	FileID             uuid.UUID
	ExpectedRevisionID uuid.UUID
	VersionLimit       int
}

type WriteQuotaReservation struct {
	Revision    *RevisionReservation
	RemoveEntry *uuid.UUID
}

func (m *projectMutation) checkWriteQuota(ctx context.Context, uploader uuid.UUID, size int64, write WriteQuotaReservation, reservation uploadReservation) (int64, error) {
	charge := quotaCharge{userID: uploader, bytes: size}
	projectBytes := size
	if revision := write.Revision; revision != nil {
		row, err := m.q.RevisionQuotaReservation(ctx, sqlc.RevisionQuotaReservationParams{
			FileID: revision.FileID, ExpectedRevisionID: revision.ExpectedRevisionID, ProjectID: m.projectID, VersionLimit: int32(revision.VersionLimit), UserID: uploader,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrRevisionConflict
		}
		if err != nil {
			return 0, fmt.Errorf("sizing new revision: %w", err)
		}
		charge.bytes -= row.UserCredit
		projectBytes -= row.ProjectCredit
	}
	if write.RemoveEntry != nil {
		credit, err := m.q.EntryRemovalQuotaCredit(ctx, sqlc.EntryRemovalQuotaCreditParams{
			EntryID: *write.RemoveEntry, ProjectID: m.projectID, UserID: charge.userID,
		})
		if err != nil {
			return 0, fmt.Errorf("sizing overwritten entry: %w", err)
		}
		charge.bytes -= credit.UserCredit
		projectBytes -= credit.ProjectCredit
	}
	if err := m.lockQuotaOwners(ctx, []uuid.UUID{charge.userID}); err != nil {
		return 0, err
	}
	if err := m.checkStorageQuotas(ctx, []quotaCharge{charge}, projectBytes, reservation); err != nil {
		return 0, err
	}
	return max(0, charge.bytes), nil
}

// ReserveWrite registers cleanup and the quota reservation before object I/O.
func (r *ObjectDeletionRepository) ReserveWrite(ctx context.Context, project *model.Project, file *model.File, write WriteQuotaReservation) error {
	return r.db.mutateProject(ctx, project.ID, true, func(m *projectMutation) error {
		reserved, err := m.checkWriteQuota(ctx, file.UploadedBy, file.SizeBytes, write, uploadReservation{})
		if err != nil {
			return err
		}
		if err := m.q.ReserveObjectWrite(ctx, sqlc.ReserveObjectWriteParams{
			StorageKey: file.StorageKey, StorageBackend: string(project.StorageBackend),
			QuotaUserID: UUIDToNullable(&file.UploadedBy), QuotaReservedBytes: reserved,
		}); err != nil {
			return fmt.Errorf("registering object before write: %w", err)
		}
		return nil
	})
}

// ReleaseWrite releases quota after a failed write and leaves object cleanup queued.
func (r *ObjectDeletionRepository) ReleaseWrite(ctx context.Context, backend model.StorageBackend, key string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return r.db.Queries.ReleaseObjectWriteReservation(ctx, sqlc.ReleaseObjectWriteReservationParams{
		StorageBackend: string(backend), StorageKey: key,
	})
}

type UserStorageStats struct {
	StorageUsed                int64 `json:"storage_used"`
	EffectiveStorageQuotaBytes int64 `json:"effective_storage_quota_bytes"`
}

func (r *UserRepository) StorageStats(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]UserStorageStats, error) {
	stats := make(map[uuid.UUID]UserStorageStats, len(ids))
	if len(ids) == 0 {
		return stats, nil
	}
	rows, err := r.db.Queries.UserStorageStats(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("reading user storage stats: %w", err)
	}
	for _, row := range rows {
		stats[row.ID] = UserStorageStats{StorageUsed: row.StorageUsed, EffectiveStorageQuotaBytes: row.EffectiveStorageQuotaBytes}
	}
	return stats, nil
}
