package e2e

import (
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func mailText(t *testing.T, raw string) string {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	part, err := multipart.NewReader(msg.Body, params["boundary"]).NextPart()
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(part)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func notificationRelay(t *testing.T, env *testutil.TestEnv) (*repository.SMTPRepository, *service.MailService, <-chan string) {
	t.Helper()
	addr, received := smtpSink(t)
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	repo := repository.NewSMTPRepository(env.DB)
	sender := service.NewMailService(repo, nil, "https://files.example.com", slog.New(slog.DiscardHandler))
	t.Cleanup(sender.Close)
	if err := sender.SaveRelay(t.Context(), &repository.SMTPConfig{Host: host, Port: port, FromAddress: "files@example.com", TLSMode: repository.TLSNone}, nil); err != nil {
		t.Fatal(err)
	}
	return repo, sender, received
}

func nextMail(t *testing.T, received <-chan string, to string, want ...string) string {
	t.Helper()
	select {
	case raw := <-received:
		if !strings.Contains(raw, "To: <"+to+">") {
			t.Fatalf("unexpected recipient, wanted %s: %s", to, raw)
		}
		text := mailText(t, raw)
		for _, needle := range want {
			if !strings.Contains(text, needle) {
				t.Fatalf("missing %q in %s", needle, text)
			}
		}
		return text
	case <-time.After(4 * time.Second):
		t.Fatalf("no email for %s", to)
	}
	return ""
}

func noMoreMail(t *testing.T, received <-chan string) {
	t.Helper()
	select {
	case raw := <-received:
		t.Fatalf("unexpected message: %s", mailText(t, raw))
	default:
	}
}

func mailSQL(t *testing.T, env *testutil.TestEnv, query string, args ...any) {
	t.Helper()
	if _, err := env.DB.Pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func runTwice(t *testing.T, job jobs.Job) {
	t.Helper()
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := job.Run(t.Context()); done <- err }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestSecurityMailIgnoresPreference(t *testing.T) {
	env := testutil.NewTestEnv(t)
	_, _, received := notificationRelay(t, env)
	owner := env.CreateUser("owner@example.com", "Owner", false)
	token := env.GetToken(owner)
	const path = "/api/v1/users/me/email-notifications"
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]bool{}, token), http.StatusBadRequest)
	_, pat, err := env.PATRepo.Create(t.Context(), owner.ID, "Personal", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]bool{"enabled": false}, pat), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]any{"enabled": false, "extra": "untrusted"}, token), http.StatusBadRequest)
	env.AssertStatus(env.Request(http.MethodPut, path, map[string]any{"enabled": false}, token), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/users/me/password", map[string]string{"current_password": "password123", "new_password": "changed-password"}, token), http.StatusNoContent)
	nextMail(t, received, owner.Email, "Your password changed", "UTC", "contact your administrator")
	_, reset, err := env.UserRepo.CreateInvite(t.Context(), owner.ID, nil, time.Hour, repository.PurposePasswordReset, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(redeem(env, reset, invitedPassword), http.StatusOK)
	nextMail(t, received, owner.Email, "Your password changed")
	env.AuditService.Stop()
	rows, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(model.AuditUserEmailNotifications), UserID: &owner.ID})
	if err != nil || len(rows) != 1 || rows[0].Metadata["extra"] != nil || rows[0].Metadata["enabled"] != false {
		t.Fatalf("preference audit: %v %v", rows, err)
	}
	env.Close()
	noMoreMail(t, received)
}

