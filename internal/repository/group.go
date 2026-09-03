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

// GroupRepository provides database operations for groups.
type GroupRepository struct {
	db *DB
}

// NewGroupRepository creates a new GroupRepository.
func NewGroupRepository(db *DB) *GroupRepository {
	return &GroupRepository{db: db}
}

// List returns a page of groups, optionally filtered by name search.
func (r *GroupRepository) List(ctx context.Context, search string, limit, offset int) ([]*model.Group, int, error) {
	var (
		countQ string
		listQ  string
		args   []interface{}
	)

	if search != "" {
		pattern := "%" + search + "%"
		countQ = `SELECT COUNT(*) FROM groups WHERE name ILIKE $1`
		listQ = `
			SELECT id, name, description, created_by, created_at, updated_at
			FROM groups
			WHERE name ILIKE $1
			ORDER BY name
			LIMIT $2 OFFSET $3`
		args = []interface{}{pattern, limit, offset}

		var total int
		if err := r.db.Pool.QueryRow(ctx, countQ, pattern).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("failed to count groups: %w", err)
		}
		rows, err := r.db.Pool.Query(ctx, listQ, args...)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to list groups: %w", err)
		}
		defer rows.Close()
		groups, err := scanGroups(rows)
		return groups, total, err
	}

	countQ = `SELECT COUNT(*) FROM groups`
	listQ = `
		SELECT id, name, description, created_by, created_at, updated_at
		FROM groups
		ORDER BY name
		LIMIT $1 OFFSET $2`
	args = []interface{}{limit, offset}

	var total int
	if err := r.db.Pool.QueryRow(ctx, countQ).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("failed to count groups: %w", err)
	}
	rows, err := r.db.Pool.Query(ctx, listQ, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list groups: %w", err)
	}
	defer rows.Close()
	groups, err := scanGroups(rows)
	return groups, total, err
}

func scanGroups(rows pgx.Rows) ([]*model.Group, error) {
	var groups []*model.Group
	for rows.Next() {
		var g model.Group
		var desc *string
		if err := rows.Scan(&g.ID, &g.Name, &desc, &g.CreatedBy, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan group: %w", err)
		}
		if desc != nil {
			g.Description = *desc
		}
		groups = append(groups, &g)
	}
	return groups, rows.Err()
}

// GetByID retrieves a group by primary key. Returns (nil, nil) if not found.
func (r *GroupRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.Group, error) {
	results, err := r.db.Queries.GetGroupByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get group: %w", err)
	}
	return database.GroupToModel(results), nil
}

// Create inserts a new group.
func (r *GroupRepository) Create(ctx context.Context, group *model.Group) error {
	if group.ID == uuid.Nil {
		group.ID = uuid.New()
	}
	result, err := r.db.Queries.CreateGroup(ctx, sqlc.CreateGroupParams{
		ID:          group.ID,
		Name:        group.Name,
		Description: nullString(group.Description),
		CreatedBy:   group.CreatedBy,
	})
	if err != nil {
		return fmt.Errorf("failed to create group: %w", err)
	}
	group.CreatedAt = database.TimestamptzToTime(result.CreatedAt)
	group.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)
	return nil
}

// Update saves name/description changes for a group.
func (r *GroupRepository) Update(ctx context.Context, group *model.Group) error {
	result, err := r.db.Queries.UpdateGroup(ctx, sqlc.UpdateGroupParams{
		ID:                group.ID,
		Name:              group.Name,
		Description:       nullString(group.Description),
		StorageQuotaBytes: group.StorageQuotaBytes,
		MaxFileSizeBytes:  group.MaxFileSizeBytes,
		DefaultTtlDays:    database.IntPtrToInt32(group.DefaultTTLDays),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("group not found")
		}
		return fmt.Errorf("failed to update group: %w", err)
	}
	group.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)
	return nil
}

// Delete removes a group by ID.
//
// A group that still owns projects is refused rather than deleted, because
// ownership is where those projects' limits and accountability come from.
// Transferring them is a decision someone has to make; clearing it silently
// would leave projects with no team behind them and nobody aware of it.
func (r *GroupRepository) Delete(ctx context.Context, id uuid.UUID) error {
	if err := r.db.Queries.DeleteGroup(ctx, id); err != nil {
		if isForeignKeyViolation(err) {
			return ErrGroupOwnsProjects
		}
		return fmt.Errorf("failed to delete group: %w", err)
	}
	return nil
}

// ListMembers returns all users that belong to a group.
func (r *GroupRepository) ListMembers(ctx context.Context, groupID uuid.UUID) ([]*model.User, error) {
	rows, err := r.db.Queries.ListGroupMembers(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("failed to list group members: %w", err)
	}
	users := make([]*model.User, len(rows))
	for i, row := range rows {
		users[i] = &model.User{
			ID:        row.ID,
			Email:     row.Email,
			Name:      row.Name,
			AvatarURL: row.AvatarUrl,
			IsAdmin:   row.IsAdmin,
			CreatedAt: database.TimestamptzToTime(row.CreatedAt),
			UpdatedAt: database.TimestamptzToTime(row.UpdatedAt),
		}
	}
	return users, nil
}

// AddMember adds a user to a group.
func (r *GroupRepository) AddMember(ctx context.Context, groupID, userID uuid.UUID) error {
	if err := r.db.Queries.AddGroupMember(ctx, sqlc.AddGroupMemberParams{
		GroupID: groupID,
		UserID:  userID,
	}); err != nil {
		return fmt.Errorf("failed to add group member: %w", err)
	}
	return nil
}

// RemoveMember removes a user from a group.
func (r *GroupRepository) RemoveMember(ctx context.Context, groupID, userID uuid.UUID) error {
	if err := r.db.Queries.RemoveGroupMember(ctx, sqlc.RemoveGroupMemberParams{
		GroupID: groupID,
		UserID:  userID,
	}); err != nil {
		return fmt.Errorf("failed to remove group member: %w", err)
	}
	return nil
}

func (r *GroupRepository) GetByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*model.Group, error) {
	groups := make(map[uuid.UUID]*model.Group, len(ids))
	for _, id := range ids {
		g, err := r.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if g != nil {
			groups[id] = g
		}
	}
	return groups, nil
}

// nullString converts a string to *string, returning nil for empty strings.
func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
