package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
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

// UserHandler handles user endpoints
type UserHandler struct {
	userRepo     *repository.UserRepository
	auditService *service.AuditService
	baseURL      string
	// mail is nil when no relay is configured. Delivery is a convenience: the
	// link is returned to the administrator either way.
	mail *service.MailService
}

// NewUserHandler creates a new UserHandler
func NewUserHandler(userRepo *repository.UserRepository, baseURL string, mailService *service.MailService) *UserHandler {
	return &UserHandler{
		userRepo: userRepo,
		baseURL:  strings.TrimRight(baseURL, "/"),
		mail:     mailService,
	}
}

// inviteURL puts the token in a fragment, so it never leaves the browser on
// the way to the page that reads it.
func (h *UserHandler) inviteURL(token string) string {
	page := "/invite"
	if strings.HasPrefix(token, repository.ResetPrefix) {
		page = "/reset"
	}
	return h.baseURL + page + "#" + token
}

// WithAuditService attaches the audit sink. Separate from the constructor
// because not every caller has one to give; the handler treats it as optional
// rather than failing a request it could otherwise serve.
func (h *UserHandler) WithAuditService(auditService *service.AuditService) *UserHandler {
	h.auditService = auditService
	return h
}

func (h *UserHandler) audit(r *http.Request, entry *service.AuditEntry) {
	if h.auditService == nil {
		return
	}
	h.auditService.Log(r.Context(), entry)
}

// RegisterRoutes registers admin-only user routes
func (h *UserHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Get("/{id}", h.Get)
	r.Patch("/{id}", h.Update)
	r.Delete("/{id}", h.Delete)
	r.Post("/{id}/invite", h.Invite)
}

// List lists all users (admin only)
func (h *UserHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))

	if limit <= 0 || limit > 100 {
		limit = 50
	}

	users, total, err := h.userRepo.List(r.Context(), limit, offset)
	if err != nil {
		InternalError(w, "failed to list users")
		return
	}

	Paginated(w, users, total, limit, offset)
}

// Search searches users by name or email (auth required)
func (h *UserHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		BadRequest(w, "search query required")
		return
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	users, total, err := h.userRepo.Search(r.Context(), query, limit, offset)
	if err != nil {
		InternalError(w, "failed to search users")
		return
	}

	Paginated(w, users, total, limit, offset)
}

// CreateUserRequest represents a request to create a user
type CreateUserRequest struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"is_admin"`
}

// InviteResponse carries a freshly issued invitation.
//
// InviteToken is the one and only time the token is readable: what is stored
// is its hash. An administrator who loses it issues a new one rather than
// recovering this one.
type InviteResponse struct {
	User *model.User `json:"user"`
	// Emailed reports that the invitation was handed to the mail queue, not
	// that it arrived. Delivery happens on a worker afterwards; a relay that
	// accepts the connection and then rejects the recipient fails out of sight
	// of this response.
	Emailed     bool   `json:"emailed"`
	InviteToken string `json:"invite_token"`
	// InviteURL is the token in a link, which is what an administrator
	// actually wants to send.
	//
	// The token is in the fragment, after the #, and that is deliberate: a
	// fragment is never sent to the server, so it cannot reach an access log,
	// a proxy, or a Referer header on the way to the next page. Everything
	// after the # stays in the browser, where the page reads it with
	// JavaScript. A query string would have put a working credential into
	// Cloudflare's logs.
	InviteURL       string    `json:"invite_url"`
	InviteExpiresAt time.Time `json:"invite_expires_at"`
}

// Create creates a new user and issues the invitation that lets them in
// (admin only).
//
// It used to create the account with an empty password hash and a fabricated
// "manual" OIDC identity, which is a login by neither route: the coworker got
// a 201 and then could not sign in by any means. The account still starts
// without a password — the invited person sets their own, and no administrator
// ever handles it — but now something exists to hand over.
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

	// Check if user already exists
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

	h.audit(r, &service.AuditEntry{
		Action:       "user.create",
		ResourceType: "user",
		ResourceID:   user.ID,
		Metadata: model.JSONB{
			"email":             user.Email,
			"is_admin":          user.IsAdmin,
			"invite_expires_at": invite.ExpiresAt,
		},
	})

	// Delivered as well, when there is a relay and the caller asked. Never
	// instead: the link is in the response either way, and an invitation must
	// not depend on mail working.
	queued := h.deliverInvite(r, user, token)

	Created(w, InviteResponse{User: user, InviteToken: token, InviteURL: h.inviteURL(token), InviteExpiresAt: invite.ExpiresAt, Emailed: queued})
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

	h.audit(r, &service.AuditEntry{
		Action:       "user.invite",
		ResourceType: "user",
		ResourceID:   user.ID,
		Metadata: model.JSONB{
			"email":             user.Email,
			"invite_expires_at": invite.ExpiresAt,
		},
	})

	// Delivered as well, when there is a relay and the caller asked. Never
	// instead: the link is in the response either way, and an invitation must
	// not depend on mail working.
	queued := h.deliverInvite(r, user, token)

	Created(w, InviteResponse{User: user, InviteToken: token, InviteURL: h.inviteURL(token), InviteExpiresAt: invite.ExpiresAt, Emailed: queued})
}

func (h *UserHandler) issueInvite(r *http.Request, user *model.User) (*repository.Invite, string, error) {
	var createdBy *uuid.UUID
	if actor := middleware.GetUserFromContext(r.Context()); actor != nil {
		id := actor.ID
		createdBy = &id
	}

	return h.userRepo.CreateInvite(r.Context(), user.ID, createdBy, inviteTTL, repository.PurposeInvite)
}

// GetMe returns the current authenticated user
func (h *UserHandler) GetMe(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	Success(w, user)
}

// Get returns a user by ID (admin only)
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

// UpdateUserRequest represents a request to update a user
type UpdateUserRequest struct {
	Name    *string `json:"name,omitempty"`
	IsAdmin *bool   `json:"is_admin,omitempty"`
}

// Update updates a user (admin only)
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
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "user not found")
			return
		}
		InternalError(w, "failed to update user")
		return
	}

	Success(w, user)
}

// Delete deletes a user (admin only)
func (h *UserHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	// Prevent deleting self
	currentUser := middleware.GetUserFromContext(r.Context())
	if currentUser != nil && currentUser.ID == id {
		BadRequest(w, "cannot delete yourself")
		return
	}

	if err := h.userRepo.Delete(r.Context(), id); err != nil {
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "user not found")
			return
		}
		InternalError(w, "failed to delete user")
		return
	}

	NoContent(w)
}

// deliverInvite mails the link if a relay is configured, and shrugs if not.
//
// Failure is deliberately invisible to the caller: the administrator has the
// link on screen, so a relay being down is an inconvenience rather than
// something that should turn a created account into an error. The mail service
// logs what it could not send.
// deliverInvite queues the invitation by mail, and reports whether it did.
//
// The answer is returned rather than assumed because it is the first thing an
// administrator wants to know, and the two outcomes call for different actions:
// with a relay, the link on screen is a fallback; without one, it is the only
// copy that will ever exist and it has to be handed over.
//
// Queued, not delivered. The worker sends afterwards, so a relay that accepts
// the connection and then rejects the recipient fails out of sight. Anything
// that tells an administrator their mail "was sent" is claiming more than this
// knows.
func (h *UserHandler) deliverInvite(r *http.Request, user *model.User, token string) bool {
	if h.mail == nil || !h.mail.Configured(r.Context()) {
		return false
	}
	h.mail.SendInvite(r.Context(), user.Email, h.inviteURL(token))
	return true
}
