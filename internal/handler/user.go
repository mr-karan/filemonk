package handler

import (
	"encoding/json"
	"errors"
	"net/http"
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
	userRepo     *repository.UserRepository
	auditService *service.AuditService
	// The link is returned to the administrator even without a relay.
	mail *service.MailService
}

func NewUserHandler(userRepo *repository.UserRepository, mailService *service.MailService, auditService *service.AuditService) *UserHandler {
	return &UserHandler{
		userRepo:     userRepo,
		auditService: auditService,
		mail:         mailService,
	}
}

func (h *UserHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Get("/{id}", h.Get)
	r.Patch("/{id}", h.Update)
	r.Delete("/{id}", h.Delete)
	r.Post("/{id}/invite", h.Invite)
	r.Delete("/{id}/identity", h.UnlinkIdentity)
}

func (h *UserHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, offset := pageParams(r, 50, 100)

	users, total, err := h.userRepo.ListUsers(r.Context(), "", limit, offset)
	if err != nil {
		InternalError(w, "failed to list users")
		return
	}

	Paginated(w, users, total, limit, offset)
}

func (h *UserHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		BadRequest(w, "search query required")
		return
	}

	limit, offset := pageParams(r, 50, 100)

	users, total, err := h.userRepo.ListUsers(r.Context(), query, limit, offset)
	if err != nil {
		InternalError(w, "failed to search users")
		return
	}

	Paginated(w, users, total, limit, offset)
}

type CreateUserRequest struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"is_admin"`
}

// InviteResponse exposes the plaintext token only at issue time. An administrator
// who loses it must issue a new one.
type InviteResponse struct {
	User *model.User `json:"user"`
	// Emailed reports that the invitation was handed to the mail queue, not
	// that it arrived. Delivery happens on a worker afterwards; a relay that
	// accepts the connection and then rejects the recipient fails out of sight
	// of this response.
	Emailed     bool   `json:"emailed"`
	InviteToken string `json:"invite_token"`
	// The token is in the fragment, after the #, and that is deliberate: a
	// fragment is never sent to the server, so it cannot reach an access log,
	// a proxy, or a Referer header on the way to the next page. Everything
	// after the # stays in the browser, where the page reads it with
	// JavaScript. A query string would have put a working credential into
	// Cloudflare's logs.
	InviteURL       string    `json:"invite_url"`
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
		Conflict(w, "user with this email already exists")
		return
	}

	user := &model.User{
		Email:   req.Email,
		Name:    req.Name,
		IsAdmin: req.IsAdmin,
	}

	if err := h.userRepo.Create(r.Context(), user); err != nil {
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

	invite, token, err := h.issueInvite(r, user)
	if err != nil {
		InternalError(w, "failed to create invitation")
		return
	}

	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		Action:       model.AuditUserCreate,
		ResourceType: "user",
		ResourceID:   user.ID,
		Metadata: model.JSONB{
			"email":             user.Email,
			"is_admin":          user.IsAdmin,
			"invite_expires_at": invite.ExpiresAt,
		},
	})

	queued := h.deliverInvite(r, user, token)

	Created(w, InviteResponse{User: user, InviteToken: token, InviteURL: h.mail.AccountLink(token), InviteExpiresAt: invite.ExpiresAt, Emailed: queued})
}

// Invite issues a fresh invitation for an existing account (admin only).
//
// Invitations expire, so without this an account whose token ran out before
// the person got to it would be unreachable forever. It is also the reset
// path: an account that has lost its password gets a new invitation rather
// than a password chosen by somebody else.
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

	// Service accounts authenticate with a personal access token and have no
	// password to set, so an invitation would produce a credential that opens
	// nothing.
	if user.IsServiceAccount {
		BadRequest(w, "service accounts cannot be invited")
		return
	}

	invite, token, err := h.issueInvite(r, user)
	if err != nil {
		InternalError(w, "failed to create invitation")
		return
	}

	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		Action:       model.AuditUserInvite,
		ResourceType: "user",
		ResourceID:   user.ID,
		Metadata: model.JSONB{
			"email":             user.Email,
			"invite_expires_at": invite.ExpiresAt,
		},
	})

	queued := h.deliverInvite(r, user, token)

	Created(w, InviteResponse{User: user, InviteToken: token, InviteURL: h.mail.AccountLink(token), InviteExpiresAt: invite.ExpiresAt, Emailed: queued})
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

	if err := h.userRepo.UnlinkOIDC(r.Context(), id); err != nil {
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "identity not found")
			return
		}
		InternalError(w, "failed to unlink identity")
		return
	}

	provider := ""
	if user.OIDCProvider != nil {
		provider = *user.OIDCProvider
	}
	issuer := ""
	if user.OIDCIssuer != nil {
		issuer = *user.OIDCIssuer
	}
	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		Action:       model.AuditUserOIDCUnlink,
		ResourceType: "user",
		ResourceID:   user.ID,
		Metadata: model.JSONB{
			"email":    user.Email,
			"provider": provider,
			"issuer":   issuer,
		},
	})

	NoContent(w)
}

func (h *UserHandler) issueInvite(r *http.Request, user *model.User) (*repository.Invite, string, error) {
	var createdBy *uuid.UUID
	if actor := middleware.GetUserFromContext(r.Context()); actor != nil {
		id := actor.ID
		createdBy = &id
	}

	return h.userRepo.CreateInvite(r.Context(), user.ID, createdBy, inviteTTL, repository.PurposeInvite)
}

func (h *UserHandler) GetMe(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	Success(w, user)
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

	Success(w, user)
}

type UpdateUserRequest struct {
	Name    *string `json:"name,omitempty"`
	IsAdmin *bool   `json:"is_admin,omitempty"`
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

	if req.Name != nil {
		user.Name = *req.Name
	}
	if req.IsAdmin != nil {
		user.IsAdmin = *req.IsAdmin
	}

	if err := h.userRepo.Update(r.Context(), user); err != nil {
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

	Success(w, user)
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

	if err := h.userRepo.Delete(r.Context(), id); err != nil {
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

// A relay outage leaves the invitation link available to the administrator. The
// delivery flag reports queueing because relay delivery happens on a worker.
func (h *UserHandler) deliverInvite(r *http.Request, user *model.User, token string) bool {
	return h.mail.SendInvite(r.Context(), user.Email, token, inviteTTL)
}
