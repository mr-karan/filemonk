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
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"golang.org/x/sync/singleflight"
)

type RefreshToken struct {
	ID         uuid.UUID  `json:"id" db:"id"`
	UserID     uuid.UUID  `json:"user_id" db:"user_id"`
	TokenHash  string     `json:"-" db:"token_hash"`
	FamilyID   uuid.UUID  `json:"-" db:"family_id"`
	ReplacedBy *uuid.UUID `json:"-" db:"replaced_by"`
	ExpiresAt  time.Time  `json:"expires_at" db:"expires_at"`
	CreatedAt  time.Time  `json:"created_at" db:"created_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty" db:"revoked_at"`
}

type TokenRepository struct {
	db        *DB
	rotations singleflight.Group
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

	queries := r.db.Queries.WithTx(tx)
	if _, err := queries.LockActiveUser(ctx, userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("failed to lock account for sign-in: %w", err)
	}

	id := uuid.New()
	result, err := queries.CreateRefreshToken(ctx, sqlc.CreateRefreshTokenParams{
		ID: id, UserID: userID, TokenHash: HashToken(token), ExpiresAt: database.TimeToTimestamptz(expiresAt), FamilyID: id,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create refresh token: %w", err)
	}
	rt := refreshTokenModel(result)

	if _, err := queries.UpdateUserLastSignIn(ctx, sqlc.UpdateUserLastSignInParams{ID: userID, LastSignInAt: database.TimeToTimestamptz(rt.CreatedAt)}); err != nil {
		return nil, fmt.Errorf("failed to record sign-in: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit sign-in: %w", err)
	}

	return rt, nil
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
	queries := r.db.Queries.WithTx(tx)
	currentHash, err := queries.LockActiveUserPassword(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPasswordChanged
		}
		return nil, fmt.Errorf("failed to lock account for sign-in: %w", err)
	}
	if currentHash != verifiedHash {
		return nil, ErrPasswordChanged
	}

	id := uuid.New()
	result, err := queries.CreateRefreshToken(ctx, sqlc.CreateRefreshTokenParams{
		ID: id, UserID: userID, TokenHash: HashToken(token), ExpiresAt: database.TimeToTimestamptz(expiresAt), FamilyID: id,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create refresh token: %w", err)
	}
	rt := refreshTokenModel(result)

	if _, err := queries.UpdateUserLastSignIn(ctx, sqlc.UpdateUserLastSignInParams{ID: userID, LastSignInAt: database.TimeToTimestamptz(rt.CreatedAt)}); err != nil {
		return nil, fmt.Errorf("failed to record sign-in: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit password sign-in: %w", err)
	}

	return rt, nil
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

	return refreshTokenModel(result), nil
}

var (
	ErrInvalidRefreshToken  = errors.New("invalid or expired refresh token")
	ErrRefreshTokenReplay   = errors.New("refresh token replay detected")
	ErrRefreshTokenRotating = errors.New("refresh token rotation already in progress")
)

// refreshTokenReuseGrace prevents a cross-instance duplicate refresh from
// revoking a family while the winning response is still in flight. It never
// grants a token: same-process duplicates are coalesced by RotateOrJoin, while
// a duplicate handled by another process receives a retryable conflict.
const refreshTokenReuseGrace = 5 * time.Second

const refreshRotationTimeout = 5 * time.Second

// RefreshRotation is the immutable result shared by simultaneous calls to
// RotateOrJoin. The plaintext exists only in process memory for the duration
// of the coalesced calls; PostgreSQL continues to store only its hash.
type RefreshRotation struct {
	Stored    *RefreshToken
	Token     string
	ExpiresAt time.Time
}

// RotateOrJoin performs at most one database rotation for simultaneous uses
// of the same token. Waiters receive the leader's exact response, avoiding
// multiple live branches while still making browser-tab races harmless.
func (r *TokenRepository) RotateOrJoin(ctx context.Context, token string, generate func() (string, time.Time, error)) (*RefreshRotation, error) {
	value, err, _ := r.rotations.Do(HashToken(token), func() (any, error) {
		// Other callers can still need the result if the first request ends.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshRotationTimeout)
		defer cancel()

		replacement, expiresAt, err := generate()
		if err != nil {
			return nil, fmt.Errorf("failed to generate refresh replacement: %w", err)
		}
		stored, err := r.Rotate(ctx, token, replacement, expiresAt)
		if err != nil {
			return nil, err
		}
		return &RefreshRotation{Stored: stored, Token: replacement, ExpiresAt: expiresAt}, nil
	})
	if err != nil {
		return nil, err
	}
	return value.(*RefreshRotation), nil
}

// Rotate spends a refresh token and creates its replacement under the same
// row lock. Reuse of a previously rotated token revokes the entire family.
func (r *TokenRepository) Rotate(ctx context.Context, token, replacement string, expiresAt time.Time) (*RefreshToken, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin refresh rotation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queries := r.db.Queries.WithTx(tx)
	tokenHash := HashToken(token)
	userID, err := queries.GetRefreshTokenUser(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalidRefreshToken
		}
		return nil, fmt.Errorf("failed to identify refresh token account: %w", err)
	}
	// Password reset locks the account before revoking its tokens. Take locks in
	// the same order so reset either revokes the new child after this commits or
	// wins first and makes the old token invalid. Token-first ordering can both
	// deadlock and let a reset statement snapshot miss an uncommitted child.
	if _, err := queries.LockActiveUser(ctx, userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalidRefreshToken
		}
		return nil, fmt.Errorf("failed to lock refresh token account: %w", err)
	}
	current, err := queries.GetRefreshTokenForUpdate(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalidRefreshToken
		}
		return nil, fmt.Errorf("failed to lock refresh token: %w", err)
	}
	if current.UserID != userID {
		return nil, ErrInvalidRefreshToken
	}

	now := time.Now()
	if !database.TimestamptzToTime(current.ExpiresAt).After(now) || current.RevokedAt.Valid {
		if current.ReplacedBy.Valid {
			revokedAt := database.TimestamptzToTime(current.RevokedAt)
			if database.TimestamptzToTime(current.ExpiresAt).After(now) && now.Sub(revokedAt) <= refreshTokenReuseGrace {
				return nil, ErrRefreshTokenRotating
			}
			if err := queries.RevokeRefreshTokenFamily(ctx, current.FamilyID); err != nil {
				return nil, fmt.Errorf("failed to revoke replayed token family: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, fmt.Errorf("failed to commit replay handling: %w", err)
			}
			return nil, ErrRefreshTokenReplay
		}
		return nil, ErrInvalidRefreshToken
	}

	nextID := uuid.New()
	next, err := queries.CreateRefreshToken(ctx, sqlc.CreateRefreshTokenParams{
		ID: nextID, UserID: current.UserID, TokenHash: HashToken(replacement), ExpiresAt: database.TimeToTimestamptz(expiresAt), FamilyID: current.FamilyID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create replacement refresh token: %w", err)
	}
	// The replaced_by foreign key is immediate, so the child must exist before
	// the parent points at it. Both writes remain atomic in this transaction.
	updated, err := queries.MarkRefreshTokenReplaced(ctx, sqlc.MarkRefreshTokenReplacedParams{ID: current.ID, ReplacedBy: database.UUIDToNullable(&nextID)})
	if err != nil {
		return nil, fmt.Errorf("failed to spend refresh token: %w", err)
	}
	if updated == 0 {
		return nil, ErrInvalidRefreshToken
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit refresh rotation: %w", err)
	}
	return refreshTokenModel(next), nil
}

func refreshTokenModel(result sqlc.RefreshToken) *RefreshToken {
	return &RefreshToken{
		ID: result.ID, UserID: result.UserID, TokenHash: result.TokenHash,
		FamilyID: result.FamilyID, ReplacedBy: database.NullableToUUIDPtr(result.ReplacedBy),
		ExpiresAt: database.TimestamptzToTime(result.ExpiresAt), CreatedAt: database.TimestamptzToTime(result.CreatedAt), RevokedAt: database.TimestamptzToTimePtr(result.RevokedAt),
	}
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
