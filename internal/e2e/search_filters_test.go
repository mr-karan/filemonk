package e2e

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestSearchFilters(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	owner := env.CreateUser("filter-owner@test.com", "Owner", false)
	other := env.CreateUser("filter-other@test.com", "Other", false)
	project := env.CreateProject(owner, "Filters", "filters")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "report-folder", &root.ID)
	endpoint := "/api/v1/projects/" + project.Slug + "/search?"
	token := env.GetToken(owner)
	insert := func(folderID, userID uuid.UUID, name, mime, date string, size int64) uuid.UUID {
		t.Helper()
		id := repository.NewUUID()
		_, err := env.DB.Pool.Exec(t.Context(), `INSERT INTO files(id, folder_id, name, size_bytes, mime_type, storage_key, uploaded_by, updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8::timestamptz)`, id, folderID, name, size, mime, "search-fixture/"+id.String(), userID, date)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := insert(root.ID, owner.ID, "report.txt", "text/plain", "2026-01-01T00:00:00Z", 5)
	last := insert(folder.ID, owner.ID, "report.txt", "text/plain", "2026-01-01T23:59:59.999999Z", 10)
	insert(root.ID, other.ID, "report.json", "application/json", "2026-01-02T00:00:00Z", 20)
	insert(root.ID, other.ID, "literal%_report.txt", "text/plain", "2026-01-01T12:00:00Z", 0)
	search := func(t *testing.T, values url.Values) repository.ProjectSearchResult {
		t.Helper()
		rr := env.Request(http.MethodGet, endpoint+values.Encode(), nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("search: %d %s", rr.Code, rr.Body.String())
		}
		var response struct {
			Data repository.ProjectSearchResult `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data
	}
	t.Run("search returns public file and folder fields", func(t *testing.T) {
		rr := env.Request(http.MethodGet, endpoint+"q=report", nil, token)
		env.AssertStatus(rr, http.StatusOK)
		var response struct {
			Data struct {
				Files   []map[string]json.RawMessage
				Folders []map[string]json.RawMessage
				Total   int
			}
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response.Data.Total != 5 || len(response.Data.Files) != 4 || len(response.Data.Folders) != 1 {
			t.Fatalf("unexpected search response: %s", rr.Body.String())
		}
		assertFields := func(item map[string]json.RawMessage, fields []string) {
			t.Helper()
			if len(item) != len(fields) {
				t.Fatalf("expected fields %v, got %v", fields, item)
			}
			for _, field := range fields {
				if _, ok := item[field]; !ok {
					t.Errorf("missing field %q", field)
				}
			}
		}
		assertFields(response.Data.Files[0], []string{
			"revision_id", "revision_number", "content_created_at", "id", "folder_id",
			"name", "size_bytes", "mime_type", "uploaded_by", "created_at", "updated_at",
		})
		assertFields(response.Data.Folders[0], []string{
			"id", "project_id", "parent_id", "name", "path", "created_by", "created_at", "updated_at",
		})
	})

	t.Run("combined filters include both ends of a UTC date", func(t *testing.T) {
		result := search(t, url.Values{"q": {"report"}, "mime": {"text/*"}, "uploader": {owner.ID.String()},
			"modified_from": {"2026-01-01"}, "modified_to": {"2026-01-01"}, "min_size": {"5"}, "max_size": {"10"}})
		if result.Total != 2 || len(result.Files) != 2 || len(result.Folders) != 0 {
			t.Fatalf("wrong result: %+v", result)
		}
		ids := map[uuid.UUID]bool{}
		for _, file := range result.Files {
			ids[file.ID] = true
		}
		if !ids[first] || !ids[last] {
			t.Fatal("date boundary excluded")
		}
	})
	t.Run("filter-only searches preserve zero and literal wildcards", func(t *testing.T) {
		result := search(t, url.Values{"max_size": {"0"}})
		if result.Total != 1 || result.Files[0].SizeBytes != 0 {
			t.Fatal("zero-byte filter failed")
		}
		result = search(t, url.Values{"q": {"%_"}})
		if result.Total != 1 || result.Files[0].Name != "literal%_report.txt" {
			t.Fatal("wildcards were not literal")
		}
	})
	t.Run("folder scope excludes siblings and other projects", func(t *testing.T) {
		result := search(t, url.Values{"mime": {"text/*"}, "folder_id": {folder.ID.String()}})
		if result.Total != 1 || result.Files[0].ID != last {
			t.Fatal("folder scope leaked a sibling")
		}
		foreign := env.CreateProject(other, "Private", "search-private")
		foreignRoot := env.GetRootFolder(foreign)
		insert(foreignRoot.ID, other.ID, "report.txt", "text/plain", "2026-01-01T00:00:00Z", 5)
		result = search(t, url.Values{"mime": {"text/*"}, "folder_id": {foreignRoot.ID.String()}})
		if result.Total != 0 {
			t.Fatal("foreign folder leaked results")
		}
	})
	t.Run("mixed results share one deterministic page boundary", func(t *testing.T) {
		seen := map[uuid.UUID]bool{}
		for offset := 0; offset < 5; offset += 2 {
			result := search(t, url.Values{"q": {"report"}, "limit": {"2"}, "offset": {strconv.Itoa(offset)}})
			if result.Total != 5 || len(result.Files)+len(result.Folders) > 2 {
				t.Fatalf("incorrect page: %+v", result)
			}
			for _, file := range result.Files {
				if seen[file.ID] {
					t.Fatal("duplicate file across pages")
				}
				seen[file.ID] = true
			}
			for _, folder := range result.Folders {
				if seen[folder.ID] {
					t.Fatal("duplicate folder across pages")
				}
				seen[folder.ID] = true
			}
		}
		if len(seen) != 5 {
			t.Fatalf("missing results: %d", len(seen))
		}
		result := search(t, url.Values{"q": {"report"}, "offset": {"100"}})
		if result.Total != 5 || len(result.Files)+len(result.Folders) != 0 {
			t.Fatal("out-of-range page lost its total")
		}
	})
	t.Run("bad ranges and excessive pagination are rejected", func(t *testing.T) {
		for _, query := range []string{"min_size=-1", "min_size=10&max_size=1", "modified_from=bad", "modified_from=2026-01-02&modified_to=2026-01-01", "offset=10001", "limit=201", "uploader=bad", "mime=bad", "type=folder&min_size=0"} {
			env.AssertStatus(env.Request(http.MethodGet, endpoint+"search=1&"+query, nil, token), http.StatusBadRequest)
		}
	})
	t.Run("resource grants do not expand project search access", func(t *testing.T) {
		grant := &model.ShareGrant{ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
			SubjectType: model.ShareSubjectUser, SubjectID: other.ID, Role: model.RoleViewer, CreatedBy: owner.ID}
		if err := env.CreateShareGrant(t.Context(), grant); err != nil {
			t.Fatal(err)
		}
		env.AssertStatus(env.Request(http.MethodGet, endpoint+"min_size=0", nil, env.GetToken(other)), http.StatusForbidden)
		memberPath := "/api/v1/projects/" + project.Slug + "/members"
		env.AssertStatus(env.Request(http.MethodPost, memberPath, map[string]string{"email": other.Email, "role": "viewer"}, token), http.StatusCreated)
		env.AssertStatus(env.Request(http.MethodGet, endpoint+"min_size=0", nil, env.GetToken(other)), http.StatusOK)
		env.AssertStatus(env.Request(http.MethodDelete, memberPath+"/"+other.ID.String(), nil, token), http.StatusNoContent)
		env.AssertStatus(env.Request(http.MethodGet, endpoint+"min_size=0", nil, env.GetToken(other)), http.StatusForbidden)
	})
	t.Run("trash and expired files are excluded before counts", func(t *testing.T) {
		expired := insert(root.ID, owner.ID, "expired-report.txt", "text/plain", "2026-01-01T00:00:00Z", 5)
		if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE files SET expires_at = $2 WHERE id = $1`, expired, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/projects/"+project.Slug+"/files/"+first.String(), nil, token), http.StatusNoContent)
		result := search(t, url.Values{"q": {"report"}, "min_size": {"0"}})
		if result.Total != 3 {
			t.Fatalf("trash/expiry leaked: %d", result.Total)
		}
	})
}

