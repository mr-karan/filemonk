package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// inviteTTL is how long an invitation stays redeemable. Long enough for a
// handover that happens over chat or in person on the next working day, short
// enough that the message it was pasted into stops being a way in.
const inviteTTL = 7 * 24 * time.Hour

type UserHandler struct {
	userRepo *repository.UserRepository
	mail     *service.MailService
}

func NewUserHandler(userRepo *repository.UserRepository, mailService *service.MailService) *UserHandler {
	return &UserHandler{userRepo: userRepo, mail: mailService}
}

func (h *UserHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Post("/approve", h.Approve)
	r.Get("/{id}", h.Get)
	r.Patch("/{id}", h.Update)
	r.Delete("/{id}", h.Delete)
	r.Put("/{id}/activation", h.SetActivation)
	r.Put("/{id}/groups", h.SetGroups)
	r.Post("/{id}/invite", h.Invite)
	r.Delete("/{id}/identity", h.UnlinkIdentity)
}

func (h *UserHandler) List(w http.ResponseWriter, r *http.Request) {
	filter := repository.UserFilter{
		Status: model.AccountStatus(r.URL.Query().Get("status")),
		Kind:   model.AccountKind(r.URL.Query().Get("type")),
	}
	if filter.Status != "" && !filter.Status.Valid() {
		BadRequest(w, "status must be pending, active, invited or deactivated")
		return
	}
	if filter.Kind != "" && !filter.Kind.Valid() {
		BadRequest(w, "type must be admin, member or service")
		return
	}
	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}

	users, total, err := h.userRepo.ListUsers(r.Context(), filter, limit, offset)
	if err != nil {
		InternalError(w, "failed to list users")
		return
	}

	ids := make([]uuid.UUID, len(users))
	for i, user := range users {
		ids[i] = user.ID
	}
	stats, err := h.userRepo.StorageStats(r.Context(), ids)
	if err != nil {
		InternalError(w, "failed to get user storage usage")
		return
	}
	results := make([]userWithStorage, len(users))
	for i, user := range users {
		results[i] = withUserStorage(user, stats[user.ID])
	}
	List(w, results, &Page{Total: total, Limit: limit, Offset: offset})
}

func (h *UserHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		BadRequest(w, "search query required")
		return
	}

	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}

	// Any account can search, and somebody waiting for approval is not a
	// colleague to share with yet.
	users, total, err := h.userRepo.ListUsers(r.Context(), repository.UserFilter{Search: query, ExcludePending: true}, limit, offset)
	if err != nil {
		InternalError(w, "failed to search users")
		return
	}

	List(w, users, &Page{Total: total, Limit: limit, Offset: offset})
}

