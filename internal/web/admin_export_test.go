package web_test

import (
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

func TestAdminAuditPageAndExport(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("audit-admin@example.com", "Admin", true)
	token := env.GetToken(admin)
	entry := &model.AuditLog{
		Action: "file.download", ActorLabel: "=SUM(A1:A2)", ProjectLabel: "+1",
		ResourceType: "file", UserAgent: "@cmd",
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
		"file.download": {"actor": "'=SUM(A1:A2)", "project": "'+1", "user_agent": "'@cmd"},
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
