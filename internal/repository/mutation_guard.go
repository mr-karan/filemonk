package repository

import (
	"context"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// txAccess binds the resolution queries to one transaction.
type txAccess struct {
	queries *sqlc.Queries
}

func (a *txAccess) EffectiveAccess(ctx context.Context, userID, projectID uuid.UUID, kind authorization.ResourceKind, resourceID *uuid.UUID) (authorization.EffectiveAccess, error) {
	return resolveEffectiveAccess(ctx, a.queries, userID, projectID, kind, resourceID)
}

func (a *txAccess) ShareLinkByToken(ctx context.Context, token string) (*model.ShareLink, error) {
	return shareLinkByToken(ctx, a.queries, token)
}

func (a *txAccess) SubtreeHasGrantRoot(ctx context.Context, userID, projectID uuid.UUID, folderPath string) (bool, error) {
	return a.queries.SubtreeHasShareGrantRootForSubject(ctx, sqlc.SubtreeHasShareGrantRootForSubjectParams{
		SubjectID: userID,
		ProjectID: projectID,
		Path:      folderPath,
	})
}
