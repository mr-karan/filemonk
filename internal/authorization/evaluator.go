package authorization

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
)

type resolveAccess func(ctx context.Context, userID, projectID uuid.UUID, kind ResourceKind, resourceID *uuid.UUID) (EffectiveAccess, error)

type AccessStore interface {
	ResolveEffectiveAccess(ctx context.Context, userID, projectID uuid.UUID, kind ResourceKind, resourceID *uuid.UUID) (EffectiveAccess, error)
	ResolveEffectiveProjectAccessFor(ctx context.Context, userID uuid.UUID, projectIDs []uuid.UUID) (map[uuid.UUID]EffectiveAccess, error)
}

type ProjectPrivacyStore interface {
	IsPersonalWorkspace(ctx context.Context, projectID uuid.UUID) (bool, error)
}

type Evaluator struct {
	access  AccessStore
	privacy ProjectPrivacyStore
}

func NewEvaluator(access AccessStore, privacy ProjectPrivacyStore) *Evaluator {
	return &Evaluator{access: access, privacy: privacy}
}

func (e *Evaluator) Require(ctx context.Context, principal Principal, action Action, resource Resource, additional ...Action) error {
	_, err := require(ctx, principal, resource, e.resolveProjectAccess(principal), false, action, additional...)
	return err
}

func IsDenied(err error) bool {
	var denied *DeniedError
	return errors.As(err, &denied)
}

func require(ctx context.Context, principal Principal, resource Resource, resolve resolveAccess, shared bool, action Action, additional ...Action) (EffectiveAccess, error) {
	if !principal.Authenticated() {
		return EffectiveAccess{}, &DeniedError{Action: action, Resource: resource, Reason: DenialUnauthenticated}
	}
	actions := append([]Action{action}, additional...)
	for _, required := range actions {
		if !required.IsValid() {
			return EffectiveAccess{}, &DeniedError{Action: required, Resource: resource, Reason: DenialInvalidAction}
		}
	}
	if !resource.Valid() {
		return EffectiveAccess{}, &DeniedError{Action: action, Resource: resource, Reason: DenialInvalidResource}
	}

	var lookupID *uuid.UUID
	if resource.Kind != ResourceProject {
		lookupID = &resource.ID
	}
	access, err := resolve(ctx, principal.ID, resource.ProjectID, resource.Kind, lookupID)
	if err != nil {
		return EffectiveAccess{}, fmt.Errorf("resolve effective access: %w", err)
	}
	if !shared && instanceAdminBypass(principal, access) {
		return access, nil
	}
	access = suppressPersonalProjectPermissions(access)
	if !access.HasBinding || (shared && access.ShareRole == "") {
		return EffectiveAccess{}, &DeniedError{Action: action, Resource: resource, Reason: DenialNoBinding}
	}
	for _, required := range actions {
		if !slices.Contains(access.PermissionCodes, string(required)) {
			return EffectiveAccess{}, &DeniedError{Action: required, Resource: resource, Reason: DenialActionNotGranted}
		}
	}
	return access, nil
}

func (e *Evaluator) resolve(ctx context.Context, userID, projectID uuid.UUID, kind ResourceKind, resourceID *uuid.UUID) (EffectiveAccess, error) {
	if e == nil || e.access == nil {
		return EffectiveAccess{}, errors.New("authorization store is required")
	}
	return e.access.ResolveEffectiveAccess(ctx, userID, projectID, kind, resourceID)
}

// Regular projects need only a privacy lookup for instance administrators.
func (e *Evaluator) resolveProjectAccess(principal Principal) resolveAccess {
	if !principal.IsInstanceAdmin {
		return e.resolve
	}
	return func(ctx context.Context, userID, projectID uuid.UUID, kind ResourceKind, resourceID *uuid.UUID) (EffectiveAccess, error) {
		if e == nil || e.privacy == nil {
			return EffectiveAccess{}, errors.New("project privacy store is required")
		}
		personal, err := e.privacy.IsPersonalWorkspace(ctx, projectID)
		if err != nil || !personal {
			return EffectiveAccess{}, err
		}
		access, err := e.resolve(ctx, userID, projectID, kind, resourceID)
		access.Personal = true
		return access, err
	}
}

func (e *Evaluator) ProjectCapabilities(ctx context.Context, principal Principal, projectID uuid.UUID) (Capabilities, error) {
	access, err := require(ctx, principal, ProjectResource(projectID), e.resolveProjectAccess(principal), false, ActionProjectRead)
	if err != nil {
		return Capabilities{}, err
	}
	return projectCapabilities(principal, access), nil
}

func (e *Evaluator) ProjectListCapabilities(ctx context.Context, principal Principal, projectIDs []uuid.UUID) (map[uuid.UUID]Capabilities, error) {
	access, err := e.access.ResolveEffectiveProjectAccessFor(ctx, principal.ID, projectIDs)
	if err != nil {
		return nil, fmt.Errorf("resolve project permissions: %w", err)
	}
	capabilities := make(map[uuid.UUID]Capabilities, len(projectIDs))
	for _, id := range projectIDs {
		if resolved, ok := access[id]; ok {
			capabilities[id] = projectCapabilities(principal, resolved)
		}
	}
	return capabilities, nil
}

func instanceAdminBypass(principal Principal, access EffectiveAccess) bool {
	return principal.IsInstanceAdmin && !access.Personal
}

