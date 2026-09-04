package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// ShareRepository provides database operations for share links (public token-gated URLs).
type ShareRepository struct{ db *DB }

// NewShareRepository creates a new ShareRepository.
func NewShareRepository(db *DB) *ShareRepository { return &ShareRepository{db: db} }

// Create inserts a new share link. project_id is derived from the resource,
// preventing a link from being listed under a project that does not own it.
func (r *ShareRepository) Create(ctx context.Context, share *model.ShareLink) error {
	if share.ID == uuid.Nil {
		share.ID = uuid.New()
	}
	var expiresAt pgtype.Timestamptz
	if share.ExpiresAt != nil {
		expiresAt = pgtype.Timestamptz{Time: *share.ExpiresAt, Valid: true}
	}
	row, err := r.db.Queries.CreateShareLink(ctx, sqlc.CreateShareLinkParams{
		ID:           share.ID,
		Token:        share.Token,
		ResourceType: sqlc.ResourceType(share.ResourceType),
		ResourceID:   share.ResourceID,
		PasswordHash: share.PasswordHash,
		ExpiresAt:    expiresAt,
		MaxDownloads: database.IntPtrToInt32(share.MaxDownloads),
		CreatedBy:    share.CreatedBy,
		AllowUpload:  share.AllowUpload,
	})
	if err != nil {
		return fmt.Errorf("failed to create share link: %w", err)
	}
	*share = *database.ShareLinkToModel(row)
	share.AllowUpload = row.AllowUpload
	return nil
}

// GetByToken retrieves a share link by its public token. Returns (nil, nil) if not found.
func (r *ShareRepository) GetByToken(ctx context.Context, token string) (*model.ShareLink, error) {
	row, err := r.db.Queries.GetShareLinkByToken(ctx, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get share link: %w", err)
	}
	link := database.ShareLinkToModel(row)
	link.AllowUpload = row.AllowUpload
	return link, nil
}

// ListByProject returns all active share links for a project.
func (r *ShareRepository) ListByProject(ctx context.Context, projectID uuid.UUID) ([]*model.ShareLink, error) {
	rows, err := r.db.Queries.ListActiveShareLinksByProject(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to list share links: %w", err)
	}
	links := make([]*model.ShareLink, 0, len(rows))
	for _, row := range rows {
		link := database.ShareLinkToModel(row)
		link.AllowUpload = row.AllowUpload
		links = append(links, link)
	}
	return links, nil
}

// Revoke marks a share link as inactive by its token.
func (r *ShareRepository) Revoke(ctx context.Context, token string) error {
	if _, err := r.db.Queries.RevokeShareLink(ctx, token); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("share link not found")
	} else if err != nil {
		return fmt.Errorf("failed to revoke share link: %w", err)
	}
	return nil
}

// IncrementDownloadCount atomically increments the download counter.
func (r *ShareRepository) IncrementDownloadCount(ctx context.Context, id uuid.UUID) error {
	if err := r.db.Queries.IncrementDownloadCount(ctx, id); err != nil {
		return fmt.Errorf("failed to increment download count: %w", err)
	}
	return nil
}

// TryIncrementDownloadCount increments the counter only if max_downloads has not been reached.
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
