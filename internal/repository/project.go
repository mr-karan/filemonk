package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type ProjectRepository struct {
	db *DB
}

// ErrProjectSlugExists means another project already owns the requested slug.
var ErrProjectSlugExists = errors.New("project slug already exists")

// ErrProjectNotFound means the project disappeared before a mutating operation
// could complete.
var ErrProjectNotFound = errors.New("project not found")

func NewProjectRepository(db *DB) *ProjectRepository {
	return &ProjectRepository{db: db}
}

func (r *ProjectRepository) Create(ctx context.Context, project *model.Project) error {
	if project.ID == uuid.Nil {
		project.ID = NewUUID()
	}

	result, err := r.db.Queries.CreateProject(ctx, sqlc.CreateProjectParams{
		ID:                project.ID,
		Name:              project.Name,
		Slug:              project.Slug,
		Description:       project.Description,
		OwnerID:           project.OwnerID,
		StorageBackend:    sqlc.StorageBackend(project.StorageBackend),
		StorageQuotaBytes: project.StorageQuotaBytes,
		OwnerGroupID:      database.UUIDToNullable(project.OwnerGroupID),
		CreatedByUserID:   database.UUIDToNullable(project.CreatedByUserID),
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "projects_slug_key" {
			return fmt.Errorf("project slug %q already exists: %w", project.Slug, ErrProjectSlugExists)
		}
		return fmt.Errorf("failed to create project: %w", err)
	}

	project.CreatedAt = database.TimestamptzToTime(result.CreatedAt)
	project.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)
	return nil
}

func (r *ProjectRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.Project, error) {
	result, err := r.db.Queries.GetProjectByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get project: %w", err)
	}
	return database.ProjectToModel(result), nil
}

func (r *ProjectRepository) GetBySlug(ctx context.Context, slug string) (*model.Project, error) {
	result, err := r.db.Queries.GetProjectBySlug(ctx, slug)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get project by slug: %w", err)
	}
	return database.ProjectToModel(result), nil
}

func (r *ProjectRepository) Update(ctx context.Context, project *model.Project) error {
	result, err := r.db.Queries.UpdateProject(ctx, sqlc.UpdateProjectParams{
		ID:                project.ID,
		Name:              project.Name,
		Description:       project.Description,
		StorageBackend:    sqlc.StorageBackend(project.StorageBackend),
		StorageQuotaBytes: project.StorageQuotaBytes,
		OwnerGroupID:      database.UUIDToNullable(project.OwnerGroupID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("project not found")
		}
		return fmt.Errorf("failed to update project: %w", err)
	}

	project.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)
	return nil
}

func (r *ProjectRepository) Delete(ctx context.Context, id uuid.UUID) error {
	return r.DeleteWithCleanup(ctx, id, nil, nil)
}

// projectMultipart is a multipart upload that belongs to a project.
type projectMultipart struct {
	StorageKey string
	UploadID   string
}

