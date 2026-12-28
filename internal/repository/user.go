package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type UserRepository struct {
	db *DB
	// A nil email policy admits every address when no domain list is configured.
	emailPolicy EmailPolicy
}

func NewUserRepository(db *DB, emailPolicy EmailPolicy) *UserRepository {
	return &UserRepository{db: db, emailPolicy: emailPolicy}
}

// EmailPolicy decides whether an address may hold an account. A nil error
// admits it.
type EmailPolicy func(email string, isServiceAccount bool) error

// ErrEmailNotAllowed means the address is outside the domains this instance
// accepts.
var ErrEmailNotAllowed = errors.New("email domain is not allowed on this instance")

// ErrUserNotFound means an active account with the requested ID does not exist.
var ErrUserNotFound = errors.New("user not found")

var ErrPendingApproval = errors.New("account is waiting for approval; approve it instead")

// ErrNotPendingApproval means the account was approved, declined or deleted
// before this approval reached it.
var ErrNotPendingApproval = errors.New("account is no longer waiting for approval")

var ErrLastInstanceAdmin = errors.New("cannot remove the last active instance administrator")

// CreateBootstrap bypasses the allowlist so -create-admin can recover an instance with a bad configuration.
func (r *UserRepository) CreateBootstrap(ctx context.Context, user *model.User, audit AuditEvent[*model.User]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.User, error) {
		return user, insertUser(ctx, queries, user)
	})
	return err
}

// GetByID returns nil without error if there is no active account.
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

// GetByEmail matches case-insensitively and returns nil without error if there is no active account.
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

// UserFilter narrows a user listing. Zero values match every account.
type UserFilter struct {
	// Search is matched case-insensitively against email and name.
	Search string
	Status model.AccountStatus
	Kind   model.AccountKind
	// ExcludePending hides sign-ups no administrator has approved yet.
	ExcludePending bool
}

