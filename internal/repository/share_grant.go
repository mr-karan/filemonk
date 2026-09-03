package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mr-karan/filemonk/internal/model"
)

// SharedFile represents a file shared with a user
// Includes share role and project context.
type SharedFile struct {
	File        *model.File
	Role        model.Role
	FolderPath  string
	ProjectID   uuid.UUID
	ProjectSlug string
	ProjectName string
}

// SharedFolder represents a folder shared with a user
// Includes share role and project context.
type SharedFolder struct {
	Folder      *model.Folder
	Role        model.Role
	ProjectID   uuid.UUID
	ProjectSlug string
	ProjectName string
}

// roleRankSQL orders roles by how much they permit, for picking the strongest
// of several that apply — several grants on one resource, or a membership and a
// team's access on one project.
//
// It is one constant rather than a literal per query because every ranking has
// to agree: a query that still ranked on the old three-value list would quietly
// pick the weaker role, and a user with both an uploader and an editor grant
// would find their editor rights come and go depending on which endpoint they
// hit. Mirrors model.Role's tiers.
//
// The column is unqualified so the same constant ranks project_members and
// team_project_access too; every query using it puts exactly one table with a
// role column in scope, or gathers the candidates into a subquery first.
const roleRankSQL = `CASE role WHEN 'admin' THEN 4 WHEN 'editor' THEN 3 WHEN 'uploader' THEN 2 WHEN 'viewer' THEN 1 ELSE 0 END`

// ShareGrantRepository handles share grant database operations
type ShareGrantRepository struct {
	db *DB
}

// NewShareGrantRepository creates a new ShareGrantRepository
func NewShareGrantRepository(db *DB) *ShareGrantRepository {
	return &ShareGrantRepository{db: db}
}

// Create creates or updates a share grant
func (r *ShareGrantRepository) Create(ctx context.Context, grant *model.ShareGrant) error {
	return r.createWithExecutor(ctx, r.db.Pool, grant)
}

