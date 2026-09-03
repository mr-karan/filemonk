package repository

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// UserRepository provides database operations for users.
type UserRepository struct {
	db *DB
	// emailPolicy gates which addresses may hold an account. Nil admits
	// everything, which is what an instance that has not configured a domain
	// list wants.
	emailPolicy EmailPolicy
}

// NewUserRepository creates a new UserRepository.
func NewUserRepository(db *DB) *UserRepository {
	return &UserRepository{db: db}
}

// EmailPolicy decides whether an address may hold an account. A nil error
// admits it.
type EmailPolicy func(email string, isServiceAccount bool) error

// ErrEmailNotAllowed means the address is outside the domains this instance
// accepts.
var ErrEmailNotAllowed = errors.New("email domain is not allowed on this instance")

// ErrUserNotFound means an active account with the requested ID does not exist.
var ErrUserNotFound = errors.New("user not found")

// WithEmailPolicy installs the domain rule.
//
// It hangs off the repository rather than the handlers on purpose. Four
// separate paths create accounts — the admin API, OIDC first sign-in, service
// accounts, and the -create-admin command — and every one of them ends at
// Create below. A check in the admin handler would be a rule that holds on one
// path out of four, which is the defect this codebase keeps producing. Here
// there is nowhere to insert a fifth path that misses it.
func (r *UserRepository) WithEmailPolicy(p EmailPolicy) *UserRepository {
	r.emailPolicy = p
	return r
}

// CreateBootstrap creates an account without consulting the policy.
//
// Exactly one caller: -create-admin. An instance whose allowlist is wrong must
// still be recoverable from the command line, and a bootstrap that can be
// locked out by a setting is not a bootstrap. Every other path goes through
// Create.
func (r *UserRepository) CreateBootstrap(ctx context.Context, user *model.User) error {
	return r.create(ctx, user)
}

// GetByID retrieves a user by primary key.
// Returns (nil, nil) if no row is found.
func (r *UserRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.User, error) {
	const q = `
		SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
		       is_admin, is_service_account, created_at, updated_at, last_sign_in_at
		FROM users
		WHERE id = $1 AND deleted_at IS NULL`

	var u model.User
	err := r.db.Pool.QueryRow(ctx, q, id).Scan(
		&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.PasswordHash,
		&u.OIDCProvider, &u.OIDCSubject,
		&u.IsAdmin, &u.IsServiceAccount, &u.CreatedAt, &u.UpdatedAt, &u.LastSignInAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get user by id: %w", err)
	}
	return &u, nil
}

// GetByEmail retrieves a user by email address (case-insensitive).
// Returns (nil, nil) if no row is found.
func (r *UserRepository) GetByEmail(ctx context.Context, email string) (*model.User, error) {
	const q = `
		SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
		       is_admin, is_service_account, created_at, updated_at, last_sign_in_at
		FROM users
		WHERE lower(email) = lower($1) AND deleted_at IS NULL`

	var u model.User
	err := r.db.Pool.QueryRow(ctx, q, email).Scan(
		&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.PasswordHash,
		&u.OIDCProvider, &u.OIDCSubject,
		&u.IsAdmin, &u.IsServiceAccount, &u.CreatedAt, &u.UpdatedAt, &u.LastSignInAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get user by email: %w", err)
	}
	return &u, nil
}

