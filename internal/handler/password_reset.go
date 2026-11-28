package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// resetTTL is how long a reset link lives.
//
// Long enough for a slow mailbox, short enough that a token sitting in a relay
// log or a forwarded message is a narrow window. Invitations get seven days
// because a handover happens over chat and may wait for the next working day;
// a reset is something someone is doing right now.
const resetTTL = 45 * time.Minute

const resetQueueDepth = 16

type passwordResetJob struct {
	email     string
	ip        string
	userAgent string
}

// PasswordResetRequest is the address to send a reset to.
type PasswordResetRequest struct {
	Email string `json:"email"`
}

// RequestPasswordReset starts a reset, and says nothing about whether it did.
//
// The response is the same — 202, same body, same timing — whether the address
// has an account, is a service account, has never redeemed its invitation, or
// is nobody at all. Anything else turns this into a way to ask which of a
// company's addresses have accounts, which is the first half of a targeted
// phish.
//
// Database work is queued after writing the response so lookup time cannot
// reveal whether the account exists.
func (h *AuthHandler) RequestPasswordReset(w http.ResponseWriter, r *http.Request) {
	ip := middleware.ClientIPFromContext(r.Context())
	allowed := h.resetAttempts.Allow(ip)

	var req PasswordResetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	JSON(w, http.StatusAccepted, Response{
		Data: map[string]string{
			"message": "If that address has an account, a reset link is on its way.",
		},
	})

	if !allowed {
		metrics.AuthAttempts.WithLabelValues("password_reset", "rate_limited").Inc()
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" {
		return
	}

	select {
	case h.resetRequests <- passwordResetJob{email: email, ip: ip, userAgent: middleware.UserAgentFromContext(r.Context())}:
	default:
		metrics.AuthAttempts.WithLabelValues("password_reset", "queue_full").Inc()
	}
}

func (h *AuthHandler) runPasswordResets(ctx context.Context) {
	defer close(h.resetsDone)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case job := <-h.resetRequests:
			h.issuePasswordReset(middleware.WithRequestInfo(ctx, job.ip, job.userAgent), job.email)
		}
	}
}

func (h *AuthHandler) issuePasswordReset(ctx context.Context, email string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if h.mail == nil || !h.mail.Configured(ctx) {
		// No relay means no way to deliver a token, so there is nothing to
		// issue. The login page does not offer a reset in this state; someone
		// who posts here anyway gets the same 202 as everyone else.
		return
	}

	user, err := h.userRepo.GetByEmail(ctx, email)
	if err != nil || user == nil {
		return
	}

	switch {
	case user.IsServiceAccount:
		// A credential for a script. There is no mailbox behind it and no
		// person to receive the link.
		return
	case user.PasswordHash == "":
		// Invited but never redeemed. The invitation is already the pending
		// credential; issuing a reset here would let a stranger mint a second
		// one for an account nobody has claimed yet.
		return
	}

	// Keyed on the account, checked here rather than at the door, so that
	// tripping it is invisible to the caller: the response went out before any
	// of this ran and is the same either way.
	if !h.resetCooldown.Allow(user.Email) {
		// A distinct outcome from rate_limited: that one is the caller being
		// throttled, this is the account being protected from its own mailbox
		// being used against it. They call for different responses.
		metrics.AuthAttempts.WithLabelValues("password_reset", "account_cooldown").Inc()
		h.logger.Warn("password reset refused: too many for this account recently",
			"user_id", user.ID)
		return
	}

	_, token, err := h.userRepo.CreateInvite(ctx, user.ID, nil, resetTTL, repository.PurposePasswordReset)
	if err != nil {
		h.logger.Error("could not issue a password reset", "error", err)
		return
	}

	h.mail.SendPasswordReset(ctx, user.Email, h.mail.BaseURL()+"/reset#"+token)

	h.auditService.Log(ctx, &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "user.password.reset_requested",
		ResourceType: "user",
		ResourceID:   user.ID,
		Metadata:     model.JSONB{"email": user.Email},
	})
}

// AuthCapabilities tells the sign-in page what it may offer.
//
// Only whether a reset is possible at all, which depends on there being a
// relay. Showing "forgot password?" with no way to send one is a dead end that
// looks like a bug; hiding it when mail works is a support ticket.
func (h *AuthHandler) AuthCapabilities(w http.ResponseWriter, r *http.Request) {
	configured := h.mail != nil && h.mail.Configured(r.Context())
	Success(w, map[string]bool{"password_reset": configured})
}
