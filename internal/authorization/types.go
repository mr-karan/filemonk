// Package authorization defines FileMonk's typed authorization vocabulary and
// evaluates permissions resolved from persisted role bindings.
package authorization

import (
	"fmt"

	"github.com/google/uuid"
)

// Action is an operation the application can authorize. Actions, rather than
// HTTP methods or booleans, are the stable names persisted in role permissions
// and used by every transport.
type Action string

const (
	ActionProjectCreate Action = "project.create"
	ActionProjectRead   Action = "project.read"
	ActionProjectUpdate Action = "project.update"
	ActionProjectDelete Action = "project.delete"

	ActionMemberRead   Action = "member.read"
	ActionMemberManage Action = "member.manage"

	ActionFolderRead          Action = "folder.read"
	ActionFolderCreate        Action = "folder.create"
	ActionFolderRename        Action = "folder.rename"
	ActionFolderMove          Action = "folder.move"
	ActionFolderRetentionEdit Action = "folder.retention.edit"
	ActionFolderDelete        Action = "folder.delete"

	ActionFileRead         Action = "file.read"
	ActionFileDownload     Action = "file.download"
	ActionFileUpload       Action = "file.upload"
	ActionFileRename       Action = "file.rename"
	ActionFileMove         Action = "file.move"
	ActionFileMetadataEdit Action = "file.metadata.edit"
	ActionFileDelete       Action = "file.delete"

	ActionShareManage Action = "share.manage"

	ActionAuditRead    Action = "audit.read"
	ActionTrashRead    Action = "trash.read"
	ActionTrashRestore Action = "trash.restore"
	ActionTrashPurge   Action = "trash.purge"

	ActionTokenManageSelf Action = "token.manage_self"

	ActionInstanceUserRead             Action = "instance.user.read"
	ActionInstanceUserManage           Action = "instance.user.manage"
	ActionInstanceGroupRead            Action = "instance.group.read"
	ActionInstanceGroupManage          Action = "instance.group.manage"
	ActionInstanceServiceAccountManage Action = "instance.service_account.manage"
	ActionInstanceSettingsManage       Action = "instance.settings.manage"
	ActionInstanceJobManage            Action = "instance.job.manage"
	ActionInstanceAuditRead            Action = "instance.audit.read"
)

// Permission is a grant stored in the authorization tables. It deliberately
// has a separate type from Action: one action may later be satisfied by a more
// general permission without changing transport code.
type Permission string