func (r *UserRepository) ListUsers(ctx context.Context, filter UserFilter, limit, offset int) ([]*model.User, int, error) {
	pattern := ""
	if filter.Search != "" {
		pattern = "%" + escapeLike(filter.Search) + "%"
	}
	total, err := r.db.Queries.CountUsersMatching(ctx, sqlc.CountUsersMatchingParams{
		Pattern: pattern, Status: string(filter.Status), ExcludePending: filter.ExcludePending, Kind: string(filter.Kind),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count users: %w", err)
	}
	rows, err := r.db.Queries.ListUsersMatching(ctx, sqlc.ListUsersMatchingParams{
		Pattern: pattern, Status: string(filter.Status), ExcludePending: filter.ExcludePending, Kind: string(filter.Kind),
		RowLimit: int32(limit), RowOffset: int32(offset),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list users: %w", err)
	}
	users := make([]*model.User, len(rows))
	for i, row := range rows {
		users[i] = modelUser(row.User)
	}
	return users, int(total), nil
}

func (r *UserRepository) CountByStatus(ctx context.Context) (map[model.AccountStatus]int, error) {
	rows, err := r.db.Queries.CountUsersByStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to count users by status: %w", err)
	}
	counts := make(map[model.AccountStatus]int, len(rows))
	for _, row := range rows {
		counts[model.AccountStatus(row.Status)] = int(row.Total)
	}
	return counts, nil
}

func (r *UserRepository) CountPendingApprovals(ctx context.Context) (int, error) {
	total, err := r.db.Queries.CountPendingApprovals(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to count accounts waiting for approval: %w", err)
	}
	return int(total), nil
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

// MailableAdmins supplies both the test-mail recipient picker and its
// validation. Service accounts use synthetic addresses, and the test message
// requires an administrator with a local password.
func (r *UserRepository) MailableAdmins(ctx context.Context) ([]*model.User, error) {
	rows, err := r.db.Queries.ListMailableAdmins(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list administrators: %w", err)
	}
	admins := make([]*model.User, len(rows))
	for i, row := range rows {
		admins[i] = modelUser(row)
	}
	return admins, nil
}

// ChangePassword checks the verified hash and retires other sign-ins in one
// transaction, under the same user lock used by sign-in and refresh.
func (r *UserRepository) ChangePassword(ctx context.Context, id uuid.UUID, verifiedHash, newHash, currentRefreshToken string, audit AuditEvent[uuid.UUID]) error {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	hash, err := queries.LockActiveUserPassword(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && hash != verifiedHash) {
		return ErrPasswordChanged
	}
	if err != nil {
		return fmt.Errorf("lock account for password change: %w", err)
	}
	if _, err := queries.UpdateUserPassword(ctx, sqlc.UpdateUserPasswordParams{ID: id, PasswordHash: newHash}); err != nil {
		return fmt.Errorf("change password: %w", err)
	}
	if err := queries.RevokeOtherRefreshFamilies(ctx, sqlc.RevokeOtherRefreshFamiliesParams{
		UserID: id, CurrentTokenHash: HashToken(currentRefreshToken),
	}); err != nil {
		return fmt.Errorf("end other sessions: %w", err)
	}
	if err := queries.ExpireOtherOutstandingInvites(ctx, sqlc.ExpireOtherOutstandingInvitesParams{UserID: id, ID: uuid.Nil}); err != nil {
		return fmt.Errorf("retire outstanding account links: %w", err)
	}
	if err := audit.record(ctx, queries, id); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit password change: %w", err)
	}
	return nil
}

// LinkOIDC supports an invited user signing in before setting a password.
// An existing provider identity must remain bound even if someone else
// asserts the same email address, and linking retires any outstanding
// invitation or reset tokens in the same transaction.
func (r *UserRepository) LinkOIDC(ctx context.Context, userID uuid.UUID, provider, issuer, subject string, audit AuditEvent[uuid.UUID]) error {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	updated, err := queries.LinkUserOIDC(ctx, sqlc.LinkUserOIDCParams{
		ID:           userID,
		OidcProvider: &provider,
		OidcIssuer:   &issuer,
		OidcSubject:  &subject,
	})
	if err != nil {
		return fmt.Errorf("failed to link oidc identity: %w", err)
	}
	if updated == 0 {
		return ErrIdentityLinked
	}
	if err := queries.ExpireOtherOutstandingInvites(ctx, sqlc.ExpireOtherOutstandingInvitesParams{
		UserID: userID,
		ID:     uuid.Nil,
	}); err != nil {
		return fmt.Errorf("failed to retire outstanding invitations on oidc link: %w", err)
	}
	if err := audit.record(ctx, queries, userID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit oidc link: %w", err)
	}
	return nil
}

// UnlinkOIDC clears the stored OIDC identity from an active account. The event
// gets the account as it was with the identity.
func (r *UserRepository) UnlinkOIDC(ctx context.Context, userID uuid.UUID, audit AuditEvent[*model.User]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.User, error) {
		user, err := lockUser(ctx, queries, userID)
		if err != nil {
			return nil, err
		}
		updated, err := queries.UnlinkUserOIDC(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("failed to unlink oidc identity: %w", err)
		}
		if updated == 0 {
			return nil, ErrUserNotFound
		}
		return user, nil
	})
	return err
}

func lockUser(ctx context.Context, queries *sqlc.Queries, id uuid.UUID) (*model.User, error) {
	if _, err := queries.LockUserForDeletion(ctx, id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("failed to lock account: %w", err)
	}
	row, err := queries.GetActiveUserByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to read the locked account: %w", err)
	}
	return modelUser(row), nil
}

func (r *UserRepository) GetByOIDCIdentity(ctx context.Context, issuer, subject string) (*model.User, error) {
	row, err := r.db.Queries.GetUserByOIDCIdentity(ctx, sqlc.GetUserByOIDCIdentityParams{
		OidcIssuer:  &issuer,
		OidcSubject: &subject,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get user by oidc identity: %w", err)
	}
	return modelUser(row), nil
}

// ClaimLegacyOIDC upgrades a pre-issuer binding (oidc_provider, oidc_subject)
// by recording the verified issuer in place.
func (r *UserRepository) ClaimLegacyOIDC(ctx context.Context, provider, subject, issuer string, audit AuditEvent[*model.User]) (*model.User, error) {
	user, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.User, error) {
		row, err := queries.ClaimLegacyOIDCIdentity(ctx, sqlc.ClaimLegacyOIDCIdentityParams{
			Issuer:   &issuer,
			Provider: &provider,
			Subject:  &subject,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to claim legacy oidc identity: %w", err)
		}
		return modelUser(row), nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return user, err
}

func (r *UserRepository) Create(ctx context.Context, user *model.User, audit AuditEvent[*model.User]) error {
	if err := r.checkEmail(user); err != nil {
		return err
	}
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.User, error) {
		return user, insertUser(ctx, queries, user)
	})
	return err
}

