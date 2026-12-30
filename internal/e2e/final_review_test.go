package e2e

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestSharedFolderMutationsKeepGrantScope(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("scope-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Grant Scope", "grant-scope")
	for _, name := range []string{"instance admin", "project editor"} {
		t.Run(name, func(t *testing.T) {
			isAdmin := name == "instance admin"
			email, folderName := "scope-editor@example.com", "editor"
			if isAdmin {
				email, folderName = "scope-admin@example.com", "admin"
			}
			user := env.CreateUser(email, name, isAdmin)
			if !isAdmin {
				env.AddMember(project.ID, user.ID, model.RoleEditor)
			}
			folder := env.CreateFolder(project, owner, folderName, nil)
			child := env.CreateFolder(project, owner, "child", &folder.ID)
			if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
				ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
				SubjectType: model.ShareSubjectUser, SubjectID: user.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
			}); err != nil {
				t.Fatal(err)
			}
			token := env.GetToken(user)
			response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
				return env.Request(http.MethodPatch, "/api/v1/shared/folders/"+child.ID.String(),
					map[string]string{"name": "renamed"}, token)
			}, func(tx pgx.Tx) {
				if _, err := tx.Exec(t.Context(), "DELETE FROM share_grants WHERE resource_id = $1", folder.ID); err != nil {
					t.Fatal(err)
				}
			})
			if response.Code != http.StatusForbidden {
				t.Errorf("rename after grant revocation returned %d, want 403", response.Code)
			}
			current, err := env.Tree.GetFolder(t.Context(), child.ID)
			if err != nil || current == nil || current.Name != child.Name {
				t.Fatalf("folder after grant revocation = %+v, %v", current, err)
			}
		})
	}
}

func TestSharedGrantRootCannotBeDeletedByInstanceAdmin(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("root-owner@example.com", "Owner", false)
	admin := env.CreateUser("root-admin@example.com", "Admin", true)
	project := env.CreateProject(owner, "Grant Root", "grant-root")
	folder := env.CreateFolder(project, owner, "shared", nil)
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: admin.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	token := env.GetToken(admin)
	env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+folder.ID.String(), nil, token), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/projects/"+project.Slug+"/folders/"+folder.ID.String(), nil, token), http.StatusNoContent)
}

func TestFolderRenameMovesOnlyItsOwnDescendants(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("rename-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Rename", "rename")
	token := env.GetToken(owner)
	folders := "/api/v1/projects/" + project.Slug + "/folders/"
	trash := func(folder *model.Folder) {
		t.Helper()
		env.AssertStatus(env.Request(http.MethodDelete, folders+folder.ID.String(), nil, token), http.StatusNoContent)
	}

	old := env.CreateFolder(project, owner, "a", nil)
	oldChild := env.CreateFolder(project, owner, "child", &old.ID)
	trash(old)
	live := env.CreateFolder(project, owner, "a", nil)
	liveChild := env.CreateFolder(project, owner, "child", &live.ID)
	deletedChild := env.CreateFolder(project, owner, "deleted-child", &liveChild.ID)
	trash(deletedChild)

	env.AssertStatus(env.Request(http.MethodPatch, folders+live.ID.String()+"/name",
		map[string]string{"name": "b"}, token), http.StatusOK)
	for _, tc := range []struct {
		folder *model.Folder
		want   string
	}{
		{oldChild, "/a/child"},
		{liveChild, "/b/child"},
		{deletedChild, "/b/child/deleted-child"},
	} {
		var path string
		if err := env.DB.Pool.QueryRow(t.Context(), "SELECT path FROM folders WHERE id = $1", tc.folder.ID).Scan(&path); err != nil {
			t.Fatal(err)
		}
		if path != tc.want {
			t.Errorf("folder %s path = %q, want %q", tc.folder.ID, path, tc.want)
		}
	}
}

func TestAuditRecordsOnlySuccessfulProjectDeletion(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("audit-delete@example.com", "Owner", false)
	missing := env.CreateProject(owner, "Concurrent Delete", "concurrent-delete")
	project := env.CreateProject(owner, "Successful Delete", "successful-delete")
	token := env.GetToken(owner)
	remove := func(project *model.Project) *httptest.ResponseRecorder {
		return env.Request(http.MethodDelete, "/api/v1/projects/"+project.Slug, nil, token)
	}
	response := requestDuringEntryMutation(t, env, missing.ID, func() *httptest.ResponseRecorder {
		return remove(missing)
	}, func(tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "DELETE FROM projects WHERE id = $1", missing.ID); err != nil {
			t.Fatal(err)
		}
	})
	env.AssertStatus(response, http.StatusNotFound)
	env.AssertStatus(remove(project), http.StatusNoContent)
	env.AuditService.Stop()

	events, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(model.AuditProjectDelete)})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ProjectLabel != project.Name {
		t.Fatalf("project.delete audit rows = %+v, want only %q", events, project.Name)
	}
}

