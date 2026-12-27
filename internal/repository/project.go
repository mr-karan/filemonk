package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type ProjectRepository struct {
	db *DB
}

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

// CreateWithOwnerSetup creates the project, its owner membership, and its root
// folder as one invariant. Callers never observe a project that cannot be
// opened, and a failed setup does not leave its slug permanently occupied.
func (r *ProjectRepository) CreateWithOwnerSetup(ctx context.Context, project *model.Project, audit AuditEvent[*model.Project]) error {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin project creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := createProjectOn(ctx, queries, project); err != nil {
		return err
	}

	role, err := queries.GetRBACRoleByScopeAndSlug(ctx, sqlc.GetRBACRoleByScopeAndSlugParams{
		Scope: sqlc.RbacScopeProject,
		Slug:  string(model.RoleAdmin),
	})
	if err != nil {
		return fmt.Errorf("failed to find the project admin role: %w", err)
	}
	if _, err := queries.AddProjectMemberWithRoleID(ctx, sqlc.AddProjectMemberWithRoleIDParams{
		ProjectID: project.ID,
		UserID:    project.OwnerID,
		RoleID:    role.ID,
	}); err != nil {
		return fmt.Errorf("failed to create project owner membership: %w", err)
	}

	if _, err := createRootFolder(ctx, queries, project.ID, project.OwnerID); err != nil {
		return err
	}
	if err := audit.record(ctx, queries, project); err != nil {
		return err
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
		DefaultTtlDays:    IntPtrToInt32(project.DefaultTTLDays),
		OwnerGroupID:      UUIDToNullable(project.OwnerGroupID),
		CreatedByUserID:   UUIDToNullable(project.CreatedByUserID),
	})
	if err != nil {
		if matchesPostgresError(err, pgUniqueViolation, "projects_slug_key") {
			return fmt.Errorf("project slug %q already exists: %w", project.Slug, ErrProjectSlugExists)
		}
		return fmt.Errorf("failed to create project: %w", err)
	}

	project.CreatedAt = TimestamptzToTime(result.CreatedAt)
	project.UpdatedAt = TimestamptzToTime(result.UpdatedAt)
	project.DefaultTTLDays = Int32PtrToInt(result.DefaultTtlDays)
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
	return projectToModel(result), nil
}

func (r *ProjectRepository) GetBySlug(ctx context.Context, slug string) (*model.Project, error) {
	result, err := r.db.Queries.GetProjectBySlug(ctx, slug)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get project by slug: %w", err)
	}
	return projectToModel(result), nil
}

// Update stores the name, description, quota and owning team of project.
func (r *ProjectRepository) Update(ctx context.Context, project *model.Project) error {
	updated, err := r.UpdateSettings(ctx, project.ID, ProjectChanges{
		Name: &project.Name, Description: &project.Description,
		SetStorageQuota: true, StorageQuotaBytes: project.StorageQuotaBytes,
		SetOwnerGroup: true, OwnerGroupID: project.OwnerGroupID,
	}, nil)
	if err != nil {
		return err
	}
	*project = *updated
	return nil
}

// ProjectChanges leaves a field without a value as it is stored.
type ProjectChanges struct {
	Name, Description *string
	SetStorageQuota   bool
	StorageQuotaBytes *int64
	SetOwnerGroup     bool
	OwnerGroupID      *uuid.UUID
	SetDefaultTTL     bool
	DefaultTTLDays    *int
}

type ProjectUpdate struct {
	Project *model.Project
	// OldTeam and NewTeam owned the project before and after the update. Both
	// are nil when the owning team did not change.
	OldTeam, NewTeam *model.Group
}

func (r *ProjectRepository) UpdateSettings(ctx context.Context, id uuid.UUID, changes ProjectChanges, audit AuditEvent[ProjectUpdate]) (*model.Project, error) {
	update, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (ProjectUpdate, error) {
		before, err := queries.LockProject(ctx, id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ProjectUpdate{}, ErrProjectNotFound
			}
			return ProjectUpdate{}, fmt.Errorf("failed to lock project: %w", err)
		}
		result, err := queries.UpdateProject(ctx, sqlc.UpdateProjectParams{
			ID:                id,
			Name:              changes.Name,
			Description:       changes.Description,
			SetStorageQuota:   changes.SetStorageQuota,
			StorageQuotaBytes: changes.StorageQuotaBytes,
			SetOwnerGroup:     changes.SetOwnerGroup,
			OwnerGroupID:      UUIDToNullable(changes.OwnerGroupID),
			SetDefaultTtl:     changes.SetDefaultTTL,
			DefaultTtlDays:    IntPtrToInt32(changes.DefaultTTLDays),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ProjectUpdate{}, ErrProjectNotFound
			}
			return ProjectUpdate{}, fmt.Errorf("failed to update project: %w", err)
		}

		update := ProjectUpdate{Project: projectToModel(result)}
		if before.OwnerGroupID != result.OwnerGroupID {
			if update.OldTeam, err = owningTeam(ctx, queries, before); err != nil {
				return ProjectUpdate{}, err
			}
			if update.NewTeam, err = owningTeam(ctx, queries, result); err != nil {
				return ProjectUpdate{}, err
			}
		}
		return update, nil
	})
	return update.Project, err
}