func TestDirectAccessMail(t *testing.T) {
	env := testutil.NewTestEnv(t)
	_, _, received := notificationRelay(t, env)
	actor := env.CreateUser("owner@example.com", "Sam", true)
	user := env.CreateUser("new@example.com", "Alex", false)
	quiet := env.CreateUser("quiet@example.com", "Quiet", false)
	if err := env.UserRepo.SetEmailNotifications(t.Context(), quiet.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	jwt := env.GetToken(actor)
	p := env.CreateProject(actor, "Finance", "finance")
	root := env.GetRootFolder(p)
	folder := env.CreateFolder(p, actor, "Contracts", &root.ID)
	file := env.CreateFile(folder, actor, "draft.txt", []byte("draft"))
	team := env.CreateGroup(actor, "Everyone else")
	env.AddGroupMember(team.ID, user.ID)
	path := "/api/v1/projects/finance"
	for _, u := range []*model.User{user, quiet} {
		env.AssertStatus(env.Request(http.MethodPost, path+"/members", map[string]string{"email": u.Email, "role": "viewer"}, jwt), http.StatusCreated)
	}
	nextMail(t, received, user.Email, "Sam added you to Finance", "Role: Viewer", "/p/finance/")
	env.AssertStatus(env.Request(http.MethodPatch, path+"/members/"+user.ID.String(), map[string]string{"role": "editor"}, jwt), http.StatusOK)
	for _, item := range []struct{ kind, id string }{{"folder", folder.ID.String()}, {"folder", folder.ID.String()}, {"file", file.ID.String()}, {"folder", root.ID.String()}} {
		env.AssertStatus(env.Request(http.MethodPost, path+"/shares", map[string]any{"resource_type": item.kind, "resource_id": item.id, "role": "viewer", "subjects": []map[string]any{
			{"type": "user", "id": user.ID}, {"type": "user", "id": quiet.ID}, {"type": "user", "id": actor.ID}, {"type": "group", "id": team.ID},
		}}, jwt), http.StatusCreated)
	}
	env.Close()
	nextMail(t, received, user.Email, `Sam shared "Contracts" with you`, "/shared/folders/"+folder.ID.String())
	nextMail(t, received, user.Email, `Sam shared "draft.txt" with you`, "/shared")
	nextMail(t, received, user.Email, `Sam shared "Finance" with you`, "/shared/folders/"+root.ID.String())
	noMoreMail(t, received)
}

func TestMailChecksAccessAtDelivery(t *testing.T) {
	env := testutil.NewTestEnv(t)
	_, sender, received := notificationRelay(t, env)
	owner := env.CreateUser("owner@example.com", "Owner", true)
	p := env.CreateProject(owner, "Budget", "budget")
	root := env.GetRootFolder(p)
	for _, state := range []string{"self", "removed", "service", "deactivated", "pending", "deleted", "opted-out", "invited", "active"} {
		user := env.CreateUser(state+"@example.com", state, false)
		env.AddMember(p.ID, user.ID, model.RoleViewer)
		member, err := env.MemberRepo.Get(t.Context(), p.ID, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		var grant model.ShareGrant
		grant.ProjectID, grant.ResourceID, grant.ResourceType, grant.CreatedBy = p.ID, root.ID, "folder", owner.ID
		grant.SubjectType, grant.SubjectID = "user", user.ID
		if state == "self" {
			grant.CreatedBy = user.ID
		}
		grant.Role = model.RoleViewer
		if err := env.CreateShareGrant(t.Context(), &grant); err != nil {
			t.Fatal(err)
		}
		actor := owner
		switch state {
		case "self":
			actor = user
		case "removed":
			if err := env.ShareGrantRepo.Delete(t.Context(), grant.ID, nil); err != nil {
				t.Fatal(err)
			}
			if err := env.MemberRepo.Remove(t.Context(), p.ID, user.ID, nil); err != nil {
				t.Fatal(err)
			}
		case "service":
			mailSQL(t, env, "UPDATE users SET is_service_account=true WHERE id=$1", user.ID)
		case "deactivated":
			mailSQL(t, env, "UPDATE users SET deactivated_at=now() WHERE id=$1", user.ID)
		case "pending":
			mailSQL(t, env, "UPDATE users SET approval_requested_at=now(),deactivated_at=now() WHERE id=$1", user.ID)
		case "deleted":
			mailSQL(t, env, "UPDATE users SET deleted_at=now() WHERE id=$1", user.ID)
		case "opted-out":
			mailSQL(t, env, "UPDATE users SET email_notifications=false WHERE id=$1", user.ID)
		case "invited":
			mailSQL(t, env, "UPDATE users SET password_hash='' WHERE id=$1", user.ID)
		}
		sender.SendProjectAdded(actor, *member)
		sender.SendShared(actor.Name, grant.ID)
		if state != "self" && state != "removed" && state != "opted-out" {
			sender.SendPasswordChanged(user.ID)
		}
	}
	sender.Close()
	nextMail(t, received, "active@example.com", "added you")
	nextMail(t, received, "active@example.com", "shared")
	nextMail(t, received, "active@example.com", "password changed")
	noMoreMail(t, received)
}

func TestFileDropMail(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) { cfg.RateLimit.AnonymousUploads = 100 })
	repo, sender, received := notificationRelay(t, env)
	job := jobs.NewFileDropJob(repo, sender)
	owner := env.CreateUser("owner@example.com", "Owner", true)
	creator := env.CreateUser("link@example.com", "Link creator", false)
	p := env.CreateProject(owner, "Finance", "finance")
	env.AddMember(p.ID, creator.ID, model.RoleAdmin)
	folder := env.CreateFolder(p, owner, "Inbox", &env.GetRootFolder(p).ID)
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	link := createFolderLink(t, env, "/api/v1/projects/finance/share-links", env.GetToken(creator), folder.ID, true)
	upload := func(start, count int) {
		for i := start; i < start+count; i++ {
			res := httptest.NewRecorder()
			env.Router.ServeHTTP(res, multipartObjectWrite(t, "/api/v1/s/"+link+"/upload", fmt.Sprintf("report-%02d.txt", i), []byte("report")))
			env.AssertStatus(res, http.StatusCreated)
		}
		var n int
		if err := env.DB.Pool.QueryRow(t.Context(), "SELECT COALESCE(sum(file_count),0) FROM file_drop_notifications").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != count {
			t.Fatalf("recorded %d of %d drops", n, count)
		}
	}
	upload(1, 40)
	runTwice(t, job)
	noMoreMail(t, received)
	const age = "UPDATE file_drop_notifications SET last_upload_at=now()-interval '11 minutes'"
	mailSQL(t, env, age)
	runTwice(t, job)
	text := nextMail(t, received, creator.Email, "40 files arrived in Inbox", "report-01.txt", "report-10.txt", "/folders/"+folder.ID.String())
	if strings.Count(text, "report-") != 10 {
		t.Fatalf("expected ten names: %s", text)
	}
	upload(41, 1)
	mailSQL(t, env, age)
	runTwice(t, job)
	noMoreMail(t, received)
	const cooldown = "UPDATE file_drop_notifications SET notified_at=now()-interval '61 minutes'"
	mailSQL(t, env, cooldown)
	runTwice(t, job)
	nextMail(t, received, creator.Email, "1 file arrived", "report-41.txt")
	upload(42, 1)
	mailSQL(t, env, age)
	mailSQL(t, env, cooldown)
	if err := env.MemberRepo.Remove(t.Context(), p.ID, creator.ID, nil); err != nil {
		t.Fatal(err)
	}
	runTwice(t, job)
	noMoreMail(t, received)
}

