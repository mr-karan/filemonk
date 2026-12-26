package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestAuditFiltersRejectInvalidValues(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("audit-filters@test.com", "Admin", true)
	env.CreateProject(admin, "Audit filters", "audit-filters")
	token := env.GetToken(admin)

	for _, test := range []struct {
		path, name, value string
		want              int
	}{
		{"/api/v1/projects/audit-filters/audit", "from", "2026-01-31T00:00:00Z", http.StatusOK},
		{"/api/v1/projects/audit-filters/audit", "to", "2026-01-31T00:00:00+05:30", http.StatusOK},
		{"/api/v1/projects/audit-filters/audit", "user_id", admin.ID.String(), http.StatusOK},
		{"/api/v1/projects/audit-filters/audit", "from", "2026-01-31", http.StatusBadRequest},
		{"/api/v1/projects/audit-filters/audit", "to", "yesterday", http.StatusBadRequest},
		{"/api/v1/projects/audit-filters/audit", "user_id", "someone", http.StatusBadRequest},
		{"/admin/audit", "from", "2026-01-31", http.StatusOK},
		{"/admin/audit", "to", "", http.StatusOK},
		{"/admin/audit", "from", "31/01/2026", http.StatusBadRequest},
		{"/admin/audit/export", "to", "2026-02-30", http.StatusBadRequest},
	} {
		path := test.path + "?" + url.Values{test.name: {test.value}}.Encode()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		if res.Code != test.want {
			t.Errorf("GET %s returned %d, want %d", path, res.Code, test.want)
		}
	}
}

func TestRepeatedAuditWriteKeepsOneEvent(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("audit-repeat@test.com", "Admin", true)
	project := env.CreateProject(admin, "Audit repeat", "audit-repeat")
	entry := &model.AuditLog{ProjectID: &project.ID, Action: "test.repeat"}
	if err := env.AuditRepo.CreateBatch(t.Context(), []*model.AuditLog{entry}); err != nil {
		t.Fatal(err)
	}
	// The queue repeats an entry when it cannot tell whether the batch
	// committed. The entry keeps its ID, so the database refuses the copy.
	if err := env.AuditRepo.Create(t.Context(), entry); err == nil {
		t.Error("the same event was written twice")
	}

	future := time.Now().Add(time.Hour)
	_, total, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{ProjectID: &project.ID, Action: "test.repeat", To: &future})
	if err != nil || total != 1 {
		t.Errorf("found %d events, want 1 (error: %v)", total, err)
	}
}
