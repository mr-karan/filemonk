package authorization

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestActionCatalogueAcceptsOnlyKnownActions(t *testing.T) {
	for _, action := range []Action{
		ActionProjectRead,
		ActionFolderRetentionEdit,
		ActionFileMetadataEdit,
		ActionFileMove,
		ActionShareManage,
		ActionTrashPurge,
		ActionInstanceSettingsManage,
	} {
		if !action.IsValid() {
			t.Errorf("%q is missing from action catalogue", action)
		}
	}
	if Action("files.delete").IsValid() {
		t.Error("unknown action must not be valid")
	}
}

func TestResourceStructuralInvariants(t *testing.T) {
	projectID := uuid.New()
	resourceID := uuid.New()

	tests := []struct {
		name     string
		resource Resource
		want     bool
	}{
		{name: "project", resource: ProjectResource(projectID), want: true},
		{name: "folder", resource: FolderResource(projectID, resourceID), want: true},
		{name: "file", resource: FileResource(projectID, resourceID), want: true},
		{name: "project requires matching id", resource: Resource{Kind: ResourceProject, ProjectID: projectID, ID: resourceID}, want: false},
		{name: "folder requires project", resource: Resource{Kind: ResourceFolder, ID: resourceID}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.resource.Valid(); got != tt.want {
				t.Errorf("Valid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCatalogueIsDefensiveAndScopeAware(t *testing.T) {
	catalogue := Catalogue("")
	if len(catalogue) == 0 {
		t.Fatal("Catalogue returned no permissions")
	}

	permission := ActionFileUpload
	if !permission.ValidForScope(ScopeProject) || !permission.ValidForScope(ScopeShare) {
		t.Errorf("%q must be valid for project and share scopes", permission)
	}
	if permission.ValidForScope(ScopeInstance) {
		t.Errorf("%q must not be valid for instance scope", permission)
	}
	if Action("not.real").ValidForScope(ScopeProject) {
		t.Error("unknown permission must not be valid in any scope")
	}

	catalogue[0].Name = "changed"
	catalogue[0].Scopes[0] = ScopeShare
	fresh := Catalogue("")
	if fresh[0].Name == "changed" || fresh[0].Scopes[0] == ScopeShare {
		t.Error("Catalogue exposed mutable package state")
	}
}

func TestEveryActionHasExactlyOneCataloguePermission(t *testing.T) {
	definitions := Catalogue("")
	seen := make(map[Action]int, len(definitions))
	for _, definition := range definitions {
		seen[definition.Code]++
		if len(definition.Scopes) == 0 {
			t.Errorf("%q has no valid scopes", definition.Code)
		}
	}

	for _, entry := range permissionCatalogue {
		permission := entry.Code
		if seen[permission] != 1 {
			t.Errorf("%q has %d catalogue entries, want 1", permission, seen[permission])
		}
		delete(seen, permission)
	}
	for permission := range seen {
		t.Errorf("catalogue has %q without a matching action", permission)
	}
}

func TestMigrationSeedsEveryCataloguePermission(t *testing.T) {
	migration, err := os.ReadFile("../database/migrations/000029_normalized_rbac.up.sql")
	if err != nil {
		t.Fatalf("read RBAC migration: %v", err)
	}

	section := string(migration)
	start := strings.Index(section, "INSERT INTO rbac_permissions")
	if start < 0 {
		t.Fatal("RBAC migration does not seed permissions")
	}
	section = section[start:]
	end := strings.Index(section, ");")
	if end < 0 {
		t.Fatal("RBAC permission seed statement is incomplete")
	}

	seeded := make(map[Action]struct{})
	for _, match := range regexp.MustCompile(`\('([a-z_.]+)'`).FindAllStringSubmatch(section[:end], -1) {
		seeded[Action(match[1])] = struct{}{}
	}
	for _, entry := range permissionCatalogue {
		permission := entry.Code
		if _, ok := seeded[permission]; !ok {
			t.Errorf("migration does not seed permission %q", permission)
		}
		delete(seeded, permission)
	}
	for permission := range seeded {
		t.Errorf("migration seeds %q without a typed action", permission)
	}
}

func TestInstanceAdminDecisionIsExplicitAndStoreIndependent(t *testing.T) {
	evaluator := NewEvaluator(nil)
	principal := Principal{ID: uuid.New(), IsInstanceAdmin: true}

	if err := evaluator.Require(context.Background(), principal, ActionProjectDelete, ProjectResource(uuid.New())); err != nil {
		t.Fatalf("instance admin denied without policy store: %v", err)
	}
}

func TestEvaluatorFailsClosedWithoutPolicyStore(t *testing.T) {
	evaluator := NewEvaluator(nil)
	err := evaluator.Require(context.Background(), Principal{ID: uuid.New()}, ActionProjectRead, ProjectResource(uuid.New()))
	if err == nil || IsDenied(err) {
		t.Fatalf("Require() error = %v, want policy-store failure", err)
	}
}

func TestBuiltInRolePermissionsRemainMigrationReference(t *testing.T) {
	if got := BuiltInRolePermissions(ScopeProject, "unknown"); got != nil {
		t.Errorf("unknown role permissions = %v, want nil", got)
	}

	uploader := BuiltInRolePermissions(ScopeShare, "uploader")
	if !contains(uploader, ActionFileUpload) || contains(uploader, ActionFileDelete) {
		t.Errorf("uploader permissions = %v, want upload without delete", uploader)
	}
	if got := BuiltInRolePermissions(ScopeProject, "uploader"); got != nil {
		t.Errorf("project uploader permissions = %v, want nil", got)
	}
}

func contains(permissions []Action, want Action) bool {
	for _, permission := range permissions {
		if permission == want {
			return true
		}
	}
	return false
}
