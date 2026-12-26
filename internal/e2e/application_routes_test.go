package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestApplicationRoutes(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("platform-admin@test.com", "Platform Admin", true)
	token := env.GetToken(admin)
	for _, check := range []struct {
		path, token, contains string
	}{
		{"/login", "", "<html"},
		{"/metrics", "", "filemonk_db_pool_connections"},
		{"/api/v1/admin/settings/", token, "\"data\""},
		{"/api/v1/admin/jobs/", token, "object_reaper"},
	} {
		t.Run(check.path, func(t *testing.T) {
			res := env.Request(http.MethodGet, check.path, nil, check.token)
			if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), check.contains) {
				t.Fatalf("GET %s returned %d, expected %q in body: %s", check.path, res.Code, check.contains, res.Body.String())
			}
		})
	}

	user := env.CreateUser("user@test.com", "User", false)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/admin/jobs", nil, env.GetToken(user)), http.StatusForbidden)
}

func TestProjectMiddlewareReturnsJSONErrors(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("project-errors@test.com", "Project Errors", true)
	res := env.Request(http.MethodGet, "/api/v1/projects/missing/", nil, env.GetToken(admin))
	if res.Code != http.StatusNotFound || res.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("missing project returned %d with content type %s: %s",
			res.Code, res.Header().Get("Content-Type"), res.Body.String())
	}
}

// With metrics_addr set, the public router must not serve metrics at all:
// that is the whole point of the setting.
func TestMetricsAddrMovesMetricsOffThePublicRouter(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) {
		cfg.Features.MetricsAddr = "127.0.0.1:9100"
	})
	defer env.Close()

	if res := env.Request(http.MethodGet, "/metrics", nil, ""); res.Code == http.StatusOK {
		t.Fatalf("public router served /metrics with metrics_addr set: %d", res.Code)
	}
	if env.MetricsRouter == nil {
		t.Fatal("no metrics router with metrics_addr set")
	}
	rec := httptest.NewRecorder()
	env.MetricsRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "filemonk_db_pool_connections") {
		t.Fatalf("metrics router returned %d: %s", rec.Code, rec.Body.String())
	}
}
