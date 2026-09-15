package authorization

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/repository"
)

// Evaluator makes authorization decisions from normalized, persisted role
// permissions. It is deliberately concrete: FileMonk has one PostgreSQL
// policy store, and adding an interface before there is another implementation
// would obscure the security boundary without buying flexibility.
type Evaluator struct {
	access *repository.AuthorizationRepository
}

// NewEvaluator constructs an evaluator over FileMonk's authorization store.
func NewEvaluator(access *repository.AuthorizationRepository) *Evaluator {
	return &Evaluator{access: access}
}

// Authorize evaluates action against resource for principal. A denied result
// is a normal outcome, while an error means authorization could not be
// evaluated and callers must fail closed.
func (e *Evaluator) Authorize(ctx context.Context, principal Principal, action Action, resource Resource) (Decision, error) {
	if !principal.Authenticated() {
		return denied(DenialUnauthenticated), nil
	}
	if !action.IsValid() {
		return denied(DenialInvalidAction), nil
	}
	if !resource.Valid() {
		return denied(DenialInvalidResource), nil
	}

	// This is the one, explicit instance-admin rule. The old system treated an
	// instance administrator as a project administrator in every HTTP surface;
	// keeping that behavior here removes the scattered short-circuit checks.
	if principal.IsInstanceAdmin {
		return Decision{Allow: true, GrantedBy: GrantSourceInstanceAdmin}, nil
	}
	if e == nil || e.access == nil {
		return denied(DenialPolicyUnavailable), fmt.Errorf("authorization repository is required")
	}

	resourceID := resourceIDForLookup(resource)
	access, err := e.access.ResolveEffectiveAccess(ctx, principal.ID, resource.ProjectID, string(resource.Kind), resourceID)
	if err != nil {
		return denied(DenialPolicyUnavailable), fmt.Errorf("resolve effective access: %w", err)
	}

	return DecideFrom(principal, action, access), nil
}

// DecideFrom applies the permission rules to an access set that has already
// been resolved. Authorize resolves and then calls it.
//
// It exists for callers that must resolve inside their own transaction, so the
// decision is made against the tree as it is under their lock rather than as it
// was when the request arrived. Those callers get the same rules as everybody
// else rather than a second, drifting copy of them.
//
// The instance-admin short circuit is not repeated here: it needs no lookup, so
// Authorize settles it before any resolution happens, and a transactional
// caller settles it the same way.
func DecideFrom(principal Principal, action Action, access repository.EffectiveAccess) Decision {
	if !access.HasBinding {
		return denied(DenialNoBinding)
	}

	required := string(PermissionFor(action))
	for _, code := range access.PermissionCodes {
		if code == required {
			return Decision{Allow: true, GrantedBy: GrantSourceRoleBinding}
		}
	}

	return denied(DenialActionNotGranted)
}

// Require is a convenience for command services. It returns a typed denial so
// transports can consistently map expected authorization failures to 403/404.
func (e *Evaluator) Require(ctx context.Context, principal Principal, action Action, resource Resource) error {
	decision, err := e.Authorize(ctx, principal, action, resource)
	if err != nil {
		return err
	}
	if decision.Allow {
		return nil
	}
	return &DeniedError{Action: action, Resource: resource, Reason: decision.Reason}
}

func denied(reason DenialReason) Decision { return Decision{Reason: reason} }

func resourceIDForLookup(resource Resource) *uuid.UUID {
	if resource.Kind == ResourceInstance || resource.Kind == ResourceProject {
		return nil
	}
	return &resource.ID
}

// FolderMutationCheck returns a check that re-runs this evaluator's decision
// for action against a folder, from inside the transaction that changes it.
//
// It is the same decision Authorize makes, resolved against the tree as it
// stands under the mutation's lock. Pass it to a repository mutation whenever
// the caller's authority over a folder depends on where that folder sits: a
// share grant covers a subtree, so a folder moved out of that subtree after the
// request arrived is no longer the caller's to change, and a check made before
// the transaction cannot see that it moved.
func (e *Evaluator) FolderMutationCheck(principal Principal, action Action) repository.FolderMutationCheck {
	return func(ctx context.Context, folder repository.FolderSnapshot, access repository.TxAccess) error {
		resource := FolderResource(folder.ProjectID, folder.ID)

		if !principal.Authenticated() {
			return &DeniedError{Action: action, Resource: resource, Reason: DenialUnauthenticated}
		}
		if !action.IsValid() {
			return &DeniedError{Action: action, Resource: resource, Reason: DenialInvalidAction}
		}
		if principal.IsInstanceAdmin {
			return nil
		}
		if e == nil {
			return fmt.Errorf("authorization evaluator is required")
		}

		resolved, err := access.EffectiveAccess(ctx, principal.ID, folder.ProjectID, string(ResourceFolder), &folder.ID)
		if err != nil {
			return fmt.Errorf("resolve effective access in transaction: %w", err)
		}

		if decision := DecideFrom(principal, action, resolved); !decision.Allow {
			return &DeniedError{Action: action, Resource: resource, Reason: decision.Reason}
		}
		return nil
	}
}

// FileMutationCheck is FolderMutationCheck for a file.
//
// A share grant reaches a file through the folder it sits in, so both a move of
// the file and a move of that folder change who may touch it. Resolving the
// file resource inside the mutation answers against wherever it actually is
// when the write happens.
func (e *Evaluator) FileMutationCheck(principal Principal, action Action) repository.FileMutationCheck {
	return func(ctx context.Context, file repository.FileSnapshot, access repository.TxAccess) error {
		resource := FileResource(file.ProjectID, file.ID)

		if !principal.Authenticated() {
			return &DeniedError{Action: action, Resource: resource, Reason: DenialUnauthenticated}
		}
		if !action.IsValid() {
			return &DeniedError{Action: action, Resource: resource, Reason: DenialInvalidAction}
		}
		if principal.IsInstanceAdmin {
			return nil
		}
		if e == nil {
			return fmt.Errorf("authorization evaluator is required")
		}

		resolved, err := access.EffectiveAccess(ctx, principal.ID, file.ProjectID, string(ResourceFile), &file.ID)
		if err != nil {
			return fmt.Errorf("resolve effective access in transaction: %w", err)
		}

		if decision := DecideFrom(principal, action, resolved); !decision.Allow {
			return &DeniedError{Action: action, Resource: resource, Reason: decision.Reason}
		}
		return nil
	}
}

// AllFileMutationChecks runs checks in order and fails on the first denial.
//
// Some writes need more than one permission at once. Overwriting a file is the
// case here: it destroys what is there as surely as a delete does and puts new
// content in its place, so it needs both, and re-checking only one of them
// inside the transaction leaves the other stale.
func AllFileMutationChecks(checks ...repository.FileMutationCheck) repository.FileMutationCheck {
	return func(ctx context.Context, file repository.FileSnapshot, access repository.TxAccess) error {
		for _, check := range checks {
			if check == nil {
				continue
			}
			if err := check(ctx, file, access); err != nil {
				return err
			}
		}
		return nil
	}
}
