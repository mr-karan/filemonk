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

	expiredWrite := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/folders", strings.NewReader(`{"name":"After expiry"}`))
	expiredWrite.Header.Set("Origin", "http://localhost:8080")
	expiredWrite.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: refresh})
	rejected := httptest.NewRecorder()
	env.Router.ServeHTTP(rejected, expiredWrite)
	env.AssertStatus(rejected, http.StatusUnauthorized)
	if rejected.Header().Get("X-FileMonk-Session") != "expired" {
		t.Fatal("authentication did not signal an expired browser access token")
	}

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

func TestDatabaseErrorDuringRefreshKeepsTheToken(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("refresh-database-error@test.com", "Refresh tester", false)
	raw, expiresAt, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(t.Context(), user.ID, raw, expiresAt, nil); err != nil {
		t.Fatal(err)
	}
	refresh := func() *httptest.ResponseRecorder {
		return env.Request(http.MethodPost, "/api/v1/auth/refresh", map[string]any{"refresh_token": raw}, "")
	}

	// Only the account lookup reads this column, so token rotation still works.
	if _, err := env.DB.Pool.Exec(t.Context(), "ALTER TABLE users RENAME COLUMN avatar_url TO unavailable"); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(refresh(), http.StatusInternalServerError)

	if _, err := env.DB.Pool.Exec(t.Context(), "ALTER TABLE users RENAME COLUMN unavailable TO avatar_url"); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(refresh(), http.StatusOK)
}

func TestNativeBrowserNavigationRenewsSession(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("refresh-navigation@test.com", "Navigation tester", false)
	raw, expiresAt, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(t.Context(), user.ID, raw, expiresAt, nil); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me", nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: raw})
	out := httptest.NewRecorder()
	env.Router.ServeHTTP(out, req)
	env.AssertStatus(out, http.StatusOK)
	if len(out.Result().Cookies()) != 2 {
		t.Fatal("native browser navigation did not refresh its session cookies")
	}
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
		pat := mint(map[string]any{"name": "administrator", "admin": true})
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/admin/settings", nil, pat), http.StatusOK)
		env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{}, pat), http.StatusForbidden)
	})
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("change-password@test.com", "Password tester", false)
	login := func(password string, want int) map[string]any {
		t.Helper()
		res := env.Request(http.MethodPost, "/api/v1/auth/login",
			map[string]string{"email": user.Email, "password": password}, "")
		if res.Code != want {
			t.Fatalf("login status = %d, want %d", res.Code, want)
		}
		if res.Code == http.StatusOK {
			return env.ParseResponse(res)["data"].(map[string]any)
		}
		return nil
	}
	current := login("password123", http.StatusOK)
	other := login("password123", http.StatusOK)

	change := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/users/me/password", strings.NewReader(body))
		req.Header.Set("Origin", "http://localhost:8080")
		req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: current["access_token"].(string)})
		req.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: current["refresh_token"].(string)})
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		return res
	}

	env.AssertStatus(change(`{"current_password":"incorrect","new_password":"different-password"}`), http.StatusBadRequest)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, other["access_token"].(string)), http.StatusOK)
	env.AssertStatus(change(`{"current_password":"password123","new_password":"different-password"}`), http.StatusNoContent)

	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, other["access_token"].(string)), http.StatusUnauthorized)
	res := env.Request(http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": other["refresh_token"]}, "")
	if res.Code != http.StatusUnauthorized {
		t.Errorf("other refresh status = %d, want 401", res.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/session", nil)
	req.Header.Set("Origin", "http://localhost:8080")
	req.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: current["refresh_token"].(string)})
	renewed := httptest.NewRecorder()
	env.Router.ServeHTTP(renewed, req)
	env.AssertStatus(renewed, http.StatusNoContent)
	req = httptest.NewRequest(http.MethodGet, "/api/v1/users/me", nil)
	for _, cookie := range renewed.Result().Cookies() {
		req.AddCookie(cookie)
	}
	ok := httptest.NewRecorder()
	env.Router.ServeHTTP(ok, req)
	env.AssertStatus(ok, http.StatusOK)

	login("password123", http.StatusUnauthorized)
	login("different-password", http.StatusOK)
}
