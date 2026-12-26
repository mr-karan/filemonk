package web_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/middleware"
)

// The API refuses to return a folder this large in one answer. Its page opens.
func TestFolderAboveTheAPILimitStillOpens(t *testing.T) {
	env := webTestEnv(t)
	owner := env.CreateUser("above-api-limit@example.com", "Owner", false)
	project := env.CreateProject(owner, "Above the API limit", "above-api-limit")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Many", &root.ID)
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO files (folder_id, name, size_bytes, mime_type, storage_key, checksum_sha256, uploaded_by)
		SELECT $1, 'scan-' || i || '.pdf', i, 'application/pdf', 'above-api-limit/' || i, repeat('0', 64), $2
		FROM generate_series(1, 10001) AS i`, folder.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	created := env.Request(http.MethodPost, "/api/v1/projects/above-api-limit/share-links", map[string]any{
		"resource_type": "folder", "resource_id": folder.ID,
	}, env.GetToken(owner))
	env.AssertStatus(created, http.StatusCreated)
	link := env.ParseResponse(created)["data"].(map[string]any)["token"].(string)

	for _, path := range []string{
		"/p/above-api-limit/folders/" + folder.ID.String(),
		"/s/" + link,
		"/api/v1/s/" + link + "/contents",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "text/html")
		req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(owner)})
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Errorf("GET %s returned %d: %.200s", path, res.Code, res.Body.String())
		}
	}
}