type CreateUserRequest struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"is_admin"`
}

// InviteResponse includes a copyable link only for an account awaiting its first sign-in.
type InviteResponse struct {
	User *model.User `json:"user"`
	// A 201 reports queueing. A 200 means the relay accepted the email.
	Emailed     bool   `json:"emailed"`
	InviteToken string `json:"invite_token,omitempty"`
	// The token is in the fragment, after the #, and that is deliberate: a
	// fragment is never sent to the server, so it cannot reach an access log,
	// a proxy, or a Referer header on the way to the next page. Everything
	// after the # stays in the browser, where the page reads it with
	// JavaScript. A query string would have put a working credential into
	// Cloudflare's logs.
	InviteURL       string    `json:"invite_url,omitempty"`
	InviteExpiresAt time.Time `json:"invite_expires_at"`
}

// Create issues an invitation so the new user sets the password without giving it
// to an administrator.
func (h *UserHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req CreateUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// Addresses are compared case-insensitively on lookup but stored verbatim,
	// so normalising here is what keeps "Bob@" and "bob@" from becoming two
	// accounts that a login can then only find one of.
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	req.Name = strings.TrimSpace(req.Name)

	if req.Email == "" || req.Name == "" {
		BadRequest(w, "email and name are required")
		return
	}

	existing, err := h.userRepo.GetByEmail(r.Context(), req.Email)
	if err != nil {
		InternalError(w, "failed to check existing user")
		return
	}
	if existing != nil {
		if existing.PendingApproval() {
			Conflict(w, repository.ErrPendingApproval.Error())
			return
		}
		Conflict(w, "user with this email already exists")
		return
	}

	user := &model.User{
		Email:   req.Email,
		Name:    req.Name,
		IsAdmin: req.IsAdmin,
	}

	facts := middleware.RequestFacts(r.Context())
	invite, token, err := h.userRepo.CreateInvited(r.Context(), user, inviteCreator(r), inviteTTL, func(invite *repository.Invite) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			Action:       model.AuditUserCreate,
			ResourceType: "user",
			ResourceID:   user.ID,
			Metadata: model.JSONB{
				"email":             user.Email,
				"is_admin":          user.IsAdmin,
				"invite_expires_at": invite.ExpiresAt,
			},
		})
	})
	if err != nil {
		// The allowlist rejecting an address is the administrator mistyping a
		// domain, not the server failing. Saying which domain was refused is
		// safe — they can already read the list — and the alternative is a
		// 500 that looks like an outage.
		if errors.Is(err, repository.ErrEmailNotAllowed) {
			BadRequest(w, err.Error())
			return
		}
		InternalError(w, "failed to create user")
		return
	}

	queued := h.mail.SendInvite(r.Context(), user.Email, token, inviteTTL)

	Created(w, InviteResponse{User: user, InviteToken: token, InviteURL: h.mail.InviteLink(token), InviteExpiresAt: invite.ExpiresAt, Emailed: queued})
}

// Invite reissues a pending invitation or emails a reset link to a joined account.
func (h *UserHandler) Invite(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get user")
		return
	}
	if user == nil {
		NotFound(w, "user not found")
		return
	}

	if user.PendingApproval() {
		Conflict(w, repository.ErrPendingApproval.Error())
		return
	}
	if user.DeactivatedAt != nil {
		Conflict(w, "account is deactivated")
		return
	}

	// Service accounts authenticate with a personal access token and have no
	// password to set, so an invitation would produce a credential that opens
	// nothing.
	if user.IsServiceAccount {
		BadRequest(w, "service accounts cannot be invited")
		return
	}

	ctx := r.Context()
	createdBy := inviteCreator(r)
	facts := middleware.RequestFacts(ctx)
	event := func(invite *repository.Invite) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			Action:       model.AuditUserInvite,
			ResourceType: "user",
			ResourceID:   user.ID,
			Metadata: model.JSONB{
				"email":             user.Email,
				"invite_expires_at": invite.ExpiresAt,
			},
		})
	}
	var (
		invite *repository.Invite
		token  string
		relay  *repository.SMTPConfig
	)
	if !user.HasJoined() {
		invite, token, err = h.userRepo.CreatePendingInvite(ctx, user.ID, createdBy, inviteTTL, event)
	}
	if user.HasJoined() || errors.Is(err, repository.ErrAccountAlreadyJoined) {
		relay, err = h.mail.Relay(ctx)
		if errors.Is(err, repository.ErrSMTPNotConfigured) {
			Conflict(w, "SMTP is required to email a reset link. On the host, set FILEMONK_ADMIN_PASSWORD and run filemonk-server -config <file> -create-admin <email>. Use -admin=false for a member or -admin=true for an administrator.")
			return
		}
		if err != nil {
			InternalError(w, "failed to load SMTP settings")
			return
		}
		invite, token, err = h.userRepo.CreateInvite(ctx, user.ID, createdBy, inviteTTL, repository.PurposePasswordReset, event)
	}
	if errors.Is(err, repository.ErrUserNotFound) {
		NotFound(w, "user not found")
		return
	}
	if err != nil {
		InternalError(w, "failed to create invitation")
		return
	}

	if relay != nil {
		if err := h.mail.DeliverPasswordReset(ctx, relay, user.Email, token, inviteTTL); err != nil {
			Error(w, http.StatusBadGateway, "SMTP relay could not deliver the reset link")
			return
		}
		Success(w, InviteResponse{User: user, InviteExpiresAt: invite.ExpiresAt, Emailed: true})
		return
	}

	queued := h.mail.SendInvite(ctx, user.Email, token, inviteTTL)
	Created(w, InviteResponse{User: user, InviteToken: token, InviteURL: h.mail.InviteLink(token), InviteExpiresAt: invite.ExpiresAt, Emailed: queued})
}

// UnlinkIdentity removes the stored SSO identity from an account so a new
// verified sign-in for that address can link cleanly.
func (h *UserHandler) UnlinkIdentity(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get user")
		return
	}
	if user == nil || user.OIDCSubject == nil {
		NotFound(w, "identity not found")
		return
	}

	facts := middleware.RequestFacts(r.Context())
	if err := h.userRepo.UnlinkOIDC(r.Context(), id, func(user *model.User) *model.AuditLog {
		provider := ""
		if user.OIDCProvider != nil {
			provider = *user.OIDCProvider
		}
		issuer := ""
		if user.OIDCIssuer != nil {
			issuer = *user.OIDCIssuer
		}
		return service.NewAuditLog(facts, service.AuditEntry{
			Action:       model.AuditUserOIDCUnlink,
			ResourceType: "user",
			ResourceID:   user.ID,
			Metadata: model.JSONB{
				"email":    user.Email,
				"provider": provider,
				"issuer":   issuer,
			},
		})
	}); err != nil {
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "identity not found")
			return
		}
		InternalError(w, "failed to unlink identity")
		return
	}

	NoContent(w)
}

func inviteCreator(r *http.Request) *uuid.UUID {
	if actor := middleware.GetUserFromContext(r.Context()); actor != nil {
		return &actor.ID
	}
	return nil
}

func (h *UserHandler) GetMe(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	h.respondWithStorage(w, r, user)
}

func (h *UserHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get user")
		return
	}
	if user == nil {
		NotFound(w, "user not found")
		return
	}

	h.respondWithStorage(w, r, user)
}

type UpdateUserRequest struct {
	Name               *string              `json:"name,omitempty"`
	IsAdmin            *bool                `json:"is_admin,omitempty"`
	StorageQuotaBytes  nullableLimit[int64] `json:"storage_quota_bytes"`
	PersonalQuotaBytes nullableLimit[int64] `json:"personal_quota_bytes"`
}

func (h *UserHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	var req UpdateUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get user")
		return
	}
	if user == nil {
		NotFound(w, "user not found")
		return
	}

	if req.Name != nil && *req.Name != user.Name {
		if !requireName(w, req.Name) {
			return
		}
	}

	if !validPositiveLimit(req.StorageQuotaBytes.value) || !validPositiveLimit(req.PersonalQuotaBytes.value) {
		BadRequest(w, "storage quotas must be greater than zero or null to inherit")
		return
	}
	user, err = h.userRepo.Update(r.Context(), id, repository.UserChanges{
		Name: req.Name, IsAdmin: req.IsAdmin,
		SetStorageQuota: req.StorageQuotaBytes.provided, StorageQuotaBytes: req.StorageQuotaBytes.value,
		SetPersonalQuota: req.PersonalQuotaBytes.provided, PersonalQuotaBytes: req.PersonalQuotaBytes.value,
	}, adminRightsEvent(r), serviceAccountRenameEvent(r), userUpdateEvent(r))
	if err != nil {
		if errors.Is(err, repository.ErrLastInstanceAdmin) {
			Conflict(w, err.Error())
			return
		}
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "user not found")
			return
		}
		InternalError(w, "failed to update user")
		return
	}

	h.respondWithStorage(w, r, user)
}

// adminRightsEvent records that someone became an administrator, or stopped
// being one. Other updates return no event.
func adminRightsEvent(r *http.Request) repository.AuditEvent[repository.UserUpdate] {
	facts := middleware.RequestFacts(r.Context())
	return func(update repository.UserUpdate) *model.AuditLog {
		user := update.After
		if update.Before.IsAdmin == user.IsAdmin {
			return nil
		}
		action := model.AuditUserAdminRevoke
		if user.IsAdmin {
			action = model.AuditUserAdminGrant
		}
		return service.NewAuditLog(facts, service.AuditEntry{
			Action:       action,
			ResourceType: "user",
			ResourceID:   user.ID,
			Metadata:     model.JSONB{"name": user.Name, "email": user.Email},
		})
	}
}

// userUpdateEvent records a new name or quota. The rename of a service account
// has its own event.
func userUpdateEvent(r *http.Request) repository.AuditEvent[repository.UserUpdate] {
	facts := middleware.RequestFacts(r.Context())
	return func(update repository.UserUpdate) *model.AuditLog {
		before, after := update.Before, update.After
		renamed := before.Name != after.Name && !after.IsServiceAccount
		if !renamed && reflect.DeepEqual(before.StorageQuotaBytes, after.StorageQuotaBytes) && reflect.DeepEqual(before.PersonalQuotaBytes, after.PersonalQuotaBytes) {
			return nil
		}
		return service.NewAuditLog(facts, service.AuditEntry{
			Action:       model.AuditUserUpdate,
			ResourceType: "user",
			ResourceID:   after.ID,
			Metadata: model.JSONB{
				"name": after.Name, "email": after.Email,
				"old_name": before.Name, "new_name": after.Name,
				"old_storage_quota_bytes": before.StorageQuotaBytes, "new_storage_quota_bytes": after.StorageQuotaBytes,
				"old_personal_quota_bytes": before.PersonalQuotaBytes, "new_personal_quota_bytes": after.PersonalQuotaBytes,
			},
		})
	}
}

func userDeletionEvent(r *http.Request) repository.AuditEvent[*model.User] {
	facts := middleware.RequestFacts(r.Context())
	return func(user *model.User) *model.AuditLog {
		if user.IsServiceAccount {
			return serviceAccountLog(facts, model.AuditServiceAccountDelete, user)
		}
		return service.NewAuditLog(facts, service.AuditEntry{
			Action:       model.AuditUserDelete,
			ResourceType: "user",
			ResourceID:   user.ID,
			Metadata:     model.JSONB{"name": user.Name, "email": user.Email},
		})
	}
}

type userWithStorage struct {
	*model.User
	repository.UserStorageStats
	StorageQuotaBytes  *int64 `json:"storage_quota_bytes"`
	PersonalQuotaBytes *int64 `json:"personal_quota_bytes"`
}

func withUserStorage(user *model.User, stats repository.UserStorageStats) userWithStorage {
	return userWithStorage{
		User: user, UserStorageStats: stats,
		StorageQuotaBytes: user.StorageQuotaBytes, PersonalQuotaBytes: user.PersonalQuotaBytes,
	}
}

func (h *UserHandler) respondWithStorage(w http.ResponseWriter, r *http.Request, user *model.User) {
	stats, err := h.userRepo.StorageStats(r.Context(), []uuid.UUID{user.ID})
	if err != nil {
		InternalError(w, "failed to get user storage usage")
		return
	}
	Success(w, withUserStorage(user, stats[user.ID]))
}

func (h *UserHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	currentUser := middleware.GetUserFromContext(r.Context())
	if currentUser != nil && currentUser.ID == id {
		BadRequest(w, "cannot delete yourself")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get user")
		return
	}
	if user == nil {
		NotFound(w, "user not found")
		return
	}
	if err := h.userRepo.Delete(r.Context(), id, middleware.RequestFacts(r.Context()), userDeletionEvent(r)); err != nil {
		if errors.Is(err, repository.ErrLastInstanceAdmin) {
			Conflict(w, err.Error())
			return
		}
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "user not found")
			return
		}
		InternalError(w, "failed to delete user")
		return
	}

	NoContent(w)
}

func (h *UserHandler) SetActivation(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}
	var req struct {
		Active *bool `json:"active"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Active == nil {
		BadRequest(w, "active is required")
		return
	}
	user := middleware.GetUserFromContext(r.Context())
	if user != nil && user.ID == id && !*req.Active {
		BadRequest(w, "cannot deactivate yourself")
		return
	}
	updated, err := h.userRepo.SetActivation(r.Context(), id, *req.Active, middleware.RequestFacts(r.Context()))
	switch {
	case errors.Is(err, repository.ErrLastInstanceAdmin), errors.Is(err, repository.ErrPendingApproval):
		Conflict(w, err.Error())
	case errors.Is(err, repository.ErrUserNotFound):
		NotFound(w, "user not found")
	case err != nil:
		InternalError(w, "failed to change account activation")
	default:
		Success(w, updated)
	}
}

