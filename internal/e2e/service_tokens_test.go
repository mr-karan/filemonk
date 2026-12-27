package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const accountsAPI = "/api/v1/service-accounts"

func createAutomationAccount(t *testing.T, env *testutil.TestEnv, jwt, name string) model.User {
	t.Helper()
	res := env.Request(http.MethodPost, accountsAPI, map[string]string{"name": name}, jwt)
	env.AssertStatus(res, http.StatusCreated)
	var out struct{ Data model.User }
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Data
}

func issueAccessToken(t *testing.T, env *testutil.TestEnv, jwt, path string, body map[string]any) handler.CreatePATResponse {
	t.Helper()
	res := env.Request(http.MethodPost, path, body, jwt)
	env.AssertStatus(res, http.StatusCreated)
	var out struct{ Data handler.CreatePATResponse }
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil || out.Data.PAT == nil || out.Data.Token == "" {
		t.Fatal("missing issued token")
	}
	return out.Data
}

func TestServiceTokenRotation(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	jwt := env.GetToken(admin)
	member := env.CreateUser("member@example.com", "Member", false)
	bot := createAutomationAccount(t, env, jwt, "Build")
	other := createAutomationAccount(t, env, jwt, "Backup")
	path := accountsAPI + "/" + bot.ID.String() + "/tokens"
	first := issueAccessToken(t, env, jwt, path, map[string]any{"name": "first"})
	second := issueAccessToken(t, env, jwt, path, map[string]any{"name": "second"})
	personal := issueAccessToken(t, env, jwt, "/api/v1/tokens", map[string]any{"name": "admin", "admin": true, "read_only": false})
	revoke := path + "/" + first.PAT.ID.String()

	for _, caller := range []string{env.GetToken(member), personal.Token, first.Token} {
		env.AssertStatus(env.Request(http.MethodGet, path, nil, caller), http.StatusForbidden)
		env.AssertStatus(env.Request(http.MethodPost, path, map[string]string{"name": "denied"}, caller), http.StatusForbidden)
		env.AssertStatus(env.Request(http.MethodDelete, revoke, nil, caller), http.StatusForbidden)
	}
	env.AssertStatus(env.Request(http.MethodPost, path, map[string]any{"name": "denied", "admin": true}, jwt), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodGet, accountsAPI+"/"+admin.ID.String()+"/tokens", nil, jwt), http.StatusNotFound)
	env.AssertStatus(env.Request(http.MethodDelete, accountsAPI+"/"+other.ID.String()+"/tokens/"+first.PAT.ID.String(), nil, jwt), http.StatusNotFound)
	env.AssertStatus(env.Request(http.MethodDelete, path+"/"+personal.PAT.ID.String(), nil, jwt), http.StatusNotFound)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, first.Token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, second.Token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodDelete, revoke, nil, jwt), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, first.Token), http.StatusUnauthorized)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, second.Token), http.StatusOK)

	res := env.Request(http.MethodGet, path+"?limit=1&offset=1", nil, jwt)
	env.AssertStatus(res, http.StatusOK)
	var out struct {
		Data struct {
			Data  []model.PersonalAccessToken
			Total int
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Total != 2 || len(out.Data.Data) != 1 {
		t.Fatalf("got %d of %d tokens, want 1 of 2", len(out.Data.Data), out.Data.Total)
	}
	listed := out.Data.Data[0]
	if listed.ID != first.PAT.ID || listed.RevokedAt == nil || listed.UserID != bot.ID {
		t.Error("expected the first token to be revoked")
	}
	if strings.Contains(res.Body.String(), first.Token) || strings.Contains(res.Body.String(), "token_hash") {
		t.Error("list exposed credentials")
	}
}

func TestServiceTokenAudit(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	jwt := env.GetToken(admin)
	project := env.CreateProject(admin, "Release", "release")
	bot := createAutomationAccount(t, env, jwt, "Build")
	path := accountsAPI + "/" + bot.ID.String()
	env.AssertStatus(env.Request(http.MethodPatch, path, map[string]string{"name": "Release job"}, jwt), http.StatusOK)
	expiry := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	body := map[string]any{"name": "publisher", "project_slug": project.Slug, "expires_at": expiry, "read_only": false}
	env.AssertStatus(env.Request(http.MethodPost, path+"/tokens", body, jwt), http.StatusNotFound)
	env.AddMember(project.ID, bot.ID, model.RoleEditor)
	issued := issueAccessToken(t, env, jwt, path+"/tokens", body)
	env.AssertStatus(env.Request(http.MethodDelete, path+"/tokens/"+issued.PAT.ID.String(), nil, jwt), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodDelete, path, nil, jwt), http.StatusNoContent)

	for action, name := range map[model.AuditAction]string{
		"service_account.create": "Build",
		"service_account.rename": "Release job",
		"service_account.delete": "Release job",
	} {
		events := listAuditByAction(t, env, action)
		if len(events) != 1 {
			t.Fatalf("%s audit count = %d, want 1", action, len(events))
		}
		e := events[0]
		if e.UserID == nil || *e.UserID != admin.ID || e.ResourceID == nil || *e.ResourceID != bot.ID || e.Metadata["name"] != name {
			t.Errorf("wrong actor or target for %s", action)
		}
	}
	for _, action := range []model.AuditAction{"token.issue", "token.revoke"} {
		events := listAuditByAction(t, env, action)
		if len(events) != 1 {
			t.Errorf("%s audit count = %d", action, len(events))
			continue
		}
		e := events[0]
		m := e.Metadata
		raw, err := json.Marshal(m)
		if err != nil || strings.Contains(string(raw), issued.Token) || strings.Contains(string(raw), repository.HashToken(issued.Token)) {
			t.Fatal("unsafe audit metadata")
		}
		if e.UserID == nil || *e.UserID != admin.ID {
			t.Errorf("wrong actor for %s", action)
		}
		for key, want := range map[string]any{
			"account_id": bot.ID.String(), "account_name": "Release job",
			"token_id": issued.PAT.ID.String(), "name": "publisher",
			"project_id": project.ID.String(), "read_only": false, "admin": false, "expires_at": expiry,
		} {
			if m[key] != want {
				t.Errorf("wrong %s metadata for %s", action, key)
			}
		}
	}
}

