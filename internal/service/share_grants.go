package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

var (
	ErrGrantInvalid = errors.New("invalid share grant")
	ErrGrantDenied  = errors.New("share grant not allowed")
	ErrGrantMissing = errors.New("share grant target not found")
)

// GrantError is a refusal that the caller may read. Its kind is one of the
// ErrGrant values.
type GrantError struct {
	Kind    error
	Message string
	// Missing names what ErrGrantMissing is about, such as user.
	Missing string
}

func (e *GrantError) Error() string { return e.Message }
func (e *GrantError) Unwrap() error { return e.Kind }

func missingGrantTarget(thing, which string) *GrantError {
	message := thing + " not found"
	if which != "" {
		message += ": " + which
	}
	return &GrantError{Kind: ErrGrantMissing, Message: message, Missing: thing}
}

// GrantSubject names a user by ID or Email, or a group by ID or Name.
type GrantSubject struct {
	Type  model.ShareSubjectType `json:"type"`
	ID    uuid.UUID              `json:"id"`
	Email string                 `json:"email,omitempty"`
	Name  string                 `json:"name,omitempty"`
}

type GrantRequest struct {
	ResourceType model.ResourceType
	ResourceID   uuid.UUID
	Role         model.Role
	RoleID       *uuid.UUID
	Subjects     []GrantSubject
}

// ShareGrants gives people and teams access to one file or folder. The caller
// checks authorization.ActionShareManage on the project first.
type ShareGrants struct {
	Grants     *repository.ShareGrantRepository
	Tree       *repository.TreeStore
	Users      *repository.UserRepository
	Groups     *repository.GroupRepository
	Roles      *repository.AuthorizationRepository
	Authorizer *authorization.Evaluator
	Mail       *MailService
}

func (s *ShareGrants) Create(ctx context.Context, user *model.User, facts model.RequestFacts, project *model.Project, req GrantRequest) ([]*model.ShareGrant, error) {
	if !req.ResourceType.IsValid() || req.ResourceID == uuid.Nil {
		return nil, &GrantError{Kind: ErrGrantInvalid, Message: "invalid resource"}
	}
	role, err := ResolveRole(ctx, s.Roles, authorization.ScopeShare, req.RoleID, req.Role, "viewer")
	if errors.Is(err, repository.ErrRoleNotFound) {
		return nil, &GrantError{Kind: ErrGrantInvalid, Message: "invalid role"}
	}
	if err != nil {
		return nil, fmt.Errorf("resolve share role: %w", err)
	}
	allowed, err := s.Authorizer.CanAssignRole(ctx, authorization.PrincipalFromUser(user), project.ID, role.Permissions)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, &GrantError{Kind: ErrGrantDenied, Message: "cannot grant permissions you do not have"}
	}
	if len(req.Subjects) == 0 {
		return nil, &GrantError{Kind: ErrGrantInvalid, Message: "subjects are required"}
	}

	metadata, err := s.Tree.ResourceAuditMetadata(ctx, project.ID, req.ResourceType, req.ResourceID)
	if err != nil {
		return nil, err
	}
	if metadata == nil {
		return nil, missingGrantTarget("resource", "")
	}
	if req.Subjects, err = s.resolveSubjects(ctx, req.Subjects); err != nil {
		return nil, err
	}
	labels, err := s.subjectLabels(ctx, req.Subjects)
	if err != nil {
		return nil, err
	}

	newIDs := make([]uuid.UUID, len(req.Subjects))
	grants := make([]*model.ShareGrant, 0, len(req.Subjects))
	for i, subject := range req.Subjects {
		newIDs[i] = repository.NewUUID()
		grants = append(grants, &model.ShareGrant{
			ID:           newIDs[i],
			ProjectID:    project.ID,
			ResourceType: req.ResourceType,
			ResourceID:   req.ResourceID,
			SubjectType:  subject.Type,
			SubjectID:    subject.ID,
			RoleID:       role.ID,
			Role:         model.Role(role.Slug),
			RoleName:     role.DisplayName,
			CreatedBy:    user.ID,
		})
	}

	metadata["role"], metadata["role_id"] = role.Slug, role.ID
	if err := s.Grants.CreateBatch(ctx, grants, func(grants []*model.ShareGrant) *model.AuditLog {
		recipients := make([]map[string]string, 0, len(grants))
		for _, grant := range grants {
			recipients = append(recipients, map[string]string{
				"type": string(grant.SubjectType), "id": grant.SubjectID.String(),
				"name":     labels[GrantSubject{Type: grant.SubjectType, ID: grant.SubjectID}],
				"grant_id": grant.ID.String(),
			})
		}
		metadata["recipients"] = recipients
		return NewAuditLog(facts, AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditShareGrant,
			ResourceType: string(req.ResourceType),
			ResourceID:   req.ResourceID,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	}); err != nil {
		return nil, err
	}

	for i, grant := range grants {
		// An upsert keeps the old ID when it only changes an existing role.
		if grant.ID == newIDs[i] && grant.SubjectType == model.ShareSubjectUser && grant.SubjectID != user.ID {
			s.Mail.SendShared(user.Name, grant.ID)
		}
	}
	return grants, nil
}

