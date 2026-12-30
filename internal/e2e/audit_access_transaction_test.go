package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestAccessChangesCommitTheirEvent(t *testing.T) {
	testChangesCommitTheirEvent(t, accessChanges)
}

func TestAccessChangesFailWithoutTheirEvent(t *testing.T) {
	testChangesFailWithoutTheirEvent(t, accessChanges)
}

// accessChanges are the ways to change projects, members, roles, share links and grants.
func accessChanges(t *testing.T, env *testutil.TestEnv) []auditedChange {
	t.Helper()
	owner := env.CreateUser("access-owner@test.com", "Owner", false)
	admin := env.CreateUser("access-admin@test.com", "Admin", true)
	project := env.CreateProject(owner, "Access changes", "access-changes")
	root := env.GetRootFolder(project)
	ownerToken, adminToken := env.GetToken(owner), env.GetToken(admin)
	const projects, roles = "/api/v1/projects", "/api/v1/admin/roles"
	base := projects + "/" + project.Slug

	names := 0
	name := func(prefix string) string {
		names++
		return fmt.Sprintf("%s-%d", prefix, names)
	}
	newUser := func() *model.User {
		return env.CreateUser(name("user")+"@test.com", "User", false)
	}
	newMember := func(role model.Role) *model.User {
		user := newUser()
		env.AddMember(project.ID, user.ID, role)
		return user
	}
	role := func(permissions ...string) map[string]any {
		return map[string]any{"slug": name("role"), "scope": "project", "display_name": "Role", "permissions": permissions}
	}
	grant := func(role string, users ...*model.User) map[string]any {
		subjects := make([]map[string]any, 0, len(users))
		for _, user := range users {
			subjects = append(subjects, map[string]any{"type": "user", "id": user.ID})
		}
		return map[string]any{"resource_type": "folder", "resource_id": root.ID, "role": role, "subjects": subjects}
	}
	newGrant := func(t *testing.T, user *model.User) *model.ShareGrant {
		grant := &model.ShareGrant{
			ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: root.ID,
			SubjectType: model.ShareSubjectUser, SubjectID: user.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
		}
		if err := env.CreateShareGrant(t.Context(), grant); err != nil {
			t.Fatal(err)
		}
		return grant
	}

	return []auditedChange{
		{"create a project", []model.AuditAction{model.AuditProjectCreate}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodPost, projects, map[string]any{"name": name("created")})
		}},
		{"change project settings", []model.AuditAction{model.AuditProjectUpdate}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodPatch, base, map[string]any{"name": name("renamed"), "default_ttl_days": 5})
		}},
		{"change a project quota", []model.AuditAction{model.AuditProjectUpdate}, func(t *testing.T) *http.Request {
			return auditedRequest(t, adminToken, http.MethodPatch, base, map[string]any{"storage_quota_bytes": 1 << 30})
		}},
		{"delete a project", []model.AuditAction{model.AuditProjectDelete}, func(t *testing.T) *http.Request {
			deleted := env.CreateProject(owner, "Deleted", name("deleted"))
			env.CreateFile(env.GetRootFolder(deleted), owner, "inside.txt", []byte("inside"))
			return auditedRequest(t, ownerToken, http.MethodDelete, projects+"/"+deleted.Slug, nil)
		}},
		{"add a member", []model.AuditAction{model.AuditMemberAdd}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodPost, base+"/members", map[string]any{"email": newUser().Email, "role": "viewer"})
		}},
		{"lower a member's role", []model.AuditAction{model.AuditMemberUpdate}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodPatch, base+"/members/"+newMember(model.RoleEditor).ID.String(), map[string]any{"role": "viewer"})
		}},
		{"remove a member", []model.AuditAction{model.AuditMemberRemove}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodDelete, base+"/members/"+newMember(model.RoleEditor).ID.String(), nil)
		}},
		{"create a role", []model.AuditAction{model.AuditRoleCreate}, func(t *testing.T) *http.Request {
			return auditedRequest(t, adminToken, http.MethodPost, roles, role("project.read", "file.read"))
		}},
		{"take a permission from a role", []model.AuditAction{model.AuditRoleUpdate}, func(t *testing.T) *http.Request {
			created := createRole(t, env, adminToken, role("project.read", "file.read"))
			return auditedRequest(t, adminToken, http.MethodPatch, roles+"/"+created.ID.String(), map[string]any{"permissions": []string{"project.read"}})
		}},
		{"delete a role", []model.AuditAction{model.AuditRoleDelete}, func(t *testing.T) *http.Request {
			created := createRole(t, env, adminToken, role("project.read"))
			return auditedRequest(t, adminToken, http.MethodDelete, roles+"/"+created.ID.String(), nil)
		}},
		{"create a share link", []model.AuditAction{model.AuditShareCreate}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodPost, base+"/share-links", map[string]any{"resource_type": "folder", "resource_id": root.ID})
		}},
		{"revoke a share link", []model.AuditAction{model.AuditShareRevoke}, func(t *testing.T) *http.Request {
			res := env.Request(http.MethodPost, base+"/share-links", map[string]any{"resource_type": "folder", "resource_id": root.ID}, ownerToken)
			env.AssertStatus(res, http.StatusCreated)
			var link struct{ Data model.ShareLink }
			if err := json.Unmarshal(res.Body.Bytes(), &link); err != nil {
				t.Fatal(err)
			}
			return auditedRequest(t, ownerToken, http.MethodDelete, base+"/share-links/"+link.Data.ID.String(), nil)
		}},
		{"share with two people", []model.AuditAction{model.AuditShareGrant}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodPost, base+"/shares", grant("viewer", newUser(), newUser()))
		}},
		{"lower the role of a grant", []model.AuditAction{model.AuditShareGrant}, func(t *testing.T) *http.Request {
			user := newUser()
			newGrant(t, user)
			return auditedRequest(t, ownerToken, http.MethodPost, base+"/shares", grant("viewer", user))
		}},
		{"revoke a grant", []model.AuditAction{model.AuditShareRevoke}, func(t *testing.T) *http.Request {
			return auditedRequest(t, ownerToken, http.MethodDelete, base+"/shares/"+newGrant(t, newUser()).ID.String(), nil)
		}},
	}
}

// The event is written after the project row is gone, so it must not take the
// project's name from there.
func TestProjectDeletionEventNamesTheProject(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	env.AuditService.Stop()
	owner := env.CreateUser("deletion-event@test.com", "Owner", false)
	project := env.CreateProject(owner, "Deleted project", "deletion-event")

	env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/projects/"+project.Slug, nil, env.GetToken(owner)), http.StatusNoContent)
	if left, err := env.ProjectRepo.GetByID(t.Context(), project.ID); err != nil || left != nil {
		t.Fatalf("deleted project = %+v, %v", left, err)
	}
	var projectID, resourceID, userID uuid.UUID
	var projectLabel, actorLabel string
	if err := env.DB.Pool.QueryRow(t.Context(), `
		SELECT project_id, resource_id, user_id, project_label, actor_label FROM audit_logs WHERE action = $1`,
		model.AuditProjectDelete).Scan(&projectID, &resourceID, &userID, &projectLabel, &actorLabel); err != nil {
		t.Fatal(err)
	}
	if projectID != project.ID || resourceID != project.ID || userID != owner.ID || projectLabel != project.Name || actorLabel != owner.Email {
		t.Errorf("event names project %s %q, resource %s and actor %s %q", projectID, projectLabel, resourceID, userID, actorLabel)
	}
}