// owningTeam returns nil when no team owns the project.
func owningTeam(ctx context.Context, queries *sqlc.Queries, project sqlc.Project) (*model.Group, error) {
	id := NullableToUUIDPtr(project.OwnerGroupID)
	if id == nil {
		return nil, nil
	}
	row, err := queries.GetGroupByID(ctx, *id)
	if err != nil {
		return nil, fmt.Errorf("failed to get owning team: %w", err)
	}
	return groupToModel(row), nil
}

// DeleteWithCleanup keeps the storage references that the database cascade
// removes. The project row lock prevents inserts between listing and deletion.
// Foreign keys force concurrent file or upload inserts to become visible to
// this transaction or fail after it commits. Staged upload blocks and retained
// versions queue their own objects by trigger as the cascade removes them.
func (r *ProjectRepository) DeleteWithCleanup(ctx context.Context, id uuid.UUID, audit AuditEvent[uuid.UUID]) error {
	return r.db.mutateProject(ctx, id, false, func(m *projectMutation) error {
		queries := m.q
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
		if err := enqueueObjectDeletions(ctx, m.q, model.StorageBackend(backend), fileKeys, pgtype.Timestamptz{}); err != nil {
			return err
		}

		deleted, err := queries.DeleteProject(ctx, id)
		if err != nil {
			return fmt.Errorf("failed to delete project: %w", err)
		}
		if deleted == 0 {
			return ErrProjectNotFound
		}

		return audit.record(ctx, queries, id)
	})
}

// ListByUser includes team projects without requiring individual project membership.
func (r *ProjectRepository) ListByUser(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*model.Project, int, error) {
	total, err := r.db.Queries.CountAccessibleProjects(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count projects: %w", err)
	}
	rows, err := r.db.Queries.ListAccessibleProjects(ctx, sqlc.ListAccessibleProjectsParams{UserID: userID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list projects: %w", err)
	}
	projects := make([]*model.Project, len(rows))
	for i, row := range rows {
		projects[i] = projectToModel(row)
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
	rows, err := r.db.Queries.ListAccessibleProjectsWithRoles(ctx, sqlc.ListAccessibleProjectsWithRolesParams{UserID: userID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list project roles: %w", err)
	}
	projects := make([]AccessibleProject, len(rows))
	for i, row := range rows {
		projects[i] = AccessibleProject{
			Project:  projectToModel(row.Project),
			Role:     model.Role(row.Role),
			RoleName: row.RoleName,
		}
	}
	return projects, int(total), nil
}

// ListAll lists team-eligible projects regardless of any account's access.
func (r *ProjectRepository) ListAll(ctx context.Context, limit, offset int) ([]*model.Project, int, error) {
	return r.ListAllFor(ctx, uuid.Nil, limit, offset)
}

// ListAllFor lists regular projects and the caller's personal workspace, if present.
func (r *ProjectRepository) ListAllFor(ctx context.Context, ownerID uuid.UUID, limit, offset int) ([]*model.Project, int, error) {
	var personalOwner pgtype.UUID
	if ownerID != uuid.Nil {
		personalOwner = UUIDToNullable(&ownerID)
	}
	total, err := r.db.Queries.CountProjects(ctx, personalOwner)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count projects: %w", err)
	}
	rows, err := r.db.Queries.ListProjectsByName(ctx, sqlc.ListProjectsByNameParams{Limit: int32(limit), Offset: int32(offset), PersonalOwner: personalOwner})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list projects: %w", err)
	}
	projects := make([]*model.Project, len(rows))
	for i, row := range rows {
		projects[i] = projectToModel(row)
	}
	return projects, int(total), nil
}

func (r *ProjectRepository) GetStorageUsed(ctx context.Context, projectID uuid.UUID) (int64, error) {
	used, err := r.db.Queries.StorageUsedForProject(ctx, projectID)
	if err != nil {
		return 0, fmt.Errorf("failed to get storage used: %w", err)
	}
	return used, nil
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

type ProjectBackendSummary struct {
	Backend model.StorageBackend
	Count   int64
	Example string
}

func (r *ProjectRepository) StorageBackendSummary(ctx context.Context) ([]ProjectBackendSummary, error) {
	rows, err := r.db.Queries.ListProjectStorageBackendSummary(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing project storage backends: %w", err)
	}
	summaries := make([]ProjectBackendSummary, len(rows))
	for i, row := range rows {
		summaries[i] = ProjectBackendSummary{Backend: model.StorageBackend(row.StorageBackend), Count: row.Count, Example: row.Example}
	}
	return summaries, nil
}
