package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// auditedEncryptionKey lets the changes store a password for the mail relay.
const auditedEncryptionKey = "0000000000000000000000000000000000000000000="

// auditedChange is one request that changes something and must leave its events.
type auditedChange struct {
	name   string
	events []model.AuditAction
	// prepare creates what the change needs and returns the request.
	prepare func(t *testing.T) *http.Request
}

func auditedChanges(t *testing.T, env *testutil.TestEnv) []auditedChange {
	t.Helper()
	owner := env.CreateUser("audited-owner@test.com", "Owner", false)
	editor := env.CreateUser("audited-editor@test.com", "Editor", false)
	project := env.CreateProject(owner, "Audited changes", "audited-changes")
	root := env.GetRootFolder(project)
	shared := env.CreateFolder(project, owner, "shared", &root.ID)
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: shared.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: editor.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/projects/" + project.Slug
	ownerToken, editorToken, pat := env.GetToken(owner), env.GetToken(editor), davMovePAT(t, env, owner)
	created := env.Request(http.MethodPost, base+"/share-links", map[string]any{
		"resource_type": "folder", "resource_id": root.ID, "allow_upload": true,
	}, ownerToken)
	env.AssertStatus(created, http.StatusCreated)
	var link struct{ Data model.ShareLink }
	if err := json.Unmarshal(created.Body.Bytes(), &link); err != nil {
		t.Fatal(err)
	}

	names := 0
	name := func(prefix string) string {
		names++
		return fmt.Sprintf("%s-%d", prefix, names)
	}
	newFile := func(parent *model.Folder) *model.File {
		return env.CreateFile(parent, owner, name("file")+".txt", []byte("before"))
	}
	newFolder := func(parent *model.Folder) *model.Folder {
		folder := env.CreateFolder(project, owner, name("folder"), &parent.ID)
		env.CreateFile(folder, owner, "inside.txt", []byte("inside"))
		return folder
	}
	api := func(method, path string, body any) *http.Request {
		return auditedRequest(t, ownerToken, method, base+path, body)
	}
	sharedAPI := func(method, path string, body any) *http.Request {
		return auditedRequest(t, editorToken, method, "/api/v1/shared"+path, body)
	}
	dav := func(method, path, destination string) *http.Request {
		req := httptest.NewRequest(method, "/dav/"+project.Slug+path, nil)
		if destination != "" {
			req.Header.Set("Destination", "/dav/"+project.Slug+destination)
		}
		req.SetBasicAuth(owner.Email, pat)
		return req
	}
	put := func(path string) *http.Request {
		req := httptest.NewRequest(http.MethodPut, "/dav/"+project.Slug+path, strings.NewReader("after"))
		req.SetBasicAuth(owner.Email, pat)
		return req
	}
	upload := func(t *testing.T, path, token string) *http.Request {
		req := multipartObjectWrite(t, path, name("upload")+".txt", []byte("after"))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req
	}
	resumable := func(t *testing.T, fields map[string]string) *http.Request {
		started := sendStorageRequest(env, limitTUSStart(base, ownerToken, fields))
		if started.Code != http.StatusCreated {
			t.Fatalf("start upload: %d %s", started.Code, started.Body)
		}
		return limitTUSPatch(started.Header().Get("Location"), ownerToken, 0, "content")
	}
	trashed := func(t *testing.T, path string) {
		if res := sendStorageRequest(env, api(http.MethodDelete, path, nil)); res.Code != http.StatusNoContent {
			t.Fatalf("move to trash: %d %s", res.Code, res.Body)
		}
	}

	return []auditedChange{
		{"upload a file", []model.AuditAction{model.AuditFileUpload}, func(t *testing.T) *http.Request {
			return upload(t, base+"/files", ownerToken)
		}},
		{"rename a file", []model.AuditAction{model.AuditFileRename}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/files/"+newFile(root).ID.String()+"/name", map[string]any{"name": name("renamed")})
		}},
		{"move a file", []model.AuditAction{model.AuditFileMove}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/files/"+newFile(root).ID.String()+"/move", map[string]any{"folder_id": newFolder(root).ID})
		}},
		{"edit file metadata", []model.AuditAction{model.AuditFileMetadata}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/files/"+newFile(root).ID.String()+"/metadata", map[string]any{"metadata": map[string]string{"key": "value"}})
		}},
		{"rename and move a file", []model.AuditAction{model.AuditFileMove}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/files/"+newFile(root).ID.String(), map[string]any{"name": name("renamed"), "folder_id": newFolder(root).ID})
		}},
		{"restore a version", []model.AuditAction{model.AuditFileRevisionCreate, model.AuditFileRevisionRestore}, func(t *testing.T) *http.Request {
			file := newFile(root)
			if res := sendStorageRequest(env, put("/"+file.Name)); res.Code != http.StatusNoContent {
				t.Fatalf("replace the file: %d %s", res.Code, res.Body)
			}
			current := storageTestFile(t, env, root.ID, file.Name)
			return api(http.MethodPost, "/files/"+file.ID.String()+"/revisions/"+file.RevisionID.String()+"/restore",
				map[string]any{"expected_revision_id": current.RevisionID})
		}},
		{"delete a file", []model.AuditAction{model.AuditFileDelete}, func(*testing.T) *http.Request {
			return api(http.MethodDelete, "/files/"+newFile(root).ID.String(), nil)
		}},
		{"restore a file", []model.AuditAction{model.AuditFileRestore}, func(t *testing.T) *http.Request {
			id := newFile(root).ID.String()
			trashed(t, "/files/"+id)
			return api(http.MethodPost, "/trash/"+id+"/restore", nil)
		}},
		{"purge a file", []model.AuditAction{model.AuditFilePurge}, func(t *testing.T) *http.Request {
			id := newFile(root).ID.String()
			trashed(t, "/files/"+id)
			return api(http.MethodDelete, "/trash/"+id, nil)
		}},
		{"create a folder", []model.AuditAction{model.AuditFolderCreate}, func(*testing.T) *http.Request {
			return api(http.MethodPost, "/folders", map[string]any{"name": name("created")})
		}},
		{"rename a folder", []model.AuditAction{model.AuditFolderRename}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/folders/"+newFolder(root).ID.String()+"/name", map[string]any{"name": name("renamed")})
		}},
		{"move a folder", []model.AuditAction{model.AuditFolderMove}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/folders/"+newFolder(root).ID.String()+"/move", map[string]any{"parent_id": newFolder(root).ID})
		}},
		{"change folder retention", []model.AuditAction{model.AuditFolderMetadata}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/folders/"+newFolder(root).ID.String()+"/retention", map[string]any{"default_ttl_days": 5})
		}},
		{"rename and move a folder", []model.AuditAction{model.AuditFolderMove}, func(*testing.T) *http.Request {
			return api(http.MethodPatch, "/folders/"+newFolder(root).ID.String(), map[string]any{"name": name("renamed"), "parent_id": newFolder(root).ID})
		}},
		{"delete a folder", []model.AuditAction{model.AuditFolderDelete}, func(*testing.T) *http.Request {
			return api(http.MethodDelete, "/folders/"+newFolder(root).ID.String(), nil)
		}},
		{"restore a folder", []model.AuditAction{model.AuditFolderRestore}, func(t *testing.T) *http.Request {
			id := newFolder(root).ID.String()
			trashed(t, "/folders/"+id)
			return api(http.MethodPost, "/trash/"+id+"/restore", nil)
		}},
		{"purge a folder", []model.AuditAction{model.AuditFolderPurge}, func(t *testing.T) *http.Request {
			id := newFolder(root).ID.String()
			trashed(t, "/folders/"+id)
			return api(http.MethodDelete, "/trash/"+id, nil)
		}},
		{"resumable upload", []model.AuditAction{model.AuditFileUpload}, func(t *testing.T) *http.Request {
			return resumable(t, map[string]string{"filename": name("resumable") + ".txt"})
		}},
		{"resumable upload over a file", []model.AuditAction{model.AuditFileRevisionCreate, model.AuditFileUpload}, func(t *testing.T) *http.Request {
			return resumable(t, replaceFields(newFile(root)))
		}},
		{"WebDAV PUT", []model.AuditAction{model.AuditFileUpload}, func(*testing.T) *http.Request {
			return put("/" + name("put") + ".txt")
		}},
		{"WebDAV PUT over a file", []model.AuditAction{model.AuditFileRevisionCreate, model.AuditFileUpload}, func(*testing.T) *http.Request {
			return put("/" + newFile(root).Name)
		}},
		{"WebDAV MKCOL", []model.AuditAction{model.AuditFolderCreate}, func(*testing.T) *http.Request {
			return dav("MKCOL", "/"+name("mkcol"), "")
		}},
		{"WebDAV COPY", []model.AuditAction{model.AuditFileCopy}, func(*testing.T) *http.Request {
			return dav("COPY", "/"+newFile(root).Name, "/"+name("copy")+".txt")
		}},
		{"WebDAV COPY over a file", []model.AuditAction{model.AuditFileRevisionCreate, model.AuditFileCopy}, func(*testing.T) *http.Request {
			return dav("COPY", "/"+newFile(root).Name, "/"+newFile(root).Name)
		}},
		{"WebDAV COPY over a folder", []model.AuditAction{model.AuditFileCopy}, func(*testing.T) *http.Request {
			return dav("COPY", "/"+newFile(root).Name, "/"+newFolder(root).Name)
		}},
		{"WebDAV MOVE of a file", []model.AuditAction{model.AuditFileMove}, func(*testing.T) *http.Request {
			return dav("MOVE", "/"+newFile(root).Name, "/"+name("moved")+".txt")
		}},
		{"WebDAV MOVE over a file", []model.AuditAction{model.AuditFileRevisionCreate, model.AuditFileMove}, func(*testing.T) *http.Request {
			return dav("MOVE", "/"+newFile(root).Name, "/"+newFile(root).Name)
		}},
		{"WebDAV MOVE of a file over a folder", []model.AuditAction{model.AuditFileMove}, func(*testing.T) *http.Request {
			return dav("MOVE", "/"+newFile(root).Name, "/"+newFolder(root).Name)
		}},
		{"WebDAV MOVE of a folder", []model.AuditAction{model.AuditFolderMove}, func(*testing.T) *http.Request {
			return dav("MOVE", "/"+newFolder(root).Name, "/"+name("moved"))
		}},
		{"WebDAV MOVE of a folder over a file", []model.AuditAction{model.AuditFolderMove}, func(*testing.T) *http.Request {
			return dav("MOVE", "/"+newFolder(root).Name, "/"+newFile(root).Name)
		}},
		{"WebDAV DELETE of a file", []model.AuditAction{model.AuditFileDelete}, func(*testing.T) *http.Request {
			return dav(http.MethodDelete, "/"+newFile(root).Name, "")
		}},
		{"WebDAV DELETE of a folder", []model.AuditAction{model.AuditFolderDelete}, func(*testing.T) *http.Request {
			return dav(http.MethodDelete, "/"+newFolder(root).Name, "")
		}},
		{"upload to a shared folder", []model.AuditAction{model.AuditFileUpload}, func(t *testing.T) *http.Request {
			return upload(t, "/api/v1/shared/folders/"+shared.ID.String()+"/files", editorToken)
		}},
		{"create a folder in a shared folder", []model.AuditAction{model.AuditFolderCreate}, func(*testing.T) *http.Request {
			return sharedAPI(http.MethodPost, "/folders/"+shared.ID.String()+"/folders", map[string]any{"name": name("created")})
		}},
		{"rename a shared file", []model.AuditAction{model.AuditFileRename}, func(*testing.T) *http.Request {
			return sharedAPI(http.MethodPatch, "/files/"+newFile(shared).ID.String(), map[string]any{"name": name("renamed")})
		}},
		{"delete a shared file", []model.AuditAction{model.AuditFileDelete}, func(*testing.T) *http.Request {
			return sharedAPI(http.MethodDelete, "/files/"+newFile(shared).ID.String(), nil)
		}},
		{"rename a folder in a shared folder", []model.AuditAction{model.AuditFolderRename}, func(*testing.T) *http.Request {
			return sharedAPI(http.MethodPatch, "/folders/"+newFolder(shared).ID.String(), map[string]any{"name": name("renamed")})
		}},
		{"delete a folder in a shared folder", []model.AuditAction{model.AuditFolderDelete}, func(*testing.T) *http.Request {
			return sharedAPI(http.MethodDelete, "/folders/"+newFolder(shared).ID.String(), nil)
		}},
		{"upload through a public link", []model.AuditAction{model.AuditShareUpload}, func(t *testing.T) *http.Request {
			return upload(t, "/api/v1/s/"+link.Data.Token+"/upload", "")
		}},
	}
}