// CreateInvited creates an account together with the invitation for it. It also
// returns the raw token, which is the only time that token is available.
func (r *UserRepository) CreateInvited(ctx context.Context, user *model.User, createdBy *uuid.UUID, ttl time.Duration, audit AuditEvent[*Invite]) (*Invite, string, error) {
	if err := r.checkEmail(user); err != nil {
		return nil, "", err
	}
	raw, hash, err := generateToken(InvitePrefix)
	if err != nil {
		return nil, "", err
	}
	invite, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*Invite, error) {
		if err := insertUser(ctx, queries, user); err != nil {
			return nil, err
		}
		return insertInvite(ctx, queries, user.ID, createdBy, hash, ttl, PurposeInvite)
	})
	if err != nil {
		return nil, "", err
	}
	return invite, raw, nil
}

func (r *UserRepository) checkEmail(user *model.User) error {
	if r.emailPolicy == nil {
		return nil
	}
	return r.emailPolicy(user.Email, user.IsServiceAccount)
}

func insertUser(ctx context.Context, queries *sqlc.Queries, user *model.User) error {
	row, err := queries.CreateUser(ctx, sqlc.CreateUserParams{
		ID:               NewUUID(),
		Email:            user.Email,
		Name:             user.Name,
		AvatarUrl:        user.AvatarURL,
		PasswordHash:     user.PasswordHash,
		OidcProvider:     user.OIDCProvider,
		OidcSubject:      user.OIDCSubject,
		IsAdmin:          user.IsAdmin,
		IsServiceAccount: user.IsServiceAccount,
		OidcIssuer:       user.OIDCIssuer,
		PendingApproval:  user.PendingApproval(),
	})
	if err != nil {
		return fmt.Errorf("failed to create user: %w", err)
	}
	*user = *modelUser(row)
	return nil
}

func (r *UserRepository) CreateServiceAccount(ctx context.Context, name, email string, audit AuditEvent[*model.User]) (*model.User, error) {
	user := &model.User{Name: name, Email: email, IsServiceAccount: true}
	if err := r.Create(ctx, user, audit); err != nil {
		return nil, err
	}
	return user, nil
}

// UserChanges leaves a field without a value as it is stored.
type UserChanges struct {
	Name               *string
	IsAdmin            *bool
	PasswordHash       *string `json:"-"`
	SetStorageQuota    bool
	StorageQuotaBytes  *int64
	SetPersonalQuota   bool
	PersonalQuotaBytes *int64
}

type UserUpdate struct {
	Before, After *model.User
}

