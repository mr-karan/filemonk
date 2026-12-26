package repository

import (
	"context"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

func (r *UserRepository) SetEmailNotifications(ctx context.Context, id uuid.UUID, enabled bool, audit AuditEvent[uuid.UUID]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (uuid.UUID, error) {
		n, err := queries.SetEmailNotifications(ctx, sqlc.SetEmailNotificationsParams{ID: id, EmailNotifications: enabled})
		if err == nil && n == 0 {
			err = ErrUserNotFound
		}
		return id, err
	})
	return err
}

func (r *SMTPRepository) AccountEmail(ctx context.Context, id uuid.UUID) (string, error) {
	return r.db.Queries.AccountEmail(ctx, id)
}

func (r *SMTPRepository) CredentialEmail(ctx context.Context, token string) (string, error) {
	return r.db.Queries.CredentialEmail(ctx, HashToken(token))
}

func (r *SMTPRepository) ApprovalEmail(ctx context.Context, id uuid.UUID, recipient string) (sqlc.ApprovalEmailRow, error) {
	return r.db.Queries.ApprovalEmail(ctx, sqlc.ApprovalEmailParams{Applicant: id, Recipient: recipient})
}

func (r *SMTPRepository) MembershipEmail(ctx context.Context, m model.ProjectMember) (sqlc.MembershipEmailRow, error) {
	return r.db.Queries.MembershipEmail(ctx, sqlc.MembershipEmailParams{ProjectID: m.ProjectID, UserID: m.UserID, CreatedAt: TimeToTimestamptz(m.CreatedAt)})
}

func (r *SMTPRepository) ShareEmail(ctx context.Context, grantID uuid.UUID) (sqlc.ShareEmailRow, error) {
	return r.db.Queries.ShareEmail(ctx, grantID)
}

func (r *SMTPRepository) RecordFileDrop(ctx context.Context, linkID, fileID uuid.UUID) error {
	return r.db.Queries.RecordFileDrop(ctx, sqlc.RecordFileDropParams{LinkID: linkID, FileID: fileID})
}

type FileDrop = sqlc.ClaimFileDropsRow

func (r *SMTPRepository) ClaimFileDrops(ctx context.Context) ([]FileDrop, error) {
	return r.db.Queries.ClaimFileDrops(ctx)
}

func (r *SMTPRepository) FileDropEmail(ctx context.Context, drop FileDrop) (sqlc.FileDropEmailRow, error) {
	return r.db.Queries.FileDropEmail(ctx, sqlc.FileDropEmailParams{ID: drop.LinkID, FileIds: drop.FileIds})
}

func (r *SMTPRepository) ClaimExpiringTokens(ctx context.Context) ([]uuid.UUID, error) {
	return r.db.Queries.ClaimExpiringTokens(ctx)
}

func (r *SMTPRepository) TokenRecipients(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	return r.db.Queries.TokenRecipients(ctx, id)
}

func (r *SMTPRepository) TokenEmail(ctx context.Context, id, recipient uuid.UUID) (sqlc.TokenEmailRow, error) {
	return r.db.Queries.TokenEmail(ctx, sqlc.TokenEmailParams{TokenID: id, RecipientID: recipient})
}

func (r *SMTPRepository) ClaimStorageWarnings(ctx context.Context) ([]uuid.UUID, error) {
	return r.db.Queries.ClaimStorageWarnings(ctx)
}

func (r *SMTPRepository) StorageRecipients(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	return r.db.Queries.StorageRecipients(ctx, id)
}

func (r *SMTPRepository) StorageEmail(ctx context.Context, id, recipient uuid.UUID) (sqlc.StorageEmailRow, error) {
	return r.db.Queries.StorageEmail(ctx, sqlc.StorageEmailParams{ProjectID: id, RecipientID: recipient})
}

func (r *SMTPRepository) AdminEmails(ctx context.Context) ([]string, error) {
	return r.db.Queries.ListAdminEmails(ctx)
}
