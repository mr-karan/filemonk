package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestAuditRepositoryFillsDurableLabels covers routes such as shared-folder
// access that know the project and actor IDs but do not carry a project in
// request context. Their audit rows must still be filterable by the labels the
// admin UI displays, and those labels must survive deletion of both subjects.
func TestAuditRepositoryFillsDurableLabels(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	actor := env.CreateUser("audit-shared@example.com", "Shared Actor", false)
	project := env.CreateProject(actor, "Audit Shared Project", "audit-shared-project")

	otherActor := env.CreateUser("other-auditor@example.com", "Other Actor", false)
	otherProject := env.CreateProject(otherActor, "Other Audit Project", "audit-other-project")
	for _, entry := range []model.AuditLog{
		{ProjectID: &project.ID, UserID: &actor.ID, Action: "file.upload", ResourceType: "file"},
		{ProjectID: &project.ID, UserID: &otherActor.ID, Action: "file.upload", ResourceType: "file"},
		{ProjectID: &otherProject.ID, UserID: &actor.ID, Action: "file.upload", ResourceType: "file"},
	} {
		if err := env.AuditRepo.Create(ctx, &entry); err != nil {
			t.Fatalf("failed to create audit row: %v", err)
		}
	}

	if err := env.ProjectRepo.DeleteWithCleanup(ctx, project.ID, nil); err != nil {
		t.Fatalf("failed to delete project: %v", err)
	}
	if err := env.UserRepo.Delete(ctx, actor.ID, model.RequestFacts{}, nil); err != nil {
		t.Fatalf("failed to delete actor: %v", err)
	}

	entries, total, err := env.AuditRepo.List(ctx, repository.AuditQuery{
		ProjectLabel: project.Name,
		ActorLabel:   actor.Email,
		Limit:        10,
	})
	if err != nil {
		t.Fatalf("failed to filter audit rows: %v", err)
	}
	if total != 1 || len(entries) != 1 {
		t.Fatalf("filtered audit rows = %d/%d, want 1/1", len(entries), total)
	}

	got := entries[0]
	if got.ProjectLabel != project.Name {
		t.Errorf("project label = %q, want %q", got.ProjectLabel, project.Name)
	}
	if got.ActorLabel != actor.Email {
		t.Errorf("actor label = %q, want %q", got.ActorLabel, actor.Email)
	}
	// Audit project IDs are immutable historical identifiers, deliberately not
	// foreign keys. User deletion still clears attribution as part of account
	// erasure, while the captured actor label keeps the event readable.
	if got.ProjectID == nil || *got.ProjectID != project.ID || got.UserID != nil {
		t.Errorf("historical references = project %v, actor %v", got.ProjectID, got.UserID)
	}
}

func TestSharedFileAuditCapturesProjectNameBeforeMutation(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("audit-owner@test.com", "Owner", false)
	editor := env.CreateUser("audit-editor@test.com", "Editor", false)
	project := env.CreateProject(owner, "Original name", "shared-audit")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "file.txt", []byte("data"))
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFile, ResourceID: file.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: editor.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	token := env.GetToken(editor)
	response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
		return env.Request(http.MethodPatch, "/api/v1/shared/files/"+file.ID.String(), map[string]string{"name": "renamed.txt"}, token)
	}, func(tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "UPDATE projects SET name = 'New name' WHERE id = $1", project.ID); err != nil {
			t.Fatal(err)
		}
	})
	env.AssertStatus(response, http.StatusOK)
	env.AuditService.Stop()

	events, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{
		ResourceID: &file.ID, Action: string(model.AuditFileRename), ProjectLabel: project.Name, ActorLabel: editor.Email,
	})
	if err != nil || len(events) != 1 {
		t.Fatalf("audit events under original name and editor label = %d, want 1 (error: %v)", len(events), err)
	}
}

func TestPublicDownloadAuditCapturesProjectAndAnonymousActor(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("audit-link-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Original name", "link-audit")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "file.txt", []byte("data"))

	created := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links", map[string]any{
		"resource_type": "file", "resource_id": file.ID, "max_downloads": 1,
	}, env.GetToken(owner))
	env.AssertStatus(created, http.StatusCreated)
	var payload struct{ Data model.ShareLink }
	if err := json.Unmarshal(created.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	backend := env.StorageManager.GetBackendForProject(project)
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, beforeReadBackend{
		Backend: backend,
		beforeRead: func(ctx context.Context) error {
			_, err := env.DB.Pool.Exec(ctx, "UPDATE projects SET name = 'New name' WHERE id = $1", project.ID)
			return err
		},
	})
	response := env.Request(http.MethodGet, "/api/v1/s/"+payload.Data.Token+"/download", nil, "")
	env.AssertStatus(response, http.StatusOK)
	env.AuditService.Stop()

	events, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{
		ResourceID: &file.ID, Action: string(model.AuditShareAccess),
	})
	if err != nil || len(events) != 1 {
		t.Fatalf("public download audit events = %d, want 1 (error: %v)", len(events), err)
	}
	event := events[0]
	if event.ProjectLabel != project.Name || event.ActorLabel != "anonymous via share link" || event.UserID != nil {
		t.Errorf("audit project/actor labels = %q/%q, user = %v", event.ProjectLabel, event.ActorLabel, event.UserID)
	}
}
