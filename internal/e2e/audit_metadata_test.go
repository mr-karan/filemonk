package e2e

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestProjectOperationsRecordAuditDetails(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Project Owner", true)
	member := env.CreateUser("member@example.com", "New Member", false)
	project := env.CreateProject(owner, "Audit details", "audit-details")
	root := env.GetRootFolder(project)
	first := env.CreateFolder(project, owner, "Incoming", &root.ID)
	second := env.CreateFolder(project, owner, "Reviewed", &root.ID)
	file := env.CreateFile(first, owner, "notes.txt", []byte("notes"))
	token := env.GetToken(owner)
	api := "/api/v1/projects/" + project.Slug
	fileURL := api + "/files/" + file.ID.String()

	env.AssertStatus(env.Request(http.MethodPatch, fileURL+"/name", map[string]string{"name": "review.txt"}, token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodPatch, fileURL+"/move", map[string]any{"folder_id": second.ID}, token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, fileURL+"/download", nil, token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, api+"/download-zip?item=file:"+file.ID.String(), nil, token), http.StatusOK)

	expiresAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	created := env.Request(http.MethodPost, api+"/share-links", map[string]any{
		"resource_type": "file", "resource_id": file.ID, "expires_at": expiresAt,
	}, token)
	env.AssertStatus(created, http.StatusCreated)
	var link struct{ Data model.ShareLink }
	if err := json.Unmarshal(created.Body.Bytes(), &link); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/s/"+link.Data.Token+"/download", nil, ""), http.StatusOK)

	grantResp := env.Request(http.MethodPost, api+"/shares", map[string]any{
		"resource_type": "file", "resource_id": file.ID, "role": "viewer",
		"subjects": []map[string]any{{"type": "user", "id": member.ID}},
	}, token)
	env.AssertStatus(grantResp, http.StatusCreated)
	var grants struct{ Data []model.ShareGrant }
	if err := json.Unmarshal(grantResp.Body.Bytes(), &grants); err != nil {
		t.Fatal(err)
	}
	if len(grants.Data) != 1 {
		t.Fatalf("created %d grants, want 1", len(grants.Data))
	}
	env.AssertStatus(env.Request(http.MethodDelete, api+"/shares/"+grants.Data[0].ID.String(), nil, token), http.StatusNoContent)

	env.AssertStatus(env.Request(http.MethodPost, api+"/members", map[string]string{"email": member.Email, "role": "viewer"}, token), http.StatusCreated)
	memberURL := api + "/members/" + member.ID.String()
	env.AssertStatus(env.Request(http.MethodPatch, memberURL, map[string]string{"role": "editor"}, token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodDelete, memberURL, nil, token), http.StatusNoContent)
	env.AuditService.Stop()
	entries, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{ProjectID: &project.ID})
	if err != nil {
		t.Fatal(err)
	}

	for _, expected := range []struct {
		action model.AuditAction
		facts  model.JSONB
	}{
		{model.AuditFileRename, model.JSONB{"name": "review.txt", "path": "/Incoming/review.txt", "from": "/Incoming/notes.txt", "to": "/Incoming/review.txt", "via": "api"}},
		{model.AuditFileMove, model.JSONB{"name": "review.txt", "path": "/Reviewed/review.txt", "from": "/Incoming/review.txt", "to": "/Reviewed/review.txt"}},
		{model.AuditFileDownload, model.JSONB{"name": "review.txt", "path": "/Reviewed/review.txt", "zip": false, "entry_count": float64(1)}},
		{model.AuditFileDownload, model.JSONB{"name": "review.txt", "path": "/Reviewed/review.txt", "zip": true, "entry_count": float64(1)}},
		{model.AuditShareCreate, model.JSONB{"path": "/Reviewed/review.txt", "link_id": link.Data.ID.String(), "role": "viewer", "expires_at": expiresAt.Format(time.RFC3339)}},
		{model.AuditShareAccess, model.JSONB{"path": "/Reviewed/review.txt", "link_id": link.Data.ID.String(), "via": "share_link", "zip": false}},
		{model.AuditShareGrant, model.JSONB{"path": "/Reviewed/review.txt", "role": "viewer"}},
		{model.AuditShareRevoke, model.JSONB{"path": "/Reviewed/review.txt", "grant_id": grants.Data[0].ID.String(), "recipients": member.Email}},
		{model.AuditMemberAdd, model.JSONB{"name": member.Name, "email": member.Email, "new_role": "viewer"}},
		{model.AuditMemberUpdate, model.JSONB{"name": member.Name, "email": member.Email, "old_role": "viewer", "new_role": "editor"}},
		{model.AuditMemberRemove, model.JSONB{"name": member.Name, "email": member.Email, "old_role": "editor"}},
	} {
		found := false
		for _, entry := range entries {
			if entry.Action == string(expected.action) {
				match := true
				for key, want := range expected.facts {
					if entry.Metadata[key] != want {
						match = false
					}
				}
				found = found || match
			}
		}
		if !found {
			t.Errorf("no %s event has the expected details: %v", expected.action, expected.facts)
		}
	}
	for _, entry := range entries {
		if entry.Action == string(model.AuditShareGrant) {
			recipients, ok := entry.Metadata["recipients"].([]any)
			if !ok || len(recipients) != 1 {
				t.Fatalf("grant recipients = %v", entry.Metadata["recipients"])
			}
			recipient, ok := recipients[0].(map[string]any)
			if !ok || recipient["name"] != member.Email || recipient["grant_id"] != grants.Data[0].ID.String() {
				t.Errorf("grant recipient details = %v", recipients[0])
			}
		}
	}
}

