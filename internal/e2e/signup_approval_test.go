package e2e

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
	"github.com/mr-karan/filemonk/internal/testutil/oidcfake"
)

func newApprovalEnv(t *testing.T, fake *oidcfake.Server, configure ...func(*config.Config)) (*testutil.TestEnv, *model.User) {
	t.Helper()
	env := newOIDCEnv(t, fake, append(configure, func(cfg *config.Config) {
		cfg.Features.EnableRegistration = true
	})...)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	saveSettings(t, env, admin, func(s *service.Settings) {
		s.AllowedEmailDomains = []string{"example.com", "partner.example"}
		s.RegistrationEmailDomains = []string{"example.com"}
		s.RegistrationRequiresApproval = true
	})
	return env, admin
}

func saveSettings(t *testing.T, env *testutil.TestEnv, admin *model.User, change func(*service.Settings)) {
	t.Helper()
	settings := env.Settings.Get()
	change(&settings)
	if err := env.Settings.Save(t.Context(), settings, admin.ID, nil); err != nil {
		t.Fatalf("save settings: %v", err)
	}
}

func newcomer(name string) oidcfake.User {
	return oidcfake.User{Subject: "sub-" + name, Email: name + "@example.com", Name: name, EmailVerified: true}
}

func signUp(t *testing.T, env *testutil.TestEnv, fake *oidcfake.Server, name string) *model.User {
	t.Helper()
	assertSSOErrorRedirect(t, ssoSignIn(t, env, fake, newcomer(name)), "pending_approval")
	user, err := env.UserRepo.GetByEmail(t.Context(), name+"@example.com")
	if err != nil || user == nil {
		t.Fatalf("sign-up created no account: %v", err)
	}
	return user
}

func groupIDsOf(t *testing.T, env *testutil.TestEnv, user *model.User) map[uuid.UUID]bool {
	t.Helper()
	groups, err := env.GroupRepo.ListForUsers(t.Context(), []uuid.UUID{user.ID})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[uuid.UUID]bool{}
	for _, group := range groups[user.ID] {
		ids[group.ID] = true
	}
	return ids
}

func TestSignupWaitsForApproval(t *testing.T) {
	fake := oidcfake.New(t)
	env, admin := newApprovalEnv(t, fake)
	defer env.Close()
	token := env.GetToken(admin)
	group := env.CreateGroup(admin, "Operations")

	user := signUp(t, env, fake, "new")
	if user.Status() != model.AccountPending || user.IsAdmin {
		t.Fatalf("status = %q, admin = %v, want a pending member", user.Status(), user.IsAdmin)
	}
	assertSSOErrorRedirect(t, ssoSignIn(t, env, fake, newcomer("new")), "pending_approval")
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, env.GetToken(user)), http.StatusUnauthorized)

	search := env.Request(http.MethodGet, "/api/v1/users/search?q=new", nil, token)
	env.AssertStatus(search, http.StatusOK)
	if total := env.ParseResponse(search)["data"].(map[string]any)["total"].(float64); total != 0 {
		t.Errorf("user search offered %v accounts waiting for approval, want 0", total)
	}

	page := workspaceSession(env, "/admin/users?status=pending", token)
	env.AssertStatus(page, http.StatusOK)
	for _, want := range []string{user.Email, `data-cy="btn-approve"`, `data-cy="btn-decline"`, `data-cy="nav-pending"`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("users page is missing %q", want)
		}
	}
	waiting := env.Request(http.MethodGet, "/login?sso_error=pending_approval", nil, "")
	if body := waiting.Body.String(); !strings.Contains(body, `data-cy="sso-notice"`) || strings.Contains(body, `data-cy="sso-error"`) {
		t.Error("the login page should show a notice, not an error, while approval is pending")
	}

	userPath := "/api/v1/users/" + user.ID.String()
	env.AssertStatus(env.Request(http.MethodPost, userPath+"/invite", nil, token), http.StatusConflict)
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users", map[string]any{"email": user.Email, "name": "New"}, token), http.StatusConflict)
	env.AssertStatus(env.Request(http.MethodPut, userPath+"/activation", map[string]any{"active": true}, token), http.StatusConflict)

	approve := map[string]any{"user_ids": []uuid.UUID{user.ID}, "group_ids": []uuid.UUID{group.ID}}
	member := env.CreateUser("member@example.com", "Member", false)
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users/approve", approve, env.GetToken(member)), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users/approve", approve, token), http.StatusOK)
	if !groupIDsOf(t, env, user)[group.ID] {
		t.Error("approval did not add the account to the chosen group")
	}
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users/approve", approve, token), http.StatusConflict)

	if cookieValue(ssoSignIn(t, env, fake, newcomer("new")), middleware.SessionCookie) == "" {
		t.Error("an approved account could not sign in")
	}
	if entries := listAuditByAction(t, env, model.AuditUserApprove); len(entries) != 1 || *entries[0].UserID != admin.ID {
		t.Errorf("approval audit entries = %+v, want one by the administrator", entries)
	}
}

