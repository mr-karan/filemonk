package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrSMTPNotConfigured means no relay has been set up on this instance.
var ErrSMTPNotConfigured = errors.New("smtp is not configured")

// TLS modes for the relay connection.
const (
	// TLSStartTLS connects in the clear and upgrades. The usual choice.
	TLSStartTLS = "starttls"
	// TLSImplicit wraps the connection in TLS from the first byte, port 465.
	TLSImplicit = "implicit"
	// TLSNone sends in the clear. Only sane for a relay on localhost, and a
	// visible choice rather than something to fall back to.
	TLSNone = "none"
)

// SMTPConfig is how to reach the relay. The password is not here — it is
// sealed, and lives beside this in the same row.
type SMTPConfig struct {
	Host        string
	Port        int
	Username    string
	FromAddress string
	FromName    string
	TLSMode     string
	UpdatedBy   *uuid.UUID
	UpdatedAt   time.Time

	// Password is nil when the relay needs none.
	Password *SealedSecret
}

// SMTPRepository reads and writes the single relay row.
type SMTPRepository struct {
	db *DB
}

func NewSMTPRepository(db *DB) *SMTPRepository {
	return &SMTPRepository{db: db}
}

// Get returns the relay settings, or ErrSMTPNotConfigured when none are set.
func (r *SMTPRepository) Get(ctx context.Context) (*SMTPConfig, error) {
	const q = `
		SELECT host, port, username, from_address, from_name, tls_mode,
		       format_version, key_id, nonce, ciphertext, updated_by, updated_at
		FROM smtp_config WHERE id = TRUE`

	var (
		c       SMTPConfig
		version *int
		keyID   *string
		nonce   []byte
		cipher  []byte
	)
	err := r.db.Pool.QueryRow(ctx, q).Scan(
		&c.Host, &c.Port, &c.Username, &c.FromAddress, &c.FromName, &c.TLSMode,
		&version, &keyID, &nonce, &cipher, &c.UpdatedBy, &c.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSMTPNotConfigured
		}
		return nil, fmt.Errorf("failed to read the smtp configuration: %w", err)
	}

	if version != nil && keyID != nil {
		c.Password = &SealedSecret{
			FormatVersion: *version, KeyID: *keyID, Nonce: nonce, Ciphertext: cipher,
		}
	}

	return &c, nil
}

// Save writes the relay settings.
//
// A nil password clears the stored one; keeping an old password beside a new
// host is how a credential ends up sent to a server it was never issued for.
// The caller decides whether "no password supplied" means clear it or keep it,
// because only the caller knows whether the operator left the field blank or
// emptied it.
func (r *SMTPRepository) Save(ctx context.Context, c *SMTPConfig) error {
	const q = `
		INSERT INTO smtp_config (
			id, host, port, username, from_address, from_name, tls_mode,
			format_version, key_id, nonce, ciphertext, updated_by, updated_at
		) VALUES (TRUE, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW())
		ON CONFLICT (id) DO UPDATE SET
			host = EXCLUDED.host, port = EXCLUDED.port,
			username = EXCLUDED.username, from_address = EXCLUDED.from_address,
			from_name = EXCLUDED.from_name, tls_mode = EXCLUDED.tls_mode,
			format_version = EXCLUDED.format_version, key_id = EXCLUDED.key_id,
			nonce = EXCLUDED.nonce, ciphertext = EXCLUDED.ciphertext,
			updated_by = EXCLUDED.updated_by, updated_at = NOW()`

	var (
		version *int
		keyID   *string
		nonce   []byte
		cipher  []byte
	)
	if c.Password != nil {
		version, keyID = &c.Password.FormatVersion, &c.Password.KeyID
		nonce, cipher = c.Password.Nonce, c.Password.Ciphertext
	}

	if _, err := r.db.Pool.Exec(ctx, q,
		c.Host, c.Port, c.Username, c.FromAddress, c.FromName, c.TLSMode,
		version, keyID, nonce, cipher, c.UpdatedBy,
	); err != nil {
		return fmt.Errorf("failed to save the smtp configuration: %w", err)
	}
	return nil
}

// Delete removes the relay settings, turning mail off.
func (r *SMTPRepository) Delete(ctx context.Context) error {
	if _, err := r.db.Pool.Exec(ctx, `DELETE FROM smtp_config WHERE id = TRUE`); err != nil {
		return fmt.Errorf("failed to remove the smtp configuration: %w", err)
	}
	return nil
}
