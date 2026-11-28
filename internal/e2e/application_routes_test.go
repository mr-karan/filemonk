package e2e

import (
	"net/http"
	"strings"
	"testing"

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
