package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

var (
	ErrRoleBuiltIn  = errors.New("built-in role cannot be changed")
	ErrRoleInUse    = errors.New("role is assigned and cannot be deleted")
	ErrRoleNotFound = errors.New("role not found")
)

// EffectiveAccess is the persisted union of every role binding applicable to
// one principal and resource. A binding with no permissions remains visible so
// the evaluator can distinguish it from no relationship at all.
type EffectiveAccess struct {
	PermissionCodes []string
	HasBinding      bool
}

// RoleDefinition is an administrator-editable named permission set. Rank is
// retained only to keep built-in roles ordered in the UI; authorization never
// compares ranks.
type RoleDefinition struct {
	ID          uuid.UUID `json:"id"`
	Slug        string    `json:"slug"`
	Scope       string    `json:"scope"`
	DisplayName string    `json:"display_name"`
	Description string    `json:"description"`
	Rank        int32     `json:"-"`
	BuiltIn     bool      `json:"built_in"`
	Permissions []string  `json:"permissions"`
}

// PermissionDefinition is the database representation of a catalogue entry.
type PermissionDefinition struct {
	ID          uuid.UUID `json:"-"`
	Slug        string    `json:"slug"`
	DisplayName string    `json:"display_name"`
	Description string    `json:"description"`
}

// AuthorizationRepository persists role definitions and resolves effective
// permissions from project membership, team access, ownership, and shares.
type AuthorizationRepository struct {
	db *DB
}

func NewAuthorizationRepository(db *DB) *AuthorizationRepository {
	return &AuthorizationRepository{db: db}
}

func (r *AuthorizationRepository) ResolveEffectiveAccess(
	ctx context.Context,
	userID, projectID uuid.UUID,
	resourceType string,
	resourceID *uuid.UUID,
) (EffectiveAccess, error) {
	row, err := r.db.Queries.ResolveEffectiveAccess(ctx, sqlc.ResolveEffectiveAccessParams{
		ProjectID:    projectID,
		UserID:       userID,
		ResourceID:   database.UUIDToNullable(resourceID),
		ResourceType: resourceType,
	})
	if err != nil {
		return EffectiveAccess{}, fmt.Errorf("failed to resolve effective permissions: %w", err)
	}
	return EffectiveAccess{PermissionCodes: row.PermissionCodes, HasBinding: row.HasBinding}, nil
}

// ResolveEffectiveProjectAccessFor resolves a project listing without an N+1
// query per card. The result contains an entry for every requested project.
func (r *AuthorizationRepository) ResolveEffectiveProjectAccessFor(
	ctx context.Context,
	userID uuid.UUID,
	projectIDs []uuid.UUID,
) (map[uuid.UUID]EffectiveAccess, error) {
	access := make(map[uuid.UUID]EffectiveAccess, len(projectIDs))
	if len(projectIDs) == 0 {
		return access, nil
	}
	rows, err := r.db.Queries.ResolveEffectiveProjectAccessFor(ctx, sqlc.ResolveEffectiveProjectAccessForParams{
		ProjectIds: projectIDs,
		UserID:     userID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to resolve project permissions: %w", err)
	}
	for _, row := range rows {
		access[row.ProjectID] = EffectiveAccess{
			PermissionCodes: row.PermissionCodes,
			HasBinding:      row.HasBinding,
		}
	}
	return access, nil
}

func (r *AuthorizationRepository) ListRoles(ctx context.Context, scope string) ([]RoleDefinition, error) {
	rows, err := r.db.Queries.ListRBACRoles(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list roles: %w", err)
	}

	roles := make([]RoleDefinition, 0, len(rows))
	for _, row := range rows {
		if scope != "" && string(row.RbacRole.Scope) != scope {
			continue
		}
		roles = append(roles, roleFromParts(row.RbacRole, row.Permissions))
	}
	return roles, nil
}

func (r *AuthorizationRepository) GetRole(ctx context.Context, id uuid.UUID) (*RoleDefinition, error) {
	row, err := r.db.Queries.GetRBACRoleByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get role: %w", err)
	}
	role, err := r.roleFromRow(ctx, r.db.Queries, row)
	if err != nil {
		return nil, err
	}
	return &role, nil
}

