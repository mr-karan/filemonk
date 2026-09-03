package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestTeamAccessReachesProjects covers the point of teams: somebody added to a
// team gets that team's projects, without being added to each one by hand.
//
// Driven through the router rather than the repository, because "can act on
// the project" is a question about the middleware that loads it — a role
// resolved correctly in a repository that no request path consults would look
// exactly like this passing.
func TestTeamAccessReachesProjects(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("team-owner@test.com", "Owner", false)
	member := env.CreateUser("team-member@test.com", "Team Member", false)

	project := env.CreateProject(owner, "Team Project", "team-project")
	team := env.CreateGroup(owner, "Engineering")
	env.AddGroupMember(team.ID, member.ID)

	token := env.GetToken(member)

	t.Run("no team access means no project", func(t *testing.T) {
		rr := env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug, nil, token)
		if rr.Code != http.StatusForbidden {
			t.Errorf("GET returned %d, want 403 — this user reaches the project through "+
				"nothing at all", rr.Code)
		}
	})

	if err := env.TeamRepo.GrantAccess(ctx, team.ID, project.ID, model.RoleEditor); err != nil {
		t.Fatalf("failed to grant team access: %v", err)
	}

	t.Run("a team editor can read the project without a membership row", func(t *testing.T) {
		if m, err := env.MemberRepo.Get(ctx, project.ID, member.ID); err != nil {
			t.Fatalf("failed to check membership: %v", err)
		} else if m != nil {
			t.Fatal("the test needs this user to have no direct membership")
		}

		rr := env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug, nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET returned %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("and can act with the role the team confers", func(t *testing.T) {
		root := env.GetRootFolder(project)

		rr := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/folders",
			map[string]interface{}{"name": "from-the-team", "parent_id": root.ID}, token)

		if rr.Code != http.StatusCreated {
			t.Errorf("POST returned %d, want 201 — editor access through a team has to "+
				"work like editor access: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("the project appears in the member's own listing", func(t *testing.T) {
		projects, total, err := env.ProjectRepo.ListByUser(ctx, member.ID, 50, 0)
		if err != nil {
			t.Fatalf("failed to list projects: %v", err)
		}
		if total != 1 || len(projects) != 1 || projects[0].ID != project.ID {
			t.Errorf("listing returned %d projects (total %d), want the team's one — a "+
				"project you can open but cannot find is not much use", len(projects), total)
		}
	})

	t.Run("removing the team's access removes the project", func(t *testing.T) {
		if err := env.TeamRepo.RevokeAccess(ctx, team.ID, project.ID); err != nil {
			t.Fatalf("failed to revoke: %v", err)
		}

		rr := env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug, nil, token)
		if rr.Code != http.StatusForbidden {
			t.Errorf("GET returned %d, want 403 after the team lost access", rr.Code)
		}
	})
}

// TestShareGrantConfersNoProjectRole is the important one.
//
// A share grant is scoped to one file or one folder. Folding grants into the
// project role — which the first draft of the design did — turns a grant on a
// single folder into that role across the whole project: every other folder,
// the member list, the audit log, project deletion. The escalation is silent,
// because the grantee was legitimately given *something*.
//
// If someone ever adds share_grants to the union in
// MemberRepository.GetUserRole, every subtest below fails.
func TestShareGrantConfersNoProjectRole(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("grant-owner@test.com", "Owner", false)
	grantee := env.CreateUser("grantee@test.com", "Grantee", false)

	project := env.CreateProject(owner, "Grant Project", "grant-project")
	root := env.GetRootFolder(project)
	shared := env.CreateFolder(project, owner, "shared", &root.ID)
	private := env.CreateFolder(project, owner, "private", &root.ID)

	env.CreateFile(private, owner, "secret.txt", []byte("not for the grantee"))

	// An editor grant on one folder — the strongest thing a grant may confer.
	grant := &model.ShareGrant{
		ProjectID:    project.ID,
		ResourceType: model.ResourceTypeFolder,
		ResourceID:   shared.ID,
		SubjectType:  model.ShareSubjectUser,
		SubjectID:    grantee.ID,
		Role:         model.RoleEditor,
		CreatedBy:    owner.ID,
	}
	if err := env.ShareGrantRepo.Create(ctx, grant); err != nil {
		t.Fatalf("failed to create grant: %v", err)
	}

	token := env.GetToken(grantee)

	t.Run("the grant confers no project role at all", func(t *testing.T) {
		role, ok, err := env.MemberRepo.GetUserRole(ctx, project.ID, grantee.ID)
		if err != nil {
			t.Fatalf("failed to resolve role: %v", err)
		}
		if ok {
			t.Errorf("the grantee resolved to project role %q — a grant on one folder "+
				"has become a role over the entire project", role)
		}
	})

	t.Run("the project itself is refused", func(t *testing.T) {
		rr := env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug, nil, token)
		if rr.Code != http.StatusForbidden {
			t.Errorf("GET project returned %d, want 403", rr.Code)
		}
	})

	t.Run("a folder the grant does not cover stays unreachable", func(t *testing.T) {
		rr := env.Request(http.MethodGet,
			"/api/v1/projects/"+project.Slug+"/folders/"+private.ID.String(), nil, token)
		if rr.Code != http.StatusForbidden {
			t.Errorf("GET a sibling folder returned %d, want 403 — an editor grant on "+
				"/shared must not open /private", rr.Code)
		}
	})

	t.Run("writing anywhere in the project is refused", func(t *testing.T) {
		rr := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/folders",
			map[string]interface{}{"name": "escalated", "parent_id": private.ID}, token)
		if rr.Code != http.StatusForbidden {
			t.Errorf("POST folder returned %d, want 403", rr.Code)
		}
	})

	t.Run("the member list is refused", func(t *testing.T) {
		rr := env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug+"/members", nil, token)
		if rr.Code != http.StatusForbidden {
			t.Errorf("GET members returned %d, want 403", rr.Code)
		}
	})

	t.Run("the project does not appear in their listing", func(t *testing.T) {
		projects, total, err := env.ProjectRepo.ListByUser(ctx, grantee.ID, 50, 0)
		if err != nil {
			t.Fatalf("failed to list projects: %v", err)
		}
		if total != 0 || len(projects) != 0 {
			t.Errorf("a grant on one folder put the whole project in the grantee's list "+
				"(%d entries)", len(projects))
		}
	})

	// And the access they were actually given still works. A test that only
	// asserted refusals would pass just as well with grants broken entirely.
	t.Run("the shared folder itself still works", func(t *testing.T) {
		rr := env.Request(http.MethodGet, "/api/v1/shared/folders/"+shared.ID.String(), nil, token)
		if rr.Code != http.StatusOK {
			t.Errorf("GET the shared folder returned %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
}

// TestGroupSharesStillWorkWithoutTeamAccess separates the two things a group
// now does. Being a share-grant subject is not being a team with project
// access, and adding the second must not have quietly implied the first.
func TestGroupSharesStillWorkWithoutTeamAccess(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("gs-owner@test.com", "Owner", false)
	member := env.CreateUser("gs-member@test.com", "Member", false)

	project := env.CreateProject(owner, "Group Share", "group-share")
	root := env.GetRootFolder(project)
	shared := env.CreateFolder(project, owner, "drop", &root.ID)

	team := env.CreateGroup(owner, "Contractors")
	env.AddGroupMember(team.ID, member.ID)

	grant := &model.ShareGrant{
		ProjectID:    project.ID,
		ResourceType: model.ResourceTypeFolder,
		ResourceID:   shared.ID,
		SubjectType:  model.ShareSubjectGroup,
		SubjectID:    team.ID,
		Role:         model.RoleEditor,
		CreatedBy:    owner.ID,
	}
	if err := env.ShareGrantRepo.Create(ctx, grant); err != nil {
		t.Fatalf("failed to create grant: %v", err)
	}

	if _, ok, err := env.MemberRepo.GetUserRole(ctx, project.ID, member.ID); err != nil {
		t.Fatalf("failed to resolve role: %v", err)
	} else if ok {
		t.Error("a grant to a group made its members project members — the group has " +
			"no team access to this project at all")
	}

	token := env.GetToken(member)
	rr := env.Request(http.MethodGet, "/api/v1/shared/folders/"+shared.ID.String(), nil, token)
	if rr.Code != http.StatusOK {
		t.Errorf("the group's grant stopped working: %d %s", rr.Code, rr.Body.String())
	}
}

// TestProjectRoleTakesTheStrongestSource checks the other direction: two ways
// in must combine to the stronger, not to whichever the query happened to
// return. A direct viewer in a team of editors is an editor.
func TestProjectRoleTakesTheStrongestSource(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("strongest-owner@test.com", "Owner", false)
	user := env.CreateUser("strongest@test.com", "User", false)

	project := env.CreateProject(owner, "Strongest", "strongest")
	env.AddMember(project.ID, user.ID, model.RoleViewer)

	team := env.CreateGroup(owner, "Editors")
	env.AddGroupMember(team.ID, user.ID)
	if err := env.TeamRepo.GrantAccess(ctx, team.ID, project.ID, model.RoleEditor); err != nil {
		t.Fatalf("failed to grant team access: %v", err)
	}

	role, ok, err := env.MemberRepo.GetUserRole(ctx, project.ID, user.ID)
	if err != nil || !ok {
		t.Fatalf("failed to resolve role: %v (found: %v)", err, ok)
	}
	if role != model.RoleEditor {
		t.Errorf("role = %q, want editor — the two sources have to be ranked against "+
			"each other, not taken in row order", role)
	}

	// And the weaker direction: an admin member in a viewer team stays admin.
	admin := env.CreateUser("strongest-admin@test.com", "Admin", false)
	env.AddMember(project.ID, admin.ID, model.RoleAdmin)
	env.AddGroupMember(team.ID, admin.ID)

	viewers := env.CreateGroup(owner, "Viewers")
	env.AddGroupMember(viewers.ID, admin.ID)
	if err := env.TeamRepo.GrantAccess(ctx, viewers.ID, project.ID, model.RoleViewer); err != nil {
		t.Fatalf("failed to grant team access: %v", err)
	}

	role, ok, err = env.MemberRepo.GetUserRole(ctx, project.ID, admin.ID)
	if err != nil || !ok {
		t.Fatalf("failed to resolve role: %v (found: %v)", err, ok)
	}
	if role != model.RoleAdmin {
		t.Errorf("role = %q, want admin — a weaker team must not demote a member", role)
	}
}

// TestMostRestrictiveLimitWins covers the inversion the review caught.
//
// The first draft resolved limits most-permissively where two teams disagreed.
// That makes every limit optional: anybody told they are over quota need only
// be added to a second group. The rule is the other way round, and this is what
// holds it there.
func TestMostRestrictiveLimitWins(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("limits-owner@test.com", "Owner", false)
	project := env.CreateProject(owner, "Limits", "limits")

	generous := env.CreateGroup(owner, "Generous")
	stingy := env.CreateGroup(owner, "Stingy")

	setGroupLimits(t, env, generous.ID, 100<<30, 5<<30, 90)
	setGroupLimits(t, env, stingy.ID, 1<<30, 1<<20, 7)

	// The generous team owns it; the stingy one merely has access.
	if err := env.TeamRepo.SetOwnerGroup(ctx, project.ID, &generous.ID); err != nil {
		t.Fatalf("failed to set owner: %v", err)
	}
	if err := env.TeamRepo.GrantAccess(ctx, stingy.ID, project.ID, model.RoleEditor); err != nil {
		t.Fatalf("failed to grant access: %v", err)
	}

	limits, err := env.ProjectRepo.ResolveLimits(ctx, project.ID)
	if err != nil {
		t.Fatalf("failed to resolve limits: %v", err)
	}

	if limits.StorageQuotaBytes == nil || *limits.StorageQuotaBytes != 1<<30 {
		t.Errorf("quota = %v, want the stingy team's 1 GiB — resolving to the most "+
			"permissive limit lets anyone escape a quota by joining a second group",
			deref(limits.StorageQuotaBytes))
	}
	if limits.MaxFileSizeBytes == nil || *limits.MaxFileSizeBytes != 1<<20 {
		t.Errorf("max file size = %v, want 1 MiB", deref(limits.MaxFileSizeBytes))
	}
	if limits.DefaultTTLDays == nil || *limits.DefaultTTLDays != 7 {
		t.Errorf("ttl = %v, want 7 days", limits.DefaultTTLDays)
	}

	t.Run("a project override beats every team", func(t *testing.T) {
		var override int64 = 512 << 20
		project.StorageQuotaBytes = &override
		if err := env.ProjectRepo.Update(ctx, project); err != nil {
			t.Fatalf("failed to set the project override: %v", err)
		}

		limits, err := env.ProjectRepo.ResolveLimits(ctx, project.ID)
		if err != nil {
			t.Fatalf("failed to resolve limits: %v", err)
		}
		if limits.StorageQuotaBytes == nil || *limits.StorageQuotaBytes != override {
			t.Errorf("quota = %v, want the project's own %d", deref(limits.StorageQuotaBytes), override)
		}
	})

	t.Run("a team that sets nothing does not loosen anything", func(t *testing.T) {
		silent := env.CreateGroup(owner, "Silent")
		if err := env.TeamRepo.GrantAccess(ctx, silent.ID, project.ID, model.RoleViewer); err != nil {
			t.Fatalf("failed to grant access: %v", err)
		}

		limits, err := env.ProjectRepo.ResolveLimits(ctx, project.ID)
		if err != nil {
			t.Fatalf("failed to resolve limits: %v", err)
		}
		if limits.MaxFileSizeBytes == nil || *limits.MaxFileSizeBytes != 1<<20 {
			t.Errorf("max file size = %v after adding a team with no limits, want 1 MiB "+
				"— a NULL is a team declining to decide, not a team saying unlimited",
				deref(limits.MaxFileSizeBytes))
		}
	})
}

// TestTeamQuotaHoldsUnderConcurrency mirrors TestQuotaHoldsUnderConcurrency for
// a limit that comes from a team rather than from the project row.
//
// The lock is on the project. If the effective quota were read before the
// transaction — from a cache, or from a value the handler already had — the
// lock would be serializing writers around a number none of them had checked
// under it, and the count below would exceed three.
func TestTeamQuotaHoldsUnderConcurrency(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("teamquota@test.com", "Owner", true)
	project := env.CreateProject(owner, "Team Quota", "team-quota")
	root := env.GetRootFolder(project)

	const (
		quota    = int64(300)
		fileSize = int64(100)
		writers  = 12
	)

	// Room for exactly three files, and the project itself sets no quota at all.
	team := env.CreateGroup(owner, "Budget")
	setGroupLimits(t, env, team.ID, quota, 0, 0)
	if err := env.TeamRepo.SetOwnerGroup(ctx, project.ID, &team.ID); err != nil {
		t.Fatalf("failed to set owner: %v", err)
	}

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int
		refused  int
	)

	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			file := &model.File{
				FolderID:   root.ID,
				Name:       fmt.Sprintf("team-racer-%d.bin", i),
				SizeBytes:  fileSize,
				MimeType:   "application/octet-stream",
				StorageKey: fmt.Sprintf("teamquota/racer-%d.bin", i),
				Metadata:   model.JSONB{},
				UploadedBy: owner.ID,
			}

			err := env.ProjectRepo.CreateFileWithinQuota(ctx, project.ID, file, env.FileRepo)

			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				accepted++
			case errors.Is(err, repository.ErrQuotaExceeded):
				refused++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if accepted != 3 {
		t.Errorf("accepted %d files, want exactly 3 (%d refused) — a team quota is only "+
			"a quota if it is resolved under the same lock as the usage sum",
			accepted, refused)
	}

	used, err := env.ProjectRepo.GetStorageUsed(ctx, project.ID)
	if err != nil {
		t.Fatalf("failed to read storage used: %v", err)
	}
	if used > quota {
		t.Errorf("stored %d bytes against a %d byte team quota", used, quota)
	}
}

// TestTeamQuotaAppliesToAWriteSurface drives a real upload, because a quota
// enforced only where a repository test calls it is a quota enforced nowhere a
// user can reach.
func TestTeamQuotaAppliesToAWriteSurface(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("teamquota-http@test.com", "Owner", true)
	project := env.CreateProject(owner, "Team Quota HTTP", "team-quota-http")
	root := env.GetRootFolder(project)

	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil)
	if err != nil {
		t.Fatalf("failed to create a token: %v", err)
	}

	team := env.CreateGroup(owner, "Tight")
	setGroupLimits(t, env, team.ID, 64, 0, 0)
	if err := env.TeamRepo.SetOwnerGroup(ctx, project.ID, &team.ID); err != nil {
		t.Fatalf("failed to set owner: %v", err)
	}

	env.CreateFile(root, owner, "filler.bin", bytes.Repeat([]byte("x"), 64))

	body := bytes.NewReader(bytes.Repeat([]byte("y"), 1024))
	req := httptest.NewRequest(http.MethodPut, "/dav/"+project.Slug+"/over-quota.bin", body)
	req.SetBasicAuth(owner.Email, pat)
	req.ContentLength = 1024

	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusInsufficientStorage {
		t.Errorf("PUT returned %d, want 507 — the team's quota did not reach the "+
			"write path", rr.Code)
	}
}

// TestDeletingATeamThatOwnsProjects covers the RESTRICT on owner_group_id.
//
// A many-to-many table would have made this deletable, and the projects would
// have been left with no team behind them and nobody aware of it. Ownership is
// where limits and accountability come from, so losing it has to be a decision.
func TestDeletingATeamThatOwnsProjects(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	admin := env.CreateUser("delete-team-admin@test.com", "Admin", true)
	project := env.CreateProject(admin, "Owned", "owned-project")

	team := env.CreateGroup(admin, "Owners")
	other := env.CreateGroup(admin, "Others")
	if err := env.TeamRepo.SetOwnerGroup(ctx, project.ID, &team.ID); err != nil {
		t.Fatalf("failed to set owner: %v", err)
	}

	token := env.GetToken(admin)

	t.Run("the API refuses with a reason", func(t *testing.T) {
		rr := env.Request(http.MethodDelete, "/api/v1/groups/"+team.ID.String(), nil, token)
		if rr.Code != http.StatusConflict {
			t.Fatalf("DELETE returned %d, want 409: %s", rr.Code, rr.Body.String())
		}

		got, err := env.GroupRepo.GetByID(ctx, team.ID)
		if err != nil || got == nil {
			t.Error("the team was deleted anyway")
		}
	})

	t.Run("a team with only access is deletable", func(t *testing.T) {
		if err := env.TeamRepo.GrantAccess(ctx, other.ID, project.ID, model.RoleEditor); err != nil {
			t.Fatalf("failed to grant access: %v", err)
		}

		rr := env.Request(http.MethodDelete, "/api/v1/groups/"+other.ID.String(), nil, token)
		if rr.Code != http.StatusNoContent {
			t.Errorf("DELETE returned %d, want 204 — losing access is not losing the "+
				"project, so that side cascades: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("transferring the projects makes it deletable", func(t *testing.T) {
		if err := env.TeamRepo.SetOwnerGroup(ctx, project.ID, nil); err != nil {
			t.Fatalf("failed to clear the owner: %v", err)
		}

		rr := env.Request(http.MethodDelete, "/api/v1/groups/"+team.ID.String(), nil, token)
		if rr.Code != http.StatusNoContent {
			t.Errorf("DELETE returned %d, want 204: %s", rr.Code, rr.Body.String())
		}
	})
}

// TestDeletingTheCreatorOfAProject covers the other half: created_by_user_id is
// attribution, so it is SET NULL. RESTRICT there would make an employee
// undeletable because they once made a project, which is a lifecycle problem
// nobody would connect to a project they have forgotten about.
func TestDeletingTheCreatorOfAProject(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	admin := env.CreateUser("creator-admin@test.com", "Admin", true)
	creator := env.CreateUser("creator@test.com", "Creator", false)

	// Through the API, so the handler is what records the attribution.
	rr := env.Request(http.MethodPost, "/api/v1/projects",
		map[string]interface{}{"name": "Made By Someone", "slug": "made-by-someone"},
		env.GetToken(creator))
	if rr.Code != http.StatusCreated {
		t.Fatalf("failed to create project: %d %s", rr.Code, rr.Body.String())
	}

	project, err := env.ProjectRepo.GetBySlug(ctx, "made-by-someone")
	if err != nil || project == nil {
		t.Fatalf("failed to read project back: %v", err)
	}
	if project.CreatedByUserID == nil || *project.CreatedByUserID != creator.ID {
		t.Fatalf("created_by_user_id = %v, want the creator", project.CreatedByUserID)
	}

	// Transfer the operational owner and folder creator so this test isolates
	// created_by_user_id. The deleted account row keeps that attribution
	// without blocking deletion.
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE projects SET owner_id = $2 WHERE id = $1`, project.ID, admin.ID,
	); err != nil {
		t.Fatalf("failed to transfer the project: %v", err)
	}
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE folders SET created_by = $2 WHERE project_id = $1`, project.ID, admin.ID,
	); err != nil {
		t.Fatalf("failed to transfer the folders: %v", err)
	}

	if rr := env.Request(http.MethodDelete, "/api/v1/users/"+creator.ID.String(), nil,
		env.GetToken(admin)); rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE user returned %d, want 204 — an employee who once made a "+
			"project must still be deletable: %s", rr.Code, rr.Body.String())
	}

	after, err := env.ProjectRepo.GetBySlug(ctx, "made-by-someone")
	if err != nil || after == nil {
		t.Fatalf("the project went with the user: %v", err)
	}
	if after.CreatedByUserID == nil || *after.CreatedByUserID != creator.ID {
		t.Errorf("created_by_user_id = %v, want deleted creator %s",
			after.CreatedByUserID, creator.ID)
	}
}

// setGroupLimits writes a team's limits. Zero means "leave this one unset",
// which is how the column reads a NULL: the team declines to decide.
func setGroupLimits(t *testing.T, env *testutil.TestEnv, groupID uuid.UUID, quota, maxFile int64, ttlDays int) {
	t.Helper()

	group, err := env.GroupRepo.GetByID(context.Background(), groupID)
	if err != nil || group == nil {
		t.Fatalf("failed to read group: %v", err)
	}

	if quota > 0 {
		group.StorageQuotaBytes = &quota
	}
	if maxFile > 0 {
		group.MaxFileSizeBytes = &maxFile
	}
	if ttlDays > 0 {
		group.DefaultTTLDays = &ttlDays
	}

	if err := env.GroupRepo.Update(context.Background(), group); err != nil {
		t.Fatalf("failed to set group limits: %v", err)
	}
}

func deref(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}
