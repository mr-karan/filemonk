package middleware

import (
	"context"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// ListAccessibleProjects returns exactly the projects a user can open under
// the same policy EffectiveProjectRole applies below. Keeping discovery and
// authorization together prevents the system-administrator mismatch where a
// project could be opened by URL but was absent from All projects and the
// sidebar.
func ListAccessibleProjects(
	ctx context.Context,
	projects *repository.ProjectRepository,
	user *model.User,
	limit, offset int,
) ([]*model.Project, int, error) {
	if user == nil {
		return nil, 0, nil
	}
	if user.IsAdmin {
		return projects.ListAll(ctx, limit, offset)
	}
	return projects.ListByUser(ctx, user.ID, limit, offset)
}

// EffectiveProjectRole answers "what may this user do in this project", which
// is the database answer plus one policy on top: a site administrator is an
// administrator of every project, whether or not they are a member of it.
//
// The two halves are deliberately separate. repository.MemberRepository.
// GetUserRole reports what the membership and team rows actually say and
// nothing more; the elevation is a decision about who runs the instance, and it
// belongs where policy lives. Both were previously stated at each call site —
// the API's project middleware and the server-rendered pages — spelled
// differently, in the one place that grants the most access of anything in the
// system. Two hand-written copies of "and admins can do anything" is not a rule
// anyone should have to keep in step by hand.
//
// The false return means no access at all; callers turn that into 403.
func EffectiveProjectRole(
	ctx context.Context,
	members *repository.MemberRepository,
	user *model.User,
	projectID uuid.UUID,
) (model.Role, bool, error) {
	if user == nil {
		return "", false, nil
	}

	role, hasAccess, err := members.GetUserRole(ctx, projectID, user.ID)
	if err != nil {
		return "", false, err
	}

	// Only where they have no membership of their own. An admin who is also a
	// member keeps the role they were given, so the audit log records what the
	// project says about them rather than flattening every admin to 'admin'.
	if !hasAccess && user.IsAdmin {
		return model.RoleAdmin, true, nil
	}

	return role, hasAccess, nil
}
