package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const verifier = "a-verifier-that-is-long-enough-to-be-accepted-0123456789"

// oauthApp plays an app and the browser of the person who connects it.
type oauthApp struct {
	t        *testing.T
	env      *testutil.TestEnv
	user     *model.User
	id       string
	redirect string
}

type tokenAnswer struct {
	status       int
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ExpiresIn    int    `json:"expires_in"`
}

func webApp(t *testing.T, env *testutil.TestEnv, user *model.User) *oauthApp {
	return &oauthApp{t: t, env: env, user: user, id: testutil.WebApp, redirect: testutil.WebAppRedirect}
}

func (a *oauthApp) query(change url.Values) string {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {a.id}, "redirect_uri": {a.redirect}, "state": {"s&t=1"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {mcpBase + "/mcp"}, "scope": {"files:read files:write"},
	}
	for name, values := range change {
		if values == nil {
			q.Del(name)
		} else {
			q[name] = values
		}
	}
	return "/oauth/authorize?" + q.Encode()
}

func (a *oauthApp) browser(method, target string, form url.Values, prepare ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	if a.user != nil {
		r.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: a.env.GetToken(a.user)})
	}
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", mcpBase)
	}
	for _, f := range prepare {
		f(r)
	}
	w := httptest.NewRecorder()
	a.env.Router.ServeHTTP(w, r)
	return w
}

// answer submits the approval page and returns what the app receives.
func (a *oauthApp) answer(form url.Values) url.Values {
	a.t.Helper()
	w := a.browser(http.MethodPost, a.query(nil), form)
	target, ok := strings.CutPrefix(w.Header().Get("Refresh"), "0; url=")
	if w.Code != http.StatusOK || !ok || !strings.HasPrefix(target, a.redirect) || w.Header().Get("Referrer-Policy") != "no-referrer" {
		a.t.Fatalf("approval got %d, %v: %s", w.Code, w.Header(), w.Body)
	}
	if !strings.Contains(html.UnescapeString(w.Body.String()), `href="`+target+`"`) {
		a.t.Errorf("the page has no link to %s", target)
	}
	u, err := url.Parse(target)
	if err != nil {
		a.t.Fatal(err)
	}
	got := u.Query()
	if got.Get("state") != "s&t=1" || got.Get("iss") != mcpBase {
		a.t.Errorf("answer: %v", got)
	}
	return got
}

func allow(access, project string) url.Values {
	return url.Values{"decision": {"allow"}, "app": {"Example App"}, "access": {access}, "project": {project}}
}

func (a *oauthApp) token(form url.Values, prepare ...func(*http.Request)) tokenAnswer {
	a.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, f := range prepare {
		f(r)
	}
	w := httptest.NewRecorder()
	a.env.Router.ServeHTTP(w, r)
	got := tokenAnswer{status: w.Code}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Header().Get("Cache-Control") != "no-store" {
		a.t.Fatalf("token: %d %v %s", w.Code, w.Header(), w.Body)
	}
	return got
}

func (a *oauthApp) codeForm(code string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "client_id": {a.id}, "code": {code},
		"redirect_uri": {a.redirect}, "code_verifier": {verifier}, "resource": {mcpBase + "/mcp"},
	}
}

func (a *oauthApp) renew(refresh string) tokenAnswer {
	a.t.Helper()
	return a.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {a.id}, "refresh_token": {refresh}})
}

func (a *oauthApp) connect(access, project string) tokenAnswer {
	a.t.Helper()
	got := a.token(a.codeForm(a.answer(allow(access, project)).Get("code")))
	if got.status != http.StatusOK || got.AccessToken == "" || got.RefreshToken == "" || got.TokenType != "Bearer" || got.ExpiresIn != 3600 {
		a.t.Fatalf("tokens: %+v", got)
	}
	return got
}

// mcp returns the status that a call with the token gets.
func (a *oauthApp) mcp(token string) int {
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	a.env.Router.ServeHTTP(w, r)
	return w.Code
}

func (a *oauthApp) agent(token string) *mcpAgent {
	a.t.Helper()
	server := httptest.NewServer(a.env.Router)
	a.t.Cleanup(server.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "Self-reported", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}, MaxRetries: -1,
	}, nil)
	if err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() { _ = session.Close() })
	return &mcpAgent{t: a.t, env: a.env, url: server.URL, session: session, raw: token}
}

