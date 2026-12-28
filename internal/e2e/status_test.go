package e2e

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const (
	statusAPI  = "/api/v1/admin/status"
	statusPage = "/admin/status"
)

// readStatus returns the API answer and the page, which must both load.
func readStatus(t *testing.T, env *testutil.TestEnv, token string) (service.Status, string) {
	t.Helper()
	page := workspaceSession(env, statusPage, token)
	env.AssertStatus(page, http.StatusOK)
	res := env.Request(http.MethodGet, statusAPI, nil, token)
	env.AssertStatus(res, http.StatusOK)
	var answer struct{ Data service.Status }
	if err := json.Unmarshal(res.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page.Body.String()+res.Body.String(), env.StoragePath) {
		t.Error("the status names a path on the server")
	}
	return answer.Data, page.Body.String()
}

// problems leaves out email, which other tests in this process can drop.
func problems(status service.Status) (titles []string) {
	for _, problem := range status.Health.Problems {
		if problem.URL != "/admin/settings/mail" {
			titles = append(titles, problem.Title)
		}
	}
	return titles
}

func TestStatusCountsWhatIsStored(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	token := env.GetToken(admin)
	second, err := storage.NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.StorageManager.RegisterBackend(model.StorageBackendS3, storagetest.NewFaultyBackend(second))
	saveWorkspaceSettings(t, env, token, map[string]any{"personal_workspaces_enabled": true, "default_project_quota_bytes": 100})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := env.DB.Pool.Exec(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Each project has a current file, one with an old version, and the same
	// two in the trash.
	size := 0
	fill := func(project *model.Project) {
		t.Helper()
		root := env.GetRootFolder(project)
		path := "/api/v1/projects/" + project.Slug + "/files"
		for _, name := range []string{"kept", "kept-version", "trashed", "trashed-version"} {
			size++
			file := env.CreateFile(root, admin, name, []byte(strings.Repeat("x", size)))
			if strings.HasSuffix(name, "version") {
				res := sendStorageRequest(env, fileTTLMultipart(t, path, token, name, "", map[string]string{
					"folder_id": root.ID.String(), "conflict_policy": "replace", "replace_file_id": file.ID.String(),
				}))
				env.AssertStatus(res, http.StatusCreated)
			}
			if strings.HasPrefix(name, "trashed") {
				env.AssertStatus(env.Request(http.MethodDelete, path+"/"+file.ID.String(), nil, token), http.StatusNoContent)
			}
		}
	}
	reports, archive := env.CreateProject(admin, "Reports", "reports"), env.CreateProject(admin, "Archive", "archive")
	exec(`UPDATE projects SET storage_backend = 's3' WHERE id = $1`, archive.ID)
	archive.StorageBackend = model.StorageBackendS3
	workspace := openWorkspace(t, env, token)
	for _, project := range []*model.Project{reports, archive, &workspace} {
		fill(project)
	}
	exec(`UPDATE files SET content_created_at = NOW() - INTERVAL '31 days' WHERE name = 'kept'`)

	status, page := readStatus(t, env, token)
	if status.Storage == nil {
		t.Fatal("no storage totals")
	}
	const live = `FROM files f JOIN folders o ON o.id = f.folder_id JOIN projects p ON p.id = o.project_id WHERE f.deleted_at IS NULL`
	const versions = `FROM file_revisions v JOIN files f ON f.id = v.file_id JOIN projects p ON p.id = v.project_id WHERE f.deleted_at IS NULL`
	for _, check := range []struct {
		name, query string
		got         int64
	}{
		{"current files", `SELECT COUNT(*) ` + live, status.Storage.Current.Files},
		{"current bytes", `SELECT SUM(f.size_bytes) ` + live, status.Storage.Current.Bytes},
		{"old versions", `SELECT COUNT(*) ` + versions, status.Storage.OldVersions.Files},
		{"old version bytes", `SELECT SUM(v.size_bytes) ` + versions, status.Storage.OldVersions.Bytes},
		{"trashed files", `SELECT COUNT(*) FROM files WHERE deleted_at IS NOT NULL`, status.Storage.Trash.Files},
		{
			"trashed bytes",
			`SELECT (SELECT SUM(size_bytes) FROM files WHERE deleted_at IS NOT NULL) +
			(SELECT SUM(size_bytes) FROM file_revisions WHERE file_id IN (SELECT id FROM files WHERE deleted_at IS NOT NULL))`,
			status.Storage.Trash.Bytes,
		},
		{"added files", `SELECT COUNT(*) ` + live + ` AND f.name <> 'kept'`, status.Storage.Added.Files},
		{"added bytes", `SELECT SUM(f.size_bytes) ` + live + ` AND f.name <> 'kept'`, status.Storage.Added.Bytes},
	} {
		var want int64
		if err := env.DB.Pool.QueryRow(t.Context(), check.query).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if check.got != want || want == 0 {
			t.Errorf("%s = %d, want %d", check.name, check.got, want)
		}
	}

	if len(status.Storage.Projects) != 3 {
		t.Fatalf("largest projects = %+v", status.Storage.Projects)
	}
	var share float64
	for i, project := range status.Storage.Projects {
		var used, files int64
		if err := env.DB.Pool.QueryRow(t.Context(), `SELECT project_storage_used(p.id),
			(SELECT COUNT(*) `+live+` AND p.slug = $1) FROM projects p WHERE p.slug = $1`, project.Slug).Scan(&used, &files); err != nil {
			t.Fatal(err)
		}
		if project.Bytes != used || project.Files != files || used == 0 {
			t.Errorf("%s: %d bytes in %d files, want %d in %d", project.Name, project.Bytes, project.Files, used, files)
		}
		if i > 0 && project.Bytes > status.Storage.Projects[i-1].Bytes {
			t.Error("the largest project is not first")
		}
		if project.Personal != (project.Slug == workspace.Slug) {
			t.Errorf("%s: personal = %t", project.Name, project.Personal)
		}
		if !project.Personal && project.LimitBytes != 100 {
			t.Errorf("%s: limit = %d", project.Name, project.LimitBytes)
		}
		share += project.Percent
	}
	if share < 99.9 || share > 100.1 {
		t.Errorf("the shares add up to %f", share)
	}

	if len(status.Storage.Locations) != 2 {
		t.Fatalf("locations = %+v", status.Storage.Locations)
	}
	for _, location := range status.Storage.Locations {
		var projects, files, bytes int64
		if err := env.DB.Pool.QueryRow(t.Context(), `SELECT COUNT(DISTINCT p.id), COUNT(*) FILTER (WHERE f.deleted_at IS NULL),
			SUM(f.size_bytes + COALESCE((SELECT SUM(size_bytes) FROM file_revisions WHERE file_id = f.id), 0))
			FROM files f JOIN folders o ON o.id = f.folder_id JOIN projects p ON p.id = o.project_id
			WHERE p.storage_backend = $1`, location.Type).Scan(&projects, &files, &bytes); err != nil {
			t.Fatal(err)
		}
		if location.Projects != projects || location.Files != files || location.Bytes != bytes {
			t.Errorf("%+v, want %d projects, %d files, %d bytes", location, projects, files, bytes)
		}
		if (location.FreeBytes != nil) != (location.Type == model.StorageBackendLocal) {
			t.Errorf("%s: free space = %v", location.Type, location.FreeBytes)
		}
	}

	if got := problems(status); len(got) > 0 {
		t.Errorf("problems = %q", got)
	}
	for _, want := range []string{"Admin&#39;s workspace", "Reports", "Local disk", "Not limited"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not show %q", want)
		}
	}

	// Totals are kept, so a second look does not read the tables again.
	env.CreateFile(env.GetRootFolder(reports), admin, "later", []byte("x"))
	if later, _ := readStatus(t, env, token); later.Storage.Current != status.Storage.Current || !later.CheckedAt.After(status.CheckedAt) {
		t.Errorf("a second look: %+v", later)
	}
}

