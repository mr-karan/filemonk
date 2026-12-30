package e2e

import (
	"bytes"
	"context"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
	"github.com/mr-karan/filemonk/internal/web"
)

func createFolderLink(t *testing.T, env *testutil.TestEnv, path, token string, folderID uuid.UUID, drop bool) string {
	t.Helper()
	res := env.Request(http.MethodPost, path, map[string]any{
		"resource_type": "folder", "resource_id": folderID, "allow_upload": drop,
	}, token)
	if res.Code != http.StatusCreated {
		t.Fatalf("creating folder link returned %d: %s", res.Code, res.Body.String())
	}
	return env.ParseResponse(res)["data"].(map[string]any)["token"].(string)
}

func TestShareDropPageIsWriteOnly(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("drop-page@test.com", "Owner", true)
	project := env.CreateProject(owner, "Drop page", "drop-page")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "inbox", &root.ID)
	childFolder := env.CreateFolder(project, owner, "filed-submissions", &folder.ID)
	childFile := env.CreateFile(folder, owner, "receipt.pdf", []byte("receipt"))

	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project.Slug + "/share-links"
	token := env.GetToken(owner)
	drop := createFolderLink(t, env, path, token, folder.ID, true)
	read := createFolderLink(t, env, path, token, folder.ID, false)

	server, err := web.NewServer(web.Deps{
		Settings:    env.Settings,
		LinkRepo:    env.ShareLinkRepo,
		Tree:        env.Tree,
		ProjectRepo: env.ProjectRepo,
		Files:       files.New(files.Dependencies{Tree: env.Tree}),
	})
	if err != nil {
		t.Fatal(err)
	}
	router := server.Routes()
	page := func(link string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/s/"+link, nil))
		return res
	}

	res := page(drop)
	if res.Code != http.StatusOK {
		t.Fatalf("enabled drop page returned %d, want 200", res.Code)
	}
	for _, name := range []string{childFolder.Name, childFile.Name} {
		if strings.Contains(res.Body.String(), name) {
			t.Errorf("drop page HTML includes child %q", name)
		}
	}
	if res := page(read); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), childFile.Name) {
		t.Errorf("readable folder page returned %d or omitted the child file", res.Code)
	}

	settings.ShareAllowUploadLinks = false
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	if res := page(drop); res.Code != http.StatusNotFound {
		t.Errorf("disabled drop page returned %d, want 404", res.Code)
	}
}

func TestShareLinkCanBeRevokedWhileFolderIsTrashed(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("share-revoke@test.com", "Owner", true)
	project := env.CreateProject(owner, "Revoke", "share-revoke")
	otherProject := env.CreateProject(owner, "Other", "share-revoke-other")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "shared", &root.ID)
	token := env.GetToken(owner)
	path := "/api/v1/projects/" + project.Slug + "/share-links"
	link := createFolderLink(t, env, path, token, folder.ID, false)

	if err := env.Tree.TrashFolder(ctx, project.ID, folder.ID, owner.ID, testutil.AllowFolderMutation, nil); err != nil {
		t.Fatal(err)
	}

	res := env.Request(http.MethodGet, path, nil, token)
	env.AssertStatus(res, http.StatusOK)
	listed := env.ParseResponse(res)["data"].([]any)[0].(map[string]any)
	if _, ok := listed["token"]; ok || strings.Contains(res.Body.String(), link) {
		t.Errorf("listing returned the link token: %s", res.Body.String())
	}
	id := listed["id"].(string)

	otherPath := "/api/v1/projects/" + otherProject.Slug + "/share-links/" + id
	env.AssertStatus(env.Request(http.MethodDelete, otherPath, nil, token), http.StatusNotFound)
	res = env.Request(http.MethodDelete, path+"/"+id, nil, token)
	if res.Code != http.StatusNoContent {
		t.Errorf("revoking trashed folder link returned %d, want 204", res.Code)
	}

	if _, err := env.Tree.RestoreTrashEntry(ctx, project.ID, folder.ID, model.ResourceTypeFolder, nil, testutil.AllowProjectMutation, nil); err != nil {
		t.Fatal(err)
	}
	res = env.Request(http.MethodGet, "/api/v1/s/"+link, nil, "")
	if res.Code != http.StatusNotFound {
		t.Errorf("revoked link after folder restore returned %d, want 404", res.Code)
	}
}