func TestSearchFilterQueryPlan(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	user := env.CreateUser("search-plan@test.com", "Planner", false)
	project := env.CreateProject(user, "Search plan", "search-plan")
	root := env.GetRootFolder(project)
	_, err := env.DB.Pool.Exec(t.Context(), `INSERT INTO files(folder_id, name, size_bytes, mime_type, storage_key, uploaded_by)
		SELECT $1, 'document-' || n || '.txt', n, CASE WHEN n % 2 = 0 THEN 'text/plain' ELSE 'application/pdf' END,
		'search-plan/' || n, $2 FROM generate_series(1,10000) n`, root.ID, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `ANALYZE files`); err != nil {
		t.Fatal(err)
	}
	rr := env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug+"/search?mime=text/*&min_size=9000&max_size=10000", nil, env.GetToken(user))
	env.AssertStatus(rr, http.StatusOK)
	conn, err := env.DB.Pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var statement string
	if err := conn.QueryRow(t.Context(), `SELECT statement FROM pg_prepared_statements WHERE statement LIKE '-- name: SearchProjectEntries%' LIMIT 1`).Scan(&statement); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(t.Context(), "EXPLAIN (ANALYZE, BUFFERS) "+statement, project.ID, "", "%", nil, nil, nil, "text/%", nil, int64(9000), int64(10000), true, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		t.Log(line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
