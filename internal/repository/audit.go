package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
)

type AuditRepository struct {
	db *DB
}

func NewAuditRepository(db *DB) *AuditRepository { return &AuditRepository{db: db} }

func (r *AuditRepository) Create(ctx context.Context, entry *model.AuditLog) error {
	return createAuditBatch(ctx, r.db.Queries, []*model.AuditLog{entry})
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
	if err := createAuditBatch(ctx, queries, entries); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit audit batch: %w", err)
	}
	return nil
}

// AuditEvent describes a change to the audit log. It runs inside the change's
// transaction, so it must not query the database: a second connection could
// wait for one held by a change that waits for this change's lock.
type AuditEvent[T any] func(change T) *model.AuditLog

// record writes the event with the change, so neither exists without the other.
// A nil event records nothing, and neither does one that returns nil.
func (event AuditEvent[T]) record(ctx context.Context, queries *sqlc.Queries, change T) error {
	_, err := event.write(ctx, queries, change)
	return err
}

// write is record for a caller that also needs the entry.
func (event AuditEvent[T]) write(ctx context.Context, queries *sqlc.Queries, change T) (*model.AuditLog, error) {
	if event == nil {
		return nil, nil
	}
	entry := event(change)
	if entry == nil {
		return nil, nil
	}
	if err := createAuditBatch(ctx, queries, []*model.AuditLog{entry}); err != nil {
		metrics.AuditLogWriteErrors.Inc()
		return nil, err
	}
	metrics.AuditLogsTotal.Inc()
	return entry, nil
}

// changeWithEvent commits a change together with its event.
func changeWithEvent[T any](ctx context.Context, db *DB, audit AuditEvent[T], change func(*sqlc.Queries) (T, error)) (T, error) {
	var zero T
	tx, queries, err := db.BeginTx(ctx)
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := change(queries)
	if err != nil {
		return zero, err
	}
	if err := audit.record(ctx, queries, result); err != nil {
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, fmt.Errorf("failed to commit change: %w", err)
	}
	return result, nil
}

func createAuditBatch(ctx context.Context, queries *sqlc.Queries, entries []*model.AuditLog) error {
	args := make([]sqlc.CreateAuditLogParams, 0, len(entries))
	for _, entry := range entries {
		if entry.ID == uuid.Nil {
			entry.ID = NewUUID()
		}
		params, err := auditCreateParams(entry)
		if err != nil {
			return err
		}
		args = append(args, params)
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

func auditCreateParams(entry *model.AuditLog) (sqlc.CreateAuditLogParams, error) {
	metadata, err := encodeMetadata(entry.Metadata)
	if err != nil {
		return sqlc.CreateAuditLogParams{}, err
	}
	var ipAddress, userAgent *string
	if entry.IPAddress != "" {
		ipAddress = &entry.IPAddress
	}
	if entry.UserAgent != "" {
		userAgent = &entry.UserAgent
	}
	return sqlc.CreateAuditLogParams{
		ID:           entry.ID,
		ProjectID:    UUIDToNullable(entry.ProjectID),
		ProjectLabel: nullableString(entry.ProjectLabel),
		UserID:       UUIDToNullable(entry.UserID),
		ActorLabel:   nullableString(entry.ActorLabel),
		Action:       entry.Action,
		ResourceType: nullableString(entry.ResourceType),
		ResourceID:   UUIDToNullable(entry.ResourceID),
		IpAddress:    ipAddress,
		UserAgent:    userAgent,
		Metadata:     metadata,
	}, nil
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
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

	// IncludePersonalDetails is for an owner's project audit view.
	IncludePersonalDetails bool
}

const AuditMaxLimit = 50000

func (r *AuditRepository) List(ctx context.Context, query AuditQuery) ([]*model.AuditLog, int, error) {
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
		entry, err := auditLogFromRow(row)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, entry)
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
	return sqlc.ListAuditLogsParams{ProjectID: UUIDToNullable(query.ProjectID), ActionPrefix: actionPrefix, UserID: UUIDToNullable(query.UserID), ResourceType: query.ResourceType, ResourceID: UUIDToNullable(query.ResourceID), FromAt: TimePtrToTimestamptz(query.From), ToAt: TimePtrToTimestamptz(query.To), ActorLabel: actorLabel, ProjectLabel: projectLabel, Search: search, RedactPersonal: query.ProjectID == nil || !query.IncludePersonalDetails}
}

func auditCountParams(params sqlc.ListAuditLogsParams) sqlc.CountAuditLogsParams {
	return sqlc.CountAuditLogsParams{ProjectID: params.ProjectID, ActionPrefix: params.ActionPrefix, UserID: params.UserID, ResourceType: params.ResourceType, ResourceID: params.ResourceID, FromAt: params.FromAt, ToAt: params.ToAt, ActorLabel: params.ActorLabel, ProjectLabel: params.ProjectLabel, Search: params.Search}
}

func auditLogFromRow(row sqlc.ListAuditLogsRow) (*model.AuditLog, error) {
	metadata, err := decodeMetadata(row.Metadata)
	if err != nil {
		return nil, fmt.Errorf("converting audit log %s: %w", row.ID, err)
	}
	return &model.AuditLog{
		ID: row.ID, ProjectID: NullableToUUIDPtr(row.ProjectID), ProjectLabel: row.ProjectLabel,
		UserID: NullableToUUIDPtr(row.UserID), ActorLabel: row.ActorLabel, Action: row.Action,
		ResourceType: row.ResourceType, ResourceID: NullableToUUIDPtr(row.ResourceID),
		IPAddress: row.IpAddress, UserAgent: row.UserAgent, Metadata: metadata, CreatedAt: row.CreatedAt.Time,
		Current: model.AuditReferences{
			ActorName: row.ActorName, ActorEmail: row.ActorEmail, ProjectSlug: row.ProjectSlug,
			ResourceName: row.CurrentResourceName, ResourcePath: row.CurrentResourcePath,
			LocationID: row.LocationID, PersonalRedacted: row.PersonalRedacted,
		},
	}, nil
}

func (r *AuditRepository) DistinctLabels(ctx context.Context) (actors, projects []string, err error) {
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
	return actors, projects, nil
}