func TestDisabledDropLinkIsUnavailableOnEveryPublicRoute(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("drop-policy@test.com", "Owner", true)
	project := env.CreateProject(owner, "Drop policy", "drop-policy")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "file.txt", []byte("file"))

	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project.Slug + "/share-links"
	token := env.GetToken(owner)
	drop := "/api/v1/s/" + createFolderLink(t, env, path, token, root.ID, true)
	read := "/api/v1/s/" + createFolderLink(t, env, path, token, root.ID, false)

	env.AssertStatus(env.Request(http.MethodGet, drop, nil, ""), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodPost, drop+"/verify", nil, ""), http.StatusOK)

	settings.ShareAllowUploadLinks = false
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	for _, route := range []struct{ method, suffix string }{
		{http.MethodGet, ""},
		{http.MethodPost, "/verify"},
		{http.MethodPost, "/upload"},
		{http.MethodGet, "/contents"},
		{http.MethodGet, "/download"},
		{http.MethodGet, "/files/" + file.ID.String() + "/download"},
	} {
		res := env.Request(route.method, drop+route.suffix, nil, "")
		if res.Code != http.StatusNotFound {
			t.Errorf("disabled drop %s %q returned %d, want 404", route.method, route.suffix, res.Code)
		}
	}
	env.AssertStatus(env.Request(http.MethodGet, read+"/contents", nil, ""), http.StatusOK)
}

func TestShareLinkListFiltersByResource(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("share-filter@test.com", "Owner", true)
	project := env.CreateProject(owner, "Filter", "share-filter")
	otherProject := env.CreateProject(owner, "Other", "share-filter-other")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "shared", &root.ID)
	token := env.GetToken(owner)
	path := "/api/v1/projects/" + project.Slug + "/share-links"
	createFolderLink(t, env, path, token, root.ID, false)
	createFolderLink(t, env, path, token, folder.ID, false)

	filter := "?resource_type=folder&resource_id=" + folder.ID.String()
	otherPath := "/api/v1/projects/" + otherProject.Slug + "/share-links"
	for _, tc := range []struct {
		name, path string
		want       []uuid.UUID
	}{
		{"no filter", path, []uuid.UUID{folder.ID, root.ID}},
		{"one folder", path + filter, []uuid.UUID{folder.ID}},
		{"file with the folder's ID", path + strings.Replace(filter, "folder", "file", 1), []uuid.UUID{}},
		{"other project", otherPath + filter, []uuid.UUID{}},
	} {
		res := env.Request(http.MethodGet, tc.path, nil, token)
		env.AssertStatus(res, http.StatusOK)
		got := []uuid.UUID{}
		for _, link := range env.ParseResponse(res)["data"].([]any) {
			got = append(got, uuid.MustParse(link.(map[string]any)["resource_id"].(string)))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: listed links for %v, want %v", tc.name, got, tc.want)
		}
	}

	for _, query := range []string{
		"?resource_type=project&resource_id=" + folder.ID.String(),
		"?resource_type=folder&resource_id=nope",
		"?resource_type=folder",
		"?resource_id=" + folder.ID.String(),
	} {
		env.AssertStatus(env.Request(http.MethodGet, path+query, nil, token), http.StatusBadRequest)
	}
}

type shareLinkLookupCounter struct {
	sqlc.DBTX
	lookups int
}

func (c *shareLinkLookupCounter) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	if strings.HasPrefix(query, "-- name: GetShareLinkByToken ") {
		c.lookups++
	}
	return c.DBTX.QueryRow(ctx, query, args...)
}