// Update records each of the events that apply to the update.
func (r *UserRepository) Update(ctx context.Context, id uuid.UUID, changes UserChanges, audits ...AuditEvent[UserUpdate]) (*model.User, error) {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := queries.LockInstanceAdminChanges(ctx); err != nil {
		return nil, fmt.Errorf("locking instance admin changes: %w", err)
	}
	if changes.IsAdmin != nil && !*changes.IsAdmin {
		if err := protectLastInstanceAdmin(ctx, queries, id); err != nil {
			return nil, err
		}
	}

	if changes.SetStorageQuota {
		if err := queries.LockUserStorageQuotas(ctx, []uuid.UUID{id}); err != nil {
			return nil, fmt.Errorf("locking user storage quota: %w", err)
		}
	}
	before, err := queries.GetActiveUserByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("failed to read user before the update: %w", err)
	}
	if changes.PasswordHash != nil {
		updated, err := queries.UpdateUserPassword(ctx, sqlc.UpdateUserPasswordParams{ID: id, PasswordHash: *changes.PasswordHash})
		if err != nil {
			return nil, fmt.Errorf("failed to update password: %w", err)
		}
		if updated == 0 {
			return nil, ErrUserNotFound
		}
	}
	row, err := queries.UpdateUser(ctx, sqlc.UpdateUserParams{
		ID: id, Name: changes.Name, IsAdmin: changes.IsAdmin,
		SetStorageQuota: changes.SetStorageQuota, StorageQuotaBytes: changes.StorageQuotaBytes,
		SetPersonalQuota: changes.SetPersonalQuota, PersonalQuotaBytes: changes.PersonalQuotaBytes,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("failed to update user: %w", err)
	}
	updated := modelUser(row)
	for _, audit := range audits {
		if err := audit.record(ctx, queries, UserUpdate{Before: modelUser(before), After: updated}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit user update: %w", err)
	}
	return updated, nil
}

func protectLastInstanceAdmin(ctx context.Context, queries *sqlc.Queries, id uuid.UUID) error {
	last, err := queries.IsLastActiveAdmin(ctx, id)
	if err != nil {
		return fmt.Errorf("checking whether this is the last active admin: %w", err)
	}
	if last {
		return ErrLastInstanceAdmin
	}
	return nil
}

// Delete clears entry attribution before locking the user. PostgreSQL takes
// a KEY SHARE lock on the user for the created_by foreign key during folder
// creation, which already holds the project advisory lock. Taking the user
// lock first here would invert that order.
//
// Project advisory locks use hashtext(project_id). Sorting project IDs
// cannot prevent deadlocks when different IDs hash to the same keys, so
// cleanup holds one project lock at a time. A failed deletion may leave
// trash entries without an actor name. Retrying finishes the cleanup.
//
// The event gets the account as it was before the deletion. A personal
// workspace that ends with the account has an event of its own.
func (r *UserRepository) Delete(ctx context.Context, id uuid.UUID, facts model.RequestFacts, audit AuditEvent[*model.User]) error {
	if err := protectLastInstanceAdmin(ctx, r.db.Queries, id); err != nil {
		return err
	}
	if err := r.clearEntryAttribution(ctx, id); err != nil {
		return err
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin user deletion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queries := r.db.Queries.WithTx(tx)
	if err := queries.LockInstanceAdminChanges(ctx); err != nil {
		return fmt.Errorf("locking instance admin changes: %w", err)
	}
	if err := protectLastInstanceAdmin(ctx, queries, id); err != nil {
		return err
	}
	workspace, err := lockOwnedWorkspace(ctx, tx, queries, id)
	if err != nil {
		return err
	}
	user, err := lockUser(ctx, queries, id)
	if err != nil {
		return err
	}

	if workspace.ID != uuid.Nil {
		if err := retirePersonalWorkspace(ctx, queries, workspace, facts); err != nil {
			return err
		}
	}

	// Keep creator IDs on the tombstone. Clear nullable actor fields so the API
	// continues to report no actor for a deleted account.
	if err := queries.ClearDeletedUserAttribution(ctx, UUIDToNullable(&id)); err != nil {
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

	if err := audit.record(ctx, queries, user); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit user deletion: %w", err)
	}
	return nil
}

func (r *UserRepository) clearEntryAttribution(ctx context.Context, id uuid.UUID) error {
	projects, err := r.db.Queries.ProjectsWithUserEntryAttribution(ctx, UUIDToNullable(&id))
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
	return r.db.mutateProject(ctx, projectID, false, func(m *projectMutation) error {
		if err := m.q.ClearUserEntryAttributionForProject(ctx, sqlc.ClearUserEntryAttributionForProjectParams{DeletedBy: UUIDToNullable(&id), ProjectID: projectID}); err != nil {
			return fmt.Errorf("failed to clear entry attribution: %w", err)
		}

		return nil
	})
}

// InvitePrefix marks an invitation token so a leaked one is recognisable in a
// log or a paste, the same way personal access tokens are marked.
const InvitePrefix = "fm_inv_"

// ResetPrefix marks a password-reset token, for the same reason.
const ResetPrefix = "fm_rst_"

// ServiceAccountDomain keeps script credentials outside the human email
// allowlist without letting a service account claim a person's address.
const ServiceAccountDomain = "service.filemonk.local"

// ErrInviteNotRedeemable covers unknown, expired and already-spent tokens
// alike. Callers must not tell the three apart to whoever presented the token:
// which one it is is information only an attacker holding a stolen token has a
// use for.
var ErrInviteNotRedeemable = errors.New("invitation is not redeemable")

var ErrAccountAlreadyJoined = errors.New("account has already joined")

// Invite is an outstanding invitation. It deliberately has no token field:
// the raw token exists only in the return value of CreateInvite, so no list,
// get or log path can grow a way to leak it later.
type Invite struct {
	ID        uuid.UUID `json:"id"`
	UserID    uuid.UUID `json:"user_id"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// CreateInvite issues an invitation for userID and returns it together with
// the raw token, which is the only time that token is available.
func (r *UserRepository) CreateInvite(ctx context.Context, userID uuid.UUID, createdBy *uuid.UUID, ttl time.Duration, purpose TokenPurpose, audit AuditEvent[*Invite]) (*Invite, string, error) {
	return r.createInvite(ctx, userID, createdBy, ttl, purpose, false, audit)
}

// CreatePendingInvite checks whether the token can be shared with the inviting
// administrator under the same account lock used for first sign-in.
func (r *UserRepository) CreatePendingInvite(ctx context.Context, userID uuid.UUID, createdBy *uuid.UUID, ttl time.Duration, audit AuditEvent[*Invite]) (*Invite, string, error) {
	return r.createInvite(ctx, userID, createdBy, ttl, PurposeInvite, true, audit)
}

func (r *UserRepository) createInvite(ctx context.Context, userID uuid.UUID, createdBy *uuid.UUID, ttl time.Duration, purpose TokenPurpose, pendingOnly bool, audit AuditEvent[*Invite]) (*Invite, string, error) {
	prefix := InvitePrefix
	if purpose == PurposePasswordReset {
		prefix = ResetPrefix
	}
	raw, hash, err := generateToken(prefix)
	if err != nil {
		return nil, "", err
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the account to serialize token issuance with other issuances and
	// password sign-in.
	queries := r.db.Queries.WithTx(tx)
	if _, err := queries.LockActiveUser(ctx, userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrUserNotFound
		}
		return nil, "", fmt.Errorf("failed to lock the account: %w", err)
	}
	if pendingOnly {
		row, err := queries.GetActiveUserByID(ctx, userID)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read the locked account: %w", err)
		}
		if modelUser(row).HasJoined() {
			return nil, "", ErrAccountAlreadyJoined
		}
	}

	// Reissuing a token must invalidate a link sent to the wrong recipient.
	// Limit invalidation to the same purpose so someone who knows a colleague's
	// email address cannot cancel their invitation by requesting a reset.
	if err := queries.ExpireOutstandingInvitesForPurpose(ctx, sqlc.ExpireOutstandingInvitesForPurposeParams{UserID: userID, Purpose: sqlc.UserTokenPurpose(purpose)}); err != nil {
		return nil, "", fmt.Errorf("failed to retire outstanding tokens: %w", err)
	}

	invite, err := insertInvite(ctx, queries, userID, createdBy, hash, ttl, purpose)
	if err != nil {
		return nil, "", err
	}
	if err := audit.record(ctx, queries, invite); err != nil {
		return nil, "", err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, "", fmt.Errorf("failed to commit invitation: %w", err)
	}

	return invite, raw, nil
}

func insertInvite(ctx context.Context, queries *sqlc.Queries, userID uuid.UUID, createdBy *uuid.UUID, hash string, ttl time.Duration, purpose TokenPurpose) (*Invite, error) {
	row, err := queries.CreateUserInvite(ctx, sqlc.CreateUserInviteParams{UserID: userID, TokenHash: hash, CreatedBy: UUIDToNullable(createdBy), ExpiresAt: time.Now().Add(ttl), Purpose: sqlc.UserTokenPurpose(purpose)})
	if err != nil {
		return nil, fmt.Errorf("failed to create token: %w", err)
	}
	return &Invite{ID: row.ID, UserID: userID, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt}, nil
}

type TokenPurpose string

const (
	// PurposeInvite is an administrator handing someone their first password.
	PurposeInvite TokenPurpose = "invite"
	// PurposePasswordReset is someone recovering an account they already have.
	PurposePasswordReset TokenPurpose = "password_reset"
)

// TokenRedeemable is a cost filter. Authorization must use RedeemInvite,
// because the token can expire or be redeemed after this check.
func (r *UserRepository) TokenRedeemable(ctx context.Context, rawToken string) (bool, error) {
	ok, err := r.db.Queries.IsUserInviteRedeemable(ctx, HashToken(rawToken))
	if err != nil {
		return false, fmt.Errorf("checking invitation: %w", err)
	}
	return ok, nil
}

// InviteRedemption is an account that has just set its password, and the kind of
// token that allowed it.
type InviteRedemption struct {
	User    *model.User
	Purpose TokenPurpose
}

// ResetDisconnect is an app that lost its access because the password was set
// from a link.
type ResetDisconnect struct {
	User *model.User
	App  *model.ConnectedApp
}

// RedeemInvite returns ErrInviteNotRedeemable for unknown, expired, or spent
// tokens. Callers must not reveal which condition matched.
func (r *UserRepository) RedeemInvite(ctx context.Context, rawToken, passwordHash string, audit AuditEvent[InviteRedemption], onDisconnect AuditEvent[ResetDisconnect]) (*model.User, TokenPurpose, error) {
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

	spent, err := queries.RedeemUserInvite(ctx, sqlc.RedeemUserInviteParams{TokenHash: HashToken(rawToken), UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrInviteNotRedeemable
		}
		return nil, "", fmt.Errorf("failed to redeem token: %w", err)
	}
	spentID := spent.ID
	purpose := TokenPurpose(spent.Purpose)

	// A password reset must invalidate outstanding invitations too. Otherwise
	// a leaked invitation could let someone take back the account after recovery.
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

	// Password recovery evicts active sessions, including their refresh tokens.
	if err := queries.RevokeAllRefreshTokensForUser(ctx, userID); err != nil {
		return nil, "", fmt.Errorf("failed to end existing sessions: %w", err)
	}
	// Whoever had the account may have connected an app to keep their access.
	apps, err := queries.DisconnectUserOAuthConnections(ctx, userID)
	if err != nil {
		return nil, "", fmt.Errorf("failed to disconnect apps: %w", err)
	}

	row, err := queries.GetActiveUserByID(ctx, userID)
	if err != nil {
		return nil, "", fmt.Errorf("failed to read the redeemed account: %w", err)
	}
	user := modelUser(row)
	if err := audit.record(ctx, queries, InviteRedemption{User: user, Purpose: purpose}); err != nil {
		return nil, "", err
	}
	for _, app := range apps {
		if err := onDisconnect.record(ctx, queries, ResetDisconnect{User: user, App: connectedAppModel(app)}); err != nil {
			return nil, "", err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, "", fmt.Errorf("failed to commit redemption: %w", err)
	}
	return user, purpose, nil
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

func (r *UserRepository) SetActivation(ctx context.Context, id uuid.UUID, active bool, facts model.RequestFacts) (*model.User, error) {
	tx, q, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := q.LockInstanceAdminChanges(ctx); err != nil {
		return nil, fmt.Errorf("lock instance admin changes: %w", err)
	}
	if !active {
		if err := protectLastInstanceAdmin(ctx, q, id); err != nil {
			return nil, err
		}
	}
	if _, err := lockOwnedWorkspace(ctx, tx, q, id); err != nil {
		return nil, err
	}
	before, err := q.GetActiveUserByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read account before changing activation: %w", err)
	}
	pending := modelUser(before).PendingApproval()
	if pending && active {
		return nil, ErrPendingApproval
	}
	row, err := q.SetUserActivation(ctx, sqlc.SetUserActivationParams{ID: id, Active: active})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("set account activation: %w", err)
	}
	action := model.AuditUserDeactivate
	switch {
	case active:
		action = model.AuditUserReactivate
	case pending:
		action = model.AuditUserDecline
	}
	if err := createAuditBatch(ctx, q, []*model.AuditLog{{
		UserID: facts.UserID, Action: string(action), ResourceType: "user", ResourceID: &id,
		IPAddress: facts.IPAddress, UserAgent: facts.UserAgent, Metadata: model.JSONB{"email": row.Email},
	}}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit account activation: %w", err)
	}
	return modelUser(row), nil
}

// Approve activates accounts waiting for approval and adds each one to groups.
// Either every account is approved or none is.
func (r *UserRepository) Approve(ctx context.Context, ids, groupIDs []uuid.UUID, facts model.RequestFacts) ([]*model.User, error) {
	tx, q, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := q.LockInstanceAdminChanges(ctx); err != nil {
		return nil, fmt.Errorf("lock instance admin changes: %w", err)
	}
	groupNames, err := groupNamesByID(ctx, q, groupIDs)
	if err != nil {
		return nil, err
	}

	approved := make([]*model.User, 0, len(ids))
	entries := make([]*model.AuditLog, 0, len(ids))
	for _, id := range ids {
		row, err := q.ApproveUser(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotPendingApproval
		}
		if err != nil {
			return nil, fmt.Errorf("approve account: %w", err)
		}
		if err := q.AddUserToGroups(ctx, sqlc.AddUserToGroupsParams{UserID: id, GroupIds: groupIDs}); err != nil {
			return nil, fmt.Errorf("add approved account to groups: %w", err)
		}
		approved = append(approved, modelUser(row))
		entries = append(entries, &model.AuditLog{
			UserID: facts.UserID, Action: string(model.AuditUserApprove), ResourceType: "user", ResourceID: &id,
			IPAddress: facts.IPAddress, UserAgent: facts.UserAgent,
			Metadata: model.JSONB{"email": row.Email, "groups": groupNames},
		})
	}
	if err := createAuditBatch(ctx, q, entries); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit account approval: %w", err)
	}
	return approved, nil
}

// SetGroups replaces the groups an account belongs to.
func (r *UserRepository) SetGroups(ctx context.Context, id uuid.UUID, groupIDs []uuid.UUID, facts model.RequestFacts) error {
	tx, q, err := r.db.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialises concurrent replacements, and deletion, for this account.
	user, err := lockUser(ctx, q, id)
	if err != nil {
		return err
	}
	groupNames, err := groupNamesByID(ctx, q, groupIDs)
	if err != nil {
		return err
	}
	if err := q.RemoveUserFromOtherGroups(ctx, sqlc.RemoveUserFromOtherGroupsParams{UserID: id, GroupIds: groupIDs}); err != nil {
		return fmt.Errorf("remove account from groups: %w", err)
	}
	if err := q.AddUserToGroups(ctx, sqlc.AddUserToGroupsParams{UserID: id, GroupIds: groupIDs}); err != nil {
		return fmt.Errorf("add account to groups: %w", err)
	}
	if err := createAuditBatch(ctx, q, []*model.AuditLog{{
		UserID: facts.UserID, Action: string(model.AuditUserGroupsUpdate), ResourceType: "user", ResourceID: &id,
		IPAddress: facts.IPAddress, UserAgent: facts.UserAgent,
		Metadata: model.JSONB{"email": user.Email, "groups": groupNames},
	}}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit account groups: %w", err)
	}
	return nil
}

// groupNamesByID returns ErrGroupNotFound unless every ID names a group.
func groupNamesByID(ctx context.Context, q *sqlc.Queries, ids []uuid.UUID) ([]string, error) {
	rows, err := q.GetGroupsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("find groups: %w", err)
	}
	found := make(map[uuid.UUID]bool, len(rows))
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		found[row.ID] = true
		names = append(names, row.Name)
	}
	for _, id := range ids {
		if !found[id] {
			return nil, ErrGroupNotFound
		}
	}
	slices.Sort(names)
	return names, nil
}