func auditedRequest(t *testing.T, token, method, path string, body any) *http.Request {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(encoded)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func replaceFields(file *model.File) map[string]string {
	return map[string]string{
		"filename": file.Name, "conflict_policy": "replace",
		"replace_file_id": file.ID.String(), "expected_revision_id": file.RevisionID.String(),
	}
}

// sendAuditedChange gives up after a while, because a request that waits for a
// second connection never ends.
func sendAuditedChange(t *testing.T, env *testutil.TestEnv, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	return sendStorageRequest(env, req.WithContext(ctx))
}

func auditIDs(t *testing.T, env *testutil.TestEnv) []uuid.UUID {
	t.Helper()
	rows, err := env.DB.Pool.Query(t.Context(), `SELECT id FROM audit_logs`)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// auditActionsSince returns the events that are not in known, oldest first.
func auditActionsSince(t *testing.T, env *testutil.TestEnv, known []uuid.UUID) []model.AuditAction {
	t.Helper()
	rows, err := env.DB.Pool.Query(t.Context(), `SELECT action FROM audit_logs WHERE id <> ALL($1) ORDER BY created_at`, known)
	if err != nil {
		t.Fatal(err)
	}
	actions, err := pgx.CollectRows(rows, pgx.RowTo[model.AuditAction])
	if err != nil {
		t.Fatal(err)
	}
	return actions
}

func TestFileChangesCommitTheirEvent(t *testing.T) {
	testChangesCommitTheirEvent(t, auditedChanges)
}

func TestFileChangesFailWithoutTheirEvent(t *testing.T) {
	testChangesFailWithoutTheirEvent(t, auditedChanges)
}

// The audit queue is stopped, so only an event written with the change exists.
// The pool has one connection, so a change that reads through the pool while
// it holds a transaction waits for itself.
func testChangesCommitTheirEvent(t *testing.T, changes func(*testing.T, *testutil.TestEnv) []auditedChange) {
	t.Helper()
	env := testutil.NewTestEnv(t, func(cfg *config.Config) {
		cfg.Database.MaxConns = 1
		cfg.Settings.EncryptionKey = auditedEncryptionKey
	})
	defer env.Close()
	env.AuditService.Stop()

	for _, change := range changes(t, env) {
		t.Run(change.name, func(t *testing.T) {
			req := change.prepare(t)
			known := auditIDs(t, env)
			if res := sendAuditedChange(t, env, req); res.Code >= 300 {
				t.Fatalf("change failed: %d %s", res.Code, res.Body)
			}
			if got := auditActionsSince(t, env, known); !slices.Equal(got, change.events) {
				t.Errorf("events = %v, want %v", got, change.events)
			}
		})
	}
}

// changeableRows lists every column of every row that an audited change can touch.
func changeableRows(t *testing.T, env *testutil.TestEnv) []string {
	t.Helper()
	rows, err := env.DB.Pool.Query(t.Context(), `
		SELECT f::text FROM files f UNION ALL SELECT v::text FROM file_revisions v UNION ALL SELECT fo::text FROM folders fo
		UNION ALL SELECT p::text FROM projects p UNION ALL SELECT pm::text FROM project_members pm
		UNION ALL SELECT rr::text FROM rbac_roles rr UNION ALL SELECT rp::text FROM rbac_role_permissions rp
		UNION ALL SELECT sl::text FROM share_links sl UNION ALL SELECT sg::text FROM share_grants sg
		UNION ALL SELECT g::text FROM groups g UNION ALL SELECT gm::text FROM group_members gm
		UNION ALL SELECT tpa::text FROM team_project_access tpa
		UNION ALL SELECT u::text FROM users u UNION ALL SELECT ui::text FROM user_invites ui
		UNION ALL SELECT rt::text FROM refresh_tokens rt
		UNION ALL SELECT (to_jsonb(pat) - 'last_used_at')::text FROM personal_access_tokens pat
		UNION ALL SELECT s::text FROM settings s UNION ALL SELECT sc::text FROM smtp_config sc
		UNION ALL SELECT loc::text FROM storage_locations loc UNION ALL SELECT cred::text FROM storage_credentials cred
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func testChangesFailWithoutTheirEvent(t *testing.T, changes func(*testing.T, *testutil.TestEnv) []auditedChange) {
	t.Helper()
	env := testutil.NewTestEnv(t, func(cfg *config.Config) { cfg.Settings.EncryptionKey = auditedEncryptionKey })
	defer env.Close()
	env.AuditService.Stop()
	if _, err := env.DB.Pool.Exec(t.Context(), `
		CREATE FUNCTION test_refuse_event() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected failure';
		END;
		$$`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := env.DB.Pool.Exec(context.Background(), `DROP FUNCTION test_refuse_event() CASCADE`); err != nil {
			t.Error(err)
		}
	}()

	prepared := changes(t, env)
	for _, fault := range []struct{ name, trigger string }{
		{"the event cannot be written", `CREATE TRIGGER test_refuse_event BEFORE INSERT ON audit_logs`},
		{"the commit fails after the event", `CREATE CONSTRAINT TRIGGER test_refuse_event AFTER INSERT ON audit_logs DEFERRABLE INITIALLY DEFERRED`},
	} {
		for _, change := range prepared {
			t.Run(fault.name+"/"+change.name, func(t *testing.T) {
				req := change.prepare(t)
				before, known := changeableRows(t, env), auditIDs(t, env)
				// A new version already wrote its own event with the change.
				if _, err := env.DB.Pool.Exec(t.Context(), fault.trigger+`
					FOR EACH ROW WHEN (NEW.action <> 'file.revision.create') EXECUTE FUNCTION test_refuse_event()`); err != nil {
					t.Fatal(err)
				}
				res := sendAuditedChange(t, env, req)
				if _, err := env.DB.Pool.Exec(t.Context(), `DROP TRIGGER test_refuse_event ON audit_logs`); err != nil {
					t.Fatal(err)
				}
				if res.Code < 500 {
					t.Errorf("status = %d, want a server error: %s", res.Code, res.Body)
				}
				if got := changeableRows(t, env); !slices.Equal(got, before) {
					t.Errorf("the failed change left\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
				}
				if got := auditActionsSince(t, env, known); len(got) != 0 {
					t.Errorf("the failed change left the events %v", got)
				}
			})
		}
	}
}

// An event is dated when its change happened, not when the request started to
// wait for the project lock. Otherwise it is listed before the changes that
// it waited for.
func TestAuditEventsFollowTheOrderOfChanges(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("audit-order@test.com", "Owner", false)
	project := env.CreateProject(owner, "Audit order", "audit-order")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	file := env.CreateFile(root, owner, "report.txt", []byte("before"))
	started := sendStorageRequest(env, limitTUSStart("/api/v1/projects/"+project.Slug, token, replaceFields(file)))
	env.AssertStatus(started, http.StatusCreated)

	var released time.Time
	res := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
		return sendStorageRequest(env, limitTUSPatch(started.Header().Get("Location"), token, 0, "content"))
	}, func(tx pgx.Tx) {
		if err := tx.QueryRow(t.Context(), `SELECT clock_timestamp()`).Scan(&released); err != nil {
			t.Fatal(err)
		}
	})
	env.AssertStatus(res, http.StatusNoContent)
	env.UploadSessions.Wait()
	env.AuditService.Stop()

	rows, err := env.DB.Pool.Query(t.Context(), `SELECT action FROM audit_logs WHERE resource_id = $1 AND created_at > $2 ORDER BY created_at`, file.ID, released)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[model.AuditAction])
	if err != nil {
		t.Fatal(err)
	}
	if want := []model.AuditAction{model.AuditFileRevisionCreate, model.AuditFileUpload}; !slices.Equal(got, want) {
		t.Errorf("events after the lock was released = %v, want %v", got, want)
	}
}
