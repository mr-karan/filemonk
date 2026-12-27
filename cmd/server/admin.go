package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// createAdmin creates or updates a password account, optionally an
// administrator.
//
// A fresh install needs this command because there is no registration
// endpoint and every user-creation API requires an administrator.
//
// The password is read from the environment rather than a flag so it does not
// land in shell history or in the output of ps.
func createAdmin(logger *slog.Logger, email, name string, isAdmin bool) error {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return errors.New("-create-admin requires an email address")
	}

	password := os.Getenv(config.AdminPasswordEnv)
	if password == "" {
		return fmt.Errorf("set %s to the password for %s", config.AdminPasswordEnv, email)
	}
	if len(password) < auth.MinPasswordLength {
		return fmt.Errorf("%s must be at least %d characters", config.AdminPasswordEnv, auth.MinPasswordLength)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	ctx := context.Background()

	db, err := app.OpenDatabase(ctx, cfg.Database, logger)
	if err != nil {
		return err
	}
	defer db.Close()

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}

	users := repository.NewUserRepository(db, nil)

	if name == "" {
		name = email
	}

	// Idempotent on purpose: re-running this to reset a locked-out admin's
	// password is the other reason to reach for it.
	existing, err := users.GetByEmail(ctx, email)
	if err != nil {
		return fmt.Errorf("failed to look up user: %w", err)
	}

	if existing != nil {
		passwordHash := string(hash)
		if _, err := users.Update(ctx, existing.ID, repository.UserChanges{PasswordHash: &passwordHash, IsAdmin: &isAdmin}, commandPasswordEvent, commandAdminRightsEvent); err != nil {
			return fmt.Errorf("failed to update user: %w", err)
		}

		logger.Info("updated existing user", "email", email, "admin", isAdmin)
		return nil
	}

	user := &model.User{
		Email:        email,
		Name:         name,
		PasswordHash: string(hash),
		IsAdmin:      isAdmin,
	}
	// Bootstrap, so the domain allowlist does not apply. An instance whose
	// allowlist is wrong — or that has not set one yet — must still be
	// recoverable from the command line, and the operator running this already
	// has the database.
	logger.Info("creating account from the command line, bypassing the email domain allowlist",
		"email", email)
	if err := users.CreateBootstrap(ctx, user, commandCreateEvent); err != nil {
		return fmt.Errorf("failed to create user: %w", err)
	}

	// The first account provides the creator for the Everyone group.
	created, err := repository.NewGroupRepository(db).EnsureEveryoneGroup(ctx, user.ID)
	if err != nil {
		logger.Warn("could not ensure the Everyone group", "error", err)
	} else if created {
		logger.Info("created the Everyone group")
	}

	logger.Info("created user", "email", email, "id", user.ID, "admin", isAdmin)
	return nil
}

func commandCreateEvent(user *model.User) *model.AuditLog {
	return commandEvent(model.AuditUserCreate, user, model.JSONB{"name": user.Name, "email": user.Email, "is_admin": user.IsAdmin})
}

func commandPasswordEvent(update repository.UserUpdate) *model.AuditLog {
	return commandEvent(model.AuditUserPasswordChange, update.After, model.JSONB{"name": update.After.Name, "email": update.After.Email})
}

func commandAdminRightsEvent(update repository.UserUpdate) *model.AuditLog {
	user := update.After
	if update.Before.IsAdmin == user.IsAdmin {
		return nil
	}
	action := model.AuditUserAdminRevoke
	if user.IsAdmin {
		action = model.AuditUserAdminGrant
	}
	return commandEvent(action, user, model.JSONB{"name": user.Name, "email": user.Email})
}

// commandEvent has no person to name, so it names the command line.
func commandEvent(action model.AuditAction, user *model.User, metadata model.JSONB) *model.AuditLog {
	return service.NewAuditLog(model.RequestFacts{ActorLabel: "Command line"}, service.AuditEntry{
		Action: action, ResourceType: "user", ResourceID: user.ID, Metadata: metadata,
	})
}
