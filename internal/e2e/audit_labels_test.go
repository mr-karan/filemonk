package e2e

import (
	"context"
	"testing"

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

	if err := env.ProjectRepo.DeleteWithCleanup(ctx, project.ID); err != nil {
		t.Fatalf("failed to delete project: %v", err)
	}
	if err := env.UserRepo.Delete(ctx, actor.ID); err != nil {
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