func TestSettingsAuditRecordsChangedFields(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("settings-admin@example.com", "Settings Admin", true)
	settings := env.Settings.Get()
	settings.AllowedFileExtensions = []string{"txt"}
	if err := env.Settings.Save(t.Context(), settings, admin.ID, nil); err != nil {
		t.Fatal(err)
	}
	response := env.Request(http.MethodPut, "/api/v1/admin/settings", map[string][]string{
		"allowed_file_extensions": {"pdf"},
	}, env.GetToken(admin))
	env.AssertStatus(response, http.StatusOK)
	env.AuditService.Stop()
	entries, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(model.AuditSettingsUpdate)})
	if err != nil || len(entries) != 1 {
		t.Fatalf("settings audit entries = %d: %v", len(entries), err)
	}
	details := entries[0].Metadata
	if details["name"] != "Instance settings" || details["via"] != "api" {
		t.Errorf("settings audit metadata = %v", details)
	}
	changed, ok := details["changed_settings"].([]any)
	if !ok || len(changed) != 1 || changed[0] != "allowed_file_extensions" {
		t.Errorf("changed settings = %v", details["changed_settings"])
	}
}

func TestAuditProjectReferenceRespectsEventScope(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Owner", true)
	project := env.CreateProject(owner, "First project", "first-project")
	other := env.CreateProject(owner, "Second project", "second-project")

	for _, tc := range []struct {
		name    string
		project *uuid.UUID
		want    string
	}{
		{"foreign project", &project.ID, ""},
		{"matching project", &other.ID, other.Name},
		{"instance event", nil, other.Name},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := &model.AuditLog{
				Action: string(model.AuditProjectUpdate), ProjectID: tc.project,
				ResourceType: "project", ResourceID: &other.ID,
			}
			if err := env.AuditRepo.Create(t.Context(), entry); err != nil {
				t.Fatal(err)
			}
			rows, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{ProjectID: tc.project})
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row.ID == entry.ID {
					if row.Current.ResourceName != tc.want {
						t.Errorf("live project name = %q, want %q", row.Current.ResourceName, tc.want)
					}
					return
				}
			}
			t.Fatal("audit event missing")
		})
	}
}

func TestShareUploadAuditKeepsFileAndLinkExpiries(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Owner", true)
	project := env.CreateProject(owner, "Drops", "drops")
	root := env.GetRootFolder(project)
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	settings.DefaultTTLDays = 7
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	created := env.Request(http.MethodPost, "/api/v1/projects/drops/share-links", map[string]any{
		"resource_type": "folder", "resource_id": root.ID, "allow_upload": true, "expires_at": expiry,
	}, env.GetToken(owner))
	if created.Code != http.StatusCreated {
		t.Fatalf("create drop link returned %d", created.Code)
	}
	var link struct{ Data model.ShareLink }
	if err := json.Unmarshal(created.Body.Bytes(), &link); err != nil {
		t.Fatal(err)
	}

	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, multipartObjectWrite(t, "/api/v1/s/"+link.Data.Token+"/upload", "receipt.txt", []byte("receipt")))
	if res.Code != http.StatusCreated {
		t.Fatalf("drop returned %d", res.Code)
	}
	file, err := env.Tree.GetByNameInFolder(t.Context(), root.ID, "receipt.txt")
	if err != nil || file == nil || file.ExpiresAt == nil {
		t.Fatalf("drop file is missing or has no expiry: %v", err)
	}

	env.AuditService.Stop()
	rows, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{ProjectID: &project.ID, Action: string(model.AuditShareUpload)})
	if err != nil || len(rows) != 1 {
		t.Fatalf("share upload audit rows = %d: %v", len(rows), err)
	}
	details := rows[0].Metadata
	value, _ := details["expires_at"].(string)
	fileExpiry, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || fileExpiry.Sub(*file.ExpiresAt).Abs() >= time.Microsecond {
		t.Errorf("expires_at = %v, want %s at PostgreSQL precision", details["expires_at"], file.ExpiresAt)
	}
	if want := expiry.Format(time.RFC3339); details["link_expires_at"] != want {
		t.Errorf("link_expires_at = %v, want %s", details["link_expires_at"], want)
	}
}

