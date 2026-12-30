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

// GetByName matches the exact name, which is unique.
func (r *GroupRepository) GetByName(ctx context.Context, name string) (*model.Group, error) {
	row, err := r.db.Queries.GetGroupByName(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting group by name: %w", err)
	}
	return groupToModel(row), nil
}

func (r *GroupRepository) Create(ctx context.Context, group *model.Group, audit AuditEvent[*model.Group]) error {
	if group.ID == uuid.Nil {
		group.ID = NewUUID()
	}
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.Group, error) {
		result, err := queries.CreateGroup(ctx, sqlc.CreateGroupParams{
			ID:          group.ID,
			Name:        group.Name,
			Description: nullableString(group.Description),
			CreatedBy:   group.CreatedBy,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create group: %w", err)
		}
		group.CreatedAt = TimestamptzToTime(result.CreatedAt)
		group.UpdatedAt = TimestamptzToTime(result.UpdatedAt)
		return group, nil
	})
	return err
}

type GroupUpdate struct {
	Before, After *model.Group
}

// GroupChanges leaves a field without a value as it is stored. SetLimits
// replaces all three limits.
type GroupChanges struct {
	Name, Description *string
	SetLimits         bool
	StorageQuotaBytes *int64
	MaxFileSizeBytes  *int64
	DefaultTTLDays    *int
}

func (r *GroupRepository) Update(ctx context.Context, id uuid.UUID, changes GroupChanges, audit AuditEvent[GroupUpdate]) (*model.Group, error) {
	update, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (GroupUpdate, error) {
		before, err := lockGroup(ctx, queries, id)
		if err != nil {
			return GroupUpdate{}, err
		}
		result, err := queries.UpdateGroup(ctx, sqlc.UpdateGroupParams{
			ID:                id,
			Name:              changes.Name,
			Description:       changes.Description,
			SetLimits:         changes.SetLimits,
			StorageQuotaBytes: changes.StorageQuotaBytes,
			MaxFileSizeBytes:  changes.MaxFileSizeBytes,
			DefaultTtlDays:    IntPtrToInt32(changes.DefaultTTLDays),
		})
		if err != nil {
			return GroupUpdate{}, fmt.Errorf("failed to update group: %w", err)
		}
		return GroupUpdate{Before: before, After: groupToModel(result)}, nil
	})
	return update.After, err
}

func lockGroup(ctx context.Context, queries *sqlc.Queries, id uuid.UUID) (*model.Group, error) {
	row, err := queries.LockGroup(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrGroupNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to lock group: %w", err)
	}
	return groupToModel(row), nil
}

// ErrGroupOwnsProjects requires the caller to transfer ownership before deletion.
var ErrGroupOwnsProjects = errors.New("group still owns projects")

type GroupDeletion struct {
	Group *model.Group
	// ProjectRoles is the access that ended with the group.
	ProjectRoles []string
}

// RemovedGroupShare is a file or folder share that ended with its group. Name
// and Path are empty if the entry no longer exists.
type RemovedGroupShare struct {
	Group *model.Group
	Grant model.ShareGrant
	Name  string
	Path  string
}

// Delete refuses to remove a group that still supplies policy and accounting
// for projects. No foreign key removes the group's shares with it.
func (r *GroupRepository) Delete(ctx context.Context, id uuid.UUID, shareAudit AuditEvent[RemovedGroupShare], audit AuditEvent[GroupDeletion]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (GroupDeletion, error) {
		group, err := lockGroup(ctx, queries, id)
		if err != nil {
			return GroupDeletion{}, err
		}
		roles, err := groupProjectRoles(ctx, queries, id)
		if err != nil {
			return GroupDeletion{}, err
		}
		if err := queries.DeleteGroup(ctx, id); err != nil {
			if matchesPostgresError(err, pgForeignKeyViolation, "") {
				return GroupDeletion{}, ErrGroupOwnsProjects
			}
			return GroupDeletion{}, fmt.Errorf("failed to delete group: %w", err)
		}
		shares, err := queries.DeleteShareGrantsForGroup(ctx, id)
		if err != nil {
			return GroupDeletion{}, fmt.Errorf("failed to remove the group's shares: %w", err)
		}
		for _, share := range shares {
			if err := shareAudit.record(ctx, queries, RemovedGroupShare{
				Group: group, Name: share.Name, Path: share.Path,
				Grant: model.ShareGrant{
					ID: share.ID, ProjectID: share.ProjectID, ResourceType: model.ResourceType(share.ResourceType), ResourceID: share.ResourceID,
					SubjectType: model.ShareSubjectGroup, SubjectID: id, RoleID: share.RoleID, Role: model.Role(share.RoleSlug),
				},
			}); err != nil {
				return GroupDeletion{}, err
			}
		}
		return GroupDeletion{Group: group, ProjectRoles: roles}, nil
	})
	return err
}

// groupProjectRoles names each project that the group gives access to, with the role.
func groupProjectRoles(ctx context.Context, queries *sqlc.Queries, id uuid.UUID) ([]string, error) {
	rows, err := queries.ListTeamProjects(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to list projects for group: %w", err)
	}
	roles := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.RoleSlug != nil {
			roles = append(roles, fmt.Sprintf("%s (%s)", row.Project.Name, *row.RoleSlug))
		}
	}
	return roles, nil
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

// GroupMemberChange is a person who joined or left a group.
type GroupMemberChange struct {
	GroupID, UserID        uuid.UUID
	GroupName, Name, Email string
	// ProjectRoles is what the membership gives. A member has no role in the
	// group itself.
	ProjectRoles []string
}

func (r *GroupRepository) AddMember(ctx context.Context, groupID, userID uuid.UUID, audit AuditEvent[GroupMemberChange]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (GroupMemberChange, error) {
		row, err := queries.AddGroupMember(ctx, sqlc.AddGroupMemberParams{GroupID: groupID, UserID: userID})
		if err != nil {
			return GroupMemberChange{}, fmt.Errorf("failed to add group member: %w", err)
		}
		roles, err := groupProjectRoles(ctx, queries, groupID)
		if err != nil {
			return GroupMemberChange{}, err
		}
		return GroupMemberChange{GroupID: groupID, UserID: userID, GroupName: row.GroupName, Name: row.Name, Email: row.Email, ProjectRoles: roles}, nil
	})
	return err
}

func (r *GroupRepository) RemoveMember(ctx context.Context, groupID, userID uuid.UUID, audit AuditEvent[GroupMemberChange]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (GroupMemberChange, error) {
		row, err := queries.RemoveGroupMember(ctx, sqlc.RemoveGroupMemberParams{GroupID: groupID, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return GroupMemberChange{}, ErrNotGroupMember
		}
		if err != nil {
			return GroupMemberChange{}, fmt.Errorf("failed to remove group member: %w", err)
		}
		roles, err := groupProjectRoles(ctx, queries, groupID)
		if err != nil {
			return GroupMemberChange{}, err
		}
		return GroupMemberChange{GroupID: groupID, UserID: userID, GroupName: row.GroupName, Name: row.Name, Email: row.Email, ProjectRoles: roles}, nil
	})
	return err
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