// PermissionFor returns the permission currently required for action.
func PermissionFor(action Action) Permission { return Permission(action) }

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
	Code        Permission `json:"code"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Scopes      []Scope    `json:"scopes"`
}

// Catalogue returns a defensive copy of FileMonk's permission catalogue.
func Catalogue() []PermissionDefinition {
	result := make([]PermissionDefinition, len(permissionCatalogue))
	for i, definition := range permissionCatalogue {
		result[i] = definition
		result[i].Scopes = append([]Scope(nil), definition.Scopes...)
	}
	return result
}

// ValidForScope reports whether p can be assigned to a role in scope.
func (p Permission) ValidForScope(scope Scope) bool {
	for _, definition := range permissionCatalogue {
		if definition.Code != p {
			continue
		}
		for _, validScope := range definition.Scopes {
			if validScope == scope {
				return true
			}
		}
		return false
	}
	return false
}

// IsValid reports whether action is in the application permission catalogue.
func (a Action) IsValid() bool {
	_, ok := actionCatalogue[a]
	return ok
}

var actionCatalogue = map[Action]struct{}{
	ActionProjectCreate: {}, ActionProjectRead: {}, ActionProjectUpdate: {}, ActionProjectDelete: {},
	ActionMemberRead: {}, ActionMemberManage: {},
	ActionFolderRead: {}, ActionFolderCreate: {}, ActionFolderRename: {}, ActionFolderMove: {}, ActionFolderRetentionEdit: {}, ActionFolderDelete: {},
	ActionFileRead: {}, ActionFileDownload: {}, ActionFileUpload: {}, ActionFileRename: {}, ActionFileMove: {}, ActionFileMetadataEdit: {}, ActionFileDelete: {},
	ActionShareManage: {},
	ActionAuditRead:   {}, ActionTrashRead: {}, ActionTrashRestore: {}, ActionTrashPurge: {},
	ActionTokenManageSelf:  {},
	ActionInstanceUserRead: {}, ActionInstanceUserManage: {}, ActionInstanceGroupRead: {}, ActionInstanceGroupManage: {},
	ActionInstanceServiceAccountManage: {}, ActionInstanceSettingsManage: {}, ActionInstanceJobManage: {}, ActionInstanceAuditRead: {},
}

var permissionCatalogue = []PermissionDefinition{
	{PermissionFor(ActionProjectCreate), "Create projects", "Create a project in this instance.", []Scope{ScopeInstance}},
	{PermissionFor(ActionProjectRead), "View project", "View a project's metadata and contents.", []Scope{ScopeProject}},
	{PermissionFor(ActionProjectUpdate), "Edit project", "Change a project's name or description.", []Scope{ScopeProject}},
	{PermissionFor(ActionProjectDelete), "Delete project", "Delete a project and its retained data.", []Scope{ScopeProject}},
	{PermissionFor(ActionMemberRead), "View members", "View project membership.", []Scope{ScopeProject}},
	{PermissionFor(ActionMemberManage), "Manage members", "Add, remove, or change project members.", []Scope{ScopeProject}},
	{PermissionFor(ActionFolderRead), "View folders", "View folders and their contents.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFolderCreate), "Create folders", "Create folders below the granted scope.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFolderRename), "Rename folders", "Rename folders below the granted scope.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFolderMove), "Move folders", "Move folders below the granted scope.", []Scope{ScopeProject}},
	{PermissionFor(ActionFolderRetentionEdit), "Edit folder retention", "Set the retention policy for a folder.", []Scope{ScopeProject}},
	{PermissionFor(ActionFolderDelete), "Delete folders", "Move folders to trash.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFileRead), "View files", "View file metadata and previews.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFileDownload), "Download files", "Download file bytes.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFileUpload), "Upload files", "Upload files below the granted scope.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFileRename), "Rename files", "Rename files below the granted scope.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionFileMove), "Move files", "Move files within a project.", []Scope{ScopeProject}},
	{PermissionFor(ActionFileMetadataEdit), "Edit file metadata", "Change file expiry or metadata.", []Scope{ScopeProject}},
	{PermissionFor(ActionFileDelete), "Delete files", "Move files to trash.", []Scope{ScopeProject, ScopeShare}},
	{PermissionFor(ActionShareManage), "Manage sharing", "Create, change, or revoke shares.", []Scope{ScopeProject}},
	{PermissionFor(ActionAuditRead), "View audit log", "View the project audit log.", []Scope{ScopeProject}},
	{PermissionFor(ActionTrashRead), "View trash", "View recoverable deleted items.", []Scope{ScopeProject}},
	{PermissionFor(ActionTrashRestore), "Restore trash", "Restore deleted items.", []Scope{ScopeProject}},
	{PermissionFor(ActionTrashPurge), "Purge trash", "Permanently delete retained items.", []Scope{ScopeProject}},
	{PermissionFor(ActionTokenManageSelf), "Manage own tokens", "Create and revoke the caller's personal access tokens.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceUserRead), "View users", "View users in this instance.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceUserManage), "Manage users", "Create, edit, or disable users.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceGroupRead), "View groups", "View groups in this instance.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceGroupManage), "Manage groups", "Create, edit, or delete groups and their memberships.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceServiceAccountManage), "Manage service accounts", "Create, edit, or revoke service accounts.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceSettingsManage), "Manage settings", "Change instance settings and SMTP configuration.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceJobManage), "Manage jobs", "Inspect and control background jobs.", []Scope{ScopeInstance}},
	{PermissionFor(ActionInstanceAuditRead), "View instance audit log", "View audit events across the instance.", []Scope{ScopeInstance}},
}

// ResourceKind identifies the object whose access is being considered.
type ResourceKind string

const (
	ResourceInstance ResourceKind = "instance"
	ResourceProject  ResourceKind = "project"
	ResourceFolder   ResourceKind = "folder"
	ResourceFile     ResourceKind = "file"
	ResourceToken    ResourceKind = "token"
)

// Resource identifies a scoped object. Folder and file resources always carry
// their containing ProjectID, so the evaluator cannot accidentally make a
// resource-grant query without its tenancy boundary.
type Resource struct {
	Kind      ResourceKind
	ProjectID uuid.UUID
	ID        uuid.UUID
}

// InstanceResource returns the singleton instance scope.
func InstanceResource() Resource { return Resource{Kind: ResourceInstance} }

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

// TokenResource returns a caller-owned credential. Tokens are instance scoped,
// rather than project scoped, because a personal access token can reach more
// than one project.
func TokenResource(tokenID uuid.UUID) Resource {
	return Resource{Kind: ResourceToken, ID: tokenID}
}

// Valid checks the structural invariant of a resource before it reaches the
// policy store. Existence is established by the command or repository that
// loaded it, not by this value object.
func (r Resource) Valid() bool {
	switch r.Kind {
	case ResourceInstance:
		return r.ProjectID == uuid.Nil && r.ID == uuid.Nil
	case ResourceProject:
		return r.ProjectID != uuid.Nil && r.ID == r.ProjectID
	case ResourceFolder, ResourceFile:
		return r.ProjectID != uuid.Nil && r.ID != uuid.Nil
	case ResourceToken:
		return r.ProjectID == uuid.Nil && r.ID != uuid.Nil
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

// Authenticated reports whether the principal has a durable account identity.
func (p Principal) Authenticated() bool { return p.ID != uuid.Nil }

// DenialReason is safe for clients, audit events, and metrics. It intentionally
// does not distinguish an absent resource from an inaccessible one.
type DenialReason string

const (
	DenialNone              DenialReason = ""
	DenialUnauthenticated   DenialReason = "unauthenticated"
	DenialInvalidAction     DenialReason = "invalid_action"
	DenialInvalidResource   DenialReason = "invalid_resource"
	DenialPolicyUnavailable DenialReason = "policy_unavailable"
	DenialNoBinding         DenialReason = "no_binding"
	DenialActionNotGranted  DenialReason = "action_not_granted"
)

// GrantSource tells audit code why a decision was allowed.
type GrantSource string

const (
	GrantSourceNone          GrantSource = ""
	GrantSourceRoleBinding   GrantSource = "role_binding"
	GrantSourceInstanceAdmin GrantSource = "instance_admin"
)

// Decision is a complete authorization result.
type Decision struct {
	Allow     bool
	Reason    DenialReason
	GrantedBy GrantSource
}

// DeniedError retains a denial's safe context for callers that need Require.
type DeniedError struct {
	Action   Action
	Resource Resource
	Reason   DenialReason
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("authorization denied for %s on %s: %s", e.Action, e.Resource.Kind, e.Reason)
}