func TestStatusNamesProblems(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	token := env.GetToken(admin)
	store := storagetest.NewFaultyBackend(env.StorageManager.GetBackend(model.StorageBackendLocal))
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, store)
	store.FailNext("Exists", 2)

	project := env.CreateProject(admin, "Reports", "reports")
	env.CreateFile(env.GetRootFolder(project), admin, "report.txt", []byte("1234567890"))
	for _, query := range []string{
		`UPDATE projects SET storage_quota_bytes = 10`,
		`INSERT INTO background_jobs (id, description, schedule, last_error) VALUES ('broken', 'Empties old trash', '@daily', 'dial tcp 10.0.0.9:9000: refused')`,
		`INSERT INTO background_jobs (id, description, schedule, last_error, enabled) VALUES ('off', 'Turned off', '@daily', 'old', false)`,
		`INSERT INTO reconciliation_cursors (name, cycle_findings, last_cycle_findings) VALUES ('missing_objects', 1, 3), ('checksum', 1, 0)`,
		`INSERT INTO pending_object_deletions (storage_key, storage_backend, delete_after, attempts) VALUES ('gone', 'local', NOW(), 2)`,
	} {
		if _, err := env.DB.Pool.Exec(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}

	status, page := readStatus(t, env, token)
	want := []string{
		"Local disk does not answer",
		"1 background job is failing",
		"3 files have no content in storage",
		"1 file is damaged",
		"1 deleted file cannot be removed from storage",
		"Reports is full",
	}
	if got := problems(status); status.Health.Healthy || !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
	for _, text := range append(want, "“Empties old trash”", `href="/admin/jobs"`, "need attention") {
		if !strings.Contains(page, text) {
			t.Errorf("the page does not show %q", text)
		}
	}
	if strings.Contains(page, "10.0.0.9") || strings.Contains(page, "Everything is working") {
		t.Error("the page shows an address, or says that all is well")
	}
}