// DeleteWithCleanup keeps the storage references that the database cascade
// removes. The project row lock prevents inserts between listing and deletion.
// Foreign keys force concurrent file or upload inserts to become visible to
// this transaction or fail after it commits.
//
// The function aborts multipart uploads before committing. If an abort fails,
// the transaction rolls back and keeps the upload row available for retry.
func (r *ProjectRepository) DeleteWithCleanup(
	ctx context.Context,
	id uuid.UUID,
	deletions *ObjectDeletionRepository,
	abortMultipart func(context.Context, string, string) error,
) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin project deletion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var backend model.StorageBackend
	if err := tx.QueryRow(ctx,
		`SELECT storage_backend FROM projects WHERE id = $1 FOR UPDATE`, id,
	).Scan(&backend); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("failed to lock project for deletion: %w", err)
	}

	keysRows, err := tx.Query(ctx, `
		SELECT f.storage_key
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		WHERE fo.project_id = $1`, id)
	if err != nil {
		return fmt.Errorf("failed to list project file keys: %w", err)
	}
	var keys []string
	for keysRows.Next() {
		var key string
		if err := keysRows.Scan(&key); err != nil {
			keysRows.Close()
			return fmt.Errorf("failed to scan project file key: %w", err)
		}
		keys = append(keys, key)
	}
	if err := keysRows.Err(); err != nil {
		keysRows.Close()
		return fmt.Errorf("failed to read project file keys: %w", err)
	}
	keysRows.Close()

	uploadRows, err := tx.Query(ctx, `
		SELECT storage_key, multipart_upload_id
		FROM incomplete_uploads
		WHERE project_id = $1`, id)
	if err != nil {
		return fmt.Errorf("failed to list project upload keys: %w", err)
	}
	var multiparts []projectMultipart
	for uploadRows.Next() {
		var key string
		var uploadID *string
		if err := uploadRows.Scan(&key, &uploadID); err != nil {
			uploadRows.Close()
			return fmt.Errorf("failed to scan project upload key: %w", err)
		}
		keys = append(keys, key)
		if uploadID != nil {
			multiparts = append(multiparts, projectMultipart{StorageKey: key, UploadID: *uploadID})
		}
	}
	if err := uploadRows.Err(); err != nil {
		uploadRows.Close()
		return fmt.Errorf("failed to read project upload keys: %w", err)
	}
	uploadRows.Close()

	if len(multiparts) > 0 && abortMultipart == nil {
		return fmt.Errorf("cannot delete project with multipart uploads without an aborter")
	}
	if len(keys) > 0 && deletions == nil {
		return fmt.Errorf("cannot delete project objects without a deletion queue")
	}
	for _, multipart := range multiparts {
		if err := abortMultipart(ctx, multipart.StorageKey, multipart.UploadID); err != nil {
			return fmt.Errorf("failed to abort multipart upload %s: %w", multipart.UploadID, err)
		}
	}

	if deletions != nil {
		if err := deletions.EnqueueAtTx(ctx, tx, backend, keys, time.Now().Add(ObjectDeletionGrace)); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE id = $1`, id); err != nil {
		return fmt.Errorf("failed to delete project: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit project deletion: %w", err)
	}
	return nil
}

// ListByUser returns the projects a user can open: the ones they own, the ones
// they are a member of, and the ones their teams can reach.
//
// The team half is why this is a union rather than a join on project_members
// alone — somebody added to a team expects that team's projects to appear,
// without also being added to each one by hand.
func (r *ProjectRepository) ListByUser(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*model.Project, int, error) {
	// One definition of "reachable", used by both the count and the page, so
	// the two cannot disagree about how many there are.
	const reachable = `
		WHERE p.owner_id = $1
		   OR EXISTS (
		       SELECT 1 FROM project_members pm
		       WHERE pm.project_id = p.id AND pm.user_id = $1
		   )
		   OR EXISTS (
		       SELECT 1 FROM team_project_access tpa
		       JOIN group_members gm ON gm.group_id = tpa.group_id
		       WHERE tpa.project_id = p.id AND gm.user_id = $1
		   )`

	countQuery := `SELECT COUNT(*) FROM projects p` + reachable

	var total int
	err := r.db.Pool.QueryRow(ctx, countQuery, userID).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count projects: %w", err)
	}

	query := `
		SELECT p.id, p.name, p.slug, p.description, p.owner_id, p.storage_backend,
		       p.storage_quota_bytes, p.owner_group_id, p.created_by_user_id,
		       p.created_at, p.updated_at
		FROM projects p` + reachable + `
		-- Alphabetical, and stable.
		--
		-- This was updated_at DESC, which reorders the sidebar as you work: a
		-- trigger touches updated_at on any change to the row, so renaming a
		-- project, editing its quota or changing its team moves it, and with a
		-- LIMIT on the sidebar it can decide which projects appear at all.
		-- Navigation you have to re-read every time you click is worse than
		-- navigation that never surfaces the newest thing.
		--
		-- id breaks ties so paging cannot show or skip the same row twice when
		-- two projects share a name.
		ORDER BY p.name ASC, p.id ASC
		LIMIT $2 OFFSET $3`

	rows, err := r.db.Pool.Query(ctx, query, userID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list projects: %w", err)
	}
	defer rows.Close()

	var projects []*model.Project
	for rows.Next() {
		var project model.Project
		err := rows.Scan(
			&project.ID, &project.Name, &project.Slug, &project.Description,
			&project.OwnerID, &project.StorageBackend, &project.StorageQuotaBytes,
			&project.OwnerGroupID, &project.CreatedByUserID,
			&project.CreatedAt, &project.UpdatedAt,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to scan project: %w", err)
		}
		projects = append(projects, &project)
	}

	return projects, total, nil
}

// ListAll returns every project on the instance, for the administrator pages
// that are about the instance rather than about one person's access.
//
// The admin pages used to assemble this from ListByUser for every account,
// relying on ownership being total so the union came out complete. That was one
// three-branch OR-EXISTS query *and* its COUNT per account — roughly forty
// round trips per render at twenty accounts, with the count discarded — and it
// was only correct by a coincidence of the data model, not by anything the
// schema enforces.
func (r *ProjectRepository) ListAll(ctx context.Context, limit, offset int) ([]*model.Project, int, error) {
	var total int
	if err := r.db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM projects`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("failed to count projects: %w", err)
	}

	const query = `
		SELECT p.id, p.name, p.slug, p.description, p.owner_id, p.storage_backend,
		       p.storage_quota_bytes, p.owner_group_id, p.created_by_user_id,
		       p.created_at, p.updated_at
		FROM projects p
		ORDER BY p.name
		LIMIT $1 OFFSET $2`

	rows, err := r.db.Pool.Query(ctx, query, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list projects: %w", err)
	}
	defer rows.Close()

	var projects []*model.Project
	for rows.Next() {
		var project model.Project
		if err := rows.Scan(
			&project.ID, &project.Name, &project.Slug, &project.Description,
			&project.OwnerID, &project.StorageBackend, &project.StorageQuotaBytes,
			&project.OwnerGroupID, &project.CreatedByUserID,
			&project.CreatedAt, &project.UpdatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("failed to scan project: %w", err)
		}
		projects = append(projects, &project)
	}

	return projects, total, rows.Err()
}

