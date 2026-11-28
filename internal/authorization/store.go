package authorization

import (
	"context"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
)

// EffectiveAccess is the persisted union of every role binding applicable to
// one principal and resource. A binding with no permissions remains visible so
// the evaluator can distinguish it from no relationship at all.
type EffectiveAccess struct {
	PermissionCodes []string
	HasBinding      bool
	// ShareRole identifies the strongest applicable grant for display and audit.
	// It is empty when access came solely from project bindings.
	ShareRole string
	// SharedRootPath is the highest granted ancestor of the resource.
	SharedRootPath string
}

// A permission checked before a transaction opens is a statement about the tree
// as it was, not as it is. Between the two the tree can move: a folder can leave
// the subtree a grant covers, or a separately granted folder can be moved into
// one about to be deleted. Authority that depends on where a folder sits has to
// be re-established where the write happens, under the same lock, or the gap is
// exploitable by anyone who can hold a request open.
//
// The types here are that seam. The repository owns the transaction and the
// lock and hands the caller a view of the folder and a resolver bound to the
// same transaction. The rule itself stays with the caller, so there is no second
// copy of the policy down here to drift from the evaluator.

// FolderSnapshot is a folder as it stands inside a mutation transaction, read
// after that transaction's lock is held.
type FolderSnapshot struct {
	ID        uuid.UUID
	ProjectID uuid.UUID
	ParentID  *uuid.UUID
	Path      string
}

// TxAccess resolves authorization facts inside a mutation transaction, so the
// answers describe the same tree the write is about to change.
//
// It is an interface so a check can be written and tested without a database,
// and so pgx stays inside this package.
type TxAccess interface {
	// EffectiveAccess is ResolveEffectiveAccess bound to the transaction.
	EffectiveAccess(ctx context.Context, userID, projectID uuid.UUID, resourceType ResourceKind, resourceID *uuid.UUID) (EffectiveAccess, error)

	// SubtreeHasGrantRoot reports whether folderPath, or anything beneath it,
	// was shared with userID directly.
	SubtreeHasGrantRoot(ctx context.Context, userID, projectID uuid.UUID, folderPath string) (bool, error)

	// ShareLinkByToken reads the public link as it exists in this transaction.
	ShareLinkByToken(ctx context.Context, token string) (*model.ShareLink, error)
}

// FolderMutationCheck re-establishes a caller's authority over a folder from
// inside the mutation that changes it.
//
// It runs after the project lock is held and after the folder has been read
// under that lock, and any error it returns aborts the mutation with nothing
// written. A nil check means the caller's authority does not depend on where
// the folder sits, which is true of project membership and false of every share
// grant.
type FolderMutationCheck func(ctx context.Context, folder FolderSnapshot, access TxAccess) error

// FileSnapshot is a file as it stands inside a mutation transaction, read after
// that transaction's locks are held.
//
// FolderID is where it actually sits at that moment, which is what a share
// grant's reach is decided from.
type FileSnapshot struct {
	ID        uuid.UUID
	ProjectID uuid.UUID
	FolderID  uuid.UUID
}

// FileMutationCheck is FolderMutationCheck for a file. A file can leave the
// subtree a grant covers two ways, by moving itself or by its folder moving, so
// callers hold both the file row lock and the folder advisory lock before it
// runs.
type FileMutationCheck func(ctx context.Context, file FileSnapshot, access TxAccess) error