func suppressPersonalProjectPermissions(access EffectiveAccess) EffectiveAccess {
	if access.Personal {
		access.PermissionCodes = slices.DeleteFunc(slices.Clone(access.PermissionCodes), func(code string) bool {
			switch Action(code) {
			case ActionProjectUpdate, ActionProjectDelete, ActionMemberManage, ActionWebhookManage:
				return true
			}
			return false
		})
	}
	return access
}

func projectCapabilities(principal Principal, access EffectiveAccess) Capabilities {
	if instanceAdminBypass(principal, access) {
		return ProjectAdminCapabilities()
	}
	return FromPermissionCodes(suppressPersonalProjectPermissions(access).PermissionCodes)
}

type ProjectLister interface {
	ListAllFor(ctx context.Context, ownerID uuid.UUID, limit, offset int) ([]*model.Project, int, error)
	ListByUser(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*model.Project, int, error)
}

func ListAccessibleProjects(ctx context.Context, projects ProjectLister, principal Principal, limit, offset int) ([]*model.Project, int, error) {
	if !principal.Authenticated() {
		return nil, 0, nil
	}
	if principal.IsInstanceAdmin {
		return projects.ListAllFor(ctx, principal.ID, limit, offset)
	}
	return projects.ListByUser(ctx, principal.ID, limit, offset)
}

// CanAssignRole requires a delegate to hold every permission they grant.
func (e *Evaluator) CanAssignRole(ctx context.Context, principal Principal, projectID uuid.UUID, permissions []string) (bool, error) {
	if !principal.Authenticated() {
		return false, nil
	}
	access, err := e.resolveProjectAccess(principal)(ctx, principal.ID, projectID, ResourceProject, nil)
	if err != nil {
		return false, fmt.Errorf("resolve role assigner permissions: %w", err)
	}
	if instanceAdminBypass(principal, access) {
		return true, nil
	}
	access = suppressPersonalProjectPermissions(access)
	for _, permission := range permissions {
		if !slices.Contains(access.PermissionCodes, permission) {
			return false, nil
		}
	}
	return true, nil
}

// RequireShared checks actions on a resource reached through a share grant.
// ShareRole is display and audit metadata. Permissions are unioned across roles.
func (e *Evaluator) RequireShared(ctx context.Context, principal Principal, resource Resource, action Action, additional ...Action) (string, error) {
	access, err := require(ctx, principal, resource, e.resolve, true, action, additional...)
	return access.ShareRole, err
}

type SharedFolderAccess struct {
	Role         string
	RootPath     string
	Capabilities Capabilities
}

func (e *Evaluator) ReadSharedFolder(ctx context.Context, principal Principal, resource Resource) (SharedFolderAccess, error) {
	access, err := require(ctx, principal, resource, e.resolve, true, ActionFolderRead, ActionFileRead)
	if err != nil {
		return SharedFolderAccess{}, err
	}
	return SharedFolderAccess{
		Role:         access.ShareRole,
		RootPath:     access.SharedRootPath,
		Capabilities: FromPermissionCodes(access.PermissionCodes),
	}, nil
}

func RequireMutation(ctx context.Context, principal Principal, resource Resource, access TxAccess, shared bool, action Action, additional ...Action) error {
	_, err := require(ctx, principal, resource, access.EffectiveAccess, shared, action, additional...)
	return err
}

func (e *Evaluator) FolderMutationCheck(principal Principal, action Action) FolderMutationCheck {
	return func(ctx context.Context, folder FolderSnapshot, access TxAccess) error {
		return RequireMutation(ctx, principal, FolderResource(folder.ProjectID, folder.ID), access, false, action)
	}
}

func (e *Evaluator) FileMutationCheck(principal Principal, action Action) FileMutationCheck {
	return func(ctx context.Context, file FileSnapshot, access TxAccess) error {
		return RequireMutation(ctx, principal, FileResource(file.ProjectID, file.ID), access, false, action)
	}
}

// ErrFolderIsGrantRoot means the delete would remove a folder explicitly shared
// with the caller.
var ErrFolderIsGrantRoot = errors.New("folder is a grant root for this caller")

// FolderDeleteCheck protects explicit grant roots from being removed by
// grantees, including when they delete a parent of a separately granted folder.
func (e *Evaluator) FolderDeleteCheck(principal Principal, shared bool) FolderMutationCheck {
	projectPrincipal := principal
	projectPrincipal.IsInstanceAdmin = principal.IsInstanceAdmin && !shared
	return func(ctx context.Context, folder FolderSnapshot, access TxAccess) error {
		if err := RequireMutation(ctx, principal, FolderResource(folder.ProjectID, folder.ID), access, shared, ActionFolderDelete); err != nil {
			return err
		}
		err := RequireMutation(ctx, projectPrincipal, ProjectResource(folder.ProjectID), access, false, ActionFolderDelete)
		if err == nil || !IsDenied(err) {
			return err
		}
		hasGrantRoot, err := access.SubtreeHasGrantRoot(ctx, principal.ID, folder.ProjectID, folder.Path)
		if err != nil {
			return fmt.Errorf("check subtree grant roots: %w", err)
		}
		if hasGrantRoot {
			return ErrFolderIsGrantRoot
		}
		return nil
	}
}

func AllFileMutationChecks(checks ...FileMutationCheck) FileMutationCheck {
	return func(ctx context.Context, file FileSnapshot, access TxAccess) error {
		for _, check := range checks {
			if err := check(ctx, file, access); err != nil {
				return err
			}
		}
		return nil
	}
}
