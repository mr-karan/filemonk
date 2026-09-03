package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/database"
)

type RefreshToken struct {
	ID        uuid.UUID  `json:"id" db:"id"`
	UserID    uuid.UUID  `json:"user_id" db:"user_id"`
	TokenHash string     `json:"-" db:"token_hash"`
	ExpiresAt time.Time  `json:"expires_at" db:"expires_at"`
	CreatedAt time.Time  `json:"created_at" db:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty" db:"revoked_at"`
}

type TokenRepository struct {
	db *DB
}

func NewTokenRepository(db *DB) *TokenRepository {
	return &TokenRepository{db: db}
}

func HashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func (r *TokenRepository) Create(ctx context.Context, userID uuid.UUID, token string, expiresAt time.Time) (*RefreshToken, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin sign-in: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var active bool
	if err := tx.QueryRow(ctx,
		`SELECT TRUE FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		userID,
	).Scan(&active); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("failed to lock account for sign-in: %w", err)
	}

	var rt RefreshToken
	err = tx.QueryRow(ctx, `
		INSERT INTO refresh_tokens (id, user_id, token_hash, expires_at)
		VALUES ($1, $2, $3, $4)
		RETURNING id, user_id, token_hash, expires_at, created_at, revoked_at`,
		uuid.New(), userID, HashToken(token), expiresAt,
	).Scan(&rt.ID, &rt.UserID, &rt.TokenHash, &rt.ExpiresAt, &rt.CreatedAt, &rt.RevokedAt)
	if err != nil {
		return nil, fmt.Errorf("failed to create refresh token: %w", err)
	}

	if _, err := tx.Exec(ctx, `UPDATE users SET last_sign_in_at = $2 WHERE id = $1 AND deleted_at IS NULL`, userID, rt.CreatedAt); err != nil {
		return nil, fmt.Errorf("failed to record sign-in: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit sign-in: %w", err)
	}

	return &rt, nil
}

// ErrPasswordChanged reports that the password a login authenticated against
// is no longer the account's password, so no session was created.
var ErrPasswordChanged = errors.New("the password changed during sign-in")

// CreateForPasswordLogin issues a refresh token for a password login, and does
// it under the same row lock the password itself is written with.
//
// Verifying a password and recording the session are two statements, and bcrypt
// puts about a hundred milliseconds between them. A password reset landing in
// that gap revokes the sessions that exist when it runs and then commits — so a
// login that read the old hash before the reset, and inserted its row after the
// revocation, walks away with a live session on an account that was just
// recovered. Repeating the login makes hitting the gap a matter of patience.
//
// Selecting the user FOR UPDATE closes it, because RedeemInvite takes the same
// lock when it writes the new password. Whichever gets there first, the other
// sees a consistent outcome: if this insert wins, the reset waits and then
// revokes the row it can now see; if the reset wins, this statement re-reads
// the row it was blocked on, finds a password_hash that no longer matches, and
// inserts nothing.
func (r *TokenRepository) CreateForPasswordLogin(ctx context.Context, userID uuid.UUID, token string, expiresAt time.Time, verifiedHash string) (*RefreshToken, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin password sign-in: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Hold the same account lock RedeemInvite takes until the session and its
	// timestamp commit. A reset that won the race changes the hash before this
	// comparison and gets ErrPasswordChanged; one that waits revokes the token
	// this transaction just inserted.
	var currentHash string
	if err := tx.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, userID).Scan(&currentHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPasswordChanged
		}
		return nil, fmt.Errorf("failed to lock account for sign-in: %w", err)
	}
	if currentHash != verifiedHash {
		return nil, ErrPasswordChanged
	}

	var rt RefreshToken
	err = tx.QueryRow(ctx, `
		INSERT INTO refresh_tokens (id, user_id, token_hash, expires_at)
		VALUES ($1, $2, $3, $4)
		RETURNING id, user_id, token_hash, expires_at, created_at, revoked_at`,
		uuid.New(), userID, HashToken(token), expiresAt,
	).Scan(&rt.ID, &rt.UserID, &rt.TokenHash, &rt.ExpiresAt, &rt.CreatedAt, &rt.RevokedAt)
	if err != nil {
		return nil, fmt.Errorf("failed to create refresh token: %w", err)
	}

	if _, err := tx.Exec(ctx, `UPDATE users SET last_sign_in_at = $2 WHERE id = $1 AND deleted_at IS NULL`, userID, rt.CreatedAt); err != nil {
		return nil, fmt.Errorf("failed to record sign-in: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit password sign-in: %w", err)
	}

	return &rt, nil
}

func (r *TokenRepository) GetByToken(ctx context.Context, token string) (*RefreshToken, error) {
	tokenHash := HashToken(token)

	result, err := r.db.Queries.GetRefreshToken(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get refresh token: %w", err)
	}

	return &RefreshToken{
		ID:        result.ID,
		UserID:    result.UserID,
		TokenHash: result.TokenHash,
		ExpiresAt: database.TimestamptzToTime(result.ExpiresAt),
		CreatedAt: database.TimestamptzToTime(result.CreatedAt),
		RevokedAt: database.TimestamptzToTimePtr(result.RevokedAt),
	}, nil
}

func (r *TokenRepository) Revoke(ctx context.Context, token string) error {
	tokenHash := HashToken(token)
	err := r.db.Queries.RevokeRefreshToken(ctx, tokenHash)
	if err != nil {
		return fmt.Errorf("failed to revoke refresh token: %w", err)
	}
	return nil
}

func (rt *RefreshToken) IsValid() bool {
	if rt == nil {
		return false
	}
	if rt.RevokedAt != nil {
		return false
	}
	if time.Now().After(rt.ExpiresAt) {
		return false
	}
	return true
}
