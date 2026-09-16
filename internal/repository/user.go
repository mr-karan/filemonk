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
	row, err := r.db.Queries.GetActiveUserByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get user by id: %w", err)
	}
	return modelUser(row), nil
}

// GetByEmail retrieves a user by email address (case-insensitive).
// Returns (nil, nil) if no row is found.
func (r *UserRepository) GetByEmail(ctx context.Context, email string) (*model.User, error) {
	row, err := r.db.Queries.GetActiveUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get user by email: %w", err)
	}
	return modelUser(row), nil
}

// ListUsers returns a page of users, optionally filtered by a search string
// that is matched case-insensitively against email and name.
func (r *UserRepository) ListUsers(ctx context.Context, search string, limit, offset int) ([]*model.User, int, error) {
	var (
		rows  []sqlc.User
		total int64
		err   error
	)
	if search != "" {
		pattern := "%" + search + "%"
		total, err = r.db.Queries.CountActiveUsersBySearch(ctx, pattern)
		if err == nil {
			rows, err = r.db.Queries.ListActiveUsersBySearch(ctx, sqlc.ListActiveUsersBySearchParams{Email: pattern, Limit: int32(limit), Offset: int32(offset)})
		}
	} else {
		total, err = r.db.Queries.CountActiveUsers(ctx)
		if err == nil {
			rows, err = r.db.Queries.ListActiveUsers(ctx, sqlc.ListActiveUsersParams{Limit: int32(limit), Offset: int32(offset)})
		}
	}
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list users or count users: %w", err)
	}
	users := make([]*model.User, len(rows))
	for i, row := range rows {
		users[i] = modelUser(row)
	}
	return users, int(total), nil
}

