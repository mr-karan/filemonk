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

type GroupRepository struct {
	db *DB
}

func NewGroupRepository(db *DB) *GroupRepository {
	return &GroupRepository{db: db}
}

// List returns a page of groups, optionally filtered by name search.
func (r *GroupRepository) List(ctx context.Context, search string, limit, offset int) ([]*model.Group, int, error) {
	var rows []sqlc.Group
	var total int64
	var err error
	if search == "" {
		total, err = r.db.Queries.CountGroups(ctx)
		if err == nil {
			rows, err = r.db.Queries.ListGroups(ctx, sqlc.ListGroupsParams{Limit: int32(limit), Offset: int32(offset)})
		}
	} else {
		pattern := "%" + escapeLike(search) + "%"
		total, err = r.db.Queries.CountGroupsByName(ctx, pattern)
		if err == nil {
			rows, err = r.db.Queries.ListGroupsByName(ctx, sqlc.ListGroupsByNameParams{Name: pattern, Limit: int32(limit), Offset: int32(offset)})
		}
	}
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list or count groups: %w", err)
	}

	groups := make([]*model.Group, len(rows))
	for i, row := range rows {
		groups[i] = groupToModel(row)
	}
	return groups, int(total), nil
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
	return groupToModel(results), nil
}

func (r *GroupRepository) Create(ctx context.Context, group *model.Group) error {
	if group.ID == uuid.Nil {
		group.ID = NewUUID()
	}
	result, err := r.db.Queries.CreateGroup(ctx, sqlc.CreateGroupParams{
		ID:          group.ID,
		Name:        group.Name,
		Description: nullableString(group.Description),
		CreatedBy:   group.CreatedBy,
	})
	if err != nil {
		return fmt.Errorf("failed to create group: %w", err)
	}
	group.CreatedAt = TimestamptzToTime(result.CreatedAt)
	group.UpdatedAt = TimestamptzToTime(result.UpdatedAt)
	return nil
}

func (r *GroupRepository) Update(ctx context.Context, group *model.Group) error {
	result, err := r.db.Queries.UpdateGroup(ctx, sqlc.UpdateGroupParams{
		ID:                group.ID,
		Name:              group.Name,
		Description:       nullableString(group.Description),
		StorageQuotaBytes: group.StorageQuotaBytes,
		MaxFileSizeBytes:  group.MaxFileSizeBytes,
		DefaultTtlDays:    IntPtrToInt32(group.DefaultTTLDays),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrGroupNotFound
		}
		return fmt.Errorf("failed to update group: %w", err)
	}
	group.UpdatedAt = TimestamptzToTime(result.UpdatedAt)
	return nil
}

// ErrGroupOwnsProjects requires the caller to transfer ownership before deletion.
var ErrGroupOwnsProjects = errors.New("group still owns projects")

// Delete refuses to remove a group that still supplies policy and accounting for projects.
func (r *GroupRepository) Delete(ctx context.Context, id uuid.UUID) error {
	if err := r.db.Queries.DeleteGroup(ctx, id); err != nil {
		if matchesPostgresError(err, pgForeignKeyViolation, "") {
			return ErrGroupOwnsProjects
		}
		return fmt.Errorf("failed to delete group: %w", err)
	}
	return nil
}

func (r *GroupRepository) ListMembers(ctx context.Context, groupID uuid.UUID) ([]*model.User, error) {
	rows, err := r.db.Queries.ListGroupMembers(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("failed to list group members: %w", err)
	}
	users := make([]*model.User, len(rows))
	for i, row := range rows {
		users[i] = modelUser(row)
	}
	return users, nil
}

// GroupMemberPreview is a group's size and its first five members by name,
// holding only their names and emails.
type GroupMemberPreview struct {
	Count   int
	Members []model.User
}

// PreviewMembers leaves out groups that have no members.
func (r *GroupRepository) PreviewMembers(ctx context.Context, groupIDs []uuid.UUID) (map[uuid.UUID]GroupMemberPreview, error) {
	if len(groupIDs) == 0 {
		return map[uuid.UUID]GroupMemberPreview{}, nil
	}
	rows, err := r.db.Queries.ListGroupMemberPreviews(ctx, groupIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to preview group members: %w", err)
	}
	previews := make(map[uuid.UUID]GroupMemberPreview, len(groupIDs))
	for _, row := range rows {
		preview := previews[row.GroupID]
		preview.Count = int(row.MemberCount)
		preview.Members = append(preview.Members, model.User{Name: row.Name, Email: row.Email})
		previews[row.GroupID] = preview
	}
	return previews, nil
}

// ListForUsers returns each account's groups, holding only their IDs and names.
func (r *GroupRepository) ListForUsers(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID][]model.Group, error) {
	rows, err := r.db.Queries.ListGroupsForUsers(ctx, userIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to list groups for users: %w", err)
	}
	groups := make(map[uuid.UUID][]model.Group, len(userIDs))
	for _, row := range rows {
		groups[row.UserID] = append(groups[row.UserID], model.Group{ID: row.ID, Name: row.Name})
	}
	return groups, nil
}

func (r *GroupRepository) AddMember(ctx context.Context, groupID, userID uuid.UUID) error {
	if err := r.db.Queries.AddGroupMember(ctx, sqlc.AddGroupMemberParams{
		GroupID: groupID,
		UserID:  userID,
	}); err != nil {
		return fmt.Errorf("failed to add group member: %w", err)
	}
	return nil
}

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
	if len(ids) == 0 {
		return groups, nil
	}
	rows, err := r.db.Queries.GetGroupsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("getting groups by ID: %w", err)
	}
	for _, row := range rows {
		groups[row.ID] = groupToModel(row)
	}
	return groups, nil
}

// EnsureEveryoneGroup creates the default human-user group if needed and adds
// accounts that are absent from it.
func (r *GroupRepository) EnsureEveryoneGroup(ctx context.Context, createdBy uuid.UUID) (bool, error) {
	id, err := r.db.Queries.GetGroupIDByName(ctx, "Everyone")
	created := errors.Is(err, pgx.ErrNoRows)
	if created {
		id, err = r.db.Queries.CreateEveryoneGroup(ctx, createdBy)
		if err != nil {
			return false, fmt.Errorf("failed to create the Everyone group: %w", err)
		}
	} else if err != nil {
		return false, fmt.Errorf("failed to look up the Everyone group: %w", err)
	}
	if err := r.db.Queries.AddAllHumanUsersToGroup(ctx, id); err != nil {
		return false, fmt.Errorf("failed to add users to the Everyone group: %w", err)
	}
	return created, nil
}
