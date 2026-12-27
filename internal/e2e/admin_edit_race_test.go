package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// Each request starts while another administrator's edit of the same row is not
// committed yet, so it reads the values from before that edit.
func TestAdminEditsKeepConcurrentChanges(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	admin := env.CreateUser("edit-race-admin@test.com", "Admin", true)
	token := env.GetToken(admin)

	person := env.CreateUser("edit-race-person@test.com", "Person", true)
	promoted := env.CreateUser("edit-race-promoted@test.com", "Promoted", false)
	bot, err := env.UserRepo.CreateServiceAccount(t.Context(), "Bot", "edit-race-bot@"+repository.ServiceAccountDomain, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE users SET is_admin = TRUE WHERE id = $1`, bot.ID); err != nil {
		t.Fatal(err)
	}
	transferred := env.CreateProject(admin, "Transferred", "edit-race-transferred")
	renamed := env.CreateProject(admin, "Renamed", "edit-race-renamed")
	owner := env.CreateGroup(admin, "Edit race owner")
	limited, named := env.CreateGroup(admin, "Edit race limited"), env.CreateGroup(admin, "Edit race named")

	const users, projects, groups = "/api/v1/users/", "/api/v1/projects/", "/api/v1/groups/"
	for _, test := range []struct {
		name, method, path string
		body               map[string]any
		table              string
		id                 uuid.UUID
		// concurrent is the edit of the other administrator.
		concurrent string
		want       map[string]any
	}{
		{
			"renaming a user does not give back admin rights", http.MethodPatch, users + person.ID.String(), map[string]any{"name": "New name"},
			"users", person.ID, `is_admin = FALSE`, map[string]any{"name": "New name", "is_admin": false},
		},
		{
			"changing admin rights keeps the new name", http.MethodPatch, users + promoted.ID.String(), map[string]any{"is_admin": true},
			"users", promoted.ID, `name = 'New name'`, map[string]any{"name": "New name", "is_admin": true},
		},
		{
			"renaming a service account does not give back admin rights", http.MethodPatch, "/api/v1/service-accounts/" + bot.ID.String(), map[string]any{"name": "New name"},
			"users", bot.ID, `is_admin = FALSE`, map[string]any{"name": "New name", "is_admin": false},
		},
		{
			"renaming a project keeps its new team and limit", http.MethodPatch, projects + transferred.Slug, map[string]any{"name": "New name"},
			"projects", transferred.ID, `description = 'New text', storage_quota_bytes = 1024, owner_group_id = '` + owner.ID.String() + `'`,
			map[string]any{"name": "New name", "description": "New text", "storage_quota_bytes": float64(1024), "owner_group_id": owner.ID.String()},
		},
		{
			"transferring a project keeps its new name", http.MethodPatch, projects + renamed.Slug, map[string]any{"owner_group_id": owner.ID},
			"projects", renamed.ID, `name = 'New name', default_ttl_days = 9`,
			map[string]any{"name": "New name", "default_ttl_days": float64(9), "owner_group_id": owner.ID.String()},
		},
		{
			"renaming a team keeps its new limits", http.MethodPatch, groups + limited.ID.String(), map[string]any{"name": "New name"},
			"groups", limited.ID, `description = 'New text', storage_quota_bytes = 1024, max_file_size_bytes = 512, default_ttl_days = 7`,
			map[string]any{"name": "New name", "description": "New text", "storage_quota_bytes": float64(1024), "max_file_size_bytes": float64(512), "default_ttl_days": float64(7)},
		},
		{
			"limiting a team keeps its new name", http.MethodPut, groups + named.ID.String() + "/limits", map[string]any{"storage_quota_bytes": 2048},
			"groups", named.ID, `name = 'Newer name', description = 'New text'`,
			map[string]any{"name": "Newer name", "description": "New text", "storage_quota_bytes": float64(2048)},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := requestDuringTransaction(t, env, func(tx pgx.Tx) {
				if _, err := tx.Exec(t.Context(), `UPDATE `+test.table+` SET `+test.concurrent+` WHERE id = $1`, test.id); err != nil {
					t.Fatal(err)
				}
			}, func() *httptest.ResponseRecorder {
				return env.Request(test.method, test.path, test.body, token)
			}, func(pgx.Tx) {})
			if res.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", res.Code, res.Body)
			}

			var row map[string]any
			if err := env.DB.Pool.QueryRow(t.Context(), `SELECT to_jsonb(r) FROM `+test.table+` r WHERE id = $1`, test.id).Scan(&row); err != nil {
				t.Fatal(err)
			}
			for column, want := range test.want {
				if got := row[column]; !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v, want %v", column, got, want)
				}
			}
		})
	}
}

// A request names only some settings. The rest can have changed since this
// process loaded them, for example through another replica.
func TestSettingsSaveKeepsSettingsItDoesNotName(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	admin := env.CreateUser("settings-partial@test.com", "Admin", true)
	if err := env.Settings.Save(t.Context(), env.Settings.Get(), admin.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE settings SET value = 'false' WHERE key = 'share_links_enabled'`); err != nil {
		t.Fatal(err)
	}

	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{"trash_retention_days": 5}, env.GetToken(admin)), http.StatusOK)
	if got := env.Settings.Get(); got.ShareLinksEnabled || got.TrashRetentionDays != 5 {
		t.Errorf("share links enabled = %v and trash retention = %d days, want false and 5", got.ShareLinksEnabled, got.TrashRetentionDays)
	}

	// A new value must fit the stored ones, not the ones loaded before.
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE settings SET value = '10' WHERE key = 'max_ttl_days'`); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{"default_ttl_days": 20}, env.GetToken(admin)), http.StatusBadRequest)
}

// The first save finds no rows that it could lock.
func TestFirstSettingsSavesDoNotCollide(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	token := env.GetToken(env.CreateUser("settings-first@test.com", "Admin", true))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	tx, err := env.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Both saves can read the empty table, and wait before their first row.
	if _, err := tx.Exec(ctx, `LOCK TABLE settings IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 2)
	for _, body := range []map[string]any{{"trash_retention_days": 5}, {"share_require_password": true}} {
		go func() { done <- env.Request(http.MethodPut, "/api/v1/admin/settings", body, token) }()
	}
	for waiting := 0; waiting < 2; time.Sleep(10 * time.Millisecond) {
		if err := env.DB.Pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND cardinality(pg_blocking_pids(pid)) > 0`).Scan(&waiting); err != nil {
			t.Fatalf("wait for both saves: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if res := <-done; res.Code != http.StatusOK {
			t.Errorf("save returned %d: %s", res.Code, res.Body)
		}
	}
	if err := env.Settings.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := env.Settings.Get(); got.TrashRetentionDays != 5 || !got.ShareRequirePassword {
		t.Errorf("trash retention = %d days and share password = %v, want 5 and true", got.TrashRetentionDays, got.ShareRequirePassword)
	}
}

func TestDeletingATeamRemovesItsShares(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	env.AuditService.Stop()
	admin := env.CreateUser("team-shares@test.com", "Admin", true)
	project := env.CreateProject(admin, "Shares", "team-shares")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, admin, "Guides", &root.ID)
	file := env.CreateFile(folder, admin, "guide.txt", []byte("guide"))
	team, other := env.CreateGroup(admin, "Readers"), env.CreateGroup(admin, "Other readers")
	share := func(kind model.ResourceType, id uuid.UUID, group *model.Group) *model.ShareGrant {
		t.Helper()
		grant := &model.ShareGrant{
			ProjectID: project.ID, ResourceType: kind, ResourceID: id,
			SubjectType: model.ShareSubjectGroup, SubjectID: group.ID, Role: model.RoleViewer, CreatedBy: admin.ID,
		}
		if err := env.CreateShareGrant(t.Context(), grant); err != nil {
			t.Fatal(err)
		}
		return grant
	}
	folderGrant := share(model.ResourceTypeFolder, folder.ID, team)
	fileGrant := share(model.ResourceTypeFile, file.ID, team)
	kept := share(model.ResourceTypeFolder, folder.ID, other)

	known := auditIDs(t, env)
	env.AssertStatus(env.Request(http.MethodDelete, teamsPath+"/"+team.ID.String(), nil, env.GetToken(admin)), http.StatusNoContent)

	rows, err := env.DB.Pool.Query(t.Context(), `SELECT id FROM share_grants`)
	if err != nil {
		t.Fatal(err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(left, []uuid.UUID{kept.ID}) {
		t.Errorf("shares left = %v, want only %v, which belongs to another team", left, kept.ID)
	}

	want := []model.AuditAction{model.AuditShareRevoke, model.AuditShareRevoke, model.AuditTeamDelete}
	if got := auditActionsSince(t, env, known); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for _, removed := range []struct {
		grant      *model.ShareGrant
		name, path string
	}{
		{folderGrant, folder.Name, folder.Path},
		{fileGrant, file.Name, folder.Path + "/" + file.Name},
	} {
		var projectID uuid.UUID
		var kind string
		var metadata map[string]any
		if err := env.DB.Pool.QueryRow(t.Context(), `
			SELECT project_id, resource_type, metadata FROM audit_logs WHERE action = 'share.revoke' AND resource_id = $1`, removed.grant.ResourceID).Scan(&projectID, &kind, &metadata); err != nil {
			t.Errorf("event of the share of %s: %v", removed.path, err)
			continue
		}
		if projectID != project.ID || kind != string(removed.grant.ResourceType) {
			t.Errorf("event of the share of %s has project %v and type %q", removed.path, projectID, kind)
		}
		for key, value := range map[string]any{
			"grant_id": removed.grant.ID.String(), "subject_type": "group", "subject_id": team.ID.String(),
			"recipients": team.Name, "role": "viewer", "name": removed.name, "path": removed.path,
		} {
			if metadata[key] != value {
				t.Errorf("event of the share of %s has %s = %v, want %v", removed.path, key, metadata[key], value)
			}
		}
	}
}
