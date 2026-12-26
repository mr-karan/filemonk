package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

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

func (r *ShareGrantRepository) CreateBatch(ctx context.Context, grants []*model.ShareGrant, audit AuditEvent[[]*model.ShareGrant]) error {
	if len(grants) == 0 {
		return nil
	}
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) ([]*model.ShareGrant, error) {
		for _, grant := range grants {
			if err := createShareGrant(ctx, queries, grant); err != nil {
				return nil, err
			}
		}
		return grants, nil
	})
	return err
}

func createShareGrant(ctx context.Context, queries *sqlc.Queries, grant *model.ShareGrant) error {
	if grant.ID == uuid.Nil {
		grant.ID = NewUUID()
	}
	row, err := queries.UpsertShareGrantWithRoleID(ctx, sqlc.UpsertShareGrantWithRoleIDParams{ID: grant.ID, ProjectID: grant.ProjectID, ResourceType: sqlc.ResourceType(grant.ResourceType), ResourceID: grant.ResourceID, SubjectType: sqlc.ShareSubjectType(grant.SubjectType), SubjectID: grant.SubjectID, RoleID: grant.RoleID, CreatedBy: grant.CreatedBy})
	if err != nil {
		return fmt.Errorf("failed to create share grant: %w", err)
	}
	*grant = shareGrantToModel(row, grant.Role, grant.RoleName)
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
	grant := shareGrantToModel(row.ShareGrant, model.Role(row.RoleSlug), row.RoleName)
	return &grant, nil
}

func (r *ShareGrantRepository) ListByResource(ctx context.Context, resourceType model.ResourceType, resourceID uuid.UUID) ([]*model.ShareGrant, error) {
	rows, err := r.db.Queries.ListShareGrantsByResourceWithRole(ctx, sqlc.ListShareGrantsByResourceWithRoleParams{ResourceType: sqlc.ResourceType(resourceType), ResourceID: resourceID})
	if err != nil {
		return nil, fmt.Errorf("failed to list share grants: %w", err)
	}
	grants := make([]*model.ShareGrant, 0, len(rows))
	for _, row := range rows {
		grant := shareGrantToModel(row.ShareGrant, model.Role(row.RoleSlug), row.RoleName)
		grants = append(grants, &grant)
	}
	return grants, nil
}

func (r *ShareGrantRepository) Delete(ctx context.Context, id uuid.UUID, audit AuditEvent[uuid.UUID]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (uuid.UUID, error) {
		if _, err := queries.DeleteShareGrant(ctx, id); errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrShareGrantNotFound
		} else if err != nil {
			return uuid.Nil, fmt.Errorf("failed to delete share grant: %w", err)
		}
		return id, nil
	})
	return err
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
		file, err := fileToModel(row.File)
		if err != nil {
			return nil, 0, err
		}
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
		folder := folderToModel(row.Folder)
		folders = append(folders, &SharedFolder{Folder: folder, Role: model.Role(row.Role), RoleName: row.RoleName, ProjectID: folder.ProjectID, ProjectSlug: row.ProjectSlug, ProjectName: row.ProjectName})
	}
	return folders, int(total), nil
}

func shareGrantToModel(row sqlc.ShareGrant, role model.Role, roleName string) model.ShareGrant {
	return model.ShareGrant{ID: row.ID, ProjectID: row.ProjectID, ResourceType: model.ResourceType(row.ResourceType), ResourceID: row.ResourceID, SubjectType: model.ShareSubjectType(row.SubjectType), SubjectID: row.SubjectID, RoleID: row.RoleID, Role: role, RoleName: roleName, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.Time}
}