func (a *oauthApp) exec(query string, args ...any) {
	a.t.Helper()
	if _, err := a.env.DB.Pool.Exec(context.Background(), query, args...); err != nil {
		a.t.Fatal(err)
	}
}

func (a *oauthApp) count(query string, args ...any) (n int) {
	a.t.Helper()
	if err := a.env.DB.Pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		a.t.Fatal(err)
	}
	return n
}

func oauthEnv(t *testing.T) (*testutil.TestEnv, *model.User) {
	env := testutil.NewTestEnv(t)
	return env, env.CreateUser("ana@example.com", "Ana", false)
}

func TestOAuthDescribesTheServer(t *testing.T) {
	env, _ := oauthEnv(t)
	get := func(path string) map[string]any {
		w := env.Request(http.MethodGet, path, nil, "")
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return got
	}
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		if got := get(path); got["resource"] != mcpBase+"/mcp" || got["authorization_servers"].([]any)[0] != mcpBase {
			t.Errorf("%s: %v", path, got)
		}
	}
	got := get("/.well-known/oauth-authorization-server")
	if got["issuer"] != mcpBase || got["token_endpoint"] != mcpBase+"/oauth/token" || got["authorization_endpoint"] != mcpBase+"/oauth/authorize" ||
		got["client_id_metadata_document_supported"] != true || got["registration_endpoint"] != nil {
		t.Errorf("server: %v", got)
	}

	want := `resource_metadata="` + mcpBase + `/.well-known/oauth-protected-resource/mcp", scope="files:read files:write"`
	missing := env.Request(http.MethodPost, "/mcp", nil, "").Header().Get("WWW-Authenticate")
	if !strings.HasSuffix(missing, want) {
		t.Errorf("challenge without a token: %s", missing)
	}
	if bad := env.Request(http.MethodPost, "/mcp", nil, "fm_oat_unknown").Header().Get("WWW-Authenticate"); !strings.HasSuffix(bad, want+`, error="invalid_token"`) {
		t.Errorf("challenge for a bad token: %s", bad)
	}
}

func TestOAuthIsOffWithMCP(t *testing.T) {
	env := testutil.NewTestEnv(t, func(c *config.Config) { c.Features.EnableMCP = false })
	app := webApp(t, env, env.CreateUser("ana@example.com", "Ana", false))
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", app.query(nil)} {
		if w := app.browser(http.MethodGet, path, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s got %d", path, w.Code)
		}
	}
	if w := env.Request(http.MethodPost, "/oauth/token", nil, ""); w.Code < 400 {
		t.Errorf("token endpoint got %d", w.Code)
	}
}