func TestDeclinedSignupStaysOut(t *testing.T) {
	fake := oidcfake.New(t)
	env, admin := newApprovalEnv(t, fake)
	defer env.Close()
	user := signUp(t, env, fake, "declined")

	path := "/api/v1/users/" + user.ID.String() + "/activation"
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]any{"active": false}, env.GetToken(admin)), http.StatusOK)
	assertSSOErrorRedirect(t, ssoSignIn(t, env, fake, newcomer("declined")), "no_account")

	declined, err := env.UserRepo.GetByID(t.Context(), user.ID)
	if err != nil || declined.Status() != model.AccountDeactivated {
		t.Fatalf("declined account = %+v (%v), want deactivated", declined, err)
	}
	if entries := listAuditByAction(t, env, model.AuditUserDecline); len(entries) != 1 {
		t.Errorf("decline audit entries = %d, want 1", len(entries))
	}
}

func TestApprovalIsAllOrNothing(t *testing.T) {
	fake := oidcfake.New(t)
	env, admin := newApprovalEnv(t, fake)
	defer env.Close()
	token := env.GetToken(admin)
	waiting := signUp(t, env, fake, "waiting")
	active := env.CreateUser("active@example.com", "Active", false)

	for name, tc := range map[string]struct {
		body map[string]any
		want int
	}{
		"account not waiting": {map[string]any{"user_ids": []uuid.UUID{waiting.ID, active.ID}}, http.StatusConflict},
		"unknown group":       {map[string]any{"user_ids": []uuid.UUID{waiting.ID}, "group_ids": []uuid.UUID{uuid.New()}}, http.StatusBadRequest},
		"nobody named":        {map[string]any{"user_ids": []uuid.UUID{}}, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users/approve", tc.body, token), tc.want)
			user, err := env.UserRepo.GetByID(t.Context(), waiting.ID)
			if err != nil || !user.PendingApproval() {
				t.Errorf("a refused approval let the account in: %+v (%v)", user, err)
			}
		})
	}
}

func TestSignupDomainsNarrowRegistrationOnly(t *testing.T) {
	fake := oidcfake.New(t)
	env, admin := newApprovalEnv(t, fake)
	defer env.Close()
	partner := oidcfake.User{Subject: "sub-partner", Email: "guest@partner.example", Name: "Guest", EmailVerified: true}

	assertSSOErrorRedirect(t, ssoSignIn(t, env, fake, partner), "no_account")

	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users", map[string]any{"email": partner.Email, "name": "Guest"}, env.GetToken(admin)), http.StatusCreated)
	if cookieValue(ssoSignIn(t, env, fake, partner), middleware.SessionCookie) == "" {
		t.Error("an invited account had to wait for approval")
	}

	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings",
		map[string]any{"registration_email_domains": []string{"elsewhere.example"}}, env.GetToken(admin)), http.StatusBadRequest)
	if got := env.Settings.Get().RegistrationEmailDomains; len(got) != 1 || got[0] != "example.com" {
		t.Errorf("a refused save changed the sign-up domains to %v", got)
	}
}

func TestWaitingForApprovalDoesNotSpendSignInAttempts(t *testing.T) {
	fake := oidcfake.New(t)
	env, _ := newApprovalEnv(t, fake, func(cfg *config.Config) { cfg.RateLimit.LoginAttempts = 2 })
	defer env.Close()
	for range 4 {
		assertSSOErrorRedirect(t, ssoSignIn(t, env, fake, newcomer("patient")), "pending_approval")
	}
}

