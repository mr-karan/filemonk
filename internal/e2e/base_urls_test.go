package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
	"github.com/mr-karan/filemonk/internal/testutil/oidcfake"
)

const secondHost = "files.example.net"

func withSecondHost(cfg *config.Config) {
	cfg.Server.AdditionalBaseURLs = []string{"http://" + secondHost}
}

func TestSSOReturnsToTheHostItStartedOn(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake, withSecondHost)
	defer env.Close()
	env.CreateUser("sam@example.com", "Sam Carter", false)

	for host, wantBase := range map[string]string{
		secondHost:         "http://" + secondHost,
		secondHost + ":80": "http://" + secondHost,
		"localhost:8080":   "http://localhost:8080",
		"evil.example.org": "http://localhost:8080",
	} {
		t.Run(host, func(t *testing.T) {
			request := func(target string, cookies []*http.Cookie) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, target, nil)
				req.Host = host
				for _, cookie := range cookies {
					req.AddCookie(cookie)
				}
				rec := httptest.NewRecorder()
				env.Router.ServeHTTP(rec, req)
				return rec
			}

			providers := env.ParseResponse(request("/api/v1/auth/providers", nil))["data"].([]any)
			if got := providers[0].(map[string]any)["login_url"]; got != wantBase+"/api/v1/auth/login/sso" {
				t.Errorf("login_url = %v, want it under %s", got, wantBase)
			}

			login := request("/api/v1/auth/login/sso", nil)
			env.AssertStatus(login, http.StatusTemporaryRedirect)
			location, err := url.Parse(login.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if got := location.Query().Get("redirect_uri"); got != wantBase+"/api/v1/auth/callback/sso" {
				t.Fatalf("redirect_uri = %q, want it under %s", got, wantBase)
			}

			// The provider refuses the code unless the exchange repeats the
			// same redirect_uri.
			code := fake.Code(location.String(), oidcfake.User{Subject: "sam", Email: "sam@example.com", EmailVerified: true})
			query := url.Values{"code": {code}, "state": {location.Query().Get("state")}}
			callback := request("/api/v1/auth/callback/sso?"+query.Encode(), login.Result().Cookies())
			if cookieValue(callback, middleware.SessionCookie) == "" {
				t.Errorf("sign-in did not finish: %d %s", callback.Code, callback.Header().Get("Location"))
			}
		})
	}
}

func TestCSRFComparesWithTheHostTheRequestReached(t *testing.T) {
	env := testutil.NewTestEnv(t, withSecondHost)
	defer env.Close()
	token := env.GetToken(env.CreateUser("owner@example.com", "Owner", true))

	for name, tc := range map[string]struct {
		host, origin string
		allowed      bool
	}{
		"second host from itself":         {secondHost, "http://" + secondHost, true},
		"first host from itself":          {"localhost:8080", "http://localhost:8080", true},
		"second host from the first":      {secondHost, "http://localhost:8080", false},
		"first host from the second":      {"localhost:8080", "http://" + secondHost, false},
		"unlisted host from itself":       {"evil.example.org", "http://evil.example.org", false},
		"second host over another scheme": {secondHost, "https://" + secondHost, false},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader("{}"))
			req.Host = tc.host
			req.Header.Set("Origin", tc.origin)
			req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
			rec := httptest.NewRecorder()
			env.Router.ServeHTTP(rec, req)
			if allowed := rec.Code != http.StatusForbidden; allowed != tc.allowed {
				t.Errorf("status = %d, want allowed = %v", rec.Code, tc.allowed)
			}
		})
	}
}

// Behind a proxy that ends TLS the server sees plain HTTP, so an https
// Destination only matches through the configured address.
func TestWebDAVAcceptsDestinationOnTheSecondHost(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) {
		cfg.Server.BaseURL = "https://files.example.com"
		cfg.Server.AdditionalBaseURLs = []string{"https://" + secondHost}
	})
	defer env.Close()
	owner := env.CreateUser("dav@example.com", "Owner", true)
	project := env.CreateProject(owner, "Hosts", "hosts")
	env.CreateFile(env.GetRootFolder(project), owner, "old.txt", []byte("content"))
	_, pat, err := env.PATRepo.Create(t.Context(), owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	move := func(destinationHost string) int {
		req := httptest.NewRequest("MOVE", "/dav/hosts/old.txt", nil)
		req.Host = secondHost
		req.SetBasicAuth(owner.Email, pat)
		req.Header.Set("Destination", "https://"+destinationHost+"/dav/hosts/new.txt")
		rec := httptest.NewRecorder()
		env.Router.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := move("files.example.com"); got != http.StatusBadGateway {
		t.Errorf("move to the other host = %d, want 502", got)
	}
	if got := move(secondHost); got != http.StatusCreated {
		t.Errorf("move on the same host = %d, want 201", got)
	}
}
