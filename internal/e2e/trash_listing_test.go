package e2e

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestTrashIsReadInPages(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("trash-pages@test.com", "Owner", false)
	project := env.CreateProject(owner, "Trash pages", "trash-pages")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	url := "/api/v1/projects/trash-pages/trash"

	// Entries that were deleted at the same moment need a stable order too.
	trashFolders := func(count int, prefix string) {
		t.Helper()
		if _, err := env.DB.Pool.Exec(t.Context(), `
			INSERT INTO folders (project_id, parent_id, name, path, created_by, deleted_at)
			SELECT $1, $2, $5 || i, '/' || $5 || i, $3, '2026-01-01T00:00:00Z'
			FROM generate_series(1, $4::integer) AS i`, project.ID, root.ID, owner.ID, count, prefix); err != nil {
			t.Fatal(err)
		}
	}
	trashFolders(1001, "old-")

	whole := listTrash(t, env, project.Slug, token)
	if len(whole) != 1001 {
		t.Errorf("the whole trash = %d entries, want all 1001", len(whole))
	}

	var paged []trashEntry
	for _, offset := range []int{0, 1000, 2000} {
		page := env.Request(http.MethodGet, url+"?limit=1000&offset="+strconv.Itoa(offset), nil, token)
		env.AssertStatus(page, http.StatusOK)
		body := env.ParseResponse(page)
		want := map[string]any{"total": 1001.0, "limit": 1000.0, "offset": float64(offset)}
		if got, _ := body["page"].(map[string]any); !maps.Equal(got, want) {
			t.Errorf("page at %d reports %v, want %v", offset, got, want)
		}
		for _, entry := range body["data"].([]any) {
			paged = append(paged, trashEntry{Name: entry.(map[string]any)["name"].(string)})
		}
	}
	if !slices.EqualFunc(paged, whole, func(a, b trashEntry) bool { return a.Name == b.Name }) {
		t.Errorf("the pages hold %d entries, want the same ones in the same order as the whole trash", len(paged))
	}

	for _, query := range []string{"limit=0", "limit=1001"} {
		assertRefused(t, env.Request(http.MethodGet, url+"?"+query, nil, token), "limit must be between 1 and 1000")
	}

	assertRefused(t, env.Request(http.MethodGet, url+"?offset=1", nil, token), "offset needs limit, between 1 and 1000")

	trashFolders(9000, "more-")
	assertRefused(t, env.Request(http.MethodGet, url, nil, token), "limit and offset")
}
