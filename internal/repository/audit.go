package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mr-karan/filemonk/internal/database"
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

// AuditRepository persists audit log entries.
type AuditRepository struct {
	db *DB

	labelsMu      sync.Mutex
	labelsAt      time.Time
	labelActors   []string
	labelProjects []string
}

// NewAuditRepository creates a new AuditRepository.
func NewAuditRepository(db *DB) *AuditRepository {
	return &AuditRepository{db: db}
}

// Create inserts a new audit log entry.
func (r *AuditRepository) Create(ctx context.Context, entry *model.AuditLog) error {
	return r.createOn(ctx, r.db.Pool, entry)
}

// CreateBatch writes a small batch in one transaction. Individual inserts keep
// the foreign-key fallback for deletion events when the async writer runs after
// the referenced project or user disappears.
func (r *AuditRepository) CreateBatch(ctx context.Context, entries []*model.AuditLog) error {
	if len(entries) == 0 {
		return nil
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin audit batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, entry := range entries {
		if err := r.createBatchEntry(ctx, tx, entry); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit audit batch: %w", err)
	}
	return nil
}

func (r *AuditRepository) createBatchEntry(ctx context.Context, tx pgx.Tx, entry *model.AuditLog) error {
	if entry.ID == uuid.Nil {
		entry.ID = uuid.New()
	}
	projectID, resourceID, userID, ipAddr, ua := auditInsertValues(entry)
	err := r.insertAuditSavepoint(ctx, tx, entry, projectID, resourceID, userID, ipAddr, ua)
	if err == nil {
		return nil
	}

	// A failed statement aborts its transaction. Run each attempt in a
	// savepoint so a missing project/user can still use the same fallback as a
	// single insert without aborting the surrounding batch.
	var fallbackProjectID, fallbackUserID pgtype.UUID
	switch missingRef(err) {
	case "project_id":
		fallbackUserID = userID
	case "user_id":
		fallbackProjectID = projectID
	default:
		return fmt.Errorf("failed to create audit log: %w", err)
	}

	if err := r.insertAuditSavepoint(ctx, tx, entry, fallbackProjectID, resourceID, fallbackUserID, ipAddr, ua); err != nil {
		return fmt.Errorf("failed to create audit log: %w", err)
	}
	return nil
}

func (r *AuditRepository) insertAuditSavepoint(
	ctx context.Context,
	tx pgx.Tx,
	entry *model.AuditLog,
	projectID, resourceID, userID pgtype.UUID,
	ipAddr, ua *string,
) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin audit savepoint: %w", err)
	}
	if err := r.insertAudit(ctx, sp, entry, projectID, resourceID, userID, ipAddr, ua); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit audit savepoint: %w", err)
	}
	return nil
}

func (r *AuditRepository) createOn(ctx context.Context, db auditQueryer, entry *model.AuditLog) error {
	if entry.ID == uuid.Nil {
		entry.ID = uuid.New()
	}

	projectID, resourceID, userID, ipAddr, ua := auditInsertValues(entry)

	// Most project routes carry the project and actor in request context, so the
	// audit service fills both durable labels before this call. Shared-resource
	// routes deliberately do not load project membership, though: they know the
	// IDs but have no project in context. Resolve any missing labels while the
	// referenced rows still exist so those events remain filterable and readable
	// after either reference is deleted.
	// The audit service writes asynchronously, so a deletion can land before
	// the record of it does. The stored labels preserve what the entry means,
	// so drop the dangling reference and keep the event rather than losing
	// the record of the very deletion that caused the conflict.
	err := r.insertAudit(ctx, db, entry, projectID, resourceID, userID, ipAddr, ua)
	if err != nil {
		switch missingRef(err) {
		case "project_id":
			err = r.insertAudit(ctx, db, entry, pgtype.UUID{}, resourceID, userID, ipAddr, ua)
		case "user_id":
			err = r.insertAudit(ctx, db, entry, projectID, resourceID, pgtype.UUID{}, ipAddr, ua)
		}
	}
	if err != nil {
		return fmt.Errorf("failed to create audit log: %w", err)
	}

	return nil
}