func TestOAuthConsentPage(t *testing.T) {
	env, user := oauthEnv(t)
	env.CreateProject(user, "Reports", "reports")
	env.CreateProject(env.CreateUser("sam@example.com", "Sam", false), "Hidden", "hidden")
	app := webApp(t, env, user)

	page := app.browser(http.MethodGet, app.query(nil), nil)
	body := page.Body.String()
	for _, want := range []string{"Connect Example App?", "app.example.com", "ana@example.com", "Reports", `value="read" checked`, `value="write"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not show %q", want)
		}
	}
	if page.Code != http.StatusOK || strings.Contains(body, "Hidden") || strings.Contains(body, "authorize-loopback") {
		t.Errorf("page: %d %s", page.Code, body)
	}
	if page.Header().Get("X-Frame-Options") != "DENY" {
		t.Error("the approval page can be framed")
	}
	if body := app.browser(http.MethodGet, app.query(url.Values{"scope": {"files:read"}}), nil).Body.String(); strings.Contains(body, `value="write"`) {
		t.Error("an app that asked to read is offered writing")
	}

	local := &oauthApp{t: t, env: env, user: user, id: testutil.LocalApp, redirect: testutil.LocalAppRedirect}
	if body := local.browser(http.MethodGet, local.query(nil), nil).Body.String(); !strings.Contains(body, "authorize-loopback") || !strings.Contains(body, "127.0.0.1:49152") {
		t.Errorf("a local app has no warning: %s", body)
	}

	visitor := &oauthApp{t: t, env: env, id: app.id, redirect: app.redirect}
	w := visitor.browser(http.MethodGet, app.query(nil), nil)
	next, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther || next.Path != "/login" || next.Query().Get("next") != app.query(nil) {
		t.Errorf("a signed-out visitor got %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestOAuthRefusesBadRequests(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	for name, tc := range map[string]struct {
		change url.Values
		// code is what the app may learn. Without one it learns nothing.
		code string
	}{
		"unknown app":          {url.Values{"client_id": {"https://other.example.com/client.json"}}, ""},
		"app without https":    {url.Values{"client_id": {"http://app.example.com/client.json"}}, ""},
		"no app":               {url.Values{"client_id": nil}, ""},
		"two apps":             {url.Values{"client_id": {app.id, testutil.LocalApp}}, ""},
		"unlisted redirect":    {url.Values{"redirect_uri": {"https://evil.example.com/callback"}}, ""},
		"no redirect":          {url.Values{"redirect_uri": nil}, ""},
		"no challenge":         {url.Values{"code_challenge": nil}, "invalid_request"},
		"plain challenge":      {url.Values{"code_challenge_method": {"plain"}}, "invalid_request"},
		"implicit flow":        {url.Values{"response_type": {"token"}}, "unsupported_response_type"},
		"another resource":     {url.Values{"resource": {"https://other.example.com/mcp"}}, "invalid_target"},
		"a repeated parameter": {url.Values{"scope": {"files:read", "files:write"}}, "invalid_request"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			w := app.browser(method, app.query(tc.change), allow("read", "all"))
			body := html.UnescapeString(w.Body.String())
			if w.Code != http.StatusBadRequest || w.Header().Get("Refresh") != "" || w.Header().Get("Location") != "" {
				t.Errorf("%s %s: got %d %v", method, name, w.Code, w.Header())
			}
			if tc.code == "" && strings.Contains(body, "authorize-return") || tc.code != "" && !strings.Contains(body, "error="+tc.code) {
				t.Errorf("%s %s: %s", method, name, body)
			}
		}
	}
	if n := app.count(`SELECT count(*) FROM oauth_connections`); n != 0 {
		t.Errorf("%d connections were made", n)
	}
}

func TestOAuthConsentIsThePersonsOwn(t *testing.T) {
	env, user := oauthEnv(t)
	hidden := env.CreateProject(env.CreateUser("sam@example.com", "Sam", false), "Hidden", "hidden")
	app := webApp(t, env, user)

	if got := app.answer(url.Values{"decision": {"deny"}}); got.Get("error") != "access_denied" || got.Has("code") {
		t.Errorf("deny: %v", got)
	}
	for name, form := range map[string]url.Values{
		"a hidden project":  allow("read", hidden.ID.String()),
		"no project choice": {"decision": {"allow"}, "app": {"Example App"}, "access": {"read"}},
		"no access choice":  {"decision": {"allow"}, "app": {"Example App"}, "project": {"all"}},
	} {
		if w := app.browser(http.MethodPost, app.query(nil), form); w.Code != http.StatusBadRequest || w.Header().Get("Refresh") != "" {
			t.Errorf("%s: got %d", name, w.Code)
		}
	}
	if w := app.browser(http.MethodPost, app.query(url.Values{"scope": {"files:read"}}), allow("write", "all")); w.Code != http.StatusBadRequest {
		t.Errorf("writing that was not asked for: got %d", w.Code)
	}
	renamed := allow("read", "all")
	renamed.Set("app", "Another Name")
	if w := app.browser(http.MethodPost, app.query(nil), renamed); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Connect Example App?") {
		t.Errorf("a name that was not on the page: got %d", w.Code)
	}
	foreign := func(r *http.Request) { r.Header.Set("Origin", "https://app.example.com") }
	if w := app.browser(http.MethodPost, app.query(nil), allow("write", "all"), foreign); w.Code != http.StatusForbidden {
		t.Errorf("another site could approve: got %d", w.Code)
	}
	if n := app.count(`SELECT count(*) FROM oauth_connections`); n != 0 {
		t.Errorf("%d connections were made", n)
	}
}

func TestOAuthConsentIsRateLimited(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	for range 30 {
		app.browser(http.MethodGet, app.query(nil), nil)
	}
	if w := app.browser(http.MethodGet, app.query(nil), nil); w.Code != http.StatusTooManyRequests {
		t.Errorf("got %d", w.Code)
	}
}

func TestOAuthTokenRequests(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	code := app.answer(allow("read", "all")).Get("code")
	for name, tc := range map[string]struct {
		change url.Values
		want   string
	}{
		"wrong verifier":    {url.Values{"code_verifier": {strings.Repeat("x", 50)}}, "invalid_grant"},
		"no verifier":       {url.Values{"code_verifier": nil}, "invalid_grant"},
		"wrong redirect":    {url.Values{"redirect_uri": {"https://app.example.com/other"}}, "invalid_grant"},
		"another app":       {url.Values{"client_id": {testutil.LocalApp}}, "invalid_grant"},
		"no app":            {url.Values{"client_id": nil}, "invalid_request"},
		"unknown code":      {url.Values{"code": {"fm_oac_unknown"}}, "invalid_grant"},
		"another resource":  {url.Values{"resource": {"https://other.example.com/mcp"}}, "invalid_target"},
		"a secret":          {url.Values{"client_secret": {"x"}}, "invalid_client"},
		"an assertion":      {url.Values{"client_assertion": {"x"}}, "invalid_client"},
		"another grant":     {url.Values{"grant_type": {"password"}}, "unsupported_grant_type"},
		"two codes":         {url.Values{"code": {code, code}}, "invalid_request"},
		"a code to refresh": {url.Values{"grant_type": {"refresh_token"}, "refresh_token": {code}}, "invalid_grant"},
	} {
		form := app.codeForm(code)
		for key, values := range tc.change {
			form[key] = values
		}
		if got := app.token(form); got.Error != tc.want || got.status < 400 || got.AccessToken != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
	basic := func(r *http.Request) { r.SetBasicAuth(app.id, "x") }
	if got := app.token(app.codeForm(code), basic); got.Error != "invalid_client" || got.status != http.StatusUnauthorized {
		t.Errorf("basic auth: %+v", got)
	}
	jsonBody := func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }
	if got := app.token(app.codeForm(code), jsonBody); got.Error != "invalid_request" {
		t.Errorf("JSON: %+v", got)
	}

	form := app.codeForm(code)
	form.Del("redirect_uri")
	if got := app.token(form); got.status != http.StatusOK || got.Scope != "files:read" {
		t.Errorf("the code no longer works after bad requests: %+v", got)
	}

	late := app.answer(allow("read", "all")).Get("code")
	app.exec(`UPDATE oauth_tokens SET expires_at = NOW() WHERE token_hash = $1`, repository.HashToken(late))
	if got := app.token(app.codeForm(late)); got.Error != "invalid_grant" {
		t.Errorf("an expired code: %+v", got)
	}
}

func TestOAuthTokensAreStoredAsHashes(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	tokens := app.connect("read", "all")
	for _, raw := range []string{tokens.AccessToken, tokens.RefreshToken} {
		if app.count(`SELECT count(*) FROM oauth_tokens t WHERE t::text LIKE '%' || $1 || '%'`, raw) != 0 {
			t.Error("the database holds a token")
		}
		if app.count(`SELECT count(*) FROM oauth_tokens WHERE token_hash = $1`, repository.HashToken(raw)) != 1 {
			t.Error("the database does not hold the hash")
		}
	}
}

func TestOAuthReuseDisconnects(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)

	code := app.answer(allow("read", "all")).Get("code")
	first := app.token(app.codeForm(code))
	if got := app.token(app.codeForm(code)); got.Error != "invalid_grant" {
		t.Errorf("a code worked twice: %+v", got)
	}
	if got := app.mcp(first.AccessToken); got != http.StatusUnauthorized {
		t.Errorf("after a code was reused, its token got %d", got)
	}

	tokens := app.connect("read", "all")
	next := app.renew(tokens.RefreshToken)
	if next.status != http.StatusOK || next.RefreshToken == tokens.RefreshToken || app.mcp(next.AccessToken) != http.StatusOK {
		t.Fatalf("renew: %+v", next)
	}
	if got := app.renew(tokens.RefreshToken); got.Error != "invalid_grant" {
		t.Errorf("a refresh token worked twice: %+v", got)
	}
	if got := app.mcp(next.AccessToken); got != http.StatusUnauthorized {
		t.Errorf("after a refresh token was reused, the access token got %d", got)
	}
	if got := app.renew(next.RefreshToken); got.Error != "invalid_grant" {
		t.Errorf("after a reuse the connection still renews: %+v", got)
	}
	if n := app.count(`SELECT count(*) FROM audit_logs WHERE action = 'app.disconnect' AND user_id IS NULL AND metadata->>'reason' <> '' AND metadata->>'account_id' = $1`, user.ID.String()); n != 2 {
		t.Errorf("%d audit entries for 2 reuses", n)
	}
}

func TestOAuthRenewsOnceAtATime(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	refresh := app.connect("read", "all").RefreshToken
	var wg sync.WaitGroup
	answers := make([]tokenAnswer, 8)
	for i := range answers {
		wg.Go(func() { answers[i] = app.renew(refresh) })
	}
	wg.Wait()
	granted := 0
	for _, got := range answers {
		if got.status == http.StatusOK {
			granted++
		}
	}
	if granted != 1 {
		t.Errorf("one refresh token gave %d new ones", granted)
	}
}

func TestOAuthLimitsRenewals(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	tokens := app.connect("read", "all")
	for range 30 {
		if tokens = app.renew(tokens.RefreshToken); tokens.status != http.StatusOK {
			t.Fatalf("renew: %+v", tokens)
		}
	}
	for range 2 {
		if got := app.renew(tokens.RefreshToken); got.status != http.StatusTooManyRequests {
			t.Errorf("renewal 31: %+v", got)
		}
	}
	if got := app.mcp(tokens.AccessToken); got != http.StatusOK {
		t.Errorf("the limit ended the connection: %d", got)
	}
	if other := app.connect("read", "all"); app.renew(other.RefreshToken).status != http.StatusOK {
		t.Error("one connection used up the limit of another")
	}
}

// Deleting a project locks a connection and then its tokens. A renewal that
// locks them the other way around ends in a deadlock.
func TestOAuthRenewalWaitsForADeletion(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	refresh := app.connect("read", "all").RefreshToken
	ctx := context.Background()
	tx, err := env.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM oauth_connections FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	answer := make(chan tokenAnswer, 1)
	go func() { answer <- app.renew(refresh) }()
	deadline := time.Now().Add(5 * time.Second)
	for app.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the renewal does not wait")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM oauth_connections`); err != nil {
		t.Errorf("delete: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Errorf("commit: %v", err)
	}
	if got := <-answer; got.Error != "invalid_grant" {
		t.Errorf("renewal after the deletion: %+v", got)
	}
}

func TestOAuthTokensWorkForAgentsOnly(t *testing.T) {
	env, user := oauthEnv(t)
	env.CreateProject(user, "Reports", "reports")
	app := webApp(t, env, user)
	tokens := app.connect("write", "all")
	if tokens.Scope != "files:read files:write" || app.mcp(tokens.AccessToken) != http.StatusOK {
		t.Errorf("tokens: %+v", tokens)
	}
	if got := app.mcp(tokens.RefreshToken); got != http.StatusUnauthorized {
		t.Errorf("a refresh token opened MCP: %d", got)
	}
	for _, path := range []string{"/api/v1/users/me", "/api/v1/projects", "/api/v1/connected-apps", "/api/v1/tokens"} {
		if w := env.Request(http.MethodGet, path, nil, tokens.AccessToken); w.Code != http.StatusUnauthorized {
			t.Errorf("%s got %d", path, w.Code)
		}
	}
	r := httptest.NewRequest("PROPFIND", "/dav/reports/", nil)
	r.SetBasicAuth(user.Email, tokens.AccessToken)
	w := httptest.NewRecorder()
	env.Router.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("WebDAV got %d", w.Code)
	}
	app.exec(`UPDATE oauth_tokens SET expires_at = NOW() WHERE kind = 'access'`)
	if got := app.mcp(tokens.AccessToken); got != http.StatusUnauthorized {
		t.Errorf("an expired token got %d", got)
	}
}

