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
)

// createAdmin creates or updates a password account, optionally an
// administrator.
//
// A fresh install has no users and no way to sign in: there is no registration
// endpoint, by design, and every user-creation API needs an authenticated
// admin to call it. Without this, standing up FileMonk — in production or on a
// developer's machine — meant hand-writing a bcrypt hash into a SQL INSERT.
//
// The password is read from the environment rather than a flag so it does not
// land in shell history or in the output of ps.
func createAdmin(logger *slog.Logger, email, name string, isAdmin bool) error {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return errors.New("-create-admin requires an email address")
	}

	password := os.Getenv(adminPasswordEnv)
	if password == "" {
		return fmt.Errorf("set %s to the password for %s", adminPasswordEnv, email)
	}
	if len(password) < auth.MinPasswordLength {
		return fmt.Errorf("%s must be at least %d characters", adminPasswordEnv, auth.MinPasswordLength)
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
		// Two calls, because Update does not write password_hash: it is the
		// profile path, and a zero value slipping through there would lock a
		// user out. Setting the password through Update alone reported success
		// and changed nothing, which is worse than failing.
		if err := users.SetPassword(ctx, existing.ID, string(hash)); err != nil {
			return fmt.Errorf("failed to set password: %w", err)
		}

		existing.IsAdmin = isAdmin
		if err := users.Update(ctx, existing); err != nil {
			return fmt.Errorf("failed to update user: %w", err)
		}

		// Never log the password itself, and say plainly that it changed.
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
	if err := users.CreateBootstrap(ctx, user); err != nil {
		return fmt.Errorf("failed to create user: %w", err)
	}

	// The Everyone group is created by the migration from the users that
	// existed at the time. A fresh install has none — groups.created_by is NOT
	// NULL and there is nobody to attribute it to — so the very first account
	// has to create it, or an instance starts with no team at all and the
	// ownership model has nowhere to begin.
	created, err := repository.NewGroupRepository(db).EnsureEveryoneGroup(ctx, user.ID)
	if err != nil {
		logger.Warn("could not ensure the Everyone group", "error", err)
	} else if created {
		logger.Info("created the Everyone group")
	}

	logger.Info("created user", "email", email, "id", user.ID, "admin", isAdmin)
	return nil
}

// adminPasswordEnv is where -create-admin reads the password from.
const adminPasswordEnv = "FILEMONK_ADMIN_PASSWORD"