func TestEmptyProjectRootShareDownloadHasZIPName(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("empty-zip@example.com", "Owner", false)
	project := env.CreateProject(owner, "Empty ZIP", "empty-zip")
	root := env.GetRootFolder(project)
	created := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links",
		map[string]any{"resource_type": "folder", "resource_id": root.ID}, env.GetToken(owner))
	if created.Code != http.StatusCreated {
		t.Fatalf("create share link: %d %s", created.Code, created.Body)
	}
	var payload struct{ Data model.ShareLink }
	if err := json.Unmarshal(created.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	download := env.Request(http.MethodGet, "/api/v1/s/"+payload.Data.Token+"/download", nil, "")
	env.AssertStatus(download, http.StatusOK)
	_, params, err := mime.ParseMediaType(download.Header().Get("Content-Disposition"))
	if err != nil || params["filename"] != "folder.zip" {
		t.Errorf("ZIP filename = %q, want folder.zip (error: %v)", params["filename"], err)
	}
	archive, err := zip.NewReader(bytes.NewReader(download.Body.Bytes()), int64(download.Body.Len()))
	if err != nil || len(archive.File) != 0 {
		t.Fatalf("download is not an empty ZIP: %v", err)
	}
}

type uploadBodyReader func([]byte) (int, error)

func (f uploadBodyReader) Read(buf []byte) (int, error) { return f(buf) }