func auditInsertValues(entry *model.AuditLog) (pgtype.UUID, pgtype.UUID, pgtype.UUID, *string, *string) {
	var projectID pgtype.UUID
	if entry.ProjectID != nil {
		projectID = pgtype.UUID{Bytes: *entry.ProjectID, Valid: true}
	}
	var resourceID pgtype.UUID
	if entry.ResourceID != nil {
		resourceID = pgtype.UUID{Bytes: *entry.ResourceID, Valid: true}
	}
	var userID pgtype.UUID
	if entry.UserID != nil {
		userID = pgtype.UUID{Bytes: *entry.UserID, Valid: true}
	}
	var ipAddr *string
	if entry.IPAddress != "" {
		s := entry.IPAddress
		ipAddr = &s
	}
	var ua *string
	if entry.UserAgent != "" {
		s := entry.UserAgent
		ua = &s
	}
	return projectID, resourceID, userID, ipAddr, ua
}

func (r *AuditRepository) insertAudit(
	ctx context.Context,
	db auditQueryer,
	entry *model.AuditLog,
	projectID, resourceID, userID pgtype.UUID,
	ipAddr, ua *string,
) error {
	query := `
		INSERT INTO audit_logs (
			id, project_id, project_label, user_id, actor_label,
			action, resource_type, resource_id, ip_address, user_agent, metadata
		)
		VALUES (
			$1, $2, COALESCE($3, (SELECT name FROM projects WHERE id = $2)),
			$4, COALESCE($5, (SELECT email FROM users WHERE id = $4)),
			$6, $7, $8, $9, $10, $11
		)
		RETURNING created_at`
	return r.insert(ctx, db, query, entry, projectID, resourceID, userID, ipAddr, ua)
}

type auditQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// missingRef names the column whose foreign key err violated, or "" if err is
// not a foreign key violation.
func missingRef(err error) string {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		return ""
	}

	for _, column := range []string{"project_id", "user_id"} {
		if strings.Contains(pgErr.ConstraintName, column) {
			return column
		}
	}

	return ""
}

func (r *AuditRepository) insert(
	ctx context.Context,
	db auditQueryer,
	query string,
	entry *model.AuditLog,
	projectID, resourceID, userID pgtype.UUID,
	ipAddr, ua *string,
) error {
	return db.QueryRow(ctx, query,
		entry.ID,
		projectID,
		nullableString(entry.ProjectLabel),
		userID,
		nullableString(entry.ActorLabel),
		entry.Action,
		nullableString(entry.ResourceType),
		resourceID,
		ipAddr,
		ua,
		database.JSONBToBytes(entry.Metadata),
	).Scan(&entry.CreatedAt)
}

