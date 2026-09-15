package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type SharedFile struct {
	File        *model.File
	Role        model.Role
	RoleName    string
	FolderPath  string
	ProjectID   uuid.UUID
	ProjectSlug string
	ProjectName string
}
type SharedFolder struct {
	Folder      *model.Folder
	Role        model.Role
	RoleName    string
	ProjectID   uuid.UUID
	ProjectSlug string
	ProjectName string
}
type ShareGrantRepository struct{ db *DB }

func NewShareGrantRepository(db *DB) *ShareGrantRepository { return &ShareGrantRepository{db: db} }

func (r *ShareGrantRepository) Create(ctx context.Context, grant *model.ShareGrant) error {
	return createShareGrant(ctx, r.db.Queries, grant)
}

func (r *ShareGrantRepository) CreateBatch(ctx context.Context, grants []*model.ShareGrant) error {
	if len(grants) == 0 {
		return nil
	}
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, grant := range grants {
		if err := createShareGrant(ctx, queries, grant); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

func createShareGrant(ctx context.Context, queries *sqlc.Queries, grant *model.ShareGrant) error {
	if grant.ID == uuid.Nil {
		grant.ID = uuid.New()
	}
	roleID := grant.RoleID
	if roleID == uuid.Nil {
		role, err := queries.GetRBACRoleByScopeAndSlug(ctx, sqlc.GetRBACRoleByScopeAndSlugParams{
			Scope: sqlc.RbacScopeShare,
			Slug:  string(grant.Role),
		})
		if err != nil {
			return fmt.Errorf("failed to resolve share role: %w", err)
		}
		roleID = role.ID
	}
	row, err := queries.UpsertShareGrantWithRoleID(ctx, sqlc.UpsertShareGrantWithRoleIDParams{ID: grant.ID, ProjectID: grant.ProjectID, ResourceType: sqlc.ResourceType(grant.ResourceType), ResourceID: grant.ResourceID, SubjectType: sqlc.ShareSubjectType(grant.SubjectType), SubjectID: grant.SubjectID, RoleID: roleID, CreatedBy: grant.CreatedBy})
	if err != nil {
		return fmt.Errorf("failed to create share grant: %w", err)
	}
	created := shareGrantToModel(row)
	created.RoleID = roleID
	if grant.Role != "" {
		created.Role = grant.Role
	}
	created.RoleName = grant.RoleName
	*grant = created
	return nil
}

func (r *ShareGrantRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.ShareGrant, error) {
	row, err := r.db.Queries.GetShareGrantByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get share grant: %w", err)
	}
	grant := shareGrantToModel(row)
	if err := populateShareGrantRole(ctx, r.db.Queries, &grant); err != nil {
		return nil, err
	}
	return &grant, nil
}

func (r *ShareGrantRepository) ListByResource(ctx context.Context, resourceType model.ResourceType, resourceID uuid.UUID) ([]*model.ShareGrant, error) {
	rows, err := r.db.Queries.ListShareGrantsByResourceWithRole(ctx, sqlc.ListShareGrantsByResourceWithRoleParams{ResourceType: sqlc.ResourceType(resourceType), ResourceID: resourceID})
	if err != nil {
		return nil, fmt.Errorf("failed to list share grants: %w", err)
	}
	grants := make([]*model.ShareGrant, 0, len(rows))
	for _, row := range rows {
		grant := shareGrantToModel(row.ShareGrant)
		grant.Role = model.Role(row.RoleSlug)
		grant.RoleName = row.RoleName
		grants = append(grants, &grant)
	}
	return grants, nil
}

func (r *ShareGrantRepository) Delete(ctx context.Context, id uuid.UUID) error {
	if _, err := r.db.Queries.DeleteShareGrant(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("share grant not found")
	} else if err != nil {
		return fmt.Errorf("failed to delete share grant: %w", err)
	}
	return nil
}

func (r *ShareGrantRepository) GetMaxRoleForFile(ctx context.Context, userID, projectID, fileID uuid.UUID) (model.Role, bool, error) {
	role, err := r.db.Queries.GetMaxShareGrantRoleForFile(ctx, sqlc.GetMaxShareGrantRoleForFileParams{SubjectID: userID, ResourceID: fileID, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to get share role for file: %w", err)
	}
	return model.Role(role), true, nil
}

func (r *ShareGrantRepository) GetMaxRoleForFolderPath(ctx context.Context, userID, projectID uuid.UUID, folderPath string) (model.Role, bool, error) {
	role, err := r.db.Queries.GetMaxShareGrantRoleForFolderPath(ctx, sqlc.GetMaxShareGrantRoleForFolderPathParams{SubjectID: userID, ProjectID: projectID, Path: folderPath})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to get share role for folder: %w", err)
	}
	return model.Role(role), true, nil
}

// SubtreeContainsGrantRoot reports whether this folder, or anything beneath it,
// was shared with the caller directly. Deleting a folder trashes its whole
// subtree, so a check on the named folder alone would let a caller destroy a
// separately granted folder by deleting its parent.
func (r *ShareGrantRepository) SubtreeContainsGrantRoot(ctx context.Context, userID, projectID uuid.UUID, folderPath string) (bool, error) {
	found, err := r.db.Queries.SubtreeHasShareGrantRootForSubject(ctx, sqlc.SubtreeHasShareGrantRootForSubjectParams{SubjectID: userID, ProjectID: projectID, Path: folderPath})
	if err != nil {
		return false, fmt.Errorf("failed to check folder grant root: %w", err)
	}
	return found, nil
}

// GetMaxRolesForFolderPaths resolves all breadcrumb paths in one query.
func (r *ShareGrantRepository) GetMaxRolesForFolderPaths(ctx context.Context, userID, projectID uuid.UUID, paths []string) (map[string]model.Role, error) {
	if len(paths) == 0 {
		return map[string]model.Role{}, nil
	}
	rows, err := r.db.Queries.GetMaxShareGrantRolesForFolderPaths(ctx, sqlc.GetMaxShareGrantRolesForFolderPathsParams{SubjectID: userID, ProjectID: projectID, Paths: paths})
	if err != nil {
		return nil, fmt.Errorf("failed to get share roles for folders: %w", err)
	}
	roles := make(map[string]model.Role, len(rows))
	for _, row := range rows {
		roles[row.Path] = model.Role(row.Slug)
	}
	return roles, nil
}

func (r *ShareGrantRepository) ListSharedFiles(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*SharedFile, int, error) {
	total, err := r.db.Queries.CountSharedFiles(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count shared files: %w", err)
	}
	rows, err := r.db.Queries.ListSharedFiles(ctx, sqlc.ListSharedFilesParams{SubjectID: userID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list shared files: %w", err)
	}
	files := make([]*SharedFile, 0, len(rows))
	for _, row := range rows {
		file := &model.File{ID: row.ID, FolderID: row.FolderID, Name: row.Name, SizeBytes: row.SizeBytes, MimeType: row.MimeType, StorageKey: row.StorageKey, ChecksumSHA256: row.ChecksumSha256, Metadata: database.BytesToJSONB(row.Metadata), UploadedBy: row.UploadedBy, CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time}
		files = append(files, &SharedFile{File: file, Role: model.Role(row.Role), RoleName: row.RoleName, FolderPath: row.FolderPath, ProjectID: row.ProjectID, ProjectSlug: row.ProjectSlug, ProjectName: row.ProjectName})
	}
	return files, int(total), nil
}

func (r *ShareGrantRepository) ListSharedFolders(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*SharedFolder, int, error) {
	total, err := r.db.Queries.CountSharedFolders(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count shared folders: %w", err)
	}
	rows, err := r.db.Queries.ListSharedFolders(ctx, sqlc.ListSharedFoldersParams{SubjectID: userID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list shared folders: %w", err)
	}
	folders := make([]*SharedFolder, 0, len(rows))
	for _, row := range rows {
		folder := &model.Folder{ID: row.ID, ProjectID: row.ProjectID, ParentID: database.NullableToUUIDPtr(row.ParentID), Name: row.Name, Path: row.Path, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time}
		folders = append(folders, &SharedFolder{Folder: folder, Role: model.Role(row.Role), RoleName: row.RoleName, ProjectID: row.ProjectID, ProjectSlug: row.ProjectSlug, ProjectName: row.ProjectName})
	}
	return folders, int(total), nil
}

func shareGrantToModel(row sqlc.ShareGrant) model.ShareGrant {
	return model.ShareGrant{ID: row.ID, ProjectID: row.ProjectID, ResourceType: model.ResourceType(row.ResourceType), ResourceID: row.ResourceID, SubjectType: model.ShareSubjectType(row.SubjectType), SubjectID: row.SubjectID, RoleID: row.RoleID, Role: model.Role(row.Role), CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.Time}
}

func populateShareGrantRole(ctx context.Context, queries *sqlc.Queries, grant *model.ShareGrant) error {
	role, err := queries.GetRBACRoleByID(ctx, grant.RoleID)
	if err != nil {
		return fmt.Errorf("failed to load share role: %w", err)
	}
	grant.Role = model.Role(role.Slug)
	grant.RoleName = role.DisplayName
	return nil
}
