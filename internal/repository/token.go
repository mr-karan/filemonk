package repository

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

type RefreshToken struct {
	ID         uuid.UUID  `json:"id"`
	UserID     uuid.UUID  `json:"user_id"`
	TokenHash  string     `json:"-"`
	FamilyID   uuid.UUID  `json:"-"`
	ReplacedBy *uuid.UUID `json:"-"`
	ExpiresAt  time.Time  `json:"expires_at"`
	CreatedAt  time.Time  `json:"created_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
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

func generateToken(prefix string) (raw, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("failed to generate token: %w", err)
	}
	raw = prefix + base64.RawURLEncoding.EncodeToString(b)
	return raw, HashToken(raw), nil
}

// ErrPasswordChanged reports that the password a login authenticated against
// is no longer the account's password, so no session was created.
var ErrPasswordChanged = errors.New("the password changed during sign-in")

// Create rechecks the password hash under the same account lock as RedeemInvite.
// A login that verified an old password before a reset must not create a session
// after the reset revokes the existing ones.
func (r *TokenRepository) Create(ctx context.Context, userID uuid.UUID, token string, expiresAt time.Time, verifiedHash *string) (*RefreshToken, error) {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	currentHash, err := queries.LockActiveUserPassword(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if verifiedHash != nil {
				return nil, ErrPasswordChanged
			}
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("failed to lock account for sign-in: %w", err)
	}
	if verifiedHash != nil && currentHash != *verifiedHash {
		return nil, ErrPasswordChanged
	}

	id := NewUUID()
	result, err := queries.CreateRefreshToken(ctx, sqlc.CreateRefreshTokenParams{
		ID: id, UserID: userID, TokenHash: HashToken(token), ExpiresAt: TimeToTimestamptz(expiresAt), FamilyID: id,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create refresh token: %w", err)
	}
	rt := refreshTokenModel(result)

	if _, err := queries.UpdateUserLastSignIn(ctx, sqlc.UpdateUserLastSignInParams{ID: userID, LastSignInAt: TimeToTimestamptz(rt.CreatedAt)}); err != nil {
		return nil, fmt.Errorf("failed to record sign-in: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit sign-in: %w", err)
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

// RefreshUserID identifies the account even if the presented token was already
// rotated. RotateOrJoin decides whether it can still be used.
func (r *TokenRepository) RefreshUserID(ctx context.Context, raw string) (uuid.UUID, error) {
	id, err := r.db.Queries.GetRefreshTokenUser(ctx, HashToken(raw))
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrInvalidRefreshToken
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("find refresh token account: %w", err)
	}
	return id, nil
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
	Stored          *RefreshToken
	Token           string
	ExpiresAt       time.Time
	PasswordVersion int64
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
		return r.rotate(ctx, token, replacement, expiresAt)
	})
	if err != nil {
		return nil, err
	}
	return value.(*RefreshRotation), nil
}

// rotate spends a refresh token and creates its replacement under the same
// row lock. Reuse of a previously rotated token revokes the entire family.
func (r *TokenRepository) rotate(ctx context.Context, token, replacement string, expiresAt time.Time) (*RefreshRotation, error) {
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
	version, err := queries.LockActiveUser(ctx, userID)
	if err != nil {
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
	if !TimestamptzToTime(current.ExpiresAt).After(now) || current.RevokedAt.Valid {
		if current.ReplacedBy.Valid {
			// The database set revoked_at, and the clock of this server can differ.
			now, err := queries.StatementNow(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to read the database clock: %w", err)
			}
			revokedAt := TimestamptzToTime(current.RevokedAt)
			if TimestamptzToTime(current.ExpiresAt).After(now) && now.Sub(revokedAt) <= refreshTokenReuseGrace {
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

	nextID := NewUUID()
	next, err := queries.CreateRefreshToken(ctx, sqlc.CreateRefreshTokenParams{
		ID: nextID, UserID: current.UserID, TokenHash: HashToken(replacement), ExpiresAt: TimeToTimestamptz(expiresAt), FamilyID: current.FamilyID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create replacement refresh token: %w", err)
	}
	// The replaced_by foreign key is immediate, so the child must exist before
	// the parent points at it. Both writes remain atomic in this transaction.
	updated, err := queries.MarkRefreshTokenReplaced(ctx, sqlc.MarkRefreshTokenReplacedParams{ID: current.ID, ReplacedBy: UUIDToNullable(&nextID)})
	if err != nil {
		return nil, fmt.Errorf("failed to spend refresh token: %w", err)
	}
	if updated == 0 {
		return nil, ErrInvalidRefreshToken
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit refresh rotation: %w", err)
	}
	return &RefreshRotation{Stored: refreshTokenModel(next), Token: replacement, ExpiresAt: expiresAt, PasswordVersion: version}, nil
}

func refreshTokenModel(result sqlc.RefreshToken) *RefreshToken {
	return &RefreshToken{
		ID: result.ID, UserID: result.UserID, TokenHash: result.TokenHash,
		FamilyID: result.FamilyID, ReplacedBy: NullableToUUIDPtr(result.ReplacedBy),
		ExpiresAt: TimestamptzToTime(result.ExpiresAt), CreatedAt: TimestamptzToTime(result.CreatedAt), RevokedAt: TimestamptzToTimePtr(result.RevokedAt),
	}
}

// EndedSession names the account that a revoked refresh token belonged to.
type EndedSession struct {
	UserID      uuid.UUID
	Email, Name string
}

// Revoke ends the session that the token belongs to, even if the token was
// already replaced. It returns nil without error if the token is unknown or
// the session has already ended.
func (r *TokenRepository) Revoke(ctx context.Context, token string) (*EndedSession, error) {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tokenHash := HashToken(token)
	userID, err := queries.GetRefreshTokenUser(ctx, tokenHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to identify refresh token account: %w", err)
	}
	// Lock the account first, as rotate does. Without it the update cannot see
	// the successor that an uncommitted rotation created, which would stay live.
	// An inactive account has no row to lock, and rotate refuses it.
	if _, err := queries.LockActiveUser(ctx, userID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("failed to lock refresh token account: %w", err)
	}
	row, err := queries.RevokeRefreshToken(ctx, tokenHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to revoke refresh token: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit sign-out: %w", err)
	}
	return &EndedSession{UserID: row.ID, Email: row.Email, Name: row.Name}, nil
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

// refreshTokenCleanupBatch keeps each delete in a short transaction of its own.
const refreshTokenCleanupBatch = 1000

func (r *TokenRepository) CleanupExpired(ctx context.Context) error {
	if err := r.db.Queries.DeleteRevokedRefreshTokens(ctx); err != nil {
		return fmt.Errorf("deleting revoked refresh tokens: %w", err)
	}
	for {
		deleted, err := r.db.Queries.DeleteExpiredRefreshTokens(ctx, refreshTokenCleanupBatch)
		if err != nil {
			return fmt.Errorf("deleting expired refresh tokens: %w", err)
		}
		if deleted < refreshTokenCleanupBatch {
			return nil
		}
	}
}