func TestOAuthKeepsToWhatWasAllowed(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("ana@example.com", "Ana", true)
	reports := env.CreateProject(admin, "Reports", "reports")
	env.CreateProject(admin, "Plans", "plans")
	env.CreateProject(env.CreateUser("sam@example.com", "Sam", false), "Hidden", "hidden")
	app := webApp(t, env, admin)

	agent := app.agent(app.connect("read", reports.ID.String()).AccessToken)
	if got := values(agent.call("browse", nil)["entries"], "id"); !slices.Equal(got, []string{"reports"}) {
		t.Errorf("one project: %v", got)
	}
	if _, err := agent.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "write_file", Arguments: toolArgs{"path": "reports/a.txt", "content": "a"}}); err == nil {
		t.Error("a read-only app could write")
	}

	agent = app.agent(app.connect("write", "all").AccessToken)
	got := values(agent.call("browse", nil)["entries"], "id")
	slices.Sort(got)
	if !slices.Equal(got, []string{"plans", "reports"}) {
		t.Errorf("an administrator's app sees %v", got)
	}
	agent.call("write_file", toolArgs{"path": "reports/a.txt", "content": "a"})
}

func TestOAuthAuditAndLinks(t *testing.T) {
	env, user := oauthEnv(t)
	env.CreateProject(user, "Reports", "reports")
	app := webApp(t, env, user)
	agent := app.agent(app.connect("write", "all").AccessToken)
	agent.call("write_file", toolArgs{"path": "reports/a.txt", "content": "a"})
	link := agent.call("write_file", toolArgs{"path": "reports/b.bin", "upload_link": true})["upload_url"]
	env.AuditService.Stop()

	var id, client string
	var hasToken bool
	if err := env.DB.Pool.QueryRow(context.Background(), `SELECT metadata->>'connection_id', metadata->>'client', metadata ? 'token_id' FROM audit_logs WHERE action = 'file.upload'`).Scan(&id, &client, &hasToken); err != nil {
		t.Fatal(err)
	}
	if client != "Example App" || hasToken || app.count(`SELECT count(*) FROM oauth_connections WHERE id = $1::uuid AND last_used_at IS NOT NULL`, id) != 1 {
		t.Errorf("audit: connection %s, client %q, token %v", id, client, hasToken)
	}
	if app.count(`SELECT count(*) FROM audit_logs WHERE action = 'app.connect' AND user_id = $1 AND resource_id = $2::uuid`, user.ID, id) != 1 {
		t.Error("the connection is not in the audit log")
	}

	if link == nil {
		t.Fatal("no upload link")
	}
	if w := env.Request(http.MethodDelete, "/api/v1/connected-apps/"+id, nil, env.GetToken(user)); w.Code != http.StatusNoContent {
		t.Fatalf("disconnect: %d %s", w.Code, w.Body)
	}
	if status, _ := agent.transfer(http.MethodPut, link, []byte("b")); status != http.StatusNotFound {
		t.Errorf("a link outlived its app: %d", status)
	}
}