func (r *AuthorizationRepository) GetRoleByScopeAndSlug(ctx context.Context, scope, slug string) (*RoleDefinition, error) {
	row, err := r.db.Queries.GetRBACRoleByScopeAndSlug(ctx, sqlc.GetRBACRoleByScopeAndSlugParams{
		Scope: sqlc.RbacScope(scope),
		Slug:  slug,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get role: %w", err)
	}
	role, err := r.roleFromRow(ctx, r.db.Queries, row)
	if err != nil {
		return nil, err
	}
	return &role, nil
}

func (r *AuthorizationRepository) ListPermissions(ctx context.Context, scope string) ([]PermissionDefinition, error) {
	rows, err := r.db.Queries.ListRBACPermissionsForScope(ctx, sqlc.RbacScope(scope))
	if err != nil {
		return nil, fmt.Errorf("failed to list permissions: %w", err)
	}
	permissions := make([]PermissionDefinition, 0, len(rows))
	for _, row := range rows {
		permissions = append(permissions, permissionFromRow(row))
	}
	return permissions, nil
}

func (r *AuthorizationRepository) CreateRole(ctx context.Context, role RoleDefinition) (*RoleDefinition, error) {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if role.ID == uuid.Nil {
		role.ID = NewUUID()
	}
	row, err := queries.CreateRBACRole(ctx, sqlc.CreateRBACRoleParams{
		ID:          role.ID,
		Slug:        role.Slug,
		Scope:       sqlc.RbacScope(role.Scope),
		DisplayName: role.DisplayName,
		Description: role.Description,
		Rank:        0,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create role: %w", err)
	}
	if err := replaceRolePermissions(ctx, queries, row.ID, role.Permissions); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit role creation: %w", err)
	}
	return r.GetRole(ctx, row.ID)
}

func (r *AuthorizationRepository) UpdateRole(ctx context.Context, role RoleDefinition) (*RoleDefinition, error) {
	existing, err := r.GetRole(ctx, role.ID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, ErrRoleNotFound
	}
	if existing.BuiltIn {
		return nil, ErrRoleBuiltIn
	}

	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row, err := queries.UpdateRBACRole(ctx, sqlc.UpdateRBACRoleParams{
		ID:          role.ID,
		Slug:        role.Slug,
		DisplayName: role.DisplayName,
		Description: role.Description,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRoleNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to update role: %w", err)
	}
	if err := replaceRolePermissions(ctx, queries, row.ID, role.Permissions); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit role update: %w", err)
	}
	return r.GetRole(ctx, row.ID)
}

func (r *AuthorizationRepository) DeleteRole(ctx context.Context, id uuid.UUID) error {
	role, err := r.GetRole(ctx, id)
	if err != nil {
		return err
	}
	if role == nil {
		return ErrRoleNotFound
	}
	if role.BuiltIn {
		return ErrRoleBuiltIn
	}
	bindings, err := r.db.Queries.CountRBACRoleBindings(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to count role assignments: %w", err)
	}
	if bindings > 0 {
		return ErrRoleInUse
	}
	deleted, err := r.db.Queries.DeleteRBACRole(ctx, id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return ErrRoleInUse
		}
		return fmt.Errorf("failed to delete role: %w", err)
	}
	if deleted == 0 {
		return ErrRoleNotFound
	}
	return nil
}

func (r *AuthorizationRepository) roleFromRow(ctx context.Context, queries *sqlc.Queries, row sqlc.RbacRole) (RoleDefinition, error) {
	permissions, err := queries.ListRBACRolePermissionSlugs(ctx, row.ID)
	if err != nil {
		return RoleDefinition{}, fmt.Errorf("failed to list role permissions: %w", err)
	}
	return roleFromParts(row, permissions), nil
}

func roleFromParts(row sqlc.RbacRole, permissions []string) RoleDefinition {
	return RoleDefinition{
		ID:          row.ID,
		Slug:        row.Slug,
		Scope:       string(row.Scope),
		DisplayName: row.DisplayName,
		Description: row.Description,
		Rank:        row.Rank,
		BuiltIn:     row.IsBuiltin,
		Permissions: permissions,
	}
}

func replaceRolePermissions(ctx context.Context, queries *sqlc.Queries, roleID uuid.UUID, slugs []string) error {
	if err := queries.ClearRBACRolePermissions(ctx, roleID); err != nil {
		return fmt.Errorf("failed to clear role permissions: %w", err)
	}
	for _, slug := range slugs {
		permission, err := queries.GetRBACPermissionBySlug(ctx, slug)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("unknown permission %q", slug)
		}
		if err != nil {
			return fmt.Errorf("failed to get permission %q: %w", slug, err)
		}
		if err := queries.AddRBACRolePermission(ctx, sqlc.AddRBACRolePermissionParams{
			RoleID:       roleID,
			PermissionID: permission.ID,
		}); err != nil {
			return fmt.Errorf("failed to add permission %q: %w", slug, err)
		}
	}
	return nil
}

func permissionFromRow(row sqlc.RbacPermission) PermissionDefinition {
	return PermissionDefinition{
		ID:          row.ID,
		Slug:        row.Slug,
		DisplayName: row.DisplayName,
		Description: row.Description,
	}
}