// ListUsers returns a page of users, optionally filtered by a search string
// that is matched case-insensitively against email and name.
func (r *UserRepository) ListUsers(ctx context.Context, search string, limit, offset int) ([]*model.User, int, error) {
	var countQ, listQ string
	var args []interface{}

	if search != "" {
		pattern := "%" + search + "%"
		countQ = `SELECT COUNT(*) FROM users
			WHERE deleted_at IS NULL AND (email ILIKE $1 OR name ILIKE $1)`
		listQ = `
			SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
			       is_admin, is_service_account, created_at, updated_at, last_sign_in_at
			FROM users
			WHERE deleted_at IS NULL AND (email ILIKE $1 OR name ILIKE $1)
			ORDER BY email
			LIMIT $2 OFFSET $3`
		args = []interface{}{pattern, limit, offset}
	} else {
		countQ = `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`
		listQ = `
			SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
			       is_admin, is_service_account, created_at, updated_at, last_sign_in_at
			FROM users
			WHERE deleted_at IS NULL
			ORDER BY email
			LIMIT $1 OFFSET $2`
		args = []interface{}{limit, offset}
	}

	var total int
	if search != "" {
		pattern := "%" + search + "%"
		if err := r.db.Pool.QueryRow(ctx, countQ, pattern).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("failed to count users: %w", err)
		}
	} else {
		if err := r.db.Pool.QueryRow(ctx, countQ).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("failed to count users: %w", err)
		}
	}

	rows, err := r.db.Pool.Query(ctx, listQ, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list users: %w", err)
	}
	defer rows.Close()

	var users []*model.User
	for rows.Next() {
		var u model.User
		if err := rows.Scan(
			&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.PasswordHash,
			&u.OIDCProvider, &u.OIDCSubject,
			&u.IsAdmin, &u.IsServiceAccount, &u.CreatedAt, &u.UpdatedAt, &u.LastSignInAt,
		); err != nil {
			return nil, 0, fmt.Errorf("failed to scan user: %w", err)
		}
		users = append(users, &u)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("failed to iterate users: %w", err)
	}

	return users, total, nil
}

func (r *UserRepository) ListServiceAccounts(ctx context.Context, limit, offset int) ([]*model.User, int, error) {
	rows, err := r.db.Queries.ListServiceAccounts(ctx, sqlc.ListServiceAccountsParams{Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list service accounts: %w", err)
	}
	users := make([]*model.User, len(rows))
	for i, u := range rows {
		users[i] = modelUser(u)
	}
	count := len(users)
	return users, count, nil
}

// MailableAdmins lists the administrators a message may be sent to.
//
// This is the one definition of "who may receive a test message", and both the
// dropdown that offers them and the check that enforces the choice read it —
// so the list on screen cannot drift from the list that is allowed. A
// service account is excluded whatever its flags say: there is no mailbox
// behind a synthesised address, and an account with no password has never been
// claimed by anybody who could read one.
func (r *UserRepository) MailableAdmins(ctx context.Context) ([]*model.User, error) {
	rows, err := r.db.Pool.Query(ctx, `
		SELECT id, email, name
		FROM users
		WHERE deleted_at IS NULL
		  AND is_admin AND NOT is_service_account AND password_hash <> ''
		ORDER BY email`)
	if err != nil {
		return nil, fmt.Errorf("failed to list administrators: %w", err)
	}
	defer rows.Close()

	var admins []*model.User
	for rows.Next() {
		u := &model.User{IsAdmin: true}
		if err := rows.Scan(&u.ID, &u.Email, &u.Name); err != nil {
			return nil, fmt.Errorf("failed to scan an administrator: %w", err)
		}
		admins = append(admins, u)
	}
	return admins, rows.Err()
}

func (r *UserRepository) List(ctx context.Context, limit, offset int) ([]*model.User, int, error) {
	return r.ListUsers(ctx, "", limit, offset)
}

func (r *UserRepository) Search(ctx context.Context, query string, limit, offset int) ([]*model.User, int, error) {
	return r.ListUsers(ctx, query, limit, offset)
}

// SetPassword replaces a user's password hash.
//
// Update deliberately does not touch password_hash — it is the profile update
// path and a stray zero value there would lock someone out. That left no way
// to set a password at all outside of creation, so an administrator resetting
// a locked-out account was told it had worked while nothing changed.
func (r *UserRepository) SetPassword(ctx context.Context, userID uuid.UUID, hash string) error {
	updated, err := r.db.Queries.UpdateUserPassword(ctx, sqlc.UpdateUserPasswordParams{
		ID:           userID,
		PasswordHash: hash,
	})
	if err != nil {
		return fmt.Errorf("failed to update password: %w", err)
	}
	if updated == 0 {
		return ErrUserNotFound
	}
	return nil
}

// LinkOIDC attaches a provider identity to an account that has none.
//
// This is the path an administrator's invitation leads to when the person then
// signs in through the identity provider instead of with a password: without
// it the login tries to create a second account for an address that is already
// taken and fails on the unique constraint.
//
// The WHERE clause is the safety: an account that already carries an identity
// cannot have it replaced by whoever asserts the same address next.
func (r *UserRepository) LinkOIDC(ctx context.Context, userID uuid.UUID, provider, subject string) error {
	const q = `
		UPDATE users
		SET oidc_provider = $2, oidc_subject = $3, updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL
		  AND oidc_provider IS NULL AND oidc_subject IS NULL`

	tag, err := r.db.Pool.Exec(ctx, q, userID, provider, subject)
	if err != nil {
		return fmt.Errorf("failed to link oidc identity: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("account already has a linked identity")
	}
	return nil
}

func (r *UserRepository) GetByOIDC(ctx context.Context, provider, subject *string) (*model.User, error) {
	row, err := r.db.Queries.GetUserByOIDC(ctx, sqlc.GetUserByOIDCParams{OidcProvider: provider, OidcSubject: subject})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get user by oidc: %w", err)
	}
	return modelUser(row), nil
}

func (r *UserRepository) Create(ctx context.Context, user *model.User) error {
	if r.emailPolicy != nil {
		if err := r.emailPolicy(user.Email, user.IsServiceAccount); err != nil {
			return err
		}
	}
	return r.create(ctx, user)
}

func (r *UserRepository) create(ctx context.Context, user *model.User) error {
	var passwordHash *string
	if user.PasswordHash != "" {
		passwordHash = &user.PasswordHash
	} else {
		empty := ""
		passwordHash = &empty
	}
	const q = `
		INSERT INTO users (email, name, avatar_url, password_hash, oidc_provider, oidc_subject, is_admin, is_service_account)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject, is_admin, is_service_account, created_at, updated_at, last_sign_in_at`
	var row sqlc.User
	err := r.db.Pool.QueryRow(ctx, q, user.Email, user.Name, user.AvatarURL, passwordHash, user.OIDCProvider, user.OIDCSubject, user.IsAdmin, user.IsServiceAccount).Scan(
		&row.ID, &row.Email, &row.Name, &row.AvatarUrl, &row.PasswordHash, &row.OidcProvider, &row.OidcSubject, &row.IsAdmin, &row.IsServiceAccount, &row.CreatedAt, &row.UpdatedAt, &row.LastSignInAt,
	)
	if err != nil {
		return fmt.Errorf("failed to create user: %w", err)
	}
	*user = *modelUser(row)
	return nil
}

func (r *UserRepository) CreateServiceAccount(ctx context.Context, name, email string) (*model.User, error) {
	user := &model.User{Name: name, Email: email, IsServiceAccount: true}
	if err := r.Create(ctx, user); err != nil {
		return nil, err
	}
	return user, nil
}

func (r *UserRepository) Update(ctx context.Context, user *model.User) error {
	row, err := r.db.Queries.UpdateUser(ctx, sqlc.UpdateUserParams{ID: user.ID, Name: user.Name, AvatarUrl: user.AvatarURL, IsAdmin: user.IsAdmin})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		return fmt.Errorf("failed to update user: %w", err)
	}
	*user = *modelUser(row)
	return nil
}

