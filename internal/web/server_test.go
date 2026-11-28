package web_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func webTestEnv(t *testing.T) *testutil.TestEnv {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to run database-backed page tests")
	}
	return testutil.NewTestEnv(t)
}

func TestLoginPageRendersCurrentUploadPolicy(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("settings-admin@example.com", "Admin", true)
	original := env.Settings.Get()

	for _, ext := range []string{".pdf", ".txt"} {
		settings := original
		settings.AllowedFileExtensions = []string{ext}
		if err := env.Settings.Save(t.Context(), settings, admin.ID); err != nil {
			t.Fatal(err)
		}

		res := env.Request(http.MethodGet, "/login", nil, "")
		if res.Code != http.StatusOK {
			t.Fatalf("login status = %d: %s", res.Code, res.Body.String())
		}
		if !strings.Contains(res.Body.String(), `"allowedExtensions":["`+ext+`"]`) {
			t.Errorf("login page did not render the current upload extension %q", ext)
		}
	}
}

func TestJobErrorStaysInItsSortableRow(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("jobs-admin@example.com", "Admin", true)
	errText := "storage reconciliation failed"
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE background_jobs SET status = 'failed', last_error = $1 WHERE id = 'storage_reconciler'", errText); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/jobs", nil)
	req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: env.GetToken(admin)})
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("jobs status = %d", res.Code)
	}
	_, remaining, found := strings.Cut(res.Body.String(), `data-name="storage_reconciler"`)
	row, _, _ := strings.Cut(remaining, "</tr>")
	if !found || !strings.Contains(row, `role="alert"`) || !strings.Contains(row, errText) {
		t.Error("job's error is not visible inside its own sortable row")
	}
	if !strings.Contains(row, "Every 30 minutes") {
		t.Error("reconciliation schedule should be described in minutes")
	}
}
