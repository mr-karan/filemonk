package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type ProjectRepository struct {
	db *DB
}

// AccessibleProject carries the effective role used to reach a project. It is
// intentionally loaded with the project list so callers rendering a page do
// not perform one role query per card.
type AccessibleProject struct {
	Project  *model.Project
	Role     model.Role
	RoleName string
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
	return createProjectOn(ctx, r.db.Queries, project)
}

// CreateWithOwnerSetup creates the project, its owner membership, and its root
// folder as one invariant. Callers never observe a project that cannot be
// opened, and a failed setup does not leave its slug permanently occupied.
func (r *ProjectRepository) CreateWithOwnerSetup(ctx context.Context, project *model.Project) error {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin project creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := createProjectOn(ctx, queries, project); err != nil {
		return err
	}

	if _, err := queries.AddProjectMember(ctx, sqlc.AddProjectMemberParams{
		ProjectID: project.ID,
		UserID:    project.OwnerID,
		Role:      sqlc.UserRoleAdmin,
	}); err != nil {
		return fmt.Errorf("failed to create project owner membership: %w", err)
	}

	if _, err := queries.CreateFolder(ctx, sqlc.CreateFolderParams{
		ID:        NewUUID(),
		ProjectID: project.ID,
		ParentID:  pgtype.UUID{},
		Name:      "",
		Path:      "/",
		CreatedBy: project.OwnerID,
	}); err != nil {
		return fmt.Errorf("failed to create project root folder: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit project creation: %w", err)
	}
	return nil
}

func createProjectOn(ctx context.Context, queries *sqlc.Queries, project *model.Project) error {
	if project.ID == uuid.Nil {
		project.ID = NewUUID()
	}

	result, err := queries.CreateProject(ctx, sqlc.CreateProjectParams{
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

	queries := r.db.Queries.WithTx(tx)
	backend, err := queries.LockProjectStorageBackend(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("failed to lock project for deletion: %w", err)
	}

	fileKeys, err := queries.ListProjectFileStorageKeys(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to list project file keys: %w", err)
	}
	keys := append([]string(nil), fileKeys...)

	uploads, err := queries.ListProjectIncompleteUploads(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to list project upload keys: %w", err)
	}
	multiparts := make([]projectMultipart, 0, len(uploads))
	for _, upload := range uploads {
		keys = append(keys, upload.StorageKey)
		if upload.MultipartUploadID != nil {
			multiparts = append(multiparts, projectMultipart{StorageKey: upload.StorageKey, UploadID: *upload.MultipartUploadID})
		}
	}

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
		if err := deletions.EnqueueAtTx(ctx, tx, model.StorageBackend(backend), keys, time.Now().Add(ObjectDeletionGrace)); err != nil {
			return err
		}
	}

	if err := queries.DeleteProject(ctx, id); err != nil {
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
	total, err := r.db.Queries.CountAccessibleProjects(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count projects: %w", err)
	}
	rows, err := r.db.Queries.ListAccessibleProjects(ctx, sqlc.ListAccessibleProjectsParams{OwnerID: userID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list projects: %w", err)
	}
	projects := make([]*model.Project, len(rows))
	for i, row := range rows {
		projects[i] = database.ProjectToModel(row)
	}
	return projects, int(total), nil
}

// ListAccessibleWithRoles returns a page of reachable projects and each
// project's strongest direct, team, or ownership role.
func (r *ProjectRepository) ListAccessibleWithRoles(ctx context.Context, userID uuid.UUID, limit, offset int) ([]AccessibleProject, int, error) {
	total, err := r.db.Queries.CountAccessibleProjects(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count projects: %w", err)
	}
	rows, err := r.db.Queries.ListAccessibleProjectsWithRoles(ctx, sqlc.ListAccessibleProjectsWithRolesParams{OwnerID: userID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list project roles: %w", err)
	}
	projects := make([]AccessibleProject, len(rows))
	for i, row := range rows {
		projects[i] = AccessibleProject{
			Project:  database.ProjectToModel(row.Project),
			Role:     model.Role(row.Role),
			RoleName: row.RoleName,
		}
	}
	return projects, int(total), nil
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
	total, err := r.db.Queries.CountProjects(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count projects: %w", err)
	}
	rows, err := r.db.Queries.ListProjectsByName(ctx, sqlc.ListProjectsByNameParams{Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list projects: %w", err)
	}
	projects := make([]*model.Project, len(rows))
	for i, row := range rows {
		projects[i] = database.ProjectToModel(row)
	}
	return projects, int(total), nil
}

func (r *ProjectRepository) GetStorageUsed(ctx context.Context, projectID uuid.UUID) (int64, error) {
	used, err := r.db.Queries.GetProjectStorageUsed(ctx, projectID)
	if err != nil {
		return 0, fmt.Errorf("failed to get storage used: %w", err)
	}
	return used, nil
}

func (r *ProjectRepository) GetFileCount(ctx context.Context, projectID uuid.UUID) (int, error) {
	count, err := r.db.Queries.GetProjectFileCount(ctx, projectID)
	if err != nil {
		return 0, fmt.Errorf("failed to get file count: %w", err)
	}
	return int(count), nil
}

type ProjectStats struct {
	FileCount   int
	StorageUsed int64
}

func (r *ProjectRepository) GetStats(ctx context.Context, projectID uuid.UUID) (ProjectStats, error) {
	row, err := r.db.Queries.GetProjectStats(ctx, projectID)
	if err != nil {
		return ProjectStats{}, fmt.Errorf("failed to get project stats: %w", err)
	}
	return ProjectStats{FileCount: int(row.FileCount), StorageUsed: row.StorageUsed}, nil
}

func (r *ProjectRepository) GetProjectsStats(ctx context.Context, projectIDs []uuid.UUID) (map[uuid.UUID]ProjectStats, error) {
	if len(projectIDs) == 0 {
		return make(map[uuid.UUID]ProjectStats), nil
	}

	rows, err := r.db.Queries.ListProjectStats(ctx, projectIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to get projects stats: %w", err)
	}
	result := make(map[uuid.UUID]ProjectStats, len(projectIDs))
	for _, row := range rows {
		result[row.ProjectID] = ProjectStats{FileCount: int(row.Count), StorageUsed: row.StorageUsed}
	}

	return result, nil
}
