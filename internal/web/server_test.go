package web_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func webTestEnv(t *testing.T) *testutil.TestEnv {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to run database-backed page tests")
	}
	return testutil.NewTestEnv(t)
}

func TestLoginPageRendersCurrentUploadPolicy(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("settings-admin@example.com", "Admin", true)
	original := env.Settings.Get()

	for _, ext := range []string{".pdf", ".txt"} {
		settings := original
		settings.AllowedFileExtensions = []string{ext}
		if err := env.Settings.Save(t.Context(), settings, admin.ID, nil); err != nil {
			t.Fatal(err)
		}

		res := env.Request(http.MethodGet, "/login", nil, "")
		if res.Code != http.StatusOK {
			t.Fatalf("login status = %d: %s", res.Code, res.Body.String())
		}
		if !strings.Contains(res.Body.String(), `"allowedExtensions":["`+ext+`"]`) {
			t.Errorf("login page did not render the current upload extension %q", ext)
		}
	}
}

func TestJobErrorStaysInItsSortableRow(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("jobs-admin@example.com", "Admin", true)
	errText := "storage reconciliation failed"
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE background_jobs SET status = 'failed', last_error = $1 WHERE id = 'storage_reconciler'", errText); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/jobs", nil)
	req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(admin)})
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("jobs status = %d", res.Code)
	}
	_, remaining, found := strings.Cut(res.Body.String(), `data-name="storage_reconciler"`)
	row, _, _ := strings.Cut(remaining, "</tr>")
	if !found || !strings.Contains(row, `role="alert"`) || !strings.Contains(row, errText) {
		t.Error("job's error is not visible inside its own sortable row")
	}
	if !strings.Contains(row, "Every 30 minutes") {
		t.Error("reconciliation schedule should be described in minutes")
	}
}

func TestLargeFolderIsServedInPages(t *testing.T) {
	env := webTestEnv(t)
	owner := env.CreateUser("large-folder@example.com", "Owner", false)
	grantee := env.CreateUser("large-folder-grantee@example.com", "Grantee", false)
	project := env.CreateProject(owner, "Large folder", "large-folder")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Scans", &root.ID)
	env.CreateFolder(project, owner, "Inside", &folder.ID)
	// The folder and 200 files are one more than a page holds.
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO files (folder_id, name, size_bytes, mime_type, storage_key, checksum_sha256, uploaded_by)
		SELECT $1, 'scan-' || i || '.pdf', i, 'application/pdf', 'large-folder/' || i, repeat('0', 64), $2
		FROM generate_series(1, 200) AS i`, folder.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: grantee.ID, Role: model.RoleViewer, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	created := env.Request(http.MethodPost, "/api/v1/projects/large-folder/share-links", map[string]any{
		"resource_type": "folder", "resource_id": folder.ID,
	}, env.GetToken(owner))
	env.AssertStatus(created, http.StatusCreated)
	link := env.ParseResponse(created)["data"].(map[string]any)["token"].(string)

	get := func(path string, user *model.User) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "text/html")
		if user != nil {
			req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(user)})
		}
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", path, res.Code, res.Body.String())
		}
		return res.Body.String()
	}
	rows := func(body string) []string {
		var names []string
		for _, match := range regexp.MustCompile(`data-cy="entry-row"\s+data-name="([^"]*)"`).FindAllStringSubmatch(body, -1) {
			names = append(names, match[1])
		}
		return names
	}

	projectURL := "/p/large-folder/folders/" + folder.ID.String()
	for _, tc := range []struct {
		name, path string
		user       *model.User
	}{
		{"project", projectURL, owner},
		{"shared", "/shared/folders/" + folder.ID.String(), grantee},
		{"public", "/s/" + link, nil},
		{"public contents", "/api/v1/s/" + link + "/contents", nil},
	} {
		first, last := rows(get(tc.path, tc.user)), rows(get(tc.path+"?page=2", tc.user))
		if len(first) != 200 || first[0] != "Inside" || len(last) != 1 {
			t.Errorf("%s: pages hold %d and %d rows, want 200 with the folder first, then 1", tc.name, len(first), len(last))
		}
		if past := rows(get(tc.path+"?page=9", tc.user)); !slices.Equal(past, last) {
			t.Errorf("%s: a page past the end shows %q, want the last page", tc.name, past)
		}
	}

	body := get(projectURL, owner)
	if !strings.Contains(body, "1 folder · 200 files") {
		t.Error("the subtitle does not count the whole folder")
	}
	if got := rows(body); !slices.Equal(got[1:4], []string{"scan-1.pdf", "scan-2.pdf", "scan-3.pdf"}) {
		t.Errorf("names start %q, want natural order", got[1:4])
	}
	if got := rows(get(projectURL+"?sort=size&dir=desc", owner)); !slices.Equal(got[:2], []string{"Inside", "scan-200.pdf"}) {
		t.Errorf("largest first starts %q", got[:2])
	}
}
