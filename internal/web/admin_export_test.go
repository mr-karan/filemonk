package web_test

import (
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func TestAdminAuditPageAndExport(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("audit-admin@example.com", "Admin", true)
	token := env.GetToken(admin)
	entry := &model.AuditLog{
		Action: "file.download", ActorLabel: "=SUM(A1:A2)", ProjectLabel: "+1",
		ResourceType: "file", UserAgent: "@cmd",
		Metadata: model.JSONB{"name": "ledger.pdf", "path": "/Finance/ledger.pdf", "via": "api", "size_bytes": 1024, "zip": false},
	}
	if err := env.AuditRepo.Create(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	if err := env.AuditRepo.Create(t.Context(), &model.AuditLog{
		Action: "folder.create", ActorLabel: "ordinary", ProjectLabel: "-1",
	}); err != nil {
		t.Fatal(err)
	}
	request := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, res.Code, res.Body.String())
		}
		return res
	}

	page := request("/admin/audit?action=file")
	for _, want := range []string{
		"Downloaded", "ledger.pdf", "/Finance/ledger.pdf", "file.download",
		"audit-detail", "Timestamp (UTC)", "Raw user agent", "1 KB", "ZIP", "Deleted",
	} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("audit details are missing %q", want)
		}
	}
	for _, family := range []string{"file", "folder", "member", "project", "role", "settings", "share", "storage", "user"} {
		if !strings.Contains(page.Body.String(), `<option value="`+family+`"`) {
			t.Errorf("audit action filter is missing %q", family)
		}
	}

	res := request("/admin/audit/export")
	rows, err := csv.NewReader(res.Body).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("CSV contains %d rows, want a header and two events", len(rows))
	}
	want := map[string]map[string]string{
		"file.download": {"actor": "'=SUM(A1:A2)", "project": "'+1", "user_agent": "'@cmd", "resource_name": "ledger.pdf", "resource_path": "/Finance/ledger.pdf", "via": "api"},
		"folder.create": {"actor": "ordinary", "project": "'-1"},
	}
	for _, row := range rows[1:] {
		fields := make(map[string]string, len(row))
		for i, value := range row {
			fields[rows[0][i]] = value
		}
		action := fields["action"]
		for name, value := range want[action] {
			if got := fields[name]; got != value {
				t.Errorf("%s %s = %q, want %q", action, name, got, value)
			}
		}
		delete(want, action)
	}
	if len(want) != 0 {
		t.Errorf("audit export is missing events: %v", want)
	}
}

func TestProjectAuditPageShowsHistoricalAndLegacyResources(t *testing.T) {
	env := webTestEnv(t)
	owner := env.CreateUser("project-audit-owner@example.com", "Project Owner", false)
	project := env.CreateProject(owner, "Research", "research")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Reports", &root.ID)
	file := env.CreateFile(folder, owner, "Current.txt", []byte("example"))
	for _, log := range []*model.AuditLog{
		{
			Action: "file.rename", ResourceType: "file", ResourceID: &file.ID,
			Metadata: model.JSONB{"name": "Renamed.txt", "path": "/Reports/Renamed.txt", "from": "/Reports/Previous.txt"},
		},
		{Action: "file.download", ResourceType: "file", ResourceID: &file.ID},
		{Action: "folder.delete", ResourceType: "folder"},
	} {
		log.ProjectID, log.UserID = &project.ID, &owner.ID
		if err := env.AuditRepo.Create(t.Context(), log); err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/p/research/audit", nil)
	req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(owner)})
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("project audit returned %d: %s", res.Code, res.Body.String())
	}
	body := res.Body.String()
	for _, want := range []string{
		"Renamed file", "/Reports/Renamed.txt", "/Reports/Previous.txt", "Downloaded",
		"/Reports/Current.txt", "Deleted folder", "Project Owner", owner.Email,
		"href=\"/p/research/folders/" + folder.ID.String() + "\"",
		"data-cy=\"project-audit-row\"", "data-cy=\"audit-detail\"",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("project audit details are missing %q", want)
		}
	}
	if strings.Contains(body, "/admin/users?q=") {
		t.Error("project audit exposes an admin account link to a non-admin")
	}
}

