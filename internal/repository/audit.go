package repository

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type AuditFilter struct {
	Action       string
	UserID       *uuid.UUID
	ResourceType *string
	ResourceID   *uuid.UUID
	From         *time.Time
	To           *time.Time
	Limit        int
	Offset       int
}

type AuditRepository struct {
	db            *DB
	labelsMu      sync.Mutex
	labelsAt      time.Time
	labelActors   []string
	labelProjects []string
}

func NewAuditRepository(db *DB) *AuditRepository { return &AuditRepository{db: db} }

func (r *AuditRepository) Create(ctx context.Context, entry *model.AuditLog) error {
	return r.createBatch(ctx, r.db.Queries, []*model.AuditLog{entry})
}

// CreateBatch writes all entries in one transaction and one database round trip.
func (r *AuditRepository) CreateBatch(ctx context.Context, entries []*model.AuditLog) error {
	if len(entries) == 0 {
		return nil
	}
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin audit batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := r.createBatch(ctx, queries, entries); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit audit batch: %w", err)
	}
	return nil
}

func (r *AuditRepository) createBatch(ctx context.Context, queries *sqlc.Queries, entries []*model.AuditLog) error {
	args := make([]sqlc.CreateAuditLogParams, 0, len(entries))
	for _, entry := range entries {
		if entry.ID == uuid.Nil {
			entry.ID = uuid.New()
		}
		args = append(args, auditCreateParams(entry))
	}
	results := queries.CreateAuditLog(ctx, args)
	var resultErr error
	results.QueryRow(func(index int, row sqlc.AuditLog, err error) {
		if err != nil && resultErr == nil {
			resultErr = fmt.Errorf("failed to create audit log: %w", err)
			return
		}
		if err == nil {
			entries[index].CreatedAt = row.CreatedAt.Time
		}
	})
	if resultErr != nil {
		return resultErr
	}
	return nil
}

func auditCreateParams(entry *model.AuditLog) sqlc.CreateAuditLogParams {
	var ipAddress, userAgent *string
	if entry.IPAddress != "" {
		ipAddress = &entry.IPAddress
	}
	if entry.UserAgent != "" {
		userAgent = &entry.UserAgent
	}
	return sqlc.CreateAuditLogParams{
		ID:           entry.ID,
		ProjectID:    database.UUIDToNullable(entry.ProjectID),
		ProjectLabel: nullableString(entry.ProjectLabel),
		UserID:       database.UUIDToNullable(entry.UserID),
		ActorLabel:   nullableString(entry.ActorLabel),
		Action:       entry.Action,
		ResourceType: nullableString(entry.ResourceType),
		ResourceID:   database.UUIDToNullable(entry.ResourceID),
		IpAddress:    ipAddress,
		UserAgent:    userAgent,
		Metadata:     database.JSONBToBytes(entry.Metadata),
	}
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (r *AuditRepository) List(ctx context.Context, projectID uuid.UUID, filter AuditFilter) ([]*model.AuditLog, int, error) {
	return r.ListAll(ctx, AuditQuery{ProjectID: &projectID, Action: filter.Action, UserID: filter.UserID, ResourceType: filter.ResourceType, ResourceID: filter.ResourceID, From: filter.From, To: filter.To, Limit: filter.Limit, Offset: filter.Offset})
}

type AuditQuery struct {
	ProjectID    *uuid.UUID
	Action       string
	UserID       *uuid.UUID
	ResourceType *string
	ResourceID   *uuid.UUID
	From         *time.Time
	To           *time.Time
	Search       string
	SkipCount    bool
	ActorLabel   string
	ProjectLabel string
	Limit        int
	Offset       int
}

const AuditMaxLimit = 50000

func (r *AuditRepository) ListAll(ctx context.Context, query AuditQuery) ([]*model.AuditLog, int, error) {
	params := auditListParams(query)
	var total int64
	var err error
	if !query.SkipCount {
		total, err = r.db.Queries.CountAuditLogs(ctx, auditCountParams(params))
		if err != nil {
			return nil, 0, fmt.Errorf("failed to count audit logs: %w", err)
		}
	}
	if query.Limit <= 0 {
		query.Limit = 100
	}
	if query.Limit > AuditMaxLimit {
		query.Limit = AuditMaxLimit
	}
	params.Limit, params.Offset = int32(query.Limit), int32(query.Offset)
	rows, err := r.db.Queries.ListAuditLogs(ctx, params)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list audit logs: %w", err)
	}
	out := make([]*model.AuditLog, 0, len(rows))
	for _, row := range rows {
		out = append(out, auditLogFromRow(row))
	}
	return out, int(total), nil
}

func auditListParams(query AuditQuery) sqlc.ListAuditLogsParams {
	var actionPrefix, actorLabel, projectLabel, search *string
	if query.Action != "" {
		value := escapeLike(query.Action) + "%"
		actionPrefix = &value
	}
	if query.ActorLabel != "" {
		actorLabel = &query.ActorLabel
	}
	if query.ProjectLabel != "" {
		projectLabel = &query.ProjectLabel
	}
	if query.Search != "" {
		value := "%" + escapeLike(query.Search) + "%"
		search = &value
	}
	return sqlc.ListAuditLogsParams{ProjectID: database.UUIDToNullable(query.ProjectID), ActionPrefix: actionPrefix, UserID: database.UUIDToNullable(query.UserID), ResourceType: query.ResourceType, ResourceID: database.UUIDToNullable(query.ResourceID), FromAt: database.TimePtrToTimestamptz(query.From), ToAt: database.TimePtrToTimestamptz(query.To), ActorLabel: actorLabel, ProjectLabel: projectLabel, Search: search}
}

func auditCountParams(params sqlc.ListAuditLogsParams) sqlc.CountAuditLogsParams {
	return sqlc.CountAuditLogsParams{ProjectID: params.ProjectID, ActionPrefix: params.ActionPrefix, UserID: params.UserID, ResourceType: params.ResourceType, ResourceID: params.ResourceID, FromAt: params.FromAt, ToAt: params.ToAt, ActorLabel: params.ActorLabel, ProjectLabel: params.ProjectLabel, Search: params.Search}
}

func auditLogFromRow(row sqlc.ListAuditLogsRow) *model.AuditLog {
	return &model.AuditLog{ID: row.ID, ProjectID: database.NullableToUUIDPtr(row.ProjectID), ProjectLabel: row.ProjectLabel, UserID: database.NullableToUUIDPtr(row.UserID), ActorLabel: row.ActorLabel, Action: row.Action, ResourceType: row.ResourceType, ResourceID: database.NullableToUUIDPtr(row.ResourceID), IPAddress: row.IpAddress, UserAgent: row.UserAgent, Metadata: database.BytesToJSONB(row.Metadata), CreatedAt: row.CreatedAt.Time}
}

const distinctLabelsTTL = time.Minute

func (r *AuditRepository) DistinctLabels(ctx context.Context) (actors, projects []string, err error) {
	r.labelsMu.Lock()
	defer r.labelsMu.Unlock()
	if !r.labelsAt.IsZero() && time.Since(r.labelsAt) < distinctLabelsTTL {
		return r.labelActors, r.labelProjects, nil
	}
	rows, err := r.db.Queries.ListAuditLabels(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list audit labels: %w", err)
	}
	for _, row := range rows {
		if row.Label == nil {
			continue
		}
		if row.Kind == "actor" {
			actors = append(actors, *row.Label)
		} else {
			projects = append(projects, *row.Label)
		}
	}
	r.labelActors, r.labelProjects, r.labelsAt = actors, projects, time.Now()
	return actors, projects, nil
}