func (r *ProjectRepository) GetStorageUsed(ctx context.Context, projectID uuid.UUID) (int64, error) {
	query := `
		SELECT COALESCE(SUM(f.size_bytes), 0)
		FROM files f
		JOIN folders fo ON f.folder_id = fo.id
		WHERE fo.project_id = $1 AND f.deleted_at IS NULL`

	var used int64
	err := r.db.Pool.QueryRow(ctx, query, projectID).Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("failed to get storage used: %w", err)
	}
	return used, nil
}

func (r *ProjectRepository) GetFileCount(ctx context.Context, projectID uuid.UUID) (int, error) {
	query := `
		SELECT COUNT(f.id)
		FROM files f
		JOIN folders fo ON f.folder_id = fo.id
		WHERE fo.project_id = $1 AND f.deleted_at IS NULL`

	var count int
	err := r.db.Pool.QueryRow(ctx, query, projectID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to get file count: %w", err)
	}
	return count, nil
}

type ProjectStats struct {
	FileCount   int
	StorageUsed int64
}

func (r *ProjectRepository) GetProjectsStats(ctx context.Context, projectIDs []uuid.UUID) (map[uuid.UUID]ProjectStats, error) {
	if len(projectIDs) == 0 {
		return make(map[uuid.UUID]ProjectStats), nil
	}

	query := `
		SELECT fo.project_id, COUNT(f.id), COALESCE(SUM(f.size_bytes), 0)
		FROM folders fo
		LEFT JOIN files f ON f.folder_id = fo.id AND f.deleted_at IS NULL
		WHERE fo.project_id = ANY($1) AND fo.deleted_at IS NULL
		GROUP BY fo.project_id`

	rows, err := r.db.Pool.Query(ctx, query, projectIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to get projects stats: %w", err)
	}
	defer rows.Close()

	result := make(map[uuid.UUID]ProjectStats, len(projectIDs))
	for rows.Next() {
		var projectID uuid.UUID
		var stats ProjectStats
		if err := rows.Scan(&projectID, &stats.FileCount, &stats.StorageUsed); err != nil {
			return nil, fmt.Errorf("failed to scan project stats: %w", err)
		}
		result[projectID] = stats
	}

	return result, nil
}
