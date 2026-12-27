package service

import (
	"context"
	"errors"
	"fmt"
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

	user, err = s.Users.ClaimLegacyOIDC(ctx, provider, id.Subject, id.Issuer, func(user *model.User) *model.AuditLog {
		return linkLog(facts, user, provider, id)
	})
	if err != nil {
		return nil, err
	}
	if user != nil {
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
		if err := s.Users.LinkOIDC(ctx, existing.ID, provider, id.Issuer, id.Subject, func(uuid.UUID) *model.AuditLog {
			return linkLog(facts, existing, provider, id)
		}); err != nil {
			if errors.Is(err, repository.ErrIdentityLinked) {
				return deny(OIDCDenyIdentityConflict, existing.ID)
			}
			return nil, err
		}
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
	if err := s.Users.Create(ctx, created, func(created *model.User) *model.AuditLog {
		return NewAuditLog(facts, AuditEntry{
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
	}); err != nil {
		if errors.Is(err, repository.ErrEmailNotAllowed) {
			return deny(OIDCDenyDomainNotAllowed, uuid.Nil)
		}
		return nil, err
	}

	if pending {
		if s.Mail != nil {
			s.Mail.SendApprovalRequest(created.ID)
		}
		return nil, &OIDCDeniedError{Reason: OIDCDenyPendingApproval}
	}
	return created, nil
}

func linkLog(facts model.RequestFacts, user *model.User, provider string, id auth.Identity) *model.AuditLog {
	return NewAuditLog(facts, AuditEntry{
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
