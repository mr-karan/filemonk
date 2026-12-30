package e2e

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestListsRejectOffsetsOutOfRange(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("offsets@test.com", "Admin", true)
	project := env.CreateProject(admin, "Offsets", "offsets")
	file := env.CreateFile(env.GetRootFolder(project), admin, "notes.txt", []byte("notes"))
	token := env.GetToken(admin)

	for _, path := range []string{
		"/api/v1/users?",
		"/api/v1/users/search?q=admin&",
		"/api/v1/groups?",
		"/api/v1/service-accounts?",
		"/api/v1/tokens?",
		"/api/v1/projects?",
		"/api/v1/projects/offsets/audit?",
		"/api/v1/projects/offsets/files/" + file.ID.String() + "/activity?",
		"/api/v1/shared?",
		"/api/v1/admin/personal-workspaces?",
		"/api/v1/admin/jobs/object_reaper/runs?",
	} {
		// 4294967295 does not fit the database's 32-bit offset and wraps to -1.
		for _, offset := range []string{"-1", "4294967295"} {
			if res := env.Request(http.MethodGet, path+"offset="+offset, nil, token); res.Code != http.StatusBadRequest {
				t.Errorf("GET %soffset=%s returned %d, want 400", path, offset, res.Code)
			}
		}
		for _, limit := range []string{"0", "-1", "9999", "ten", ""} {
			assertRefused(t, env.Request(http.MethodGet, path+"limit="+limit, nil, token), "limit must be between 1 and ")
		}
		if res := env.Request(http.MethodGet, path+"offset=1", nil, token); res.Code != http.StatusOK {
			t.Errorf("GET %soffset=1 returned %d, want 200 with the default limit", path, res.Code)
		}
	}
}

func TestShareLinkRejectsDownloadLimitBelowOne(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("download-limit@test.com", "Owner", true)
	project := env.CreateProject(owner, "Download limit", "download-limit")
	root := env.GetRootFolder(project)

	for limit, want := range map[int]int{-1: http.StatusBadRequest, 0: http.StatusBadRequest, 1: http.StatusCreated} {
		res := env.Request(http.MethodPost, "/api/v1/projects/download-limit/share-links", map[string]any{
			"resource_type": "folder", "resource_id": root.ID, "max_downloads": limit,
		}, env.GetToken(owner))
		if res.Code != want {
			t.Errorf("max_downloads %d returned %d, want %d: %s", limit, res.Code, want, res.Body.String())
		}
	}
}

