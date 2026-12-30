package handler_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/testutil"
)

func handlerTestEnv(t *testing.T) *testutil.TestEnv {
	t.Helper()
	testutil.RequireDatabase(t)
	return testutil.NewTestEnv(t)
}

func TestFolderRetentionDays(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("retention-owner@example.com", "Owner", true)
	project := env.CreateProject(owner, "Retention", "retention-test")
	token := env.GetToken(owner)
	base := "/api/v1/projects/" + project.Slug + "/folders"

	for _, tc := range []struct {
		name string
		days any
		want int
	}{
		{"omitted", nil, http.StatusCreated},
		{"one day", 1, http.StatusCreated},
		{"zero", 0, http.StatusBadRequest},
		{"negative", -1, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"name": tc.name}
			if tc.days != nil {
				body["default_ttl_days"] = tc.days
			}
			res := env.Request(http.MethodPost, base, body, token)
			if res.Code != tc.want {
				t.Fatalf("create returned %d, want %d: %s", res.Code, tc.want, res.Body.String())
			}
			if tc.days == 1 {
				data, ok := env.ParseResponse(res)["data"].(map[string]any)
				if got := data["default_ttl_days"]; !ok || got != float64(1) {
					t.Errorf("created retention = %v, want one day", got)
				}
			}
		})
	}
}

func TestEntryUpdateRoutes(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("entry-owner@example.com", "Owner", true)
	project := env.CreateProject(owner, "Entries", "entry-test")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "original", &root.ID)
	target := env.CreateFolder(project, owner, "target", &root.ID)
	file := env.CreateFile(folder, owner, "original.txt", []byte("content"))
	token := env.GetToken(owner)
	base := "/api/v1/projects/" + project.Slug
	folderURL := base + "/folders/" + folder.ID.String()
	fileURL := base + "/files/" + file.ID.String()
	expires := time.Now().Add(time.Hour).UTC()

	for _, tc := range []struct {
		name string
		path string
		body map[string]any
		want int
	}{
		{"empty folder update", folderURL, map[string]any{}, 400},
		{"empty file update", fileURL, map[string]any{}, 400},
		{"folder update names an unknown field", folderURL, map[string]any{"name": "renamed", "folder_id": target.ID}, 400},
		{"file update names an unknown field", fileURL, map[string]any{"name": "renamed.txt", "parent_id": target.ID}, 400},
		{"folder retention both ways", folderURL, map[string]any{"clear_ttl": true, "default_ttl_days": 5}, 400},
		{"folder moved two ways", folderURL, map[string]any{"parent_id": target.ID, "parent_path": "/target"}, 400},
		{"file moved two ways", fileURL, map[string]any{"folder_id": target.ID, "folder_path": "/target"}, 400},
		{"folder rename", folderURL, map[string]any{"name": "renamed"}, 200},
		{"folder move", folderURL, map[string]any{"parent_id": target.ID}, 200},
		{"folder retention", folderURL, map[string]any{"default_ttl_days": 30}, 200},
		{"file rename", fileURL, map[string]any{"name": "renamed.txt"}, 200},
		{"file move", fileURL, map[string]any{"folder_id": target.ID}, 200},
		{"file metadata", fileURL, map[string]any{"expires_at": expires}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := env.Request(http.MethodPatch, tc.path, tc.body, token)
			env.AssertStatus(res, tc.want)
		})
	}

	gotFolder, err := env.Tree.GetFolder(t.Context(), folder.ID)
	if err != nil || gotFolder == nil || gotFolder.Path != "/target/renamed" ||
		gotFolder.DefaultTTLDays == nil || *gotFolder.DefaultTTLDays != 30 {
		t.Errorf("updated folder = %+v, %v, want /target/renamed with 30-day retention", gotFolder, err)
	}
	gotFile, err := env.Tree.GetFile(t.Context(), file.ID)
	if err != nil || gotFile == nil || gotFile.ExpiresAt == nil ||
		!gotFile.ExpiresAt.Equal(expires.Truncate(time.Microsecond)) {
		t.Errorf("updated file = %+v, %v, want expiry %v", gotFile, err, expires)
	}

	res := env.Request(http.MethodGet, fileURL, nil, token)
	env.AssertStatus(res, http.StatusOK)
	data, ok := env.ParseResponse(res)["data"].(map[string]any)
	if !ok || data["name"] != "renamed.txt" || data["folder_id"] != target.ID.String() {
		t.Fatalf("file GET did not expose the expected public fields: %s", res.Body.String())
	}
	if _, exists := data["storage_key"]; exists {
		t.Error("file GET exposed storage_key")
	}
}