// CreateBatch creates multiple share grants atomically in a transaction.
// If any insert fails, all are rolled back.
func (r *ShareGrantRepository) CreateBatch(ctx context.Context, grants []*model.ShareGrant) error {
	if len(grants) == 0 {
		return nil
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, grant := range grants {
		if err := r.createWithExecutor(ctx, tx, grant); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

type queryExecutor interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (r *ShareGrantRepository) createWithExecutor(ctx context.Context, exec queryExecutor, grant *model.ShareGrant) error {
	query := `
		INSERT INTO share_grants (id, project_id, resource_type, resource_id, subject_type, subject_id, role, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (resource_type, resource_id, subject_type, subject_id)
		DO UPDATE SET role = EXCLUDED.role
		RETURNING id, created_at`

	if grant.ID == uuid.Nil {
		grant.ID = uuid.New()
	}

	err := exec.QueryRow(ctx, query,
		grant.ID, grant.ProjectID, grant.ResourceType, grant.ResourceID,
		grant.SubjectType, grant.SubjectID, grant.Role, grant.CreatedBy,
	).Scan(&grant.ID, &grant.CreatedAt)
	if err != nil {
		return fmt.Errorf("failed to create share grant: %w", err)
	}

	return nil
}

// GetByID retrieves a share grant by ID
func (r *ShareGrantRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.ShareGrant, error) {
	query := `
		SELECT id, project_id, resource_type, resource_id, subject_type, subject_id, role, created_by, created_at
		FROM share_grants
		WHERE id = $1`

	var grant model.ShareGrant
	err := r.db.Pool.QueryRow(ctx, query, id).Scan(
		&grant.ID, &grant.ProjectID, &grant.ResourceType, &grant.ResourceID,
		&grant.SubjectType, &grant.SubjectID, &grant.Role, &grant.CreatedBy, &grant.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get share grant: %w", err)
	}

	return &grant, nil
}

// ListByResource lists share grants for a resource
func (r *ShareGrantRepository) ListByResource(ctx context.Context, resourceType model.ResourceType, resourceID uuid.UUID) ([]*model.ShareGrant, error) {
	query := `
		SELECT id, project_id, resource_type, resource_id, subject_type, subject_id, role, created_by, created_at
		FROM share_grants
		WHERE resource_type = $1 AND resource_id = $2
		ORDER BY created_at DESC`

	rows, err := r.db.Pool.Query(ctx, query, resourceType, resourceID)
	if err != nil {
		return nil, fmt.Errorf("failed to list share grants: %w", err)
	}
	defer rows.Close()

	var grants []*model.ShareGrant
	for rows.Next() {
		var grant model.ShareGrant
		err := rows.Scan(
			&grant.ID, &grant.ProjectID, &grant.ResourceType, &grant.ResourceID,
			&grant.SubjectType, &grant.SubjectID, &grant.Role, &grant.CreatedBy, &grant.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan share grant: %w", err)
		}
		grants = append(grants, &grant)
	}

	return grants, nil
}

// Delete deletes a share grant
func (r *ShareGrantRepository) Delete(ctx context.Context, id uuid.UUID) error {
	query := `DELETE FROM share_grants WHERE id = $1`

	result, err := r.db.Pool.Exec(ctx, query, id)
	if err != nil {
		return fmt.Errorf("failed to delete share grant: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("share grant not found")
	}

	return nil
}

// GetMaxRoleForFile returns the highest role granted to userID over a file.
//
// projectID must be the project the file actually belongs to: grants are
// project-scoped, and a grant from another project must never authorise a
// resource here.
func (r *ShareGrantRepository) GetMaxRoleForFile(ctx context.Context, userID, projectID, fileID uuid.UUID) (model.Role, bool, error) {
	query := `
		SELECT sg.role
		FROM share_grants sg
		LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
		WHERE sg.resource_type = 'file' AND sg.resource_id = $2
			AND sg.project_id = $3
			AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
		ORDER BY ` + roleRankSQL + ` DESC
		LIMIT 1`

	var roleText pgtype.Text
	err := r.db.Pool.QueryRow(ctx, query, userID, fileID, projectID).Scan(&roleText)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to get share role for file: %w", err)
	}

	if !roleText.Valid {
		return "", false, nil
	}

	return model.Role(roleText.String), true, nil
}

// GetMaxRoleForFolderPath returns the highest role granted to userID over
// folderPath, or over any folder that contains it.
//
// projectID must be the project the folder belongs to. Both the grant and
// the granted folder are constrained to it, so a grant in one project can
// never authorise a same-named path in another.
//
// The prefix match escapes LIKE metacharacters, because folder paths are
// built from user-supplied names: a folder called "50%" would otherwise
// match paths it does not contain.
func (r *ShareGrantRepository) GetMaxRoleForFolderPath(ctx context.Context, userID, projectID uuid.UUID, folderPath string) (model.Role, bool, error) {
	query := `
		SELECT sg.role
		FROM share_grants sg
		JOIN folders fo
			ON sg.resource_type = 'folder' AND sg.resource_id = fo.id
			AND fo.project_id = sg.project_id
			AND fo.deleted_at IS NULL
		LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
		WHERE ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
			AND sg.project_id = $2
			AND (
				fo.path = '/'
				OR $3 = fo.path
				OR $3 LIKE replace(replace(replace(fo.path, '\', '\\'), '%', '\%'), '_', '\_') || '/%'
			)
		ORDER BY ` + roleRankSQL + ` DESC
		LIMIT 1`

	var roleText pgtype.Text
	err := r.db.Pool.QueryRow(ctx, query, userID, projectID, folderPath).Scan(&roleText)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to get share role for folder: %w", err)
	}

	if !roleText.Valid {
		return "", false, nil
	}

	return model.Role(roleText.String), true, nil
}

// ListSharedFiles lists files shared with a user
func (r *ShareGrantRepository) ListSharedFiles(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*SharedFile, int, error) {
	countQuery := `
		SELECT COUNT(*) FROM (
			SELECT sg.resource_id
			FROM share_grants sg
			JOIN files f ON f.id = sg.resource_id AND f.deleted_at IS NULL
			JOIN folders fo ON fo.id = f.folder_id AND fo.deleted_at IS NULL
			LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
			WHERE sg.resource_type = 'file'
				AND (f.expires_at IS NULL OR f.expires_at > NOW())
				AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
			GROUP BY sg.resource_id
		) AS shared_files`

	var total int
	err := r.db.Pool.QueryRow(ctx, countQuery, userID).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count shared files: %w", err)
	}

	listQuery := `
		WITH grants AS (
			SELECT DISTINCT ON (sg.resource_id) sg.resource_id, sg.role
			FROM share_grants sg
			LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
			WHERE sg.resource_type = 'file'
				AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
			ORDER BY sg.resource_id, ` + roleRankSQL + ` DESC
		)
		SELECT g.resource_id, g.role,
			   f.id, f.folder_id, f.name, f.size_bytes, f.mime_type, f.storage_key, f.checksum_sha256, f.metadata, f.uploaded_by, f.created_at, f.updated_at,
			   fo.path, fo.project_id, p.slug, p.name
		FROM grants g
		JOIN files f ON f.id = g.resource_id AND f.deleted_at IS NULL
			AND (f.expires_at IS NULL OR f.expires_at > NOW())
		JOIN folders fo ON f.folder_id = fo.id AND fo.deleted_at IS NULL
		JOIN projects p ON fo.project_id = p.id
		ORDER BY f.updated_at DESC
		LIMIT $2 OFFSET $3`

	rows, err := r.db.Pool.Query(ctx, listQuery, userID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list shared files: %w", err)
	}
	defer rows.Close()

	var files []*SharedFile
	for rows.Next() {
		var file model.File
		var resourceID uuid.UUID
		var role model.Role
		var folderPath string
		var projectID uuid.UUID
		var projectSlug string
		var projectName string
		err := rows.Scan(
			&resourceID, &role,
			&file.ID, &file.FolderID, &file.Name, &file.SizeBytes, &file.MimeType, &file.StorageKey,
			&file.ChecksumSHA256, &file.Metadata, &file.UploadedBy, &file.CreatedAt, &file.UpdatedAt,
			&folderPath, &projectID, &projectSlug, &projectName,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to scan shared file: %w", err)
		}

		_ = resourceID
		files = append(files, &SharedFile{
			File:        &file,
			Role:        role,
			FolderPath:  folderPath,
			ProjectID:   projectID,
			ProjectSlug: projectSlug,
			ProjectName: projectName,
		})
	}

	return files, total, nil
}

// ListSharedFolders lists folders shared with a user
func (r *ShareGrantRepository) ListSharedFolders(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*SharedFolder, int, error) {
	countQuery := `
		SELECT COUNT(*) FROM (
			SELECT sg.resource_id
			FROM share_grants sg
			JOIN folders fo ON fo.id = sg.resource_id AND fo.deleted_at IS NULL
			LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
			WHERE sg.resource_type = 'folder'
				AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
			GROUP BY sg.resource_id
		) AS shared_folders`

	var total int
	err := r.db.Pool.QueryRow(ctx, countQuery, userID).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count shared folders: %w", err)
	}

	listQuery := `
		WITH grants AS (
			SELECT DISTINCT ON (sg.resource_id) sg.resource_id, sg.role
			FROM share_grants sg
			LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
			WHERE sg.resource_type = 'folder'
				AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
			ORDER BY sg.resource_id, ` + roleRankSQL + ` DESC
		)
		SELECT g.resource_id, g.role,
			   fo.id, fo.project_id, fo.parent_id, fo.name, fo.path, fo.created_by, fo.created_at, fo.updated_at,
			   p.slug, p.name
		FROM grants g
		JOIN folders fo ON fo.id = g.resource_id AND fo.deleted_at IS NULL
		JOIN projects p ON fo.project_id = p.id
		ORDER BY fo.updated_at DESC
		LIMIT $2 OFFSET $3`

	rows, err := r.db.Pool.Query(ctx, listQuery, userID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list shared folders: %w", err)
	}
	defer rows.Close()

	var folders []*SharedFolder
	for rows.Next() {
		var folder model.Folder
		var resourceID uuid.UUID
		var role model.Role
		var projectSlug string
		var projectName string
		err := rows.Scan(
			&resourceID, &role,
			&folder.ID, &folder.ProjectID, &folder.ParentID, &folder.Name, &folder.Path,
			&folder.CreatedBy, &folder.CreatedAt, &folder.UpdatedAt,
			&projectSlug, &projectName,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to scan shared folder: %w", err)
		}

		_ = resourceID
		folders = append(folders, &SharedFolder{
			Folder:      &folder,
			Role:        role,
			ProjectID:   folder.ProjectID,
			ProjectSlug: projectSlug,
			ProjectName: projectName,
		})
	}

	return folders, total, nil
}