func (r *UserRepository) ListServiceAccounts(ctx context.Context, limit, offset int) ([]*model.User, int, error) {
	total, err := r.db.Queries.CountServiceAccounts(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count service accounts: %w", err)
	}
	rows, err := r.db.Queries.ListServiceAccounts(ctx, sqlc.ListServiceAccountsParams{Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list service accounts: %w", err)
	}
	users := make([]*model.User, len(rows))
	for i, u := range rows {
		users[i] = modelUser(u)
	}
	return users, int(total), nil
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
	rows, err := r.db.Queries.ListMailableAdmins(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list administrators: %w", err)
	}
	admins := make([]*model.User, len(rows))
	for i, row := range rows {
		admins[i] = &model.User{ID: row.ID, Email: row.Email, Name: row.Name, IsAdmin: true}
	}
	return admins, nil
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
	updated, err := r.db.Queries.LinkUserOIDC(ctx, sqlc.LinkUserOIDCParams{ID: userID, OidcProvider: &provider, OidcSubject: &subject})
	if err != nil {
		return fmt.Errorf("failed to link oidc identity: %w", err)
	}
	if updated == 0 {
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
	row, err := r.db.Queries.CreateUser(ctx, sqlc.CreateUserParams{ID: NewUUID(), Email: user.Email, Name: user.Name, AvatarUrl: user.AvatarURL, PasswordHash: user.PasswordHash, OidcProvider: user.OIDCProvider, OidcSubject: user.OIDCSubject, IsAdmin: user.IsAdmin, IsServiceAccount: user.IsServiceAccount})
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

// Delete tombstones a user.
//
// Entry attribution is cleared first, one project per transaction, and only
// then does the deletion transaction take the user row. Doing both in one
// transaction inverts two lock orders at once.
//
// The first is against the user row. A folder create holds its project's
// advisory lock and then touches the user row for the created_by foreign key,
// which Postgres takes as a KEY SHARE lock. Holding the user row FOR UPDATE and
// then asking for that project's lock is the same pair in the opposite order.
//
// The second is between two deletions. The advisory lock is keyed by
// hashtext(project_id), and hashing does not preserve id order, so ordering the
// list by project id does not order the locks it takes. Two colliding ids are
// enough for two deletions to ask for the same two keys in opposite orders.
//
// One lock at a time answers both, and bounds what a user attributed across
// very many projects holds at once. The cost is that cleanup is no longer
// atomic with the tombstone: if the deletion then fails, some entries have had
// deleted_by cleared for a user who still exists. That is the same value a
// successful deletion writes, it is invisible except as a missing actor name on
// an old trash entry, and repeating the deletion finishes the job.
func (r *UserRepository) Delete(ctx context.Context, id uuid.UUID) error {
	if err := r.clearEntryAttribution(ctx, id); err != nil {
		return err
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin user deletion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queries := r.db.Queries.WithTx(tx)
	if _, err := queries.LockActiveUser(ctx, id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		return fmt.Errorf("failed to lock user for deletion: %w", err)
	}

	// Reproduce the nullable ON DELETE actions that a physical deletion used to
	// provide. Attribution columns backed by RESTRICT keep the stable tombstone
	// ID; nullable actor fields are cleared so their existing API semantics do
	// not change.
	//
	// Tree entries are not here: they were cleared above, under the lock that
	// every other entry write takes.
	if err := queries.ClearDeletedUserAttribution(ctx, database.UUIDToNullable(&id)); err != nil {
		return fmt.Errorf("failed to clear user attribution: %w", err)
	}

	// Access, credentials, and live grants must disappear immediately. Authored
	// files, folders, projects, and teams retain their truthful creator IDs.
	updated, err := queries.SoftDeleteUser(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to delete user: %w", err)
	}
	if updated == 0 {
		return ErrUserNotFound
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit user deletion: %w", err)
	}
	return nil
}

// clearEntryAttribution drops this user from the deleted_by of every folder and
// file that carries it, one project at a time.
//
// Each project gets its own transaction holding only that project's advisory
// lock, so nothing here ever holds two of them, and nothing here holds a lock
// any other path would want while waiting for one it holds.
func (r *UserRepository) clearEntryAttribution(ctx context.Context, id uuid.UUID) error {
	projects, err := r.db.Queries.ProjectsWithUserEntryAttribution(ctx, database.UUIDToNullable(&id))
	if err != nil {
		return fmt.Errorf("failed to find projects with user attribution: %w", err)
	}

	for _, projectID := range projects {
		if err := r.clearEntryAttributionForProject(ctx, id, projectID); err != nil {
			return err
		}
	}
	return nil
}

func (r *UserRepository) clearEntryAttributionForProject(ctx context.Context, id, projectID uuid.UUID) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin attribution cleanup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queries := r.db.Queries.WithTx(tx)
	if err := queries.LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("failed to lock project for attribution cleanup: %w", err)
	}
	if err := queries.ClearUserEntryAttributionForProject(ctx, sqlc.ClearUserEntryAttributionForProjectParams{DeletedBy: database.UUIDToNullable(&id), ProjectID: projectID}); err != nil {
		return fmt.Errorf("failed to clear entry attribution: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit attribution cleanup: %w", err)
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
	queries := r.db.Queries.WithTx(tx)
	if _, err := queries.LockActiveUser(ctx, userID); err != nil {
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
	if err := queries.ExpireOutstandingInvitesForPurpose(ctx, sqlc.ExpireOutstandingInvitesForPurposeParams{UserID: userID, Purpose: sqlc.UserTokenPurpose(purpose)}); err != nil {
		return nil, "", fmt.Errorf("failed to retire outstanding tokens: %w", err)
	}

	invite, err := queries.CreateUserInvite(ctx, sqlc.CreateUserInviteParams{UserID: userID, TokenHash: hash, CreatedBy: database.UUIDToNullable(createdBy), ExpiresAt: time.Now().Add(ttl), Purpose: sqlc.UserTokenPurpose(purpose)})
	if err != nil {
		return nil, "", fmt.Errorf("failed to create token: %w", err)
	}
	inv := &Invite{ID: invite.ID, UserID: userID, ExpiresAt: invite.ExpiresAt, CreatedAt: invite.CreatedAt}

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
	ok, err := r.db.Queries.IsUserInviteRedeemable(ctx, HashToken(rawToken))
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
	queries := r.db.Queries.WithTx(tx)
	userID, err := queries.LockUserForInviteRedemption(ctx, HashToken(rawToken))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrInviteNotRedeemable
		}
		return nil, "", fmt.Errorf("failed to lock account for redemption: %w", err)
	}

	// The conditional UPDATE is what makes a token single-use. Every
	// redemption for this account now serializes on the user row, and this
	// predicate still rejects a token spent before this transaction got there.
	spent, err := queries.RedeemUserInvite(ctx, sqlc.RedeemUserInviteParams{TokenHash: HashToken(rawToken), UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrInviteNotRedeemable
		}
		return nil, "", fmt.Errorf("failed to redeem token: %w", err)
	}
	spentID := spent.ID
	purpose := TokenPurpose(spent.Purpose)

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
	if err := queries.ExpireOtherOutstandingInvites(ctx, sqlc.ExpireOtherOutstandingInvitesParams{UserID: userID, ID: spentID}); err != nil {
		return nil, "", fmt.Errorf("failed to retire the remaining tokens: %w", err)
	}

	updated, err := queries.UpdateUserPassword(ctx, sqlc.UpdateUserPasswordParams{ID: userID, PasswordHash: passwordHash})
	if err != nil {
		return nil, "", fmt.Errorf("failed to set password: %w", err)
	}
	if updated == 0 {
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
	if err := queries.RevokeAllRefreshTokensForUser(ctx, userID); err != nil {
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