// List returns audit entries for one project.
//
// It delegates to ListAll rather than keeping a second, sqlc-generated read
// path: the generated model predates the project_label/actor_label columns
// and cannot represent a NULL resource_type, so it drops the labels and
// fails to scan instance-scoped rows.
func (r *AuditRepository) List(ctx context.Context, projectID uuid.UUID, filter AuditFilter) ([]*model.AuditLog, int, error) {
	return r.ListAll(ctx, AuditQuery{
		ProjectID:    &projectID,
		Action:       filter.Action,
		UserID:       filter.UserID,
		ResourceType: filter.ResourceType,
		ResourceID:   filter.ResourceID,
		Limit:        filter.Limit,
		Offset:       filter.Offset,
	})
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// AuditQuery filters the instance-wide audit listing.
type AuditQuery struct {
	// ProjectID limits results to one project. Nil returns every project.
	ProjectID *uuid.UUID
	// Action matches a prefix, so "share" covers share.create and share.access.
	Action string
	// UserID limits results to one actor.
	UserID *uuid.UUID
	// ResourceType and ResourceID narrow to one resource's history.
	ResourceType *string
	ResourceID   *uuid.UUID
	// From and To bound the time range, inclusive of From and exclusive of To.
	// An audit question is nearly always "what happened between these times",
	// so this is the filter that makes the rest usable.
	From *time.Time
	To   *time.Time
	// Search matches the actor, project, resource type or source address. The
	// labels are the stored ones rather than the joined names, so a search
	// still finds entries whose user or project has since been deleted —
	// which is exactly when someone is searching.
	Search string
	// SkipCount omits COUNT(*). Use it when the caller does not need an exact
	// total; paginated views and capped exports can keep the count enabled when
	// they need to distinguish a complete result from a truncated one.
	SkipCount bool
	// ActorLabel and ProjectLabel match the labels stored on the row, not the
	// joined names. An audit search is most often about an account or project
	// that has since been deleted, which is precisely the case a join drops.
	ActorLabel   string
	ProjectLabel string
	Limit        int
	Offset       int
}

// ListAll returns audit entries newest-first across projects.
//
// Labels stored on the row are preferred over the joined name, so an entry
// still identifies its actor and project after either has been deleted.
// AuditMaxLimit is the most rows one ListAll call will return. High enough for
// an export to answer a real question, low enough that a mistyped filter cannot
// stream the whole table into a browser.
const AuditMaxLimit = 50000

func (r *AuditRepository) ListAll(ctx context.Context, q AuditQuery) ([]*model.AuditLog, int, error) {
	where := []string{"1 = 1"}
	args := []any{}

	if q.ProjectID != nil {
		args = append(args, *q.ProjectID)
		where = append(where, fmt.Sprintf("a.project_id = $%d", len(args)))
	}
	if q.Action != "" {
		// The action is a LIKE prefix; ?action=%25 must not match everything.
		args = append(args, escapeLike(q.Action)+"%")
		where = append(where, fmt.Sprintf("a.action LIKE $%d", len(args)))
	}
	if q.UserID != nil {
		args = append(args, *q.UserID)
		where = append(where, fmt.Sprintf("a.user_id = $%d", len(args)))
	}
	if q.ResourceType != nil {
		args = append(args, *q.ResourceType)
		where = append(where, fmt.Sprintf("a.resource_type = $%d", len(args)))
	}
	if q.ResourceID != nil {
		args = append(args, *q.ResourceID)
		where = append(where, fmt.Sprintf("a.resource_id = $%d", len(args)))
	}
	if q.From != nil {
		args = append(args, *q.From)
		where = append(where, fmt.Sprintf("a.created_at >= $%d", len(args)))
	}
	if q.To != nil {
		args = append(args, *q.To)
		where = append(where, fmt.Sprintf("a.created_at < $%d", len(args)))
	}
	if q.ActorLabel != "" {
		args = append(args, q.ActorLabel)
		where = append(where, fmt.Sprintf("a.actor_label = $%d", len(args)))
	}
	if q.ProjectLabel != "" {
		args = append(args, q.ProjectLabel)
		where = append(where, fmt.Sprintf("a.project_label = $%d", len(args)))
	}
	if q.Search != "" {
		// One parameter reused across the alternatives, so the caller's text is
		// escaped once and matched the same way everywhere.
		args = append(args, "%"+escapeLike(q.Search)+"%")
		where = append(where, fmt.Sprintf(`(
			a.actor_label ILIKE $%d
			OR a.project_label ILIKE $%d
			OR a.resource_type ILIKE $%d
			OR a.ip_address ILIKE $%d
			OR a.action ILIKE $%d
		)`, len(args), len(args), len(args), len(args), len(args)))
	}

	clause := strings.Join(where, " AND ")

	var total int
	if !q.SkipCount {
		countSQL := "SELECT COUNT(*) FROM audit_logs a WHERE " + clause
		if err := r.db.Pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("failed to count audit logs: %w", err)
		}
	}

	// Enforce a maximum so a mistyped filter cannot stream the whole table into
	// a browser or export.
	if q.Limit <= 0 {
		q.Limit = 100
	}
	if q.Limit > AuditMaxLimit {
		q.Limit = AuditMaxLimit
	}

	args = append(args, q.Limit, q.Offset)
	listSQL := fmt.Sprintf(`
		SELECT a.id, a.project_id, COALESCE(a.project_label, p.name, ''),
		       a.user_id, COALESCE(a.actor_label, u.email, ''),
		       a.action, COALESCE(a.resource_type, ''), a.resource_id,
		       COALESCE(a.ip_address, ''), COALESCE(a.user_agent, ''),
		       a.metadata, a.created_at
		FROM audit_logs a
		LEFT JOIN projects p ON p.id = a.project_id
		LEFT JOIN users u ON u.id = a.user_id
		WHERE %s
		ORDER BY a.created_at DESC
		LIMIT $%d OFFSET $%d`, clause, len(args)-1, len(args))

	rows, err := r.db.Pool.Query(ctx, listSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list audit logs: %w", err)
	}
	defer rows.Close()

	out := []*model.AuditLog{}
	for rows.Next() {
		var (
			entry      model.AuditLog
			projectID  pgtype.UUID
			userID     pgtype.UUID
			resourceID pgtype.UUID
			metadata   []byte
			createdAt  pgtype.Timestamptz
		)

		if err := rows.Scan(
			&entry.ID, &projectID, &entry.ProjectLabel,
			&userID, &entry.ActorLabel,
			&entry.Action, &entry.ResourceType, &resourceID,
			&entry.IPAddress, &entry.UserAgent,
			&metadata, &createdAt,
		); err != nil {
			return nil, 0, fmt.Errorf("failed to scan audit log: %w", err)
		}

		if projectID.Valid {
			id := uuid.UUID(projectID.Bytes)
			entry.ProjectID = &id
		}
		if userID.Valid {
			id := uuid.UUID(userID.Bytes)
			entry.UserID = &id
		}
		if resourceID.Valid {
			id := uuid.UUID(resourceID.Bytes)
			entry.ResourceID = &id
		}
		entry.Metadata = database.BytesToJSONB(metadata)
		entry.CreatedAt = createdAt.Time

		out = append(out, &entry)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("failed to read audit logs: %w", err)
	}

	return out, total, nil
}