func TestOAuthDisconnect(t *testing.T) {
	env, user := oauthEnv(t)
	other := env.CreateUser("sam@example.com", "Sam", false)
	reports := env.CreateProject(user, "Reports", "reports")
	app := webApp(t, env, user)
	app.answer(allow("read", "all")) // The app never fetched its tokens.
	tokens := app.connect("read", reports.ID.String())

	list := func(who *model.User) []map[string]any {
		var got struct{ Data []map[string]any }
		w := env.Request(http.MethodGet, "/api/v1/connected-apps", nil, env.GetToken(who))
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("list: %d %s", w.Code, w.Body)
		}
		return got.Data
	}
	apps := list(user)
	if len(apps) != 1 || apps[0]["name"] != "Example App" || apps[0]["project_slug"] != "reports" || apps[0]["read_only"] != true || len(list(other)) != 0 {
		t.Fatalf("apps: %v", apps)
	}
	if body := app.browser(http.MethodGet, "/tokens", nil).Body.String(); !strings.Contains(body, `data-name="Example App"`) || !strings.Contains(body, mcpBase+"/mcp") {
		t.Error("the page does not list the app")
	}

	path := "/api/v1/connected-apps/" + apps[0]["id"].(string)
	if w := env.Request(http.MethodDelete, path, nil, env.GetToken(other)); w.Code != http.StatusNotFound || app.mcp(tokens.AccessToken) != http.StatusOK {
		t.Errorf("somebody else got %d", w.Code)
	}
	_, pat, err := env.PATRepo.Create(context.Background(), user.ID, "script", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := env.Request(http.MethodDelete, path, nil, pat); w.Code != http.StatusForbidden {
		t.Errorf("an access token got %d", w.Code)
	}
	if w := env.Request(http.MethodDelete, path, nil, env.GetToken(user)); w.Code != http.StatusNoContent {
		t.Fatalf("disconnect: %d %s", w.Code, w.Body)
	}
	if got := app.renew(tokens.RefreshToken); app.mcp(tokens.AccessToken) != http.StatusUnauthorized || got.Error != "invalid_grant" {
		t.Errorf("a disconnected app still works: %+v", got)
	}
	if w := env.Request(http.MethodDelete, path, nil, env.GetToken(user)); w.Code != http.StatusNotFound || len(list(user)) != 0 {
		t.Errorf("disconnecting twice got %d", w.Code)
	}
	if n := app.count(`SELECT count(*) FROM audit_logs WHERE action = 'app.disconnect' AND user_id = $1`, user.ID); n != 1 {
		t.Errorf("%d audit entries", n)
	}
}

