package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

const teamPrefix = "team:"

// Access is one person or team that an item is shared with.
type Access struct {
	With string `json:"with" jsonschema:"email address, or team: and the name of a team"`
	Role string `json:"role"`
}

type shareIn struct {
	ID   string   `json:"id" jsonschema:"file or folder to share"`
	With []string `json:"with" jsonschema:"email addresses of people with an account, or team: and a team name, such as team:Design"`
	Role string   `json:"role,omitempty" jsonschema:"viewer (read), uploader (also add files) or editor (also change files); viewer unless set"`
}

type unshareIn struct {
	ID   string   `json:"id" jsonschema:"file or folder"`
	With []string `json:"with" jsonschema:"email addresses, or team: and a team name"`
}

type shareOut struct {
	Item       Entry    `json:"item"`
	SharedWith []Access `json:"shared_with" jsonschema:"everyone this item is now shared with"`
}

const maxSubjects = 50

func (s *session) shareable(ctx context.Context, id string, with []string) (*place, error) {
	at, err := s.open(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(with) == 0 {
		return nil, refuse("Name at least one person or team.")
	}
	if len(with) > maxSubjects {
		return nil, refuse(fmt.Sprintf("Name at most %d people and teams at once.", maxSubjects))
	}
	return at, s.Authorizer.Require(ctx, s.principal(), authorization.ActionShareManage, authorization.ProjectResource(at.project.ID))
}

func (s *session) share(ctx context.Context, in shareIn) (shareOut, error) {
	at, err := s.shareable(ctx, in.ID, in.With)
	if err != nil {
		return shareOut{}, err
	}
	if !at.isFile() && at.Folder.ParentID == nil {
		return shareOut{}, refuse("A whole project cannot be shared. Share a folder or file in it.")
	}
	subjects := make([]service.GrantSubject, 0, len(in.With))
	for _, name := range in.With {
		subject, err := s.subject(ctx, name)
		if err != nil {
			return shareOut{}, err
		}
		subjects = append(subjects, subject)
	}
	kind, id := at.resource()
	if _, err := s.Grants.Create(ctx, s.user, at.actor.Facts, at.project, service.GrantRequest{
		ResourceType: kind, ResourceID: id, Role: model.Role(strings.ToLower(strings.TrimSpace(in.Role))), Subjects: subjects,
	}); err != nil {
		return shareOut{}, err
	}
	return s.shared(ctx, at)
}

func (s *session) subject(ctx context.Context, raw string) (service.GrantSubject, error) {
	name := strings.TrimSpace(raw)
	if team, ok := strings.CutPrefix(name, teamPrefix); ok {
		team = strings.TrimSpace(team)
		groups, _, err := s.Grants.Groups.List(ctx, team, 100, 0)
		if err != nil {
			return service.GrantSubject{}, err
		}
		for _, group := range groups {
			if strings.EqualFold(group.Name, team) {
				return service.GrantSubject{Type: model.ShareSubjectGroup, ID: group.ID}, nil
			}
		}
		return service.GrantSubject{}, refuse(fmt.Sprintf("There is no team named %q.", team))
	}
	user, err := s.Grants.Users.GetByEmail(ctx, name)
	if err != nil {
		return service.GrantSubject{}, err
	}
	if user == nil {
		return service.GrantSubject{}, refuse(fmt.Sprintf("Nobody on this server has the address %q. Only people with an account can get access.", name))
	}
	return service.GrantSubject{Type: model.ShareSubjectUser, ID: user.ID}, nil
}

func (s *session) unshare(ctx context.Context, in unshareIn) (shareOut, error) {
	at, err := s.shareable(ctx, in.ID, in.With)
	if err != nil {
		return shareOut{}, err
	}
	grants, labels, err := s.grants(ctx, at)
	if err != nil {
		return shareOut{}, err
	}
	var revoke []uuid.UUID
	for _, raw := range in.With {
		name, found := strings.TrimSpace(raw), false
		if team, ok := strings.CutPrefix(name, teamPrefix); ok {
			name = teamPrefix + strings.TrimSpace(team)
		}
		for i, grant := range grants {
			if !strings.EqualFold(labels[i], name) {
				continue
			}
			found = true
			if !slices.Contains(revoke, grant.ID) {
				revoke = append(revoke, grant.ID)
			}
		}
		if !found {
			return shareOut{}, refuse(fmt.Sprintf("This item is not shared with %q. Access can also come from the project or a folder above.", name))
		}
	}
	for _, id := range revoke {
		if err := s.Grants.Revoke(ctx, s.user, at.actor.Facts, at.project, id); err != nil {
			return shareOut{}, err
		}
	}
	return s.shared(ctx, at)
}

func (s *session) shared(ctx context.Context, at *place) (shareOut, error) {
	with, err := s.sharedWith(ctx, at)
	if with == nil {
		with = []Access{}
	}
	return shareOut{Item: s.entry(at), SharedWith: with}, err
}

// sharedWith is empty for a user who may not manage sharing.
func (s *session) sharedWith(ctx context.Context, at *place) ([]Access, error) {
	err := s.Authorizer.Require(ctx, s.principal(), authorization.ActionShareManage, authorization.ProjectResource(at.project.ID))
	if authorization.IsDenied(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	grants, labels, err := s.grants(ctx, at)
	var access []Access
	for i, grant := range grants {
		if labels[i] != "" {
			access = append(access, Access{With: labels[i], Role: string(grant.Role)})
		}
	}
	return access, err
}

// grants returns the shares of one item and the name behind each. A deleted
// account or team has no name.
func (s *session) grants(ctx context.Context, at *place) ([]*model.ShareGrant, []string, error) {
	kind, id := at.resource()
	grants, err := s.Grants.Grants.ListByResource(ctx, kind, id)
	if err != nil || len(grants) == 0 {
		return nil, nil, err
	}
	var userIDs, groupIDs []uuid.UUID
	for _, grant := range grants {
		if grant.SubjectType == model.ShareSubjectUser {
			userIDs = append(userIDs, grant.SubjectID)
		} else {
			groupIDs = append(groupIDs, grant.SubjectID)
		}
	}
	users, err := s.Grants.Users.GetByIDs(ctx, userIDs)
	if err != nil {
		return nil, nil, err
	}
	groups, err := s.Grants.Groups.GetByIDs(ctx, groupIDs)
	if err != nil {
		return nil, nil, err
	}
	labels := make([]string, len(grants))
	for i, grant := range grants {
		if user := users[grant.SubjectID]; user != nil {
			labels[i] = user.Email
		} else if group := groups[grant.SubjectID]; group != nil {
			labels[i] = teamPrefix + group.Name
		}
	}
	return grants, labels, nil
}
