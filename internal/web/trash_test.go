package web_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/middleware"
)

func TestTrashPageReachesEveryEntry(t *testing.T) {
	env := webTestEnv(t)
	owner := env.CreateUser("trash-page@example.com", "Owner", false)
	project := env.CreateProject(owner, "Trash page", "trash-page")
	root := env.GetRootFolder(project)
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO folders (project_id, parent_id, name, path, created_by, deleted_at)
		SELECT $1, $2, 'old-' || i, '/old-' || i, $3, now() - i * interval '1 second'
		FROM generate_series(1, 501) AS i`, project.ID, root.ID, owner.ID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, query string
		rows        int
		want        []string
		unwanted    string
	}{
		{"first", "", 500, []string{"501 items", "/p/trash-page/trash?page=2", "Empty trash"}, `data-name="old-501"`},
		// Emptying the trash from here would also delete the first page.
		{"second", "?page=2", 1, []string{"501 items", "/p/trash-page/trash?page=1", `data-name="old-501"`}, "Empty trash"},
		{"past the end", "?page=9", 1, []string{`data-name="old-501"`}, "The trash is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/p/trash-page/trash"+tc.query, nil)
			req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(owner)})
			res := httptest.NewRecorder()
			env.Router.ServeHTTP(res, req)
			env.AssertStatus(res, http.StatusOK)
			body := res.Body.String()
			if rows := strings.Count(body, `data-cy="trash-row"`); rows != tc.rows {
				t.Errorf("the page lists %d entries, want %d", rows, tc.rows)
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("the page lacks %q", want)
				}
			}
			if strings.Contains(body, tc.unwanted) {
				t.Errorf("the page has %q", tc.unwanted)
			}
		})
	}
}