// maxApprovals is one page of the users screen.
const maxApprovals = 100

type ApproveUsersRequest struct {
	UserIDs  []uuid.UUID `json:"user_ids"`
	GroupIDs []uuid.UUID `json:"group_ids"`
}

// Approve lets sign-ups waiting for approval in, and adds them to groups.
func (h *UserHandler) Approve(w http.ResponseWriter, r *http.Request) {
	var req ApproveUsersRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	userIDs, groupIDs := uniqueIDs(req.UserIDs), uniqueIDs(req.GroupIDs)
	if len(userIDs) == 0 || len(userIDs) > maxApprovals {
		BadRequest(w, fmt.Sprintf("user_ids must name between 1 and %d users", maxApprovals))
		return
	}

	users, err := h.userRepo.Approve(r.Context(), userIDs, groupIDs, middleware.RequestFacts(r.Context()))
	switch {
	case errors.Is(err, repository.ErrNotPendingApproval):
		Conflict(w, "one of these accounts is no longer waiting for approval; nobody was approved")
		return
	case errors.Is(err, repository.ErrGroupNotFound):
		BadRequest(w, "group not found")
		return
	case err != nil:
		InternalError(w, "failed to approve users")
		return
	}
	for _, user := range users {
		h.mail.SendApproved(user.ID)
	}
	List(w, users, nil)
}

type SetUserGroupsRequest struct {
	GroupIDs *[]uuid.UUID `json:"group_ids"`
}

// SetGroups replaces the groups a user belongs to.
func (h *UserHandler) SetGroups(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}
	var req SetUserGroupsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.GroupIDs == nil {
		BadRequest(w, "group_ids is required")
		return
	}

	err = h.userRepo.SetGroups(r.Context(), id, uniqueIDs(*req.GroupIDs), middleware.RequestFacts(r.Context()))
	switch {
	case errors.Is(err, repository.ErrUserNotFound):
		NotFound(w, "user not found")
	case errors.Is(err, repository.ErrGroupNotFound):
		BadRequest(w, "group not found")
	case err != nil:
		InternalError(w, "failed to change the user's groups")
	default:
		NoContent(w)
	}
}

// uniqueIDs never returns nil: a nil slice reaches PostgreSQL as NULL, and
// NOT (x = ANY(NULL)) matches no row instead of every row.
func uniqueIDs(ids []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
