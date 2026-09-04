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
	if !access.HasBinding {
		return denied(DenialNoBinding), nil
	}

	required := string(PermissionFor(action))
	for _, code := range access.PermissionCodes {
		if code == required {
			return Decision{Allow: true, GrantedBy: GrantSourceRoleBinding}, nil
		}
	}

	return denied(DenialActionNotGranted), nil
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