func TestSetUserGroupsReplacesMembership(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	admin := env.CreateUser("admin@example.com", "Admin", true)
	user := env.CreateUser("user@example.com", "User", false)
	before, after := env.CreateGroup(admin, "Before"), env.CreateGroup(admin, "After")
	env.AddGroupMember(before.ID, user.ID)
	path := "/api/v1/users/" + user.ID.String() + "/groups"

	env.AssertStatus(env.Request(http.MethodPut, path, map[string]any{}, env.GetToken(admin)), http.StatusBadRequest)
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]any{"group_ids": []uuid.UUID{after.ID}}, env.GetToken(user)), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]any{"group_ids": []uuid.UUID{after.ID}}, env.GetToken(admin)), http.StatusNoContent)
	if got := groupIDsOf(t, env, user); len(got) != 1 || !got[after.ID] {
		t.Errorf("groups = %v, want only %s", got, after.ID)
	}
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]any{"group_ids": []uuid.UUID{}}, env.GetToken(admin)), http.StatusNoContent)
	if got := groupIDsOf(t, env, user); len(got) != 0 {
		t.Errorf("groups = %v, want none", got)
	}
}

// The status shown on a row comes from Go and the filter from the
// user_account_status view, so each status is checked through both.
func TestUserStatusFilterMatchesModel(t *testing.T) {
	fake := oidcfake.New(t)
	env, admin := newApprovalEnv(t, fake)
	defer env.Close()
	token := env.GetToken(admin)

	signUp(t, env, fake, "pending")
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users", map[string]any{"email": "invited@example.com", "name": "Invited"}, token), http.StatusCreated)
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/service-accounts", map[string]any{"name": "robot"}, token), http.StatusCreated)
	left := env.CreateUser("left@example.com", "Left", false)
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/users/"+left.ID.String()+"/activation", map[string]any{"active": false}, token), http.StatusOK)

	counts, err := env.UserRepo.CountByStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for status, want := range map[model.AccountStatus]int{
		model.AccountPending: 1, model.AccountInvited: 1, model.AccountDeactivated: 1, model.AccountActive: 2,
	} {
		users, total, err := env.UserRepo.ListUsers(t.Context(), repository.UserFilter{Status: status}, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if total != want || len(users) != want || counts[status] != want {
			t.Errorf("%s: listed %d of %d, counted %d, want %d", status, len(users), total, counts[status], want)
		}
		for _, user := range users {
			if user.Status() != status {
				t.Errorf("%s is %q in Go and %q in SQL", user.Email, user.Status(), status)
			}
		}
	}

	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users?status=nonsense", nil, token), http.StatusBadRequest)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users?type=nonsense", nil, token), http.StatusBadRequest)
	service := env.Request(http.MethodGet, "/api/v1/users?type=service", nil, token)
	env.AssertStatus(service, http.StatusOK)
	if total := env.ParseResponse(service)["data"].(map[string]any)["total"].(float64); total != 1 {
		t.Errorf("service accounts listed = %v, want 1", total)
	}
}

func TestApprovalMail(t *testing.T) {
	fake := oidcfake.New(t)
	env, admin := newApprovalEnv(t, fake)
	defer env.Close()

	addr, received := smtpSink(t)
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings/smtp", map[string]any{
		"host": host, "port": port, "from_address": "filemonk@example.test", "tls_mode": repository.TLSNone,
	}, env.GetToken(admin)), http.StatusOK)

	next := func() string {
		t.Helper()
		select {
		case msg := <-received:
			return msg
		case <-time.After(10 * time.Second):
			t.Fatal("no message reached the relay")
			return ""
		}
	}

	person := newcomer("mailed")
	person.Name = "Mailed\r\nhttps://phish.example.com"
	assertSSOErrorRedirect(t, ssoSignIn(t, env, fake, person), "pending_approval")
	request := next()
	request += mailText(t, request)
	for _, want := range []string{"To: <admin@example.com>", "Name: Mailed https://phish.example.com\r\n", "/admin/users?status=pending"} {
		if !strings.Contains(request, want) {
			t.Errorf("approval request is missing %q:\n%s", want, request)
		}
	}

	user, err := env.UserRepo.GetByEmail(t.Context(), person.Email)
	if err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/users/approve", map[string]any{"user_ids": []uuid.UUID{user.ID}}, env.GetToken(admin)), http.StatusOK)
	if msg := next(); !strings.Contains(msg, "To: <mailed@example.com>") {
		t.Errorf("approval message went elsewhere:\n%s", msg)
	}
}