func modelUser(row sqlc.User) *model.User {
	return &model.User{
		ID:               row.ID,
		Email:            row.Email,
		Name:             row.Name,
		AvatarURL:        row.AvatarUrl,
		PasswordHash:     row.PasswordHash,
		OIDCProvider:     row.OidcProvider,
		OIDCSubject:      row.OidcSubject,
		IsAdmin:          row.IsAdmin,
		IsServiceAccount: row.IsServiceAccount,
		LastSignInAt:     database.TimestamptzToTimePtr(row.LastSignInAt),
		CreatedAt:        database.TimestamptzToTime(row.CreatedAt),
		UpdatedAt:        database.TimestamptzToTime(row.UpdatedAt),
	}
}

func (r *UserRepository) Delete(ctx context.Context, id uuid.UUID) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin user deletion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists bool
	if err := tx.QueryRow(ctx,
		`SELECT TRUE FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		id,
	).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		return fmt.Errorf("failed to lock user for deletion: %w", err)
	}

	// Reproduce the nullable ON DELETE actions that a physical deletion used to
	// provide. Attribution columns backed by RESTRICT keep the stable tombstone
	// ID; nullable actor fields are cleared so their existing API semantics do
	// not change.
	if _, err := tx.Exec(ctx, `
		WITH
		cleared_audit_actor AS (
			UPDATE audit_logs SET user_id = NULL WHERE user_id = $1 RETURNING 1
		),
		cleared_activity_actor AS (
			UPDATE activities
			SET user_id = CASE WHEN user_id = $1 THEN NULL ELSE user_id END,
			    affected_user_id = CASE WHEN affected_user_id = $1 THEN NULL ELSE affected_user_id END
			WHERE user_id = $1 OR affected_user_id = $1
			RETURNING 1
		),
		cleared_settings_actor AS (
			UPDATE settings SET updated_by = NULL WHERE updated_by = $1 RETURNING 1
		),
		cleared_invite_actor AS (
			UPDATE user_invites SET created_by = NULL WHERE created_by = $1 RETURNING 1
		),
		cleared_file_deleter AS (
			UPDATE files SET deleted_by = NULL WHERE deleted_by = $1 RETURNING 1
		),
		cleared_folder_deleter AS (
			UPDATE folders SET deleted_by = NULL WHERE deleted_by = $1 RETURNING 1
		),
		cleared_storage_actor AS (
			UPDATE storage_locations SET created_by = NULL WHERE created_by = $1 RETURNING 1
		),
		cleared_credentials_actor AS (
			UPDATE storage_credentials SET updated_by = NULL WHERE updated_by = $1 RETURNING 1
		)
		UPDATE smtp_config SET updated_by = NULL WHERE updated_by = $1`,
		id,
	); err != nil {
		return fmt.Errorf("failed to clear user attribution: %w", err)
	}

	// Access, credentials, and live grants must disappear immediately. Authored
	// files, folders, projects, and teams retain their truthful creator IDs.
	tag, err := tx.Exec(ctx, `
		WITH
		removed_project_access AS (
			DELETE FROM project_members WHERE user_id = $1 RETURNING 1
		),
		removed_group_access AS (
			DELETE FROM group_members WHERE user_id = $1 RETURNING 1
		),
		removed_share_grants AS (
			DELETE FROM share_grants
			WHERE (subject_type = 'user' AND subject_id = $1) OR created_by = $1
			RETURNING 1
		),
		removed_share_links AS (
			DELETE FROM share_links WHERE created_by = $1 RETURNING 1
		),
		removed_refresh_tokens AS (
			DELETE FROM refresh_tokens WHERE user_id = $1 RETURNING 1
		),
		removed_auth_codes AS (
			DELETE FROM auth_codes WHERE user_id = $1 RETURNING 1
		),
		removed_access_tokens AS (
			DELETE FROM personal_access_tokens WHERE user_id = $1 RETURNING 1
		),
		removed_invites AS (
			DELETE FROM user_invites WHERE user_id = $1 RETURNING 1
		)
		UPDATE users
		SET email = 'deleted+' || id::text || '@filemonk.invalid',
		    name = 'Deleted user',
		    avatar_url = NULL,
		    password_hash = '',
		    oidc_provider = NULL,
		    oidc_subject = NULL,
		    is_admin = FALSE,
		    deleted_at = NOW(),
		    last_sign_in_at = NULL,
		    updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL`,
		id,
	)
	if err != nil {
		return fmt.Errorf("failed to delete user: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrUserNotFound
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit user deletion: %w", err)
	}
	return nil
}

// InvitePrefix marks an invitation token so a leaked one is recognisable in a
// log or a paste, the same way personal access tokens are marked.
const InvitePrefix = "fm_inv_"

// ResetPrefix marks a password-reset token, for the same reason.
const ResetPrefix = "fm_rst_"

// ServiceAccountDomain is the synthetic domain every service account sits on.
//
// They are credentials for scripts rather than people, so they are held
// outside the human email allowlist — and constrained to this domain rather
// than exempted from checking, so that a service account can never be given a
// real person's address.
const ServiceAccountDomain = "service.filemonk.local"

// ErrInviteNotRedeemable covers unknown, expired and already-spent tokens
// alike. Callers must not tell the three apart to whoever presented the token:
// which one it is is information only an attacker holding a stolen token has a
// use for.
var ErrInviteNotRedeemable = errors.New("invitation is not redeemable")

// Invite is an outstanding invitation. It deliberately has no token field:
// the raw token exists only in the return value of CreateInvite, so no list,
// get or log path can grow a way to leak it later.
type Invite struct {
	ID        uuid.UUID `json:"id"`
	UserID    uuid.UUID `json:"user_id"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

func generateInviteToken(purpose TokenPurpose) (string, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("failed to generate token: %w", err)
	}

	// A distinct prefix per purpose, for the same reason the invite prefix
	// exists: a token that turns up in a log or a paste is recognisable for
	// what it is, and the page redeeming it can label itself correctly.
	prefix := InvitePrefix
	if purpose == PurposePasswordReset {
		prefix = ResetPrefix
	}

	raw := prefix + base64.RawURLEncoding.EncodeToString(b)
	return raw, HashToken(raw), nil
}

