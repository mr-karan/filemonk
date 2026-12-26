package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

func (h *AuthHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	user := middleware.User(r.Context())
	if user.PasswordHash == "" || user.IsServiceAccount {
		Forbidden(w, "this account signs in without a local password")
		return
	}
	if h.throttled(w, r, "password_change") {
		return
	}

	var req struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if len(req.New) < auth.MinPasswordLength || len(req.New) > auth.MaxPasswordLength {
		BadRequest(w, fmt.Sprintf("new password must be %d to %d bytes", auth.MinPasswordLength, auth.MaxPasswordLength))
		return
	}
	if len(req.Current) > auth.MaxPasswordLength || bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.Current)) != nil {
		h.spendAttempt(r)
		BadRequest(w, "current password is incorrect")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.New), bcrypt.DefaultCost)
	if err != nil {
		InternalError(w, "failed to hash new password")
		return
	}
	var refresh string
	if r.Header.Get("Authorization") == "" {
		if cookie, err := r.Cookie(middleware.RefreshCookie); err == nil {
			refresh = cookie.Value
		}
	}

	facts := middleware.RequestFacts(r.Context())
	err = h.userRepo.ChangePassword(r.Context(), user.ID, user.PasswordHash, string(hash), refresh, func(id uuid.UUID) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID: &user.ID, ActorLabel: user.Email,
			Action: model.AuditUserPasswordChange, ResourceType: "user", ResourceID: id,
		})
	})
	switch {
	case errors.Is(err, repository.ErrPasswordChanged):
		Conflict(w, "password changed during the request")
		return
	case err != nil:
		InternalError(w, "failed to change password")
		return
	}
	h.mail.SendPasswordChanged(user.ID)
	NoContent(w)
}

func (h *AuthHandler) SetEmailNotifications(w http.ResponseWriter, r *http.Request) {
	user := middleware.User(r.Context())
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Enabled == nil {
		BadRequest(w, "enabled must be true or false")
		return
	}
	facts := middleware.RequestFacts(r.Context())
	if err := h.userRepo.SetEmailNotifications(r.Context(), user.ID, *req.Enabled, func(id uuid.UUID) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID: &user.ID, ActorLabel: user.Email,
			Action: model.AuditUserEmailNotifications, ResourceType: "user", ResourceID: id,
			Metadata: model.JSONB{"enabled": *req.Enabled},
		})
	}); err != nil {
		InternalError(w, "failed to save email preference")
		return
	}
	NoContent(w)
}