func TestAuditPanelShowsOnlyChangedPairsAndMarksEmptyList(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("audit-details@example.com", "Admin", true)
	entry := &model.AuditLog{
		Action: string(model.AuditFileMove), ResourceType: "file",
		Metadata: model.JSONB{
			"name": "notes.txt", "old_name": "notes.txt", "new_name": "notes.txt",
			"from": "/Incoming/notes.txt", "to": "/Reviewed/notes.txt",
			"old_permissions": []string{"read"}, "new_permissions": []string{"read"},
			"changed_settings": []string{}, "link_expires_at": "2027-01-02T00:00:00Z",
			"old_role": "viewer", "new_role": "editor",
		},
	}
	if err := env.AuditRepo.Create(t.Context(), entry); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/audit", nil)
	req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(admin)})
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("admin audit returned %d", res.Code)
	}
	body := res.Body.String()
	for _, want := range []string{
		"<dt>Changed settings</dt><dd>—</dd>", "<dt>Link expires at</dt>",
		"<dt>From</dt><dd>/Incoming/notes.txt</dd>", "<dt>To</dt><dd>/Reviewed/notes.txt</dd>",
		"<dt>Old role</dt><dd>viewer</dd>", "<dt>New role</dt><dd>editor</dd>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("audit panel is missing %q", want)
		}
	}
	for _, label := range []string{"Old name", "New name", "Old permissions", "New permissions"} {
		if strings.Contains(body, "<dt>"+label+"</dt>") {
			t.Errorf("audit panel shows the unchanged field %q", label)
		}
	}
}

// A role can grant the audit log without the files. The breadcrumb must not
// link such a member to a project page that answers 403.
func TestProjectAuditBreadcrumbLinksOnlyWhenTheProjectIsReadable(t *testing.T) {
	env := webTestEnv(t)
	owner := env.CreateUser("audit-crumb-owner@example.com", "Owner", false)
	auditor := env.CreateUser("audit-crumb-auditor@example.com", "Auditor", false)
	project := env.CreateProject(owner, "Ledger", "ledger")
	role, err := env.AuthorizationRepo.CreateRole(t.Context(), repository.RoleDefinition{
		Scope: "project", DisplayName: "Auditor", Slug: "auditor",
		Permissions: []string{string(authorization.ActionProjectRead), string(authorization.ActionAuditRead)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.AddMember(project.ID, auditor.ID, model.Role(role.Slug))

	link := `href="/p/ledger"`
	for _, tc := range []struct {
		user     *model.User
		wantLink bool
	}{{owner, true}, {auditor, false}} {
		req := httptest.NewRequest(http.MethodGet, "/p/ledger/audit", nil)
		req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(tc.user)})
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("%s: project audit returned %d", tc.user.Email, res.Code)
		}
		body := res.Body.String()
		start := strings.Index(body, `class="breadcrumb"`)
		if start < 0 {
			t.Fatalf("%s: project audit has no breadcrumb", tc.user.Email)
		}
		crumb := body[start:]
		crumb = crumb[:strings.Index(crumb, "</nav>")]
		if got := strings.Contains(crumb, link); got != tc.wantLink {
			t.Errorf("%s: breadcrumb link present = %v, want %v", tc.user.Email, got, tc.wantLink)
		}
		if !strings.Contains(crumb, "Ledger") {
			t.Errorf("%s: breadcrumb lost the project name", tc.user.Email)
		}
	}
}

// The sidebar, the project list and the Open menu all link to the project
// root. A member who may read only the audit log is sent there instead of a
// 403. A folder URL stays forbidden.
func TestAuditOnlyMemberIsSentToTheAuditLog(t *testing.T) {
	env := webTestEnv(t)
	owner := env.CreateUser("audit-home-owner@example.com", "Owner", false)
	auditor := env.CreateUser("audit-home-auditor@example.com", "Auditor", false)
	project := env.CreateProject(owner, "Ledger", "ledger")
	root := env.GetRootFolder(project)
	role, err := env.AuthorizationRepo.CreateRole(t.Context(), repository.RoleDefinition{
		Scope: "project", DisplayName: "Auditor", Slug: "auditor",
		Permissions: []string{string(authorization.ActionProjectRead), string(authorization.ActionAuditRead)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.AddMember(project.ID, auditor.ID, model.Role(role.Slug))

	get := func(user *model.User, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(user)})
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		return res
	}

	if res := get(auditor, "/p/ledger/"); res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/p/ledger/audit" {
		t.Fatalf("audit-only member at the project root got %d to %q", res.Code, res.Header().Get("Location"))
	}
	if res := get(auditor, "/p/ledger/folders/"+root.ID.String()); res.Code != http.StatusForbidden {
		t.Fatalf("audit-only member at a folder got %d, want 403", res.Code)
	}
	if res := get(owner, "/p/ledger/"); res.Code != http.StatusOK {
		t.Fatalf("owner at the project root got %d", res.Code)
	}
}
