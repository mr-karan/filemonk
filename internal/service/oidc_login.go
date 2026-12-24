package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type OIDCDenial string

const (
	OIDCDenyEmailMissing      OIDCDenial = "email_missing"
	OIDCDenyEmailUnverified   OIDCDenial = "email_unverified"
	OIDCDenyDomainNotAllowed  OIDCDenial = "domain_not_allowed"
	OIDCDenyNoAccount         OIDCDenial = "no_account"
	OIDCDenyAllowlistRequired OIDCDenial = "allowlist_required"
	OIDCDenyIdentityConflict  OIDCDenial = "identity_conflict"
	// OIDCDenyRegistrationDomain is an address that may hold an account but may
	// not create its own.
	OIDCDenyRegistrationDomain OIDCDenial = "registration_domain_not_allowed"
	OIDCDenyPendingApproval    OIDCDenial = "pending_approval"
)

// OIDCDeniedError reports a policy denial after an ID token has been verified.
type OIDCDeniedError struct {
	Reason OIDCDenial
}

func (e *OIDCDeniedError) Error() string { return string(e.Reason) }

// OIDCLogin resolves a verified external identity into a local account.
type OIDCLogin struct {
	Users             *repository.UserRepository
	Settings          *SettingsService
	Audit             *AuditService
	Mail              *MailService
	Logger            *slog.Logger
	AllowRegistration bool
}

func (s OIDCLogin) Resolve(ctx context.Context, facts model.RequestFacts, provider string, id auth.Identity) (*model.User, error) {
	email := strings.ToLower(strings.TrimSpace(id.Email))

	deny := func(reason OIDCDenial, resourceID uuid.UUID) (*model.User, error) {
		actor := email
		if actor == "" {
			actor = "unknown"
		}
		if s.Audit != nil {
			s.Audit.Log(facts, AuditEntry{
				UserID:       nil,
				ActorLabel:   actor,
				Action:       model.AuditUserOIDCDenied,
				ResourceType: "user",
				ResourceID:   resourceID,
				Metadata: model.JSONB{
					"provider":       provider,
					"issuer":         id.Issuer,
					"subject":        id.Subject,
					"email":          email,
					"email_verified": id.EmailVerified,
					"reason":         string(reason),
				},
			})
		}
		return nil, &OIDCDeniedError{Reason: reason}
	}

	if id.Subject == "" {
		return nil, fmt.Errorf("OIDC provider %q returned empty subject", provider)
	}

	local, domain, hasAt := strings.Cut(email, "@")
	if !hasAt || local == "" || domain == "" || strings.Contains(domain, "@") {
		return deny(OIDCDenyEmailMissing, uuid.Nil)
	}

	if !id.EmailVerified {
		return deny(OIDCDenyEmailUnverified, uuid.Nil)
	}

	allowed, restricted := s.Settings.EmailDomainAllowed(email)
	if restricted && !allowed {
		return deny(OIDCDenyDomainNotAllowed, uuid.Nil)
	}

	user, err := s.Users.GetByOIDCIdentity(ctx, id.Issuer, id.Subject)
	if err != nil {
		return nil, err
	}
	if user != nil {
		if user.PendingApproval() {
			return deny(OIDCDenyPendingApproval, user.ID)
		}
		if user.DeactivatedAt != nil {
			return deny(OIDCDenyNoAccount, uuid.Nil)
		}
		return user, nil
	}

	user, err = s.Users.ClaimLegacyOIDC(ctx, provider, id.Subject, id.Issuer)
	if err != nil {
		return nil, err
	}
	if user != nil {
		s.auditLink(facts, user, provider, id)
		return user, nil
	}

	existing, err := s.Users.GetByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.PendingApproval() {
			return deny(OIDCDenyPendingApproval, existing.ID)
		}
		if existing.IsServiceAccount || existing.DeactivatedAt != nil {
			return deny(OIDCDenyNoAccount, uuid.Nil)
		}
		if existing.OIDCSubject != nil {
			return deny(OIDCDenyIdentityConflict, existing.ID)
		}
		if err := s.Users.LinkOIDC(ctx, existing.ID, provider, id.Issuer, id.Subject); err != nil {
			if errors.Is(err, repository.ErrIdentityLinked) {
				return deny(OIDCDenyIdentityConflict, existing.ID)
			}
			return nil, err
		}
		s.auditLink(facts, existing, provider, id)
		existing.OIDCProvider = &provider
		existing.OIDCIssuer = &id.Issuer
		existing.OIDCSubject = &id.Subject
		return existing, nil
	}

	if !s.AllowRegistration {
		return deny(OIDCDenyNoAccount, uuid.Nil)
	}
	mayRegister, restricted := s.Settings.RegistrationDomainAllowed(email)
	if !restricted {
		return deny(OIDCDenyAllowlistRequired, uuid.Nil)
	}
	if !mayRegister {
		return deny(OIDCDenyRegistrationDomain, uuid.Nil)
	}

	var avatarURL *string
	if id.AvatarURL != "" {
		avatar := id.AvatarURL
		avatarURL = &avatar
	}
	name := strings.TrimSpace(id.Name)
	if name == "" {
		name = email
	}
	created := &model.User{
		Email:        email,
		Name:         name,
		AvatarURL:    avatarURL,
		OIDCProvider: &provider,
		OIDCIssuer:   &id.Issuer,
		OIDCSubject:  &id.Subject,
	}
	pending := s.Settings.Get().RegistrationRequiresApproval
	if pending {
		now := time.Now()
		created.DeactivatedAt, created.ApprovalRequestedAt = &now, &now
	}
	if err := s.Users.Create(ctx, created); err != nil {
		if errors.Is(err, repository.ErrEmailNotAllowed) {
			return deny(OIDCDenyDomainNotAllowed, uuid.Nil)
		}
		return nil, err
	}

	if s.Audit != nil {
		s.Audit.Log(facts, AuditEntry{
			UserID:       &created.ID,
			ActorLabel:   created.Email,
			Action:       model.AuditUserRegister,
			ResourceType: "user",
			ResourceID:   created.ID,
			Metadata: model.JSONB{
				"provider":         provider,
				"issuer":           id.Issuer,
				"pending_approval": pending,
			},
		})
	}

	if pending {
		s.notifyAdmins(ctx, created)
		return nil, &OIDCDeniedError{Reason: OIDCDenyPendingApproval}
	}
	return created, nil
}

// notifyAdmins never fails the sign-up: the request also shows on the users
// page.
func (s OIDCLogin) notifyAdmins(ctx context.Context, user *model.User) {
	if s.Mail == nil || !s.Mail.Configured(ctx) {
		return
	}
	admins, err := s.Users.AdminEmails(ctx)
	if err != nil {
		s.Logger.ErrorContext(ctx, "could not tell administrators about a sign-up waiting for approval", "error", err)
		return
	}
	for _, admin := range admins {
		s.Mail.SendApprovalRequest(admin, user.Name, user.Email)
	}
}

func (s OIDCLogin) auditLink(facts model.RequestFacts, user *model.User, provider string, id auth.Identity) {
	if s.Audit == nil {
		return
	}
	s.Audit.Log(facts, AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       model.AuditUserOIDCLink,
		ResourceType: "user",
		ResourceID:   user.ID,
		Metadata: model.JSONB{
			"provider": provider,
			"issuer":   id.Issuer,
			"subject":  id.Subject,
		},
	})
}