// resolveSubjects gives every subject its ID, and drops one that names the same
// user or group again.
func (s *ShareGrants) resolveSubjects(ctx context.Context, subjects []GrantSubject) ([]GrantSubject, error) {
	resolved := make([]GrantSubject, 0, len(subjects))
	for _, subject := range subjects {
		isUser := subject.Type == model.ShareSubjectUser
		if !isUser && subject.Type != model.ShareSubjectGroup {
			return nil, &GrantError{Kind: ErrGrantInvalid, Message: "the type of a subject is user or group"}
		}
		if (subject.Email != "" && !isUser) || (subject.Name != "" && isUser) {
			return nil, &GrantError{Kind: ErrGrantInvalid, Message: "use email for a user and name for a group"}
		}
		if label := subject.Email + subject.Name; label != "" {
			if subject.ID != uuid.Nil {
				return nil, &GrantError{Kind: ErrGrantInvalid, Message: "send id, or email or name, for a subject, not both"}
			}
			if isUser {
				user, err := s.Users.GetByEmail(ctx, subject.Email)
				if err != nil {
					return nil, err
				}
				if user == nil {
					return nil, missingGrantTarget("user", label)
				}
				subject.ID = user.ID
			} else {
				group, err := s.Groups.GetByName(ctx, subject.Name)
				if err != nil {
					return nil, err
				}
				if group == nil {
					return nil, missingGrantTarget("group", label)
				}
				subject.ID = group.ID
			}
		}
		subject = GrantSubject{Type: subject.Type, ID: subject.ID}
		if !slices.Contains(resolved, subject) {
			resolved = append(resolved, subject)
		}
	}
	return resolved, nil
}

func (s *ShareGrants) subjectLabels(ctx context.Context, subjects []GrantSubject) (map[GrantSubject]string, error) {
	var userIDs, groupIDs []uuid.UUID
	for _, subject := range subjects {
		if !subject.Type.IsValid() || subject.ID == uuid.Nil {
			return nil, &GrantError{Kind: ErrGrantInvalid, Message: "invalid subject"}
		}
		if subject.Type == model.ShareSubjectUser {
			userIDs = append(userIDs, subject.ID)
		} else {
			groupIDs = append(groupIDs, subject.ID)
		}
	}
	labels := make(map[GrantSubject]string, len(subjects))
	if len(userIDs) > 0 {
		users, err := s.Users.GetByIDs(ctx, userIDs)
		if err != nil {
			return nil, err
		}
		for _, id := range userIDs {
			if users[id] == nil {
				return nil, missingGrantTarget("user", id.String())
			}
			labels[GrantSubject{Type: model.ShareSubjectUser, ID: id}] = users[id].Email
		}
	}
	if len(groupIDs) > 0 {
		groups, err := s.Groups.GetByIDs(ctx, groupIDs)
		if err != nil {
			return nil, err
		}
		for _, id := range groupIDs {
			if groups[id] == nil {
				return nil, missingGrantTarget("group", id.String())
			}
			labels[GrantSubject{Type: model.ShareSubjectGroup, ID: id}] = groups[id].Name
		}
	}
	return labels, nil
}

func (s *ShareGrants) Revoke(ctx context.Context, user *model.User, facts model.RequestFacts, project *model.Project, id uuid.UUID) error {
	grant, err := s.Grants.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if grant == nil || grant.ProjectID != project.ID {
		return missingGrantTarget("share grant", "")
	}

	metadata := model.JSONB{
		"grant_id": grant.ID, "subject_type": grant.SubjectType, "subject_id": grant.SubjectID,
		"role": grant.Role, "role_id": grant.RoleID,
	}
	switch grant.SubjectType {
	case model.ShareSubjectUser:
		subject, err := s.Users.GetByID(ctx, grant.SubjectID)
		if err != nil {
			slog.WarnContext(ctx, "failed to get revoked grant recipient", "error", err)
		}
		if subject != nil {
			metadata["recipients"] = subject.Email
		}
	case model.ShareSubjectGroup:
		subject, err := s.Groups.GetByID(ctx, grant.SubjectID)
		if err != nil {
			slog.WarnContext(ctx, "failed to get revoked grant recipient", "error", err)
		}
		if subject != nil {
			metadata["recipients"] = subject.Name
		}
	}
	resource, err := s.Tree.ResourceAuditMetadata(ctx, project.ID, grant.ResourceType, grant.ResourceID)
	if err != nil {
		slog.WarnContext(ctx, "failed to get revoked grant resource", "error", err)
	}
	maps.Copy(metadata, resource)

	return s.Grants.Delete(ctx, id, func(uuid.UUID) *model.AuditLog {
		return NewAuditLog(facts, AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditShareRevoke,
			ResourceType: string(grant.ResourceType),
			ResourceID:   grant.ResourceID,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	})
}

// ResolveRole finds a role by ID, or by slug when there is no ID. It returns
// repository.ErrRoleNotFound for a role outside scope.
func ResolveRole(
	ctx context.Context,
	roles *repository.AuthorizationRepository,
	scope authorization.Scope,
	roleID *uuid.UUID,
	legacy model.Role,
	defaultSlug string,
) (*repository.RoleDefinition, error) {
	if roleID != nil && *roleID != uuid.Nil {
		role, err := roles.GetRole(ctx, *roleID)
		if err != nil {
			return nil, err
		}
		if role == nil || role.Scope != string(scope) {
			return nil, repository.ErrRoleNotFound
		}
		return role, nil
	}
	slug := string(legacy)
	if slug == "" {
		slug = defaultSlug
	}
	role, err := roles.GetRoleByScopeAndSlug(ctx, string(scope), slug)
	if err != nil {
		return nil, err
	}
	if role == nil {
		return nil, repository.ErrRoleNotFound
	}
	return role, nil
}