func TestPATFileAudit(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Owner", false)
	jwt := env.GetToken(owner)
	project := env.CreateProject(owner, "Reports", "reports")
	root := env.GetRootFolder(project)
	issued := issueAccessToken(t, env, jwt, "/api/v1/tokens", map[string]any{"name": "sync", "read_only": false})
	res := uploadFile(env, project.Slug, root.ID.String(), "report.txt", []byte("report"), issued.Token)
	env.AssertStatus(res, http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/projects/reports/files/"+res.Header().Get("X-File-Id")+"/download", nil, issued.Token), http.StatusOK)
	env.AssertStatus(workspaceDAV(env, http.MethodGet, "/dav/reports/report.txt", owner.Email, issued.Token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/tokens/"+issued.PAT.ID.String(), nil, jwt), http.StatusNoContent)
	want := map[string]bool{
		"token.issue/api": true, "token.revoke/api": true,
		"file.upload/tus": true, "file.download/api": true, "file.download/webdav": true,
	}
	env.AuditService.Stop()
	events, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Metadata["token_id"] == issued.PAT.ID.String() && e.UserID != nil && *e.UserID == owner.ID {
			via, _ := e.Metadata["via"].(string)
			delete(want, e.Action+"/"+via)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing token attribution for %v", want)
	}
}

func TestExpiredTokenPages(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	jwt := env.GetToken(admin)
	bot := createAutomationAccount(t, env, jwt, "Build")
	past := time.Now().Add(-time.Hour)
	for path, user := range map[string]model.User{"/tokens": *admin, "/admin/service-accounts/" + bot.ID.String() + "/tokens": bot} {
		if _, _, err := env.PATRepo.Create(t.Context(), user.ID, "old", &past, model.PATScope{}, nil); err != nil {
			t.Fatal(err)
		}
		res := workspaceSession(env, path, jwt)
		env.AssertStatus(res, http.StatusOK)
		html := res.Body.String()
		if !strings.Contains(html, `data-status="expired"`) || !strings.Contains(html, ">Expired<") || strings.Contains(html, `data-cy="btn-revoke"`) {
			t.Errorf("%s should show an expired token without a revoke action", path)
		}
	}
}