func TestShareFolderContentsResolvesTokenOnce(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("share-lookup@test.com", "Owner", true)
	project := env.CreateProject(owner, "Lookup", "share-lookup")
	root := env.GetRootFolder(project)
	link := createFolderLink(t, env, "/api/v1/projects/"+project.Slug+"/share-links", env.GetToken(owner), root.ID, false)

	counter := &shareLinkLookupCounter{DBTX: env.DB.Pool}
	links := repository.NewShareRepository(&repository.DB{Pool: env.DB.Pool, Queries: sqlc.New(counter)})
	operations := files.New(files.Dependencies{
		Tree:       env.Tree,
		Projects:   env.ProjectRepo,
		Settings:   env.Settings,
		Storage:    env.StorageManager,
		ShareLinks: links,
	})
	shares := handler.NewShareHandler(operations, links, env.Tree, env.ProjectRepo,
		env.Settings, nil, nil, nil, handler.ShareUnlock{}, slog.New(slog.DiscardHandler), nil, "")
	router := chi.NewRouter()
	shares.RegisterPublicRoutes(router, router, nil)

	res := httptest.NewRecorder()
	router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/"+link+"/contents", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("listing shared folder returned %d, want 200", res.Code)
	}
	if counter.lookups != 1 {
		t.Errorf("listing shared folder resolved the token %d times, want 1", counter.lookups)
	}
}

func TestDropLinkUploadRechecksInstancePolicy(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := t.Context()
	owner := env.CreateUser("drop-policy@test.com", "Owner", true)
	project := env.CreateProject(owner, "Drop policy", "drop-policy")
	root := env.GetRootFolder(project)
	settings := env.Settings.Get()
	settings.ShareLinksEnabled = true
	settings.ShareAllowUploadLinks = true
	settings.ShareRequirePassword = false
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	token := createFolderLink(t, env, "/api/v1/projects/"+project.Slug+"/share-links", env.GetToken(owner), root.ID, true)

	for _, tc := range []struct {
		name   string
		change func(*service.Settings)
	}{
		{"public links disabled", func(s *service.Settings) { s.ShareLinksEnabled = false }},
		{"drop links disabled", func(s *service.Settings) { s.ShareAllowUploadLinks = false }},
		{"password required", func(s *service.Settings) { s.ShareRequirePassword = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := strings.ReplaceAll(tc.name, " ", "-") + ".txt"
			req := multipartObjectWrite(t, "/api/v1/s/"+token+"/upload", name, []byte("submission"))
			t.Cleanup(func() {
				if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
					t.Error(err)
				}
			})
			response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
				rr := httptest.NewRecorder()
				env.Router.ServeHTTP(rr, req)
				return rr
			}, func(pgx.Tx) {
				changed := settings
				tc.change(&changed)
				if err := env.Settings.Save(ctx, changed, owner.ID, nil); err != nil {
					t.Fatal(err)
				}
			})
			if response.Code != http.StatusNotFound {
				t.Errorf("upload after policy change returned %d, want 404: %s", response.Code, response.Body)
			}
			file, err := env.Tree.GetByNameInFolder(ctx, root.ID, name)
			if err != nil || file != nil {
				t.Fatalf("upload after policy change published a file: present=%v, err=%v", file != nil, err)
			}
		})
	}
}

func TestShareUploadUnlockCookieRequiresOrigin(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("drop-csrf@test.com", "Owner", true)
	project := env.CreateProject(owner, "Drop CSRF", "drop-csrf")
	root := env.GetRootFolder(project)
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}

	const password = "test drop password"
	created := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links", map[string]any{
		"resource_type": "folder", "resource_id": root.ID, "allow_upload": true, "password": password,
	}, env.GetToken(owner))
	env.AssertStatus(created, http.StatusCreated)
	token := env.ParseResponse(created)["data"].(map[string]any)["token"].(string)
	path := "/api/v1/s/" + token
	unlocked := env.Request(http.MethodPost, path+"/verify", map[string]string{"password": password}, "")
	env.AssertStatus(unlocked, http.StatusOK)
	cookies := unlocked.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "fm_share_unlock" {
		t.Fatal("verification did not issue a share unlock cookie")
	}

	upload := func(origin string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, err := form.CreateFormFile("file", "submission-"+strconv.FormatBool(origin != "")+".txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("submission")); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path+"/upload", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.AddCookie(cookies[0])
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		return res
	}
	env.AssertStatus(upload(""), http.StatusForbidden)
	env.AssertStatus(upload("http://localhost:8080"), http.StatusCreated)
}