func TestTUSPublicationReportsChangedExtensionPolicy(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("tus-policy@example.com", "Owner", false)
	project := env.CreateProject(owner, "TUS Policy", "tus-policy")
	token := env.GetToken(owner)
	const name = "blocked.bin"
	create := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/upload/", nil)
	create.Header.Set("Authorization", "Bearer "+token)
	create.Header.Set("Tus-Resumable", "1.0.0")
	create.Header.Set("Upload-Length", "1")
	create.Header.Set("Upload-Metadata", tusMetadata(map[string]string{"filename": name, "folder_id": env.GetRootFolder(project).ID.String()}))
	created := httptest.NewRecorder()
	env.Router.ServeHTTP(created, create)
	if created.Code != http.StatusCreated {
		t.Fatalf("create upload: %d %s", created.Code, created.Body)
	}

	// The body is read after PATCH validates the current extension policy
	// and before publication validates it again.
	changePolicy := sync.OnceFunc(func() {
		settings := env.Settings.Get()
		settings.AllowedFileExtensions = []string{".txt"}
		settings.AllowExtensionlessFiles = true
		if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
			t.Fatal(err)
		}
	})
	data := bytes.NewReader([]byte("x"))
	body := uploadBodyReader(func(buf []byte) (int, error) {
		changePolicy()
		return data.Read(buf)
	})
	patch := httptest.NewRequest(http.MethodPatch, created.Header().Get("Location"), body)
	patch.ContentLength = 1
	patch.Header.Set("Authorization", "Bearer "+token)
	patch.Header.Set("Tus-Resumable", "1.0.0")
	patch.Header.Set("Upload-Offset", "0")
	patch.Header.Set("Content-Type", "application/offset+octet-stream")
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, patch)
	env.AssertStatus(response, http.StatusUnsupportedMediaType)
	var payload struct {
		ErrorType string `json:"error_type"`
		Data      struct {
			Filename                string   `json:"filename"`
			AllowedExtensions       []string `json:"allowed_extensions"`
			AllowExtensionlessFiles bool     `json:"allow_extensionless_files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ErrorType != "file_type_not_allowed" || payload.Data.Filename != name ||
		!slices.Equal(payload.Data.AllowedExtensions, []string{".txt"}) || !payload.Data.AllowExtensionlessFiles {
		t.Fatalf("file type rejection omitted policy details: %s", response.Body)
	}
}

func TestTUSCreateRejectsUploadOverTeamQuota(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("tus-quota@example.com", "Owner", true)
	project := env.CreateProject(owner, "Team Quota", "tus-team-quota")
	team := env.CreateGroup(owner, "Budget")
	setGroupLimits(t, env, team.ID, 64, 0, 0)
	project.OwnerGroupID = &team.ID
	if err := env.ProjectRepo.Update(t.Context(), project); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/upload/", nil)
	req.Header.Set("Authorization", "Bearer "+env.GetToken(owner))
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", "65")
	req.Header.Set("Upload-Metadata", tusMetadata(map[string]string{
		"filename": "quota.bin", "folder_id": env.GetRootFolder(project).ID.String(),
	}))
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, req)
	env.AssertStatus(response, http.StatusInsufficientStorage)
}

func TestAdminTeamPageListsGrantedProjects(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("team-admin@example.com", "Admin", true)
	team := env.CreateGroup(admin, "Review Team")
	project := env.CreateProject(admin, "Granted Project", "granted-project")
	env.GrantTeamAccess(project.ID, team.ID, model.RoleViewer)
	raw, expiry, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(t.Context(), admin.ID, raw, expiry, nil); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/groups/"+team.ID.String(), nil)
	req.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: raw})
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, req)
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte(project.Name)) {
		t.Fatalf("team page did not list granted project: %d", response.Code)
	}
}

func TestAdminTeamsPagePreviewsMembers(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("teams-admin@example.com", "Admin", true)
	big, small := env.CreateGroup(admin, "Big Team"), env.CreateGroup(admin, "Small Team")
	for i := range 7 {
		user := env.CreateUser(fmt.Sprintf("teammate-%d@example.com", i), fmt.Sprintf("Teammate %d", i), false)
		env.AddGroupMember(big.ID, user.ID)
		if i >= 5 {
			env.AddGroupMember(small.ID, user.ID)
		}
	}

	page := workspaceSession(env, "/admin/groups", env.GetToken(admin))
	env.AssertStatus(page, http.StatusOK)
	_, rows, _ := strings.Cut(page.Body.String(), `data-name="Big Team"`)
	bigRow, smallRow, found := strings.Cut(rows, `data-name="Small Team"`)
	if !found {
		t.Fatal("teams page did not list both teams")
	}
	for _, want := range []string{`data-members="7"`, "Teammate 0", "Teammate 4", "+2 more"} {
		if !strings.Contains(bigRow, want) {
			t.Errorf("big team row is missing %q", want)
		}
	}
	if strings.Contains(bigRow, "Teammate 5") {
		t.Error("big team row lists more than five members")
	}
	for _, want := range []string{`data-members="2"`, "Teammate 5", "Teammate 6"} {
		if !strings.Contains(smallRow, want) {
			t.Errorf("small team row is missing %q", want)
		}
	}
	if strings.Contains(smallRow, " more</span>") {
		t.Error("small team row claims hidden members")
	}
}

func TestLastInstanceAdminCannotBeRemoved(t *testing.T) {
	t.Parallel()
	t.Run("demotion", func(t *testing.T) {
		env := testutil.NewTestEnv(t)
		admin := env.CreateUser("last-admin@example.com", "Admin", true)
		path := "/api/v1/users/" + admin.ID.String()
		token := env.GetToken(admin)
		response := env.Request(http.MethodPatch, path, map[string]bool{"is_admin": false}, token)
		env.AssertStatus(response, http.StatusConflict)
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users", nil, token), http.StatusOK)

		env.CreateUser("other-admin@example.com", "Other Admin", true)
		env.AssertStatus(env.Request(http.MethodPatch, path, map[string]bool{"is_admin": false}, token), http.StatusOK)
	})
	t.Run("deletion", func(t *testing.T) {
		env := testutil.NewTestEnv(t)
		admin := env.CreateUser("last-admin@example.com", "Admin", true)
		err := env.UserRepo.Delete(t.Context(), admin.ID, model.RequestFacts{}, nil)
		if err == nil || errors.Is(err, repository.ErrUserNotFound) {
			t.Errorf("deleting the last admin returned %v, want refusal", err)
		}
		if current, err := env.UserRepo.GetByID(t.Context(), admin.ID); err != nil || current == nil || !current.IsAdmin {
			t.Fatalf("last admin did not survive deletion attempt: %+v, %v", current, err)
		}
		env.CreateUser("other-admin@example.com", "Other Admin", true)
		if err := env.UserRepo.Delete(t.Context(), admin.ID, model.RequestFacts{}, nil); err != nil {
			t.Fatalf("delete admin with another admin present: %v", err)
		}
	})
	t.Run("concurrent demotions", func(t *testing.T) {
		env := testutil.NewTestEnv(t)
		first := env.CreateUser("first-admin@example.com", "First Admin", true)
		second := env.CreateUser("second-admin@example.com", "Second Admin", true)
		start := make(chan struct{})
		done := make(chan error, 2)
		for _, admin := range []*model.User{first, second} {
			go func() {
				<-start
				isAdmin := false
				_, err := env.UserRepo.Update(t.Context(), admin.ID, repository.UserChanges{IsAdmin: &isAdmin})
				done <- err
			}()
		}
		close(start)
		var demoted int
		for range 2 {
			if err := <-done; err == nil {
				demoted++
			}
		}
		if demoted != 1 {
			t.Fatalf("%d concurrent demotions succeeded, want 1", demoted)
		}
	})

}