func TestStatusNamesAStoreWhoseSettingsDoNotLoad(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	env.CreateProject(admin, "Archive", "archive")
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE projects SET storage_backend = 's3'`); err != nil {
		t.Fatal(err)
	}
	status, page := readStatus(t, env, env.GetToken(admin))
	if got := problems(status); !slices.Equal(got, []string{"S3 does not answer"}) || !strings.Contains(page, `data-name="s3"`) {
		t.Errorf("problems = %q", got)
	}
}

func TestStatusSaysHowFarTheFileCheckIs(t *testing.T) {
	env := testutil.NewTestEnv(t)
	token := env.GetToken(env.CreateUser("admin@example.test", "Admin", true))
	for _, test := range []struct{ query, want string }{
		{`SELECT 1`, "Not checked yet"},
		{`INSERT INTO reconciliation_cursors (name, last_created_at, last_id) VALUES ('missing_objects', NOW(), gen_random_uuid())`, "None missing so far"},
		{`UPDATE reconciliation_cursors SET updated_at = '-infinity'`, "Not all checked"},
		{`UPDATE reconciliation_cursors SET last_created_at = NULL, last_id = NULL, updated_at = NOW()`, "None missing"},
	} {
		if _, err := env.DB.Pool.Exec(t.Context(), test.query); err != nil {
			t.Fatal(err)
		}
		status, _ := readStatus(t, env, token)
		for _, check := range status.Health.Checks {
			if check.Name == "Files" && (check.Detail != test.want || check.Healthy != (test.want != "Not all checked")) {
				t.Errorf("files = %+v, want %q", check, test.want)
			}
		}
	}
}

func TestMailCountsWhatTheRelayRefuses(t *testing.T) {
	env := testutil.NewTestEnv(t)
	sender := service.NewMailService(repository.NewSMTPRepository(env.DB), nil, "https://files.example.com", slog.New(slog.DiscardHandler))
	// Nothing listens on this port.
	if err := sender.SaveRelay(t.Context(), &repository.SMTPConfig{Host: "127.0.0.1", Port: 1, FromAddress: "files@example.com", TLSMode: repository.TLSNone}, nil); err != nil {
		t.Fatal(err)
	}
	sender.SendPasswordChanged(env.CreateUser("person@example.test", "Person", false).ID)
	sender.Close()
	if got := sender.Undelivered(); got != 1 {
		t.Errorf("undelivered = %d, want 1", got)
	}
}

func TestStatusShowsTheRestWhenAQueryIsSlow(t *testing.T) {
	env := testutil.NewTestEnv(t)
	token := env.GetToken(env.CreateUser("admin@example.test", "Admin", true))
	tx, err := env.DB.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), `LOCK TABLE files IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	page := workspaceSession(env, statusPage, token)
	if took := time.Since(started); took > 4*time.Second {
		t.Errorf("the page took %s", took)
	}
	env.AssertStatus(page, http.StatusOK)
	for _, want := range []string{"These totals could not be read in time", "Storage limits could not be checked", "Running since"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("the page does not show %q", want)
		}
	}

	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status, _ := readStatus(t, env, token); status.Storage == nil || len(problems(status)) > 0 {
		t.Errorf("after the query is fast again: %+v", status)
	}
}

func TestStatusIsForAdministrators(t *testing.T) {
	env, admin := oauthEnv(t)
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE users SET is_admin = true WHERE id = $1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	project := env.CreateProject(admin, "Reports", "reports")
	person := env.GetToken(env.CreateUser("person@example.test", "Person", false))
	pat := func(scope model.PATScope) string {
		t.Helper()
		_, raw, err := env.PATRepo.Create(t.Context(), admin.ID, "script", nil, scope, nil)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, test := range []struct {
		name, token string
		want        int
	}{
		{"nobody", "", http.StatusUnauthorized},
		{"a person", person, http.StatusForbidden},
		{"a token for one project", pat(model.PATScope{ProjectID: &project.ID}), http.StatusForbidden},
		{"a token without administrator rights", pat(model.PATScope{}), http.StatusForbidden},
		{"an agent", webApp(t, env, admin).connect("write", "all").AccessToken, http.StatusUnauthorized},
		{"an administrator's token", pat(model.PATScope{Admin: true}), http.StatusOK},
	} {
		if res := env.Request(http.MethodGet, statusAPI, nil, test.token); res.Code != test.want {
			t.Errorf("%s got %d, want %d", test.name, res.Code, test.want)
		}
	}
	env.AssertStatus(workspaceSession(env, statusPage, person), http.StatusForbidden)
}