func TestOAuthEndsWithAPasswordReset(t *testing.T) {
	env, user := oauthEnv(t)
	other := env.CreateUser("sam@example.com", "Sam", false)
	ctx := context.Background()
	app := webApp(t, env, user)
	tokens := app.connect("read", "all")
	code := app.answer(allow("read", "all")).Get("code")
	untouched := webApp(t, env, other).connect("read", "all")
	_, pat, err := env.PATRepo.Create(ctx, user.ID, "script", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	session, err := env.UserRepo.GetByID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	_, link, err := env.UserRepo.CreateInvite(ctx, user.ID, nil, time.Hour, repository.PurposePasswordReset, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := env.Request(http.MethodPost, "/api/v1/auth/invite/redeem", map[string]any{"token": link, "password": "a-brand-new-password"}, ""); w.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}

	if app.mcp(tokens.AccessToken) != http.StatusUnauthorized || app.renew(tokens.RefreshToken).Error != "invalid_grant" || app.token(app.codeForm(code)).Error != "invalid_grant" {
		t.Error("an app survived the password reset")
	}
	if app.mcp(untouched.AccessToken) != http.StatusOK || app.mcp(pat) != http.StatusOK {
		t.Error("the reset ended access that it should keep")
	}
	if n := app.count(`SELECT count(*) FROM audit_logs WHERE action = 'app.disconnect' AND user_id = $1 AND actor_label = $2 AND metadata->>'reason' = 'The password was reset'`, user.ID, user.Email); n != 2 {
		t.Errorf("%d audit entries for 2 connections", n)
	}

	// An approval that was already past the session check when the reset ended.
	late := model.ConnectedApp{UserID: user.ID, ClientID: app.id, Name: "Example App", ReadOnly: true}
	if _, err := env.AppRepo.Connect(ctx, late, session.PasswordVersion, app.redirect, "", nil); !errors.Is(err, repository.ErrPasswordChanged) {
		t.Errorf("an approval from before the reset: %v", err)
	}
}

func TestOAuthEndsWithTheAccount(t *testing.T) {
	env, user := oauthEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	app := webApp(t, env, user)
	tokens := app.connect("read", "all")
	code := app.answer(allow("read", "all")).Get("code")

	app.exec(`UPDATE users SET deactivated_at = NOW() WHERE id = $1`, user.ID)
	if app.mcp(tokens.AccessToken) != http.StatusUnauthorized || app.renew(tokens.RefreshToken).Error != "invalid_grant" || app.token(app.codeForm(code)).Error != "invalid_grant" {
		t.Error("the app of a deactivated account still works")
	}
	if w := env.Request(http.MethodDelete, "/api/v1/users/"+user.ID.String(), nil, env.GetToken(admin)); w.Code >= 300 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if n := app.count(`SELECT (SELECT count(*) FROM oauth_connections) + (SELECT count(*) FROM oauth_tokens)`); n != 0 {
		t.Errorf("%d rows are left after the account was deleted", n)
	}
}

func TestOAuthCleanup(t *testing.T) {
	env, user := oauthEnv(t)
	app := webApp(t, env, user)
	live := app.connect("read", "all")
	idle := app.connect("read", "all")
	app.exec(`UPDATE oauth_tokens SET expires_at = NOW() - INTERVAL '1 second' WHERE connection_id = (SELECT connection_id FROM oauth_tokens WHERE token_hash = $1)`, repository.HashToken(idle.AccessToken))
	app.answer(allow("read", "all")) // A new connection still waits for its app.
	app.exec(`UPDATE oauth_connections SET created_at = NOW() - INTERVAL '2 hours'`)
	ended := app.connect("read", "all")
	app.exec(`UPDATE oauth_connections SET revoked_at = NOW() WHERE id = (SELECT connection_id FROM oauth_tokens WHERE token_hash = $1)`, repository.HashToken(ended.AccessToken))
	if err := env.AppRepo.CleanupExpired(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := app.count(`SELECT count(*) FROM oauth_connections`); n != 2 || app.mcp(live.AccessToken) != http.StatusOK {
		t.Errorf("%d connections are left, want the live one and the waiting one", n)
	}
}