type downloadQueryTraceKey struct{}

type downloadQueryTracer struct{}

func (downloadQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if counts, ok := ctx.Value(downloadQueryTraceKey{}).(map[string]int); ok {
		name, _, _ := strings.Cut(strings.TrimPrefix(data.SQL, "-- name: "), " ")
		counts[name]++
	}
	return ctx
}

func (downloadQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestDownloadAuditUsesResolvedPath(t *testing.T) {
	var cfg *config.Config
	env := testutil.NewTestEnv(t, func(c *config.Config) { cfg = c })
	owner := env.CreateUser("owner@example.com", "Owner", true)
	project := env.CreateProject(owner, "Downloads", "downloads")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Reports", &root.ID)
	file := env.CreateFile(folder, owner, "notes.txt", []byte("notes"))
	token := env.GetToken(owner)
	pat := davMovePAT(t, env, owner)
	api := "/api/v1/projects/" + project.Slug
	fileURL := api + "/files/" + file.ID.String()
	created := env.Request(http.MethodPost, api+"/share-links", map[string]any{
		"resource_type": "file", "resource_id": file.ID,
	}, token)
	if created.Code != http.StatusCreated {
		t.Fatalf("create share link returned %d", created.Code)
	}
	var link struct{ Data model.ShareLink }
	if err := json.Unmarshal(created.Body.Bytes(), &link); err != nil {
		t.Fatal(err)
	}

	poolConfig := env.DB.Pool.Config()
	poolConfig.ConnConfig.Tracer = downloadQueryTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	app, err := app.New(t.Context(), cfg, &repository.DB{Pool: pool, Queries: sqlc.New(pool)}, app.Options{
		Logger: slog.New(slog.DiscardHandler), Version: "test", ManualJobs: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	for _, tc := range []struct {
		name, url, token string
		projectFileReads int
	}{
		{"selection ZIP", api + "/download-zip?item=file:" + file.ID.String(), token, 0},
		{"project file", fileURL + "/download", token, 1},
		{"public link", "/api/v1/s/" + link.Data.Token + "/download", "", 0},
		{"revision", fileURL + "/revisions/" + file.RevisionID.String() + "/download", token, 0},
		{"WebDAV", "/dav/" + project.Slug + "/Reports/notes.txt", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := make(map[string]int)
			ctx := context.WithValue(t.Context(), downloadQueryTraceKey{}, queries)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, tc.url, nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.name == "WebDAV" {
				req.SetBasicAuth(owner.Email, pat)
			}
			res := httptest.NewRecorder()
			app.Router.ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("download returned %d", res.Code)
			}
			if got := queries["GetFolderByID"]; got != 0 {
				t.Errorf("download read the folder %d extra times", got)
			}
			if got := queries["GetFileByIDForProject"]; got != tc.projectFileReads {
				t.Errorf("download read the project file %d times, want %d", got, tc.projectFileReads)
			}
		})
	}

	app.AuditService.Stop()
	rows, _, err := app.AuditRepo.List(t.Context(), repository.AuditQuery{ProjectID: &project.ID, ResourceType: new("file"), ResourceID: &file.ID})
	if err != nil {
		t.Fatal(err)
	}
	downloads := 0
	for _, row := range rows {
		switch model.AuditAction(row.Action) {
		case model.AuditFileDownload, model.AuditFileRevisionDownload, model.AuditShareAccess:
			downloads++
			if got := row.Metadata["path"]; got != "/Reports/notes.txt" {
				t.Errorf("%s audit path = %v", row.Action, got)
			}
		}
	}
	if downloads != 5 {
		t.Errorf("recorded %d downloads, want 5", downloads)
	}
}
