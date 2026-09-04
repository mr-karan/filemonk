package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/database"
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
		FromName: row.FromName, TLSMode: row.TlsMode, UpdatedBy: database.NullableToUUIDPtr(row.UpdatedBy), UpdatedAt: row.UpdatedAt,
	}
	if row.FormatVersion != nil && row.KeyID != nil {
		c.Password = &SealedSecret{FormatVersion: int(*row.FormatVersion), KeyID: *row.KeyID, Nonce: row.Nonce, Ciphertext: row.Ciphertext}
	}
	return c, nil
}

// Save writes the relay settings. A nil password clears the stored one.
func (r *SMTPRepository) Save(ctx context.Context, c *SMTPConfig) error {
	var version *int32
	var keyID *string
	var nonce, cipher []byte
	if c.Password != nil {
		v := int32(c.Password.FormatVersion)
		version, keyID = &v, &c.Password.KeyID
		nonce, cipher = c.Password.Nonce, c.Password.Ciphertext
	}
	err := r.db.Queries.UpsertSMTPConfig(ctx, sqlc.UpsertSMTPConfigParams{
		Host: c.Host, Port: int32(c.Port), Username: c.Username, FromAddress: c.FromAddress, FromName: c.FromName,
		TlsMode: c.TLSMode, FormatVersion: version, KeyID: keyID, Nonce: nonce, Ciphertext: cipher, UpdatedBy: database.UUIDToNullable(c.UpdatedBy),
	})
	if err != nil {
		return fmt.Errorf("failed to save the smtp configuration: %w", err)
	}
	return nil
}

// Delete removes the relay settings, turning mail off.
func (r *SMTPRepository) Delete(ctx context.Context) error {
	if err := r.db.Queries.DeleteSMTPConfig(ctx); err != nil {
		return fmt.Errorf("failed to remove the smtp configuration: %w", err)
	}
	return nil
}
