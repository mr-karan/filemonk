package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

const FileTTLBackfillJobID = "file_ttl_backfill"

var ErrFileTTLBackfillUnavailable = errors.New("a file lifetime update is already queued or the job is disabled")

type FileTTLBackfill struct {
	db *DB
}

func NewFileTTLBackfill(db *DB) *FileTTLBackfill {
	return &FileTTLBackfill{db: db}
}

type FileTTLImpact struct {
	ProjectID   uuid.UUID `json:"project_id"`
	ProjectName string    `json:"project_name"`
	FileCount   int64     `json:"file_count"`
	SizeBytes   int64     `json:"size_bytes"`
}

type fileTTLBackfillRequest struct {
	ID              uuid.UUID
	CapDays         int
	PersonalCapDays *int
	Cutoff          time.Time
	Actor           model.RequestFacts
	AfterID         uuid.UUID
	Affected        int
}

func (r *FileTTLBackfill) Preview(ctx context.Context, capDays, personalCapDays int) ([]FileTTLImpact, error) {
	impact := []FileTTLImpact{}
	if capDays == 0 && personalCapDays == 0 {
		return impact, nil
	}
	cutoff, err := r.cutoff(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.Queries.PreviewFileTTLBackfill(ctx, sqlc.PreviewFileTTLBackfillParams{
		Cutoff: cutoff, CapDays: int32(capDays), PersonalCapDays: int32(personalCapDays),
	})
	if err != nil {
		return nil, fmt.Errorf("previewing file lifetime update: %w", err)
	}
	for _, row := range rows {
		impact = append(impact, FileTTLImpact{ProjectID: row.ProjectID, ProjectName: row.ProjectName, FileCount: row.FileCount, SizeBytes: row.SizeBytes})
	}
	return impact, nil
}

func (r *FileTTLBackfill) Queue(ctx context.Context, capDays, personalCapDays int, actor model.RequestFacts) error {
	cutoff, err := r.cutoff(ctx)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(fileTTLBackfillRequest{
		ID: NewUUID(), CapDays: capDays, PersonalCapDays: &personalCapDays, Cutoff: cutoff, Actor: actor,
	})
	if err != nil {
		return fmt.Errorf("encoding file lifetime update: %w", err)
	}
	rows, err := r.db.Queries.QueueJobPayload(ctx, sqlc.QueueJobPayloadParams{ID: FileTTLBackfillJobID, PendingPayload: payload})
	if err != nil {
		return fmt.Errorf("queueing file lifetime update: %w", err)
	}
	if rows == 0 {
		return ErrFileTTLBackfillUnavailable
	}
	return nil
}

func (r *FileTTLBackfill) cutoff(ctx context.Context) (time.Time, error) {
	cutoff, err := r.db.Queries.FileTTLBackfillCutoff(ctx)
	if err != nil {
		return cutoff, fmt.Errorf("reading file lifetime update cutoff: %w", err)
	}
	return cutoff, nil
}

func (r *FileTTLBackfill) Run(ctx context.Context) (int, error) {
	var request fileTTLBackfillRequest
	for {
		done, err := r.applyBatch(ctx, &request)
		if err != nil || done {
			return request.Affected, err
		}
	}
}

func (r *FileTTLBackfill) applyBatch(ctx context.Context, previous *fileTTLBackfillRequest) (bool, error) {
	tx, q, err := r.db.BeginTx(ctx)
	if err != nil {
		return false, fmt.Errorf("starting file lifetime update batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	payload, err := q.LockJobPayload(ctx, FileTTLBackfillJobID)
	if err != nil {
		return false, fmt.Errorf("locking file lifetime update: %w", err)
	}
	if len(payload) == 0 {
		return true, nil
	}
	var request fileTTLBackfillRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return false, fmt.Errorf("decoding file lifetime update: %w", err)
	}
	if previous.ID != uuid.Nil && previous.ID != request.ID {
		return true, nil
	}

	// Requests queued before personal caps used the same deadline for all projects.
	personalCapDays := request.CapDays
	if request.PersonalCapDays != nil {
		personalCapDays = *request.PersonalCapDays
	}
	ids, err := q.ApplyFileTTLBackfillBatch(ctx, sqlc.ApplyFileTTLBackfillBatchParams{
		AfterID: request.AfterID, Cutoff: request.Cutoff, CapDays: int32(request.CapDays),
		PersonalCapDays: int32(personalCapDays), BatchSize: 500,
	})
	if err != nil {
		return false, fmt.Errorf("updating existing file lifetimes: %w", err)
	}
	done := len(ids) == 0
	payload = nil
	if done {
		if err := auditFileTTLBackfill(ctx, q, request, personalCapDays); err != nil {
			return false, err
		}
	} else {
		request.Affected += len(ids)
		request.AfterID = ids[len(ids)-1]
		payload, err = json.Marshal(request)
		if err != nil {
			return false, fmt.Errorf("encoding file lifetime update progress: %w", err)
		}
	}
	if err := q.SetJobPayload(ctx, sqlc.SetJobPayloadParams{ID: FileTTLBackfillJobID, PendingPayload: payload}); err != nil {
		return false, fmt.Errorf("saving file lifetime update progress: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing file lifetime update batch: %w", err)
	}
	*previous = request
	return done, nil
}

func auditFileTTLBackfill(ctx context.Context, q *sqlc.Queries, request fileTTLBackfillRequest, personalCapDays int) error {
	actor := request.Actor
	if actor.UserID != nil {
		if _, err := q.LockBackfillAuditUser(ctx, *actor.UserID); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("looking up file lifetime update actor: %w", err)
			}
			actor.UserID = nil
		}
	}
	return createAuditBatch(ctx, q, []*model.AuditLog{{
		ID: request.ID, UserID: actor.UserID, ActorLabel: actor.ActorLabel, IPAddress: actor.IPAddress, UserAgent: actor.UserAgent,
		Action: string(model.AuditSettingsFileTTLApply), ResourceType: "settings",
		Metadata: model.JSONB{"name": "Existing file lifetimes", "max_ttl_days": request.CapDays, "personal_cap_days": personalCapDays, "rows_affected": request.Affected},
	}})
}