// CreateInvite issues an invitation for userID and returns it together with
// the raw token, which is the only time that token is available.
func (r *UserRepository) CreateInvite(ctx context.Context, userID uuid.UUID, createdBy *uuid.UUID, ttl time.Duration, purpose TokenPurpose) (*Invite, string, error) {
	raw, hash, err := generateInviteToken(purpose)
	if err != nil {
		return nil, "", err
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// One live token per purpose is a claim about the whole table, and the
	// retire-then-insert below cannot make it true on its own: two issuances
	// whose retirement statements both run before either insert each update
	// nothing and each add a row, leaving two working links where the second
	// was meant to cancel the first. Locking the account first serializes them.
	//
	// This is also the lock CreateForPasswordLogin waits on, so issuing a token
	// cannot interleave with a login either.
	var active bool
	if err := tx.QueryRow(ctx,
		`SELECT TRUE FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		userID,
	).Scan(&active); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrUserNotFound
		}
		return nil, "", fmt.Errorf("failed to lock the account: %w", err)
	}

	// A person gets one live token per purpose. Re-inviting somebody — because
	// the first token expired, or because the handover went to the wrong place
	// — has to retire the previous one, or the note that went astray keeps
	// working.
	//
	// Scoped to the same purpose, and that scoping is a security property, not
	// tidiness: if requesting a reset retired a pending invitation, anyone who
	// knows a colleague's address could break their onboarding on demand
	// without ever authenticating.
	if _, err := tx.Exec(ctx, `
		UPDATE user_invites SET expires_at = NOW()
		WHERE user_id = $1 AND purpose = $2 AND redeemed_at IS NULL AND expires_at > NOW()`,
		userID, string(purpose)); err != nil {
		return nil, "", fmt.Errorf("failed to retire outstanding tokens: %w", err)
	}

	inv := &Invite{UserID: userID}
	if err := tx.QueryRow(ctx, `
		INSERT INTO user_invites (user_id, token_hash, created_by, expires_at, purpose)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, expires_at, created_at`,
		userID, hash, createdBy, time.Now().Add(ttl), string(purpose),
	).Scan(&inv.ID, &inv.ExpiresAt, &inv.CreatedAt); err != nil {
		return nil, "", fmt.Errorf("failed to create token: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, "", fmt.Errorf("failed to commit invitation: %w", err)
	}

	return inv, raw, nil
}

// TokenPurpose is why a credential token exists. Redemption is the same act
// either way — spend it, set the password, end every live session — so both
// live in one table and one function rather than two that must be kept in
// step.
type TokenPurpose string

const (
	// PurposeInvite is an administrator handing someone their first password.
	PurposeInvite TokenPurpose = "invite"
	// PurposePasswordReset is someone recovering an account they already have.
	PurposePasswordReset TokenPurpose = "password_reset"
)

// TokenRedeemable reports whether a token could be spent right now, without
// spending it.
//
// Only for skipping expensive work before the real attempt: redemption itself
// re-checks the same conditions inside its transaction, so a token that goes
// stale between the two calls is still refused. Treating this as the
// authorisation decision would be a time-of-check bug; it is a cost filter.
func (r *UserRepository) TokenRedeemable(ctx context.Context, rawToken string) bool {
	var ok bool
	err := r.db.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM user_invites
			WHERE token_hash = $1 AND redeemed_at IS NULL AND expires_at > NOW()
		)`, HashToken(rawToken)).Scan(&ok)
	return err == nil && ok
}

// RedeemInvite spends a token, sets the account's password and ends every live
// session, in one transaction. It reports which purpose the token was for.
//
// Returns ErrInviteNotRedeemable when the token is unknown, expired or spent —
// one error for all three, because telling them apart only helps somebody who
// found a token and wants to know what they have.
func (r *UserRepository) RedeemInvite(ctx context.Context, rawToken, passwordHash string) (*model.User, TokenPurpose, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the active account before spending the invite. Delete follows the
	// same users-first order before removing invites; a reversed order lets
	// each transaction hold one row while waiting on the other.
	var userID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT ui.user_id
		FROM user_invites ui
		JOIN users u ON u.id = ui.user_id
		WHERE ui.token_hash = $1
		  AND ui.redeemed_at IS NULL
		  AND ui.expires_at > NOW()
		  AND u.deleted_at IS NULL
		FOR UPDATE OF u`, HashToken(rawToken)).Scan(&userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrInviteNotRedeemable
		}
		return nil, "", fmt.Errorf("failed to lock account for redemption: %w", err)
	}

	// The conditional UPDATE is what makes a token single-use. Every
	// redemption for this account now serializes on the user row, and this
	// predicate still rejects a token spent before this transaction got there.
	var (
		spentID uuid.UUID
		purpose TokenPurpose
	)
	err = tx.QueryRow(ctx, `
		UPDATE user_invites SET redeemed_at = NOW()
		WHERE token_hash = $1 AND user_id = $2
		  AND redeemed_at IS NULL AND expires_at > NOW()
		RETURNING id, purpose`, HashToken(rawToken), userID).Scan(&spentID, &purpose)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrInviteNotRedeemable
		}
		return nil, "", fmt.Errorf("failed to redeem token: %w", err)
	}

	// Every other live token for this person dies with it, whatever its
	// purpose.
	//
	// Issuance retires only within a purpose, so that requesting a reset
	// cannot cancel somebody's pending invitation — see CreateInvite. But
	// redemption is the other half of that rule and has to be wider: an
	// outstanding invitation for an established account is a password-setting
	// credential like any other, so a leaked one would survive the very reset
	// performed to recover from the leak, and could be redeemed later to take
	// the account back.
	//
	// Nothing outstanding is worth keeping once a password has been set from a
	// token: an invitation that arrives after the person is already in is a
	// second key to a door they have walked through.
	if _, err := tx.Exec(ctx, `
		UPDATE user_invites SET expires_at = NOW()
		WHERE user_id = $1 AND id <> $2 AND redeemed_at IS NULL AND expires_at > NOW()`,
		userID, spentID); err != nil {
		return nil, "", fmt.Errorf("failed to retire the remaining tokens: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE users SET password_hash = $2, updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL`,
		userID, passwordHash)
	if err != nil {
		return nil, "", fmt.Errorf("failed to set password: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, "", ErrInviteNotRedeemable
	}

	// Every live session ends here, in the same transaction as the new
	// password.
	//
	// Setting a password from a token means the person either just arrived or
	// just lost control of the account. In the second case the entire point is
	// to evict whoever is already inside, and a surviving refresh token defeats
	// that — they mint a fresh access token and carry on as though nothing
	// happened. Access tokens already issued still work until they expire;
	// that window is 15 minutes and is accepted rather than engineered away.
	if _, err := tx.Exec(ctx, `
		UPDATE refresh_tokens SET revoked_at = NOW()
		WHERE user_id = $1 AND revoked_at IS NULL`, userID); err != nil {
		return nil, "", fmt.Errorf("failed to end existing sessions: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, "", fmt.Errorf("failed to commit redemption: %w", err)
	}

	user, err := r.GetByID(ctx, userID)
	return user, purpose, err
}

func (r *UserRepository) GetByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*model.User, error) {
	users := make(map[uuid.UUID]*model.User, len(ids))
	if len(ids) == 0 {
		return users, nil
	}

	rows, err := r.db.Queries.GetUsersByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("failed to get users by IDs: %w", err)
	}
	for _, row := range rows {
		users[row.ID] = modelUser(row)
	}
	return users, nil
}
