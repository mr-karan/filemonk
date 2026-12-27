package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const teamsPath = "/api/v1/groups"

func TestTeamChangesCommitTheirEvent(t *testing.T) {
	testChangesCommitTheirEvent(t, teamChanges)
}

func TestTeamChangesFailWithoutTheirEvent(t *testing.T) {
	testChangesFailWithoutTheirEvent(t, teamChanges)
}

// teamChanges are the ways to change a team, its members and its access to projects.
func teamChanges(t *testing.T, env *testutil.TestEnv) []auditedChange {
	t.Helper()
	admin := env.CreateUser("team-admin@test.com", "Admin", true)
	project := env.CreateProject(admin, "Team changes", "team-changes")
	token := env.GetToken(admin)

	names := 0
	name := func(prefix string) string {
		names++
		return fmt.Sprintf("%s-%d", prefix, names)
	}
	newUser := func() *model.User {
		return env.CreateUser(name("user")+"@test.com", "User", false)
	}
	// newTeam has one member, and access to the project.
	newTeam := func() (path string, team *model.Group, member *model.User) {
		team, member = env.CreateGroup(admin, name("team")), newUser()
		env.AddGroupMember(team.ID, member.ID)
		env.GrantTeamAccess(project.ID, team.ID, model.RoleEditor)
		return teamsPath + "/" + team.ID.String(), team, member
	}

	return []auditedChange{
		{"create a team", []model.AuditAction{"team.create"}, func(t *testing.T) *http.Request {
			return auditedRequest(t, token, http.MethodPost, teamsPath, map[string]any{"name": name("created"), "description": "New"})
		}},
		{"rename a team", []model.AuditAction{"team.update"}, func(t *testing.T) *http.Request {
			path, _, _ := newTeam()
			return auditedRequest(t, token, http.MethodPatch, path, map[string]any{"name": name("renamed")})
		}},
		{"change the limits of a team", []model.AuditAction{"team.update"}, func(t *testing.T) *http.Request {
			path, _, _ := newTeam()
			return auditedRequest(t, token, http.MethodPut, path+"/limits", map[string]any{"storage_quota_bytes": 1 << 30})
		}},
		{"delete a team", []model.AuditAction{"team.delete"}, func(t *testing.T) *http.Request {
			path, _, _ := newTeam()
			return auditedRequest(t, token, http.MethodDelete, path, nil)
		}},
		{"delete a team with a share", []model.AuditAction{model.AuditShareRevoke, "team.delete"}, func(t *testing.T) *http.Request {
			path, team, _ := newTeam()
			if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
				ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: env.GetRootFolder(project).ID,
				SubjectType: model.ShareSubjectGroup, SubjectID: team.ID, Role: model.RoleViewer, CreatedBy: admin.ID,
			}); err != nil {
				t.Fatal(err)
			}
			return auditedRequest(t, token, http.MethodDelete, path, nil)
		}},
		{"add a team member", []model.AuditAction{"team.member.add"}, func(t *testing.T) *http.Request {
			path, _, _ := newTeam()
			return auditedRequest(t, token, http.MethodPost, path+"/members", map[string]any{"user_id": newUser().ID})
		}},
		{"remove a team member", []model.AuditAction{"team.member.remove"}, func(t *testing.T) *http.Request {
			path, _, member := newTeam()
			return auditedRequest(t, token, http.MethodDelete, path+"/members/"+member.ID.String(), nil)
		}},
		{"give a team access", []model.AuditAction{"team.access.grant"}, func(t *testing.T) *http.Request {
			other := env.CreateProject(admin, "Other", name("other"))
			path, _, _ := newTeam()
			return auditedRequest(t, token, http.MethodPost, path+"/projects", map[string]any{"project_id": other.ID, "role": "viewer"})
		}},
		{"lower the role of a team", []model.AuditAction{"team.access.update"}, func(t *testing.T) *http.Request {
			path, _, _ := newTeam()
			return auditedRequest(t, token, http.MethodPost, path+"/projects", map[string]any{"project_id": project.ID, "role": "viewer"})
		}},
		{"remove the access of a team", []model.AuditAction{"team.access.revoke"}, func(t *testing.T) *http.Request {
			path, _, _ := newTeam()
			return auditedRequest(t, token, http.MethodDelete, path+"/projects/"+project.ID.String(), nil)
		}},
		// These two have an event of their own, which names the teams.
		{"replace a person's teams", []model.AuditAction{model.AuditUserGroupsUpdate}, func(t *testing.T) *http.Request {
			_, _, member := newTeam()
			_, team, _ := newTeam()
			return auditedRequest(t, token, http.MethodPut, "/api/v1/users/"+member.ID.String()+"/groups", map[string]any{"group_ids": []uuid.UUID{team.ID}})
		}},
		{"approve an account into a team", []model.AuditAction{model.AuditUserApprove}, func(t *testing.T) *http.Request {
			_, team, _ := newTeam()
			user := newUser()
			if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE users SET deactivated_at = now(), approval_requested_at = now() WHERE id = $1`, user.ID); err != nil {
				t.Fatal(err)
			}
			return auditedRequest(t, token, http.MethodPost, "/api/v1/users/approve", map[string]any{"user_ids": []uuid.UUID{user.ID}, "group_ids": []uuid.UUID{team.ID}})
		}},
	}
}

func TestTeamRequestsThatChangeNothingLeaveNoEvent(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	env.AuditService.Stop()
	admin := env.CreateUser("unchanged-admin@test.com", "Admin", true)
	member := env.CreateUser("unchanged-member@test.com", "Member", false)
	outsider := env.CreateUser("unchanged-outsider@test.com", "Outsider", false)
	project := env.CreateProject(admin, "Unchanged", "unchanged")
	other := env.CreateProject(admin, "Unchanged other", "unchanged-other")
	team := env.CreateGroup(admin, "Unchanged")
	env.AddGroupMember(team.ID, member.ID)
	env.GrantTeamAccess(project.ID, team.ID, model.RoleEditor)
	project.OwnerGroupID = &team.ID
	if err := env.ProjectRepo.Update(t.Context(), project); err != nil {
		t.Fatal(err)
	}

	path, missing := teamsPath+"/"+team.ID.String(), teamsPath+"/"+uuid.NewString()
	adminToken, memberToken := env.GetToken(admin), env.GetToken(member)
	access := map[string]any{"project_id": project.ID, "role": "editor"}
	for _, test := range []struct {
		name, token, method, path string
		body                      any
		want                      int
	}{
		{"remove someone who is not a member", adminToken, http.MethodDelete, path + "/members/" + outsider.ID.String(), nil, http.StatusNoContent},
		{"remove access that the team does not have", adminToken, http.MethodDelete, path + "/projects/" + other.ID.String(), nil, http.StatusNoContent},
		{"remove access of a team that does not exist", adminToken, http.MethodDelete, missing + "/projects/" + project.ID.String(), nil, http.StatusNoContent},
		{"give the role that the team has", adminToken, http.MethodPost, path + "/projects", access, http.StatusNoContent},
		{"delete a team that does not exist", adminToken, http.MethodDelete, missing, nil, http.StatusNoContent},
		{"delete a team that owns a project", adminToken, http.MethodDelete, path, nil, http.StatusConflict},
		{"add a member twice", adminToken, http.MethodPost, path + "/members", map[string]any{"user_id": member.ID}, http.StatusConflict},
		{"create a team with a used name", adminToken, http.MethodPost, teamsPath, map[string]any{"name": team.Name}, http.StatusConflict},
		{"create a team as a member", memberToken, http.MethodPost, teamsPath, map[string]any{"name": "Mine"}, http.StatusForbidden},
		{"rename a team as a member", memberToken, http.MethodPatch, path, map[string]any{"name": "Mine"}, http.StatusForbidden},
		{"change limits as a member", memberToken, http.MethodPut, path + "/limits", map[string]any{}, http.StatusForbidden},
		{"add a member as a member", memberToken, http.MethodPost, path + "/members", map[string]any{"user_id": outsider.ID}, http.StatusForbidden},
		{"remove a member as a member", memberToken, http.MethodDelete, path + "/members/" + member.ID.String(), nil, http.StatusForbidden},
		{"give access as a member", memberToken, http.MethodPost, path + "/projects", access, http.StatusForbidden},
		{"remove access as a member", memberToken, http.MethodDelete, path + "/projects/" + project.ID.String(), nil, http.StatusForbidden},
		{"delete a team as a member", memberToken, http.MethodDelete, path, nil, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			before, known := changeableRows(t, env), auditIDs(t, env)
			env.AssertStatus(env.Request(test.method, test.path, test.body, test.token), test.want)
			if got := changeableRows(t, env); !reflect.DeepEqual(got, before) {
				t.Errorf("the request left\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
			}
			if got := auditActionsSince(t, env, known); len(got) != 0 {
				t.Errorf("events = %v, want none", got)
			}
		})
	}
}

func TestTeamEventsNamePeopleAndRoles(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	env.AuditService.Stop()
	admin := env.CreateUser("details-admin@test.com", "Admin", true)
	person := env.CreateUser("details-person@test.com", "Person", false)
	project := env.CreateProject(admin, "Handbook", "handbook")
	owned := env.CreateProject(admin, "Owned", "owned")
	team := env.CreateGroup(admin, "Writers")
	owned.OwnerGroupID = &team.ID
	if err := env.ProjectRepo.Update(t.Context(), owned); err != nil {
		t.Fatal(err)
	}
	roleID := func(slug string) string {
		role, err := env.AuthorizationRepo.GetRoleByScopeAndSlug(t.Context(), "project", slug)
		if err != nil || role == nil {
			t.Fatalf("role %q = %v, %v", slug, role, err)
		}
		return role.ID.String()
	}
	viewer, editor := roleID("viewer"), roleID("editor")

	path := teamsPath + "/" + team.ID.String()
	personFields := map[string]any{"name": person.Name, "email": person.Email, "team": "Authors", "team_id": team.ID.String(), "project_roles": []any{"Handbook (editor)"}}
	for _, change := range []struct {
		action, method, path string
		body                 any
		resourceType         string
		resourceID           uuid.UUID
		projectID            *uuid.UUID
		want                 map[string]any
	}{
		{"team.update", http.MethodPatch, path, map[string]any{"name": "Authors", "description": "They write"}, "team", team.ID, nil, map[string]any{
			"name": "Authors", "old_name": "Writers", "new_name": "Authors", "old_description": "", "new_description": "They write",
			"old_storage_quota_bytes": nil, "new_storage_quota_bytes": nil, "old_max_file_size_bytes": nil, "new_max_file_size_bytes": nil,
			"old_default_ttl_days": nil, "new_default_ttl_days": nil,
		}},
		{"team.update", http.MethodPut, path + "/limits", map[string]any{"storage_quota_bytes": 5 << 30, "default_ttl_days": 7}, "team", team.ID, nil, map[string]any{
			"name": "Authors", "old_name": "Authors", "new_name": "Authors", "old_description": "They write", "new_description": "They write",
			"old_storage_quota_bytes": nil, "new_storage_quota_bytes": float64(5 << 30), "old_max_file_size_bytes": nil, "new_max_file_size_bytes": nil,
			"old_default_ttl_days": nil, "new_default_ttl_days": float64(7),
		}},
		{"team.access.grant", http.MethodPost, path + "/projects", map[string]any{"project_id": project.ID, "role": "viewer"}, "team", team.ID, &project.ID,
			map[string]any{"name": "Authors", "new_role": "viewer", "new_role_id": viewer}},
		{"team.access.update", http.MethodPost, path + "/projects", map[string]any{"project_id": project.ID, "role": "editor"}, "team", team.ID, &project.ID,
			map[string]any{"name": "Authors", "old_role": "viewer", "old_role_id": viewer, "new_role": "editor", "new_role_id": editor}},
		{"team.member.add", http.MethodPost, path + "/members", map[string]any{"user_id": person.ID}, "member", person.ID, nil, personFields},
		{"team.member.remove", http.MethodDelete, path + "/members/" + person.ID.String(), nil, "member", person.ID, nil, personFields},
		{"team.access.revoke", http.MethodDelete, path + "/projects/" + project.ID.String(), nil, "team", team.ID, &project.ID,
			map[string]any{"name": "Authors", "old_role": "editor", "old_role_id": editor}},
	} {
		assertTeamEvent(t, env, admin, change.action, change.method, change.path, change.body, change.resourceType, change.resourceID, change.projectID, change.want)
	}

	owned.OwnerGroupID = nil
	if err := env.ProjectRepo.Update(t.Context(), owned); err != nil {
		t.Fatal(err)
	}
	env.GrantTeamAccess(project.ID, team.ID, model.RoleViewer)
	assertTeamEvent(t, env, admin, "team.delete", http.MethodDelete, path, nil, "team", team.ID, nil,
		map[string]any{"name": "Authors", "project_roles": []any{"Handbook (viewer)"}})
}

// assertTeamEvent sends a request and compares the one event that it leaves.
func assertTeamEvent(t *testing.T, env *testutil.TestEnv, admin *model.User, action, method, path string, body any, resourceType string, resourceID uuid.UUID, projectID *uuid.UUID, want map[string]any) {
	t.Helper()
	known := auditIDs(t, env)
	if res := env.Request(method, path, body, env.GetToken(admin)); res.Code >= 300 {
		t.Fatalf("%s: status = %d: %s", action, res.Code, res.Body)
	}
	rows, err := env.DB.Pool.Query(t.Context(), `
		SELECT action, resource_type, resource_id, project_id, user_id, actor_label, metadata FROM audit_logs WHERE id <> ALL($1)`, known)
	if err != nil {
		t.Fatal(err)
	}
	type event struct {
		Action, ResourceType string
		ResourceID           uuid.UUID
		ProjectID            *uuid.UUID
		UserID               uuid.UUID
		ActorLabel           string
		Metadata             map[string]any
	}
	got, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[event])
	if err != nil {
		t.Errorf("%s: read its event: %v", action, err)
		return
	}
	for _, key := range []string{"via", "actor_name", "token_id"} {
		delete(got.Metadata, key)
	}
	if expected := (event{action, resourceType, resourceID, projectID, admin.ID, admin.Email, want}); !reflect.DeepEqual(got, expected) {
		t.Errorf("%s: event = %+v, want %+v", action, got, expected)
	}
}

// An event names the role that the change replaced, not one that another
// administrator replaced a moment before.
func TestTeamAccessEventNamesTheReplacedRole(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	admin := env.CreateUser("replaced-role@test.com", "Admin", true)
	project := env.CreateProject(admin, "Replaced role", "replaced-role")
	team := env.CreateGroup(admin, "Replaced role")
	env.GrantTeamAccess(project.ID, team.ID, model.RoleViewer)

	res := requestDuringTransaction(t, env, func(tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), `SELECT 1 FROM groups WHERE id = $1 FOR NO KEY UPDATE`, team.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `
			UPDATE team_project_access SET role_id = (SELECT id FROM rbac_roles WHERE scope = 'project' AND slug = 'admin') WHERE group_id = $1`, team.ID); err != nil {
			t.Fatal(err)
		}
	}, func() *httptest.ResponseRecorder {
		return env.Request(http.MethodPost, teamsPath+"/"+team.ID.String()+"/projects", map[string]any{"project_id": project.ID, "role": "editor"}, env.GetToken(admin))
	}, func(pgx.Tx) {})
	env.AssertStatus(res, http.StatusNoContent)

	entries := listAuditByAction(t, env, "team.access")
	if len(entries) != 1 || entries[0].Metadata["old_role"] != "admin" || entries[0].Metadata["new_role"] != "editor" {
		t.Errorf("events = %+v, want one from admin to editor", entries)
	}
}

func TestAuditPageFiltersTeamEvents(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	admin := env.CreateUser("team-filter@test.com", "Admin", true)
	person := env.CreateUser("team-filter-person@test.com", "Filtered person", false)
	project := env.CreateProject(admin, "Filtered project", "team-filter")
	team := env.CreateGroup(admin, "Filtered team")
	token, path := env.GetToken(admin), teamsPath+"/"+team.ID.String()
	env.AssertStatus(env.Request(http.MethodPut, path+"/limits", map[string]any{"storage_quota_bytes": 5 << 30}, token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodPost, path+"/members", map[string]any{"user_id": person.ID}, token), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodPost, path+"/projects", map[string]any{"project_id": project.ID, "role": "viewer"}, token), http.StatusNoContent)
	if err := env.AuditRepo.Create(t.Context(), &model.AuditLog{Action: string(model.AuditFileUpload), Metadata: model.JSONB{"name": "unrelated.txt"}}); err != nil {
		t.Fatal(err)
	}

	page := workspaceSession(env, "/admin/audit?action=team", token)
	env.AssertStatus(page, http.StatusOK)
	for _, want := range []string{`<option value="team" selected>Team</option>`, "Updated team", "5 GB", "Added team member", person.Email, "Gave team access"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("the team filter is missing %q", want)
		}
	}
	if strings.Contains(page.Body.String(), "unrelated.txt") {
		t.Error("the team filter shows a file event")
	}

	projectPage := workspaceSession(env, "/p/"+project.Slug+"/audit", token)
	env.AssertStatus(projectPage, http.StatusOK)
	if body := projectPage.Body.String(); !strings.Contains(body, "Gave team access") || strings.Contains(body, "Added team member") {
		t.Error("the project's audit log must show the access given to the team, and not the team's members")
	}
}
