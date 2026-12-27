package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
	"github.com/mr-karan/filemonk/internal/testutil/oidcfake"
)

// The password the invited user chooses for themselves. Long enough to pass
// the minimum the redemption endpoint enforces.
const invitedPassword = "onboarding-password"

// createInvitedUser provisions a user the way an administrator does and returns
// the account and the one-time token from the response.
func createInvitedUser(t *testing.T, env *testutil.TestEnv, adminToken, email, name string, isAdmin bool) (map[string]interface{}, string) {
	t.Helper()

	rr := env.Request("POST", "/api/v1/users", map[string]interface{}{
		"email":    email,
		"name":     name,
		"is_admin": isAdmin,
	}, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Expected 201 creating a user, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	data := env.ParseResponse(rr)["data"].(map[string]interface{})

	token, ok := data["invite_token"].(string)
	if !ok || token == "" {
		t.Fatalf("Expected an invitation token in the creation response, got: %v", data)
	}

	user, ok := data["user"].(map[string]interface{})
	if !ok {
		t.Fatalf("Expected the created user in the response, got: %v", data)
	}

	return user, token
}

func login(env *testutil.TestEnv, email, password string) *httptest.ResponseRecorder {
	return env.Request("POST", "/api/v1/auth/login", map[string]string{
		"email":    email,
		"password": password,
	}, "")
}

func redeem(env *testutil.TestEnv, token, password string) *httptest.ResponseRecorder {
	return env.Request("POST", "/api/v1/auth/invite/redeem", map[string]string{
		"token":    token,
		"password": password,
	}, "")
}

// The whole point of the provisioning flow: an account an administrator created
// has to be one its owner can actually sign in to. It used to be created with
// no password and a fabricated OIDC identity, so the 201 was the end of the
// road — password login and OIDC both refused it.
func TestProvisioning_AdminCreatedUserCanAuthenticate(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	created, inviteToken := createInvitedUser(t, env, adminToken, "coworker@test.com", "Coworker", false)
	if _, signedIn := created["last_sign_in_at"]; signedIn {
		t.Fatal("an unredeemed invitation must not have a last sign-in")
	}

	// Nothing to sign in with until the invitation is redeemed.
	if rr := login(env, "coworker@test.com", invitedPassword); rr.Code != http.StatusUnauthorized {
		t.Errorf("Expected 401 before redemption, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	rr := redeem(env, inviteToken, invitedPassword)
	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200 redeeming the invitation, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	joined, err := env.UserRepo.GetByEmail(context.Background(), "coworker@test.com")
	if err != nil {
		t.Fatalf("failed to reload redeemed user: %v", err)
	}
	if joined.LastSignInAt == nil {
		t.Fatal("redeeming an invitation established a session but recorded no last sign-in")
	}
	firstSignIn := *joined.LastSignInAt
	time.Sleep(5 * time.Millisecond)

	rr = login(env, "coworker@test.com", invitedPassword)
	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200 logging in as the invited user, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	data := env.ParseResponse(rr)["data"].(map[string]interface{})
	accessToken, _ := data["access_token"].(string)
	if accessToken == "" {
		t.Fatal("Expected an access token from the login")
	}

	signedIn, err := env.UserRepo.GetByEmail(context.Background(), "coworker@test.com")
	if err != nil {
		t.Fatalf("failed to reload signed-in user: %v", err)
	}
	if signedIn.LastSignInAt == nil || !signedIn.LastSignInAt.After(firstSignIn) {
		t.Errorf("last sign-in was not advanced: first=%v latest=%v", firstSignIn, signedIn.LastSignInAt)
	}

	rr = env.Request("GET", "/api/v1/users/me", nil, accessToken)
	if rr.Code != http.StatusOK {
		t.Fatalf("Expected the invited user's token to authenticate, got %d", rr.Code)
	}

	me := env.ParseResponse(rr)["data"].(map[string]interface{})
	if me["email"] != "coworker@test.com" {
		t.Errorf("Expected the invited user, got %v", me["email"])
	}
	if me["is_admin"] != false {
		t.Errorf("Expected a non-administrator, got %v", me["is_admin"])
	}
}

func TestProvisioning_NonAdminCannotCreateUsers(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	userToken := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/users", map[string]interface{}{
		"email": "stranger@test.com",
		"name":  "Stranger",
	}, userToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403 for a non-administrator, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	// Nor may they mint an invitation for an account that already exists, which
	// would be a password reset on somebody else's account.
	victim := env.CreateUser("victim@test.com", "Victim", true)
	rr = env.Request("POST", fmt.Sprintf("/api/v1/users/%s/invite", victim.ID), nil, userToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403 inviting as a non-administrator, got %d. Body: %s", rr.Code, rr.Body.String())
	}
}

func TestProvisioning_InviteIsSingleUse(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	_, inviteToken := createInvitedUser(t, env, adminToken, "once@test.com", "Once", false)

	if rr := redeem(env, inviteToken, invitedPassword); rr.Code != http.StatusOK {
		t.Fatalf("Expected the first redemption to succeed, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	rr := redeem(env, inviteToken, "a-different-password")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 redeeming a spent invitation, got %d. Body: %s", rr.Code, rr.Body.String())
	}
	// Unknown, expired and spent are one answer, or a stranger holding a token
	// learns what they have.
	if body := rr.Body.String(); strings.Contains(body, "spent") || strings.Contains(body, "expired") {
		t.Errorf("the refusal distinguishes why: %s", body)
	}

	// The second attempt must not have changed the password either.
	if rr := login(env, "once@test.com", "a-different-password"); rr.Code != http.StatusUnauthorized {
		t.Errorf("A spent invitation must not set a new password: got %d", rr.Code)
	}
	if rr := login(env, "once@test.com", invitedPassword); rr.Code != http.StatusOK {
		t.Errorf("The password set by the first redemption should still work: got %d", rr.Code)
	}
}

func TestProvisioning_ExpiredInviteIsRefused(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("expired@test.com", "Expired", false)

	_, token, err := env.UserRepo.CreateInvite(context.Background(), user.ID, nil, -time.Minute, repository.PurposeInvite, nil)
	if err != nil {
		t.Fatalf("Failed to create an expired invitation: %v", err)
	}

	rr := redeem(env, token, invitedPassword)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 redeeming an expired invitation, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	if rr := login(env, "expired@test.com", invitedPassword); rr.Code != http.StatusUnauthorized {
		t.Errorf("An expired invitation must not set a password: got %d", rr.Code)
	}
}

func TestProvisioning_ReissuingRetiresThePreviousInvite(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	user, firstToken := createInvitedUser(t, env, adminToken, "reissued@test.com", "Reissued", false)
	userID := user["id"].(string)

	rr := env.Request("POST", fmt.Sprintf("/api/v1/users/%s/invite", userID), nil, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Expected 201 reissuing an invitation, got %d. Body: %s", rr.Code, rr.Body.String())
	}
	data := env.ParseResponse(rr)["data"].(map[string]interface{})
	secondToken := data["invite_token"].(string)
	link, _ := data["invite_url"].(string)
	if !strings.HasSuffix(link, "#"+secondToken) || data["emailed"] != false {
		t.Fatal("pending account must receive a copyable link without SMTP")
	}

	if secondToken == firstToken {
		t.Fatal("A reissued invitation must be a new token")
	}

	if rr := redeem(env, firstToken, invitedPassword); rr.Code != http.StatusBadRequest {
		t.Errorf("Expected the superseded invitation to be refused, got %d", rr.Code)
	}
	if rr := redeem(env, secondToken, invitedPassword); rr.Code != http.StatusOK {
		t.Errorf("Expected the current invitation to be accepted, got %d. Body: %s", rr.Code, rr.Body.String())
	}
}

func TestProvisioning_JoinedAccountResetIsEmailOnly(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("reset-admin@example.test", "Admin", true)
	user := env.CreateUser("reset-user@example.test", "User", false)
	addr, received := smtpSink(t)
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.NewSMTPRepository(env.DB).Save(t.Context(), &repository.SMTPConfig{
		Host: host, Port: port, FromAddress: "filemonk@example.test", TLSMode: repository.TLSNone,
	}, nil); err != nil {
		t.Fatal(err)
	}

	rr := env.Request(http.MethodPost, "/api/v1/users/"+user.ID.String()+"/invite", nil, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusOK)
	data := env.ParseResponse(rr)["data"].(map[string]any)
	for _, key := range []string{"invite_token", "invite_url"} {
		if _, ok := data[key]; ok {
			t.Errorf("response includes %s for a joined account", key)
		}
	}
	if data["emailed"] != true {
		t.Error("response did not confirm the email")
	}

	var token string
	select {
	case raw := <-received:
		msg, err := mail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if to := msg.Header.Get("To"); to != "<"+user.Email+">" {
			t.Errorf("reset email is addressed to %q, want %s", to, user.Email)
		}
		for word := range strings.FieldsSeq(mailText(t, raw)) {
			link, err := url.Parse(word)
			if err == nil && link.Host == "localhost:8080" && link.Path == "/reset" {
				token = link.Fragment
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SMTP relay did not receive the reset email")
	}
	if token == "" || strings.Contains(rr.Body.String(), token) {
		t.Fatal("reset link must contain a token that appears only in the email")
	}
	env.AssertStatus(redeem(env, token, invitedPassword), http.StatusOK)
	env.AssertStatus(login(env, user.Email, invitedPassword), http.StatusOK)

	env.AuditService.Stop()
	entries, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{
		Action: string(model.AuditUserInvite), UserID: &admin.ID, ResourceID: &user.ID,
	})
	if err != nil || len(entries) != 1 || entries[0].Action != string(model.AuditUserInvite) {
		t.Errorf("got %d reset issuance audit entries for the user, want 1: %v", len(entries), err)
	}
	env.Close()
	notice := nextMail(t, received, user.Email, "Your password changed", "UTC")
	if strings.Contains(notice, token) {
		t.Fatal("password change notice included the spent reset link")
	}
	noMoreMail(t, received)
}

func TestProvisioning_JoinedAccountResetWithoutSMTPDoesNotIssueToken(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("reset-admin@example.test", "Admin", true)
	user := env.CreateUser("reset-user@example.test", "User", false)

	rr := env.Request(http.MethodPost, "/api/v1/users/"+user.ID.String()+"/invite", nil, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusConflict)
	if !strings.Contains(rr.Body.String(), "FILEMONK_ADMIN_PASSWORD") || !strings.Contains(rr.Body.String(), "-create-admin") {
		t.Error("the response does not tell the administrator how to reset the password on the host")
	}
	var count int
	if err := env.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM user_invites WHERE user_id = $1`, user.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("the refused reset issued %d tokens", count)
	}
}

func TestProvisioning_SSOAccountResetWithoutSMTPDoesNotExposeInvite(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	admin := env.CreateUser("reset-admin@example.test", "Admin", true)
	adminToken := env.GetToken(admin)

	provider, subject := "sso", "sso-user"
	user := &model.User{
		Email:        "sso-user@example.test",
		Name:         "SSO User",
		OIDCProvider: &provider,
		OIDCIssuer:   &fake.Issuer,
		OIDCSubject:  &subject,
	}
	if err := env.UserRepo.Create(t.Context(), user, nil); err != nil {
		t.Fatal(err)
	}
	if user.PasswordHash != "" || user.OIDCProvider == nil || user.LastSignInAt != nil {
		t.Fatal("expected an account with only an SSO identity")
	}

	path := "/api/v1/users/" + user.ID.String()
	assertNoInvite := func(t *testing.T) {
		t.Helper()
		rr := env.Request(http.MethodPost, path+"/invite", nil, adminToken)
		if rr.Code != http.StatusConflict {
			t.Fatalf("reissuing invite returned %d, want 409 without SMTP", rr.Code)
		}
		for _, key := range []string{"invite_token", "invite_url"} {
			if strings.Contains(rr.Body.String(), strconv.Quote(key)) {
				t.Errorf("response includes %s for a joined account", key)
			}
		}
	}
	t.Run("linked identity only", assertNoInvite)

	t.Run("last sign-in only after unlink", func(t *testing.T) {
		callback := ssoSignIn(t, env, fake, oidcfake.User{
			Subject: subject, Email: user.Email, Name: user.Name, EmailVerified: true,
		})
		if callback.Code != http.StatusSeeOther || cookieValue(callback, middleware.SessionCookie) == "" {
			t.Fatal("SSO callback did not establish a session")
		}
		if rr := env.Request(http.MethodDelete, path+"/identity", nil, adminToken); rr.Code != http.StatusNoContent {
			t.Fatalf("unlinking identity returned %d, want 204", rr.Code)
		}
		stored, err := env.UserRepo.GetByID(t.Context(), user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored == nil || stored.PasswordHash != "" || stored.OIDCProvider != nil || stored.LastSignInAt == nil {
			t.Fatal("expected an account with only a recorded sign-in")
		}
		assertNoInvite(t)
	})
}

// The token is a credential. It appears in the response that created it and
// nowhere else — not in a listing, not in a get, and not in the database in a
// form anyone could use.
func TestProvisioning_InviteTokenIsNeverReadableAgain(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	user, inviteToken := createInvitedUser(t, env, adminToken, "quiet@test.com", "Quiet", false)
	userID := user["id"].(string)

	for _, path := range []string{
		"/api/v1/users",
		"/api/v1/users/" + userID,
		"/api/v1/users/search?q=quiet",
	} {
		rr := env.Request("GET", path, nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d", path, rr.Code)
		}
		if strings.Contains(rr.Body.String(), inviteToken) {
			t.Errorf("GET %s leaked the invitation token", path)
		}
		if strings.Contains(rr.Body.String(), "password_hash") {
			t.Errorf("GET %s leaked the password hash field", path)
		}
	}

	ctx := context.Background()
	var rawMatches, hashMatches int
	if err := env.DB.Pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM user_invites WHERE token_hash = $1`, inviteToken).Scan(&rawMatches); err != nil {
		t.Fatalf("Failed to query invitations: %v", err)
	}
	if err := env.DB.Pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM user_invites WHERE token_hash = $1`, repository.HashToken(inviteToken)).Scan(&hashMatches); err != nil {
		t.Fatalf("Failed to query invitations: %v", err)
	}

	if rawMatches != 0 {
		t.Error("The raw invitation token is stored in the database")
	}
	if hashMatches != 1 {
		t.Errorf("Expected exactly one stored invitation hash, got %d", hashMatches)
	}
}

func TestProvisioning_MembershipManagementRequiresProjectAdmin(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	editor := env.CreateUser("editor@test.com", "Editor", false)
	newcomer := env.CreateUser("newcomer@test.com", "Newcomer", false)

	project := env.CreateProject(owner, "Migration", "migration")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)

	ownerToken := env.GetToken(owner)
	editorToken := env.GetToken(editor)

	membersPath := fmt.Sprintf("/api/v1/projects/%s/members", project.Slug)
	newcomerPath := fmt.Sprintf("%s/%s", membersPath, newcomer.ID)

	// An editor holds no membership rights at all.
	rr := env.Request("POST", membersPath, map[string]interface{}{
		"email": newcomer.Email,
		"role":  "viewer",
	}, editorToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403 adding a member as an editor, got %d", rr.Code)
	}

	rr = env.Request("POST", membersPath, map[string]interface{}{
		"email": newcomer.Email,
		"role":  "viewer",
	}, ownerToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Expected 201 adding a member as the owner, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	rr = env.Request("PATCH", newcomerPath, map[string]interface{}{"role": "editor"}, editorToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403 changing a role as an editor, got %d", rr.Code)
	}
	rr = env.Request("DELETE", newcomerPath, nil, editorToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403 removing a member as an editor, got %d", rr.Code)
	}

	rr = env.Request("PATCH", newcomerPath, map[string]interface{}{"role": "editor"}, ownerToken)
	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200 changing a role as the owner, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	rr = env.Request("GET", membersPath, nil, ownerToken)
	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200 listing members, got %d", rr.Code)
	}
	if role := memberRole(t, env, rr, newcomer.ID.String()); role != "editor" {
		t.Errorf("Expected the listed role to be editor, got %q", role)
	}

	rr = env.Request("DELETE", newcomerPath, nil, ownerToken)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("Expected 204 removing a member as the owner, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	// Removed for real: the project is no longer reachable for them.
	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s", project.Slug), nil, env.GetToken(newcomer))
	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403 for a removed member, got %d", rr.Code)
	}
}

// An instance administrator is not a member of the project, and manages its
// membership anyway — that is how an operator fixes a project whose own admin
// has left.
func TestProvisioning_InstanceAdminCanManageAnyProjectMembership(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	admin := env.CreateUser("admin@test.com", "Admin", true)
	newcomer := env.CreateUser("newcomer@test.com", "Newcomer", false)

	project := env.CreateProject(owner, "Ops", "ops")
	adminToken := env.GetToken(admin)

	rr := env.Request("POST", fmt.Sprintf("/api/v1/projects/%s/members", project.Slug), map[string]interface{}{
		"email": newcomer.Email,
		"role":  "viewer",
	}, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Expected 201 adding a member as an instance administrator, got %d. Body: %s", rr.Code, rr.Body.String())
	}
}

func memberRole(t *testing.T, env *testutil.TestEnv, rr *httptest.ResponseRecorder, userID string) string {
	t.Helper()

	members := env.ParseResponse(rr)["data"].([]interface{})
	for _, raw := range members {
		m := raw.(map[string]interface{})
		if m["user_id"] == userID {
			return m["role"].(string)
		}
	}

	t.Fatalf("User %s is not in the member list", userID)
	return ""
}