// DistinctLabels returns the actors and projects that appear in the log, for
// the filter pickers.
//
// Drawn from the audit rows rather than from the users and projects tables on
// purpose: the entries outlive what they refer to, and someone filtering by a
// departed colleague or a deleted project needs to find them in the list.
// distinctLabelsTTL is how long the picker may be stale.
//
// The query is two scans of audit_logs, and neither actor_label nor
// project_label is indexed, so its cost grows with the whole log — on a page
// someone reloads while narrowing a search. A minute of staleness is invisible
// on a filter picker: the worst case is that an action taken seconds ago is not
// yet offered by name, and the date and action filters still reach it.
//
// Caching rather than bounding the query by date, which was the other option:
// the filter is a strict select, so a label missing from it cannot be searched
// for at all, and "who was that person who left last year" is exactly what an
// audit search is for.
const distinctLabelsTTL = time.Minute

func (r *AuditRepository) DistinctLabels(ctx context.Context) (actors, projects []string, err error) {
	r.labelsMu.Lock()
	defer r.labelsMu.Unlock()

	if !r.labelsAt.IsZero() && time.Since(r.labelsAt) < distinctLabelsTTL {
		return r.labelActors, r.labelProjects, nil
	}

	const q = `
		SELECT 'actor' AS kind, actor_label AS label FROM audit_logs
		WHERE actor_label IS NOT NULL AND actor_label <> ''
		UNION
		SELECT 'project', project_label FROM audit_logs
		WHERE project_label IS NOT NULL AND project_label <> ''
		ORDER BY 1, 2`

	rows, err := r.db.Pool.Query(ctx, q)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list audit labels: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var kind, label string
		if err := rows.Scan(&kind, &label); err != nil {
			return nil, nil, fmt.Errorf("failed to scan audit label: %w", err)
		}
		if kind == "actor" {
			actors = append(actors, label)
		} else {
			projects = append(projects, label)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	// Only a successful read is cached, so a failure is retried rather than
	// remembered for a minute.
	r.labelActors, r.labelProjects, r.labelsAt = actors, projects, time.Now()

	return actors, projects, nil
}