func TestNamesCannotBeBlank(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("names@test.com", "Admin", true)
	member := env.CreateUser("named@test.com", "Member", false)
	env.CreateProject(admin, "Named project", "named-project")
	team := env.CreateGroup(admin, "Named team")
	token := env.GetToken(admin)

	account := env.Request(http.MethodPost, "/api/v1/service-accounts", map[string]string{"name": "Named account"}, token)
	env.AssertStatus(account, http.StatusCreated)
	accountID := env.ParseResponse(account)["data"].(map[string]any)["id"].(string)

	for _, target := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/users"},
		{http.MethodPatch, "/api/v1/users/" + member.ID.String()},
		{http.MethodPost, "/api/v1/service-accounts"},
		{http.MethodPatch, "/api/v1/service-accounts/" + accountID},
		{http.MethodPost, "/api/v1/groups"},
		{http.MethodPatch, "/api/v1/groups/" + team.ID.String()},
		{http.MethodPost, "/api/v1/projects"},
		{http.MethodPatch, "/api/v1/projects/named-project"},
	} {
		for _, name := range []string{"", "  "} {
			body := map[string]string{"name": name, "email": "new@test.com", "slug": "blank-name"}
			if res := env.Request(target.method, target.path, body, token); res.Code != http.StatusBadRequest {
				t.Errorf("%s %s with name %q returned %d, want 400", target.method, target.path, name, res.Code)
			}
		}
	}

	res := env.Request(http.MethodPatch, "/api/v1/users/"+member.ID.String(), map[string]string{"name": " Renamed "}, token)
	env.AssertStatus(res, http.StatusOK)
	if name := env.ParseResponse(res)["data"].(map[string]any)["name"]; name != "Renamed" {
		t.Errorf("renamed user is called %q, want %q", name, "Renamed")
	}

	// Older versions stored blank names, so sending one back is not a rename.
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE groups SET name = ' ' WHERE id = $1`, team.ID); err != nil {
		t.Fatal(err)
	}
	res = env.Request(http.MethodPatch, "/api/v1/groups/"+team.ID.String(), map[string]string{"name": " ", "description": "New"}, token)
	env.AssertStatus(res, http.StatusOK)
	if saved := env.ParseResponse(res)["data"].(map[string]any); saved["name"] != " " || saved["description"] != "New" {
		t.Errorf("saved team = %q, %q, want the stored name and the new description", saved["name"], saved["description"])
	}
}

type failedRow struct{}

func (failedRow) Scan(...any) error { return errors.New("database unavailable") }

func TestDatabaseFailureIsNotReportedAsMissing(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("lookup-failure@test.com", "Owner", true)
	project := env.CreateProject(owner, "Lookup failure", "lookup-failure")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "notes.txt", []byte("notes"))
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}

	linksPath := "/api/v1/projects/lookup-failure/share-links"
	folderLink := createFolderLink(t, env, linksPath, env.GetToken(owner), root.ID, false)
	dropLink := createFolderLink(t, env, linksPath, env.GetToken(owner), root.ID, true)
	res := env.Request(http.MethodPost, linksPath, map[string]any{"resource_type": "file", "resource_id": file.ID}, env.GetToken(owner))
	env.AssertStatus(res, http.StatusCreated)
	fileLink := env.ParseResponse(res)["data"].(map[string]any)["token"].(string)

	// Only the file and folder lookups fail, so the links themselves resolve.
	tree := repository.NewTreeStore(&repository.DB{Pool: env.DB.Pool, Queries: sqlc.New(queryRowHook{
		DBTX:     env.DB.Pool,
		queryRow: func(context.Context, string, ...any) pgx.Row { return failedRow{} },
	})}, false)
	operations := files.New(files.Dependencies{
		Tree: tree, Projects: env.ProjectRepo, Settings: env.Settings, Storage: env.StorageManager, ShareLinks: env.ShareLinkRepo,
	})
	router := chi.NewRouter()
	handler.NewShareHandler(operations, env.ShareLinkRepo, tree, env.ProjectRepo,
		env.Settings, nil, nil, nil, handler.ShareUnlock{}, slog.New(slog.DiscardHandler), nil, "").
		RegisterPublicRoutes(router, router, nil)
	grants := handler.NewShareGrantHandler(operations, &service.ShareGrants{Grants: env.ShareGrantRepo, Tree: tree, Users: env.UserRepo, Groups: env.GroupRepo})
	router.Get("/grants", func(w http.ResponseWriter, r *http.Request) {
		grants.List(w, r.WithContext(middleware.WithProject(r.Context(), project)))
	})

	for _, request := range []struct{ name, method, path string }{
		{"file grants", http.MethodGet, "/grants?resource_type=file&resource_id=" + file.ID.String()},
		{"folder grants", http.MethodGet, "/grants?resource_type=folder&resource_id=" + root.ID.String()},
		{"file link", http.MethodGet, "/" + fileLink},
		{"folder link", http.MethodGet, "/" + folderLink},
		{"folder link contents", http.MethodGet, "/" + folderLink + "/contents"},
		{"folder link file", http.MethodGet, "/" + folderLink + "/files/" + file.ID.String() + "/download"},
		{"drop link upload", http.MethodPost, "/" + dropLink + "/upload"},
	} {
		t.Run(request.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, httptest.NewRequest(request.method, request.path, strings.NewReader("")))
			if rr.Code != http.StatusInternalServerError {
				t.Errorf("returned %d, want 500: %s", rr.Code, rr.Body.String())
			}
		})
	}
}
