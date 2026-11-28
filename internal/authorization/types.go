// Package authorization defines FileMonk's typed authorization vocabulary and
// evaluates permissions resolved from persisted role bindings.
package authorization

import (
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
)

// Action is an operation the application can authorize. Actions, rather than
// HTTP methods or booleans, are the stable names persisted in role permissions
// and used by every transport.
type Action string

//go:generate go run ./genactions

// Scope is where a permission-bearing role may be assigned.
type Scope string

const (
	ScopeInstance Scope = "instance"
	ScopeProject  Scope = "project"
	ScopeShare    Scope = "share"
)

// PermissionDefinition is the immutable application catalogue entry used by
// role-management validation and the administrator UI.
type PermissionDefinition struct {
	Code        Action  `json:"code"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Scopes      []Scope `json:"scopes"`
}

// Catalogue returns a defensive copy of the permission definitions. An empty
// scope returns every definition.
func Catalogue(scope Scope) []PermissionDefinition {
	result := make([]PermissionDefinition, 0, len(permissionCatalogue))
	for _, entry := range permissionCatalogue {
		if scope != "" && !slices.Contains(entry.Scopes, scope) {
			continue
		}
		definition := entry.PermissionDefinition
		definition.Scopes = slices.Clone(definition.Scopes)
		result = append(result, definition)
	}
	return result
}

// ValidForScope reports whether p can be assigned to a role in scope.
func (a Action) ValidForScope(scope Scope) bool {
	for _, definition := range permissionCatalogue {
		if definition.Code != a {
			continue
		}
		return slices.Contains(definition.Scopes, scope)
	}
	return false
}

// IsValid reports whether action is in the application permission catalogue.
func (a Action) IsValid() bool {
	for _, definition := range permissionCatalogue {
		if definition.Code == a {
			return true
		}
	}
	return false
}

type actionDefinition struct {
	PermissionDefinition
	capability func(*Capabilities) *bool
}

// ResourceKind identifies the object whose access is being considered.
type ResourceKind string

const (
	ResourceProject ResourceKind = "project"
	ResourceFolder  ResourceKind = "folder"
	ResourceFile    ResourceKind = "file"
)

// Resource identifies a scoped object. Folder and file resources always carry
// their containing ProjectID, so the evaluator cannot accidentally make a
// resource-grant query without its tenancy boundary.
type Resource struct {
	Kind      ResourceKind
	ProjectID uuid.UUID
	ID        uuid.UUID
}

// ProjectResource returns a project-wide scope.
func ProjectResource(projectID uuid.UUID) Resource {
	return Resource{Kind: ResourceProject, ProjectID: projectID, ID: projectID}
}

// FolderResource returns a folder scope within projectID.
func FolderResource(projectID, folderID uuid.UUID) Resource {
	return Resource{Kind: ResourceFolder, ProjectID: projectID, ID: folderID}
}

// FileResource returns a file scope within projectID.
func FileResource(projectID, fileID uuid.UUID) Resource {
	return Resource{Kind: ResourceFile, ProjectID: projectID, ID: fileID}
}

// Valid checks the structural invariant of a resource before it reaches the
// policy store. Existence is established by the command or repository that
// loaded it, not by this value object.
func (r Resource) Valid() bool {
	switch r.Kind {
	case ResourceProject:
		return r.ProjectID != uuid.Nil && r.ID == r.ProjectID
	case ResourceFolder, ResourceFile:
		return r.ProjectID != uuid.Nil && r.ID != uuid.Nil
	default:
		return false
	}
}

// Principal is an authenticated actor. Authentication middleware constructs it
// from a trusted account record; callers must never populate it from request
// JSON or token claims alone.
type Principal struct {
	ID               uuid.UUID
	IsInstanceAdmin  bool
	IsServiceAccount bool
}

// PrincipalFromUser derives authorization flags from a trusted account record.
func PrincipalFromUser(user *model.User) Principal {
	if user == nil {
		return Principal{}
	}
	return Principal{ID: user.ID, IsInstanceAdmin: user.IsAdmin, IsServiceAccount: user.IsServiceAccount}
}

// Authenticated reports whether the principal has a durable account identity.
func (p Principal) Authenticated() bool { return p.ID != uuid.Nil }

// DenialReason is safe for clients, audit events, and metrics. It intentionally
// does not distinguish an absent resource from an inaccessible one.
type DenialReason string

const (
	DenialUnauthenticated  DenialReason = "unauthenticated"
	DenialInvalidAction    DenialReason = "invalid_action"
	DenialInvalidResource  DenialReason = "invalid_resource"
	DenialNoBinding        DenialReason = "no_binding"
	DenialActionNotGranted DenialReason = "action_not_granted"
)

// DeniedError retains a denial's safe context for mutation callers.
type DeniedError struct {
	Action   Action
	Resource Resource
	Reason   DenialReason
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("authorization denied for %s on %s: %s", e.Action, e.Resource.Kind, e.Reason)
}