func TestTokenExpiryMail(t *testing.T) {
	env := testutil.NewTestEnv(t)
	repo, sender, received := notificationRelay(t, env)
	job := jobs.NewTokenExpiryJob(repo, sender)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	user := env.CreateUser("owner@example.com", "Owner", false)
	quiet := env.CreateUser("off@example.com", "Off", true)
	bot := createAutomationAccount(t, env, env.GetToken(admin), "Automation")
	mailSQL(t, env, "UPDATE users SET email_notifications=false WHERE id=$1", quiet.ID)
	for _, tc := range []struct {
		user *model.User
		name string
		days int
	}{{user, "Personal", 7}, {&bot, "Reports", 1}, {quiet, "Ignored", 1}, {user, "Later", 8}, {user, "Past", -1}, {user, "Revoked", 1}, {user, "Short-lived", 1}} {
		at := time.Now().Add(time.Duration(tc.days) * 24 * time.Hour)
		token, _, err := env.PATRepo.Create(t.Context(), tc.user.ID, tc.name, &at, model.PATScope{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.name == "Revoked" {
			if err := env.PATRepo.Revoke(t.Context(), token.ID, user.ID, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	mailSQL(t, env, "UPDATE personal_access_tokens SET created_at=now()-interval '30 days' WHERE name<>'Short-lived'")
	runTwice(t, job)
	runTwice(t, job)
	if len(received) != 2 {
		t.Fatalf("got %d emails, want personal and service", len(received))
	}
	for range 2 {
		raw := <-received
		body := mailText(t, raw)
		switch {
		case strings.Contains(raw, "To: <"+user.Email+">") && strings.Contains(body, "Personal") && !strings.Contains(body, "Automation"):
		case strings.Contains(raw, "To: <"+admin.Email+">") && strings.Contains(body, "Automation") && strings.Contains(body, "Reports") && strings.Contains(body, "/admin/service-accounts/"+bot.ID.String()+"/tokens"):
		default:
			t.Fatalf("unexpected token email: %s", raw)
		}
	}
}

func TestStorageMail(t *testing.T) {
	env := testutil.NewTestEnv(t)
	repo, sender, received := notificationRelay(t, env)
	job := jobs.NewStorageWarningJob(repo, sender)
	owner := env.CreateUser("owner@example.com", "Owner", false)
	other := env.CreateUser("other@example.com", "Other", true)
	quiet := env.CreateUser("quiet@example.com", "Quiet", false)
	mailSQL(t, env, "UPDATE users SET email_notifications=false WHERE id=$1", quiet.ID)
	p := env.CreateProject(owner, "Finance", "finance")
	env.AddMember(p.ID, other.ID, model.RoleEditor)
	env.AddMember(p.ID, quiet.ID, model.RoleAdmin)
	file := env.CreateFile(env.GetRootFolder(p), other, "report", make([]byte, 90))
	runTwice(t, job)
	noMoreMail(t, received)
	mailSQL(t, env, "UPDATE projects SET storage_quota_bytes=100,storage_notified=NULL WHERE id=$1", p.ID)
	runTwice(t, job)
	noMoreMail(t, received)
	for _, size := range []int{80, 90, 79, 89, 90, 95, 81, 79, 90} {
		mailSQL(t, env, "UPDATE files SET size_bytes=$1 WHERE id=$2", size, file.ID)
		runTwice(t, job)
	}
	for range 2 {
		nextMail(t, received, owner.Email, "Finance has used at least 90%", "/p/finance/")
	}
	noMoreMail(t, received)
}

func TestScheduledMailRequiresRelayAndCurrentAccess(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	member := env.CreateUser("member@example.com", "Member", false)
	project := env.CreateProject(admin, "Finance", "finance")
	env.AddMember(project.ID, member.ID, model.RoleAdmin)
	root := env.GetRootFolder(project)
	env.CreateFile(root, member, "report", make([]byte, 90))
	mailSQL(t, env, "UPDATE projects SET storage_quota_bytes=100 WHERE id=$1", project.ID)
	bot := createAutomationAccount(t, env, env.GetToken(admin), "Reports")
	expiry := time.Now().Add(time.Hour)
	token, _, err := env.PATRepo.Create(t.Context(), bot.ID, "Reporting", &expiry, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.PATRepo.Create(t.Context(), bot.ID, "One-off", &expiry, model.PATScope{}, nil); err != nil {
		t.Fatal(err)
	}
	mailSQL(t, env, "UPDATE personal_access_tokens SET created_at=now()-interval '30 days' WHERE id=$1", token.ID)
	repo := repository.NewSMTPRepository(env.DB)
	offline := service.NewMailService(repo, nil, "https://files.example.com", slog.New(slog.DiscardHandler))
	runTwice(t, jobs.NewStorageWarningJob(repo, offline))
	runTwice(t, jobs.NewTokenExpiryJob(repo, offline))
	offline.Close()
	repo, sender, received := notificationRelay(t, env)
	projects, err := repo.ClaimStorageWarnings(t.Context())
	if err != nil || len(projects) != 1 || projects[0] != project.ID {
		t.Fatalf("storage claims after configuring mail: %v %v", projects, err)
	}
	tokens, err := repo.ClaimExpiringTokens(t.Context())
	if err != nil || len(tokens) != 1 || tokens[0] != token.ID {
		t.Fatalf("token claims after configuring mail: %v %v", tokens, err)
	}
	if err := env.MemberRepo.Remove(t.Context(), project.ID, member.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := sender.DeliverStorageWarning(t.Context(), project.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	mailSQL(t, env, "UPDATE users SET is_admin=false WHERE id=$1", admin.ID)
	if err := sender.DeliverTokenExpiry(t.Context(), token.ID, admin.ID); err != nil {
		t.Fatal(err)
	}
	noMoreMail(t, received)
}

func TestNotificationRecipients(t *testing.T) {
	env := testutil.NewTestEnv(t)
	repo, sender, received := notificationRelay(t, env)
	owner := env.CreateUser("owner@example.com", "Owner", true)
	project := env.CreateProject(owner, "Finance", "finance")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "report", make([]byte, 90))
	mailSQL(t, env, "UPDATE projects SET storage_quota_bytes=100 WHERE id=$1", project.ID)
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	link := createFolderLink(t, env, "/api/v1/projects/finance/share-links", env.GetToken(owner), root.ID, true)
	drop, err := env.ShareLinkRepo.GetByToken(t.Context(), link)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	bot := createAutomationAccount(t, env, env.GetToken(owner), "Reports")
	token, _, err := env.PATRepo.Create(t.Context(), bot.ID, "Reports", &at, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"deactivated", "pending", "deleted", "service", "disabled"} {
		user := env.CreateUser(state+"@example.com", state, true)
		env.AddMember(project.ID, user.ID, model.RoleAdmin)
		mailSQL(t, env, `UPDATE users SET
 deactivated_at=CASE WHEN $2 IN ('pending','deactivated') THEN now() END,
 approval_requested_at=CASE WHEN $2='pending' THEN now() END,
 deleted_at=CASE WHEN $2='deleted' THEN now() END,
 is_service_account=($2='service'), email_notifications=($2<>'disabled')
 WHERE id=$1`, user.ID, state)
		mailSQL(t, env, "UPDATE share_links SET created_by=$1 WHERE id=$2", user.ID, drop.ID)
		if err := repo.RecordFileDrop(t.Context(), drop.ID, file.ID); err != nil {
			t.Fatal(err)
		}
		mailSQL(t, env, "UPDATE file_drop_notifications SET last_upload_at=now()-interval '15 minutes',notified_at=NULL")
		runTwice(t, jobs.NewFileDropJob(repo, sender))
		if err := sender.DeliverTokenExpiry(t.Context(), token.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		if err := sender.DeliverStorageWarning(t.Context(), project.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		noMoreMail(t, received)
	}
}
