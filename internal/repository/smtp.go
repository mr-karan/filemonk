package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

var ErrSMTPNotConfigured = errors.New("smtp is not configured")

const (
	TLSStartTLS = "starttls"
	TLSImplicit = "implicit"
	TLSNone     = "none"
)

type SMTPConfig struct {
	Host        string
	Port        int
	Username    string
	FromAddress string
	FromName    string
	TLSMode     string
	UpdatedBy   *uuid.UUID
	UpdatedAt   time.Time
	Password    *SealedSecret
}

type SMTPRepository struct{ db *DB }

func NewSMTPRepository(db *DB) *SMTPRepository { return &SMTPRepository{db: db} }

// Get returns the relay settings, or ErrSMTPNotConfigured when none are set.
func (r *SMTPRepository) Get(ctx context.Context) (*SMTPConfig, error) {
	row, err := r.db.Queries.GetSMTPConfig(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSMTPNotConfigured
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the smtp configuration: %w", err)
	}
	c := &SMTPConfig{
		Host: row.Host, Port: int(row.Port), Username: row.Username, FromAddress: row.FromAddress,
		FromName: row.FromName, TLSMode: row.TlsMode, UpdatedBy: NullableToUUIDPtr(row.UpdatedBy), UpdatedAt: row.UpdatedAt,
	}
	if row.FormatVersion != nil && row.KeyID != nil {
		c.Password = &SealedSecret{FormatVersion: int(*row.FormatVersion), KeyID: *row.KeyID, Nonce: row.Nonce, Ciphertext: row.Ciphertext}
	}
	return c, nil
}

// Save clears the stored password when password is nil.
func (r *SMTPRepository) Save(ctx context.Context, c *SMTPConfig, audit AuditEvent[*SMTPConfig]) error {
	var version *int32
	var keyID *string
	var nonce, cipher []byte
	if c.Password != nil {
		v := int32(c.Password.FormatVersion)
		version, keyID = &v, &c.Password.KeyID
		nonce, cipher = c.Password.Nonce, c.Password.Ciphertext
	}
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*SMTPConfig, error) {
		if err := queries.UpsertSMTPConfig(ctx, sqlc.UpsertSMTPConfigParams{
			Host: c.Host, Port: int32(c.Port), Username: c.Username, FromAddress: c.FromAddress, FromName: c.FromName,
			TlsMode: c.TLSMode, FormatVersion: version, KeyID: keyID, Nonce: nonce, Ciphertext: cipher, UpdatedBy: UUIDToNullable(c.UpdatedBy),
		}); err != nil {
			return nil, fmt.Errorf("failed to save the smtp configuration: %w", err)
		}
		return c, nil
	})
	return err
}

func (r *SMTPRepository) Delete(ctx context.Context, audit AuditEvent[struct{}]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (struct{}, error) {
		if err := queries.DeleteSMTPConfig(ctx); err != nil {
			return struct{}{}, fmt.Errorf("failed to remove the smtp configuration: %w", err)
		}
		return struct{}{}, nil
	})
	return err
}

// ReplacePasswordEnvelope only updates the password read by the caller. A
// concurrent save or deletion must win over credential rotation.
func (r *SMTPRepository) ReplacePasswordEnvelope(ctx context.Context, old, next *SealedSecret) error {
	version := int32(next.FormatVersion)
	if err := r.db.Queries.ReplaceSMTPPasswordEnvelope(ctx, sqlc.ReplaceSMTPPasswordEnvelopeParams{
		NewFormatVersion: &version, NewKeyID: &next.KeyID, NewNonce: next.Nonce, NewCiphertext: next.Ciphertext,
		OldKeyID: &old.KeyID, OldNonce: old.Nonce, OldCiphertext: old.Ciphertext,
	}); err != nil {
		return fmt.Errorf("failed to replace the smtp password envelope: %w", err)
	}
	return nil
}
