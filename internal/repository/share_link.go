package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type ShareRepository struct{ db *DB }

func NewShareRepository(db *DB) *ShareRepository { return &ShareRepository{db: db} }

// Create derives the project from the shared resource to keep links in their owning project.
func (r *ShareRepository) Create(ctx context.Context, share *model.ShareLink, audit AuditEvent[*model.ShareLink]) error {
	if share.ID == uuid.Nil {
		share.ID = NewUUID()
	}
	var expiresAt pgtype.Timestamptz
	if share.ExpiresAt != nil {
		expiresAt = pgtype.Timestamptz{Time: *share.ExpiresAt, Valid: true}
	}
	token := share.Token
	created, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.ShareLink, error) {
		row, err := queries.CreateShareLink(ctx, sqlc.CreateShareLinkParams{
			ID:           share.ID,
			TokenHash:    HashToken(token),
			ResourceType: sqlc.ResourceType(share.ResourceType),
			ResourceID:   share.ResourceID,
			PasswordHash: share.PasswordHash,
			ExpiresAt:    expiresAt,
			MaxDownloads: IntPtrToInt32(share.MaxDownloads),
			CreatedBy:    share.CreatedBy,
			AllowUpload:  share.AllowUpload,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create share link: %w", err)
		}
		return shareLinkToModel(row), nil
	})
	if err != nil {
		return err
	}
	*share = *created
	share.Token = token
	return nil
}

// GetByToken retrieves a share link by its public token. Returns (nil, nil) if not found.
func (r *ShareRepository) GetByToken(ctx context.Context, token string) (*model.ShareLink, error) {
	return shareLinkByToken(ctx, r.db.Queries, token)
}

func shareLinkByToken(ctx context.Context, queries *sqlc.Queries, token string) (*model.ShareLink, error) {
	row, err := queries.GetShareLinkByToken(ctx, HashToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get share link: %w", err)
	}
	link := shareLinkToModel(row)
	link.Token = token
	return link, nil
}

// GetInProject retrieves a share link by its ID. Returns (nil, nil) if the project has no such link.
func (r *ShareRepository) GetInProject(ctx context.Context, id, projectID uuid.UUID) (*model.ShareLink, error) {
	row, err := r.db.Queries.GetShareLinkInProject(ctx, sqlc.GetShareLinkInProjectParams{ID: id, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get share link: %w", err)
	}
	return shareLinkToModel(row), nil
}

func (r *ShareRepository) ListByProject(ctx context.Context, projectID uuid.UUID) ([]*model.ShareLink, error) {
	return r.listActive(ctx, sqlc.ListActiveShareLinksByProjectParams{ProjectID: projectID})
}

func (r *ShareRepository) ListByResource(ctx context.Context, projectID uuid.UUID, resourceType model.ResourceType, resourceID uuid.UUID) ([]*model.ShareLink, error) {
	return r.listActive(ctx, sqlc.ListActiveShareLinksByProjectParams{
		ProjectID:    projectID,
		ResourceType: new(sqlc.ResourceType(resourceType)),
		ResourceID:   UUIDToNullable(&resourceID),
	})
}

func (r *ShareRepository) listActive(ctx context.Context, params sqlc.ListActiveShareLinksByProjectParams) ([]*model.ShareLink, error) {
	rows, err := r.db.Queries.ListActiveShareLinksByProject(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to list share links: %w", err)
	}
	links := make([]*model.ShareLink, 0, len(rows))
	for _, row := range rows {
		link := shareLinkToModel(row)
		links = append(links, link)
	}
	return links, nil
}

func (r *ShareRepository) Revoke(ctx context.Context, id uuid.UUID, audit AuditEvent[uuid.UUID]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (uuid.UUID, error) {
		if _, err := queries.RevokeShareLink(ctx, id); errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrShareLinkNotFound
		} else if err != nil {
			return uuid.Nil, fmt.Errorf("failed to revoke share link: %w", err)
		}
		return id, nil
	})
	return err
}

// TryIncrementDownloadCount increments the counter only while the link is active,
// unexpired and below its download limit.
func (r *ShareRepository) TryIncrementDownloadCount(ctx context.Context, id uuid.UUID) (bool, error) {
	_, err := r.db.Queries.TryIncrementShareLinkDownloadCount(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to try increment download count: %w", err)
	}
	return true, nil
}
