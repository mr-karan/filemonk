package e2e

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestSharedRenameReturnsNotFoundWhenEntryDisappears(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("shared-rename-race-owner@test.com", "Owner", false)
	editor := env.CreateUser("shared-rename-race-editor@test.com", "Editor", false)
	project := env.CreateProject(owner, "Rename race", "rename-race")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "shared", &root.ID)
	file := env.CreateFile(folder, owner, "file.txt", []byte("data"))
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: editor.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	token := env.GetToken(editor)

	for _, entry := range []struct {
		route string
		query string
		id    uuid.UUID
	}{
		{"/files/" + file.ID.String(), "UPDATE files SET deleted_at = statement_timestamp() WHERE id = $1", file.ID},
		{"/folders/" + folder.ID.String(), "UPDATE folders SET deleted_at = statement_timestamp() WHERE id = $1", folder.ID},
	} {
		response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
			return env.Request(http.MethodPatch, "/api/v1/shared"+entry.route, map[string]string{"name": "renamed.txt"}, token)
		}, func(tx pgx.Tx) {
			if _, err := tx.Exec(t.Context(), entry.query, entry.id); err != nil {
				t.Fatal(err)
			}
		})
		env.AssertStatus(response, http.StatusNotFound)
	}
}

func TestWebDAVCopyKeepsDestinationFolderWhenPublishFails(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := t.Context()
	owner := env.CreateUser("dav-copy-quota@test.com", "Owner", false)
	project := env.CreateProject(owner, "COPY quota", "copy-quota")
	root := env.GetRootFolder(project)
	source := env.CreateFile(root, owner, "source.txt", []byte("data"))
	target := env.CreateFolder(project, owner, "target", &root.ID)
	if _, err := env.DB.Pool.Exec(ctx, "UPDATE projects SET storage_quota_bytes = $1 WHERE id = $2", source.SizeBytes, project.ID); err != nil {
		t.Fatal(err)
	}
	pat := davMovePAT(t, env, owner)

	request := httptest.NewRequest("COPY", "/dav/"+project.Slug+"/source.txt", nil)
	request.SetBasicAuth(owner.Email, pat)
	request.Header.Set("Destination", "/dav/"+project.Slug+"/target")
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, request)
	env.AssertStatus(response, http.StatusInsufficientStorage)
	if current, err := env.Tree.GetFolder(ctx, target.ID); current == nil || err != nil {
		t.Fatalf("failed COPY removed the destination: %+v, %v", current, err)
	}
}

func TestWebDAVRecordsActualStatusAndUnifiedAudit(t *testing.T) {
	testutil.Serial(t) // reads process-wide metrics
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("dav-observability@test.com", "Owner", false)
	project := env.CreateProject(owner, "WebDAV observability", "dav-observability")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "source.txt", []byte("data"))
	pat := davMovePAT(t, env, owner)

	partial := metrics.WebDAVRequestsTotal.WithLabelValues("GET", "206")
	full := metrics.WebDAVRequestsTotal.WithLabelValues("GET", "200")
	partialBefore, fullBefore := partial.Get(), full.Get()
	request := httptest.NewRequest(http.MethodGet, "/dav/"+project.Slug+"/source.txt", nil)
	request.SetBasicAuth(owner.Email, pat)
	request.Header.Set("Range", "bytes=1-2")
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, request)
	env.AssertStatus(response, http.StatusPartialContent)
	if response.Body.String() != "at" {
		t.Errorf("ranged body = %q, want at", response.Body.String())
	}
	if partial.Get()-partialBefore != 1 || full.Get() != fullBefore {
		t.Errorf("GET metric deltas = 206:%d 200:%d, want 206:1 200:0", partial.Get()-partialBefore, full.Get()-fullBefore)
	}

	env.AssertStatus(davMove(env, project, owner, pat, "/source.txt", "/renamed.txt", "F"), http.StatusCreated)
	env.AuditService.Stop()

	events, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{
		ProjectID: &project.ID, ResourceID: &file.ID, Action: string(model.AuditFileMove),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("file.move events = %d, want 1", len(events))
	}
	event := events[0]
	if event.Action != string(model.AuditFileMove) || event.Metadata["via"] != "webdav" || event.UserID == nil || *event.UserID != owner.ID {
		t.Errorf("unexpected WebDAV audit event: %+v", event)
	}
}

func TestRootFolderRejectsModification(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("root-mutation@test.com", "Owner", false)
	project := env.CreateProject(owner, "Root mutation", "root-mutation")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	folderURL := "/api/v1/projects/" + project.Slug + "/folders/" + root.ID.String()
	pat := davMovePAT(t, env, owner)

	t.Run("REST rename", func(t *testing.T) {
		env.AssertStatus(env.Request(http.MethodPatch, folderURL+"/name", map[string]string{"name": "other"}, token), http.StatusForbidden)
	})
	t.Run("REST delete", func(t *testing.T) {
		env.AssertStatus(env.Request(http.MethodDelete, folderURL, nil, token), http.StatusForbidden)
	})
	t.Run("DAV move", func(t *testing.T) {
		env.AssertStatus(davMove(env, project, owner, pat, "/", "/other", "T"), http.StatusForbidden)
	})
	t.Run("DAV move to an existing destination", func(t *testing.T) {
		env.CreateFolder(project, owner, "existing", &root.ID)
		env.AssertStatus(davMove(env, project, owner, pat, "/", "/existing", "F"), http.StatusForbidden)
	})
	t.Run("DAV move to an absent parent", func(t *testing.T) {
		env.AssertStatus(davMove(env, project, owner, pat, "/", "/missing/other", "T"), http.StatusForbidden)
	})
	t.Run("DAV delete", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/dav/"+project.Slug+"/", nil)
		req.SetBasicAuth(owner.Email, pat)
		response := httptest.NewRecorder()
		env.Router.ServeHTTP(response, req)
		env.AssertStatus(response, http.StatusForbidden)
	})
}

func TestFolderMoveCycleReturnsConflict(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("folder-cycle@test.com", "Owner", false)
	project := env.CreateProject(owner, "Folder cycle", "folder-cycle")
	root := env.GetRootFolder(project)
	parent := env.CreateFolder(project, owner, "parent", &root.ID)
	child := env.CreateFolder(project, owner, "child", &parent.ID)

	url := "/api/v1/projects/" + project.Slug + "/folders/" + parent.ID.String() + "/move"
	env.AssertStatus(env.Request(http.MethodPatch, url, map[string]string{"parent_id": child.ID.String()}, env.GetToken(owner)), http.StatusConflict)
}

func TestSharedUploadConflictsWhenDestinationDisappears(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("upload-conflict-owner@test.com", "Owner", false)
	editor := env.CreateUser("upload-conflict-editor@test.com", "Editor", false)
	project := env.CreateProject(owner, "Upload conflict", "shared-upload-conflict")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "drop", &root.ID)
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: editor.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	req := multipartObjectWrite(t, "/api/v1/shared/folders/"+folder.ID.String()+"/files", "new.txt", []byte("data"))
	req.Header.Set("Authorization", "Bearer "+env.GetToken(editor))
	response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		return res
	}, func(tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "UPDATE folders SET deleted_at = statement_timestamp() WHERE id = $1", folder.ID); err != nil {
			t.Fatal(err)
		}
	})
	env.AssertStatus(response, http.StatusConflict)
}
