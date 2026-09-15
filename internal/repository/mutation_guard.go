package repository

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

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
	EffectiveAccess(ctx context.Context, userID, projectID uuid.UUID, resourceType string, resourceID *uuid.UUID) (EffectiveAccess, error)

	// SubtreeHasGrantRoot reports whether folderPath, or anything beneath it,
	// was shared with userID directly.
	SubtreeHasGrantRoot(ctx context.Context, userID, projectID uuid.UUID, folderPath string) (bool, error)

	// ShareLinkUsableForUpload reports whether an upload link is still active,
	// unexpired, and still pointed at this folder. An anonymous drop has no
	// principal to re-authorize, so the link itself is the authority.
	ShareLinkUsableForUpload(ctx context.Context, linkID, folderID uuid.UUID) (bool, error)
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

// txAccess binds the resolution queries to one transaction.
type txAccess struct {
	queries *sqlc.Queries
}

func newTxAccess(db *DB, tx pgx.Tx) TxAccess {
	return &txAccess{queries: db.Queries.WithTx(tx)}
}

// newTxAccessTx is newTxAccess for code that holds the transaction but not the
// pool it came from.
func newTxAccessTx(tx pgx.Tx) TxAccess {
	return &txAccess{queries: sqlc.New(tx)}
}

func (a *txAccess) EffectiveAccess(ctx context.Context, userID, projectID uuid.UUID, resourceType string, resourceID *uuid.UUID) (EffectiveAccess, error) {
	row, err := a.queries.ResolveEffectiveAccess(ctx, sqlc.ResolveEffectiveAccessParams{
		ProjectID:    projectID,
		UserID:       userID,
		ResourceID:   database.UUIDToNullable(resourceID),
		ResourceType: resourceType,
	})
	if err != nil {
		return EffectiveAccess{}, err
	}
	return EffectiveAccess{PermissionCodes: row.PermissionCodes, HasBinding: row.HasBinding}, nil
}

func (a *txAccess) ShareLinkUsableForUpload(ctx context.Context, linkID, folderID uuid.UUID) (bool, error) {
	return a.queries.ShareLinkStillUsableForUpload(ctx, sqlc.ShareLinkStillUsableForUploadParams{ID: linkID, ResourceID: folderID})
}

func (a *txAccess) SubtreeHasGrantRoot(ctx context.Context, userID, projectID uuid.UUID, folderPath string) (bool, error) {
	return a.queries.SubtreeHasShareGrantRootForSubject(ctx, sqlc.SubtreeHasShareGrantRootForSubjectParams{
		SubjectID: userID,
		ProjectID: projectID,
		Path:      folderPath,
	})
}
