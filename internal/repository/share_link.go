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
type ShareRepository struct {
	db *DB
}

// NewShareRepository creates a new ShareRepository.
func NewShareRepository(db *DB) *ShareRepository {
	return &ShareRepository{db: db}
}

// Create inserts a new share link.
//
// project_id is derived here from the resource rather than supplied by the
// caller: resource_type/resource_id already determine it, and a link whose
// project column disagreed with its resource would be worse than none — it
// would list under one project and serve another's bytes. The column is NOT
// NULL, so a resource that has gone away between the handler's check and this
// insert fails the insert instead of creating a link to nothing.
//
// The literals are cast to resource_type because $3 is otherwise deduced twice
// — as the enum from the column it is inserted into, and as text from the
// comparison — which Postgres rejects outright.
func (r *ShareRepository) Create(ctx context.Context, share *model.ShareLink) error {
	if share.ID == uuid.Nil {
		share.ID = uuid.New()
	}

	q := `
		INSERT INTO share_links (
			id, token, resource_type, resource_id,
			password_hash, expires_at, max_downloads, created_by, allow_upload,
			project_id
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, (
			SELECT fo.project_id
			FROM folders fo
			WHERE $3 = 'folder'::resource_type AND fo.id = $4 AND fo.deleted_at IS NULL
			UNION ALL
			SELECT fo.project_id
			FROM files f
			JOIN folders fo ON fo.id = f.folder_id
			WHERE $3 = 'file'::resource_type AND f.id = $4
			  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
			LIMIT 1
		))
		RETURNING id, token, resource_type, resource_id, password_hash, expires_at,
		          max_downloads, download_count, created_by, created_at, is_active, allow_upload`

	var (
		passwordHash *string
		expiresAt    pgtype.Timestamptz
		maxDownloads *int32
	)
	passwordHash = share.PasswordHash
	if share.ExpiresAt != nil {
		expiresAt = pgtype.Timestamptz{Time: *share.ExpiresAt, Valid: true}
	}
	if share.MaxDownloads != nil {
		md := int32(*share.MaxDownloads)
		maxDownloads = &md
	}

	var (
		row         sqlc.ShareLink
		allowUpload bool
	)
	err := r.db.Pool.QueryRow(ctx, q,
		share.ID,
		share.Token,
		string(share.ResourceType),
		share.ResourceID,
		passwordHash,
		expiresAt,
		maxDownloads,
		share.CreatedBy,
		share.AllowUpload,
	).Scan(
		&row.ID, &row.Token, &row.ResourceType, &row.ResourceID,
		&row.PasswordHash, &row.ExpiresAt, &row.MaxDownloads, &row.DownloadCount,
		&row.CreatedBy, &row.CreatedAt, &row.IsActive, &allowUpload,
	)
	if err != nil {
		return fmt.Errorf("failed to create share link: %w", err)
	}

	out := database.ShareLinkToModel(row)
	out.AllowUpload = allowUpload
	*share = *out
	return nil
}

// GetByToken retrieves a share link by its public token. Returns (nil, nil) if not found.
func (r *ShareRepository) GetByToken(ctx context.Context, token string) (*model.ShareLink, error) {
	q := `
		SELECT id, token, resource_type, resource_id, password_hash, expires_at,
		       max_downloads, download_count, created_by, created_at, is_active,
		       allow_upload
		FROM share_links
		WHERE token = $1`

	var (
		row         sqlc.ShareLink
		allowUpload bool
	)
	err := r.db.Pool.QueryRow(ctx, q, token).Scan(
		&row.ID, &row.Token, &row.ResourceType, &row.ResourceID,
		&row.PasswordHash, &row.ExpiresAt, &row.MaxDownloads, &row.DownloadCount,
		&row.CreatedBy, &row.CreatedAt, &row.IsActive, &allowUpload,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get share link: %w", err)
	}

	out := database.ShareLinkToModel(row)
	out.AllowUpload = allowUpload
	return out, nil
}

// ListByProject returns all active share links for a project.
//
// This reads share_links.project_id rather than joining back through the
// linked file or folder. The join hid exactly the links an administrator most
// needs to see: one whose resource had been deleted vanished from the list
// while its token kept answering.
func (r *ShareRepository) ListByProject(ctx context.Context, projectID uuid.UUID) ([]*model.ShareLink, error) {
	q := `
		SELECT sl.id, sl.token, sl.resource_type, sl.resource_id,
		       sl.password_hash, sl.expires_at, sl.max_downloads, sl.download_count,
		       sl.created_by, sl.created_at, sl.is_active, sl.allow_upload
		FROM share_links sl
		WHERE sl.is_active = true
		  AND sl.project_id = $1
		ORDER BY sl.created_at DESC`

	rows, err := r.db.Pool.Query(ctx, q, projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to list share links: %w", err)
	}
	defer rows.Close()

	var links []*model.ShareLink
	for rows.Next() {
		var (
			row         sqlc.ShareLink
			allowUpload bool
		)
		if err := rows.Scan(
			&row.ID, &row.Token, &row.ResourceType, &row.ResourceID,
			&row.PasswordHash, &row.ExpiresAt, &row.MaxDownloads, &row.DownloadCount,
			&row.CreatedBy, &row.CreatedAt, &row.IsActive, &allowUpload,
		); err != nil {
			return nil, fmt.Errorf("failed to scan share link: %w", err)
		}

		link := database.ShareLinkToModel(row)
		link.AllowUpload = allowUpload
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate share links: %w", err)
	}
	return links, nil
}

// Revoke marks a share link as inactive by its token.
func (r *ShareRepository) Revoke(ctx context.Context, token string) error {
	result, err := r.db.Pool.Exec(ctx,
		`UPDATE share_links SET is_active = false WHERE token = $1`, token)
	if err != nil {
		return fmt.Errorf("failed to revoke share link: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("share link not found")
	}
	return nil
}

// IncrementDownloadCount atomically increments the download counter.
func (r *ShareRepository) IncrementDownloadCount(ctx context.Context, id uuid.UUID) error {
	if _, err := r.db.Pool.Exec(ctx,
		`UPDATE share_links SET download_count = download_count + 1 WHERE id = $1`, id,
	); err != nil {
		return fmt.Errorf("failed to increment download count: %w", err)
	}
	return nil
}

// TryIncrementDownloadCount increments the counter only if max_downloads has not been
// reached. Returns (true, nil) if the increment succeeded, (false, nil) if the limit
// was already reached.
func (r *ShareRepository) TryIncrementDownloadCount(ctx context.Context, id uuid.UUID) (bool, error) {
	q := `
		UPDATE share_links
		SET download_count = download_count + 1
		WHERE id = $1
		  AND (max_downloads IS NULL OR download_count < max_downloads)
		RETURNING id`

	var dummy uuid.UUID
	err := r.db.Pool.QueryRow(ctx, q, id).Scan(&dummy)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("failed to try increment download count: %w", err)
	}
	return true, nil
}
