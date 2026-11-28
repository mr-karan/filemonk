package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestBrowserSessionCanRefreshBeforeRetryingWrite(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("refresh-write@test.com", "Refresh tester", false)
	project := env.CreateProject(user, "Refresh", "refresh-write")

	login := env.Request(http.MethodPost, "/api/v1/auth/login",
		map[string]string{"email": user.Email, "password": "password123"}, "")
	env.AssertStatus(login, http.StatusOK)
	refresh := env.ParseResponse(login)["data"].(map[string]any)["refresh_token"].(string)

	refreshReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/session", nil)
	refreshReq.Header.Set("Origin", "http://localhost:8080")
	refreshReq.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: refresh})
	renewed := httptest.NewRecorder()
	env.Router.ServeHTTP(renewed, refreshReq)
	if renewed.Code != http.StatusNoContent {
		t.Fatalf("refresh status = %d, want 204", renewed.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/folders", strings.NewReader(`{"name":"After expiry"}`))
	req.Header.Set("Origin", "http://localhost:8080")
	cookies := map[string]string{}
	for _, cookie := range renewed.Result().Cookies() {
		cookies[cookie.Name] = cookie.Value
		req.AddCookie(cookie)
	}
	if cookies[middleware.SessionCookie] == "" || cookies[middleware.RefreshCookie] == "" || cookies[middleware.RefreshCookie] == refresh {
		t.Fatal("refresh did not renew both browser cookies")
	}

	out := httptest.NewRecorder()
	env.Router.ServeHTTP(out, req)
	env.AssertStatus(out, http.StatusCreated)
}

func TestPATScopeAcrossAPIAndWebDAV(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("pat-admin@test.com", "Scope tester", true)
	alpha := env.CreateProject(owner, "Alpha", "pat-alpha")
	beta := env.CreateProject(owner, "Beta", "pat-beta")
	jwt := env.GetToken(owner)

	mint := func(body map[string]any) string {
		t.Helper()
		res := env.Request(http.MethodPost, "/api/v1/tokens", body, jwt)
		env.AssertStatus(res, http.StatusCreated)
		return env.ParseResponse(res)["data"].(map[string]any)["token"].(string)
	}
	dav := func(method, slug, path string, pat string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/dav/"+slug+"/"+path, nil)
		req.Header.Set("Depth", "0")
		req.SetBasicAuth(owner.Email, pat)
		out := httptest.NewRecorder()
		env.Router.ServeHTTP(out, req)
		return out
	}

	t.Run("project-bound read-only", func(t *testing.T) {
		pat := mint(map[string]any{"name": "reporter", "project_slug": alpha.Slug})
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/projects/"+alpha.Slug, nil, pat), http.StatusOK)
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/projects/"+beta.Slug, nil, pat), http.StatusForbidden)
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/projects", nil, pat), http.StatusForbidden)
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/shared", nil, pat), http.StatusForbidden)
		env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/"+alpha.Slug+"/folders",
			map[string]string{"name": "Forbidden"}, pat), http.StatusForbidden)
		env.AssertStatus(dav("PROPFIND", alpha.Slug, "", pat), http.StatusMultiStatus)
		env.AssertStatus(dav("PROPFIND", beta.Slug, "", pat), http.StatusForbidden)
		env.AssertStatus(dav("MKCOL", alpha.Slug, "forbidden", pat), http.StatusForbidden)
	})

	t.Run("write access does not imply administration", func(t *testing.T) {
		pat := mint(map[string]any{"name": "writer", "read_only": false})
		env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/"+alpha.Slug+"/folders",
			map[string]string{"name": "Allowed"}, pat), http.StatusCreated)
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/admin/settings", nil, pat), http.StatusForbidden)
		if res := env.Request(http.MethodPost, "/api/v1/tokens", map[string]string{"name": "another"}, pat); res.Code != http.StatusForbidden {
			t.Errorf("token creation with another token = %d, want 403", res.Code)
		}
	})

	t.Run("explicit admin", func(t *testing.T) {
		pat := mint(map[string]any{"name": "administrator", "read_only": false, "admin": true})
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/admin/settings", nil, pat), http.StatusOK)
	})
}
