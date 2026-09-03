package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/jackc/pgx/v5"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/database"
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
	if len(password) < 8 {
		return fmt.Errorf("%s must be at least 8 characters", adminPasswordEnv)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	ctx := context.Background()

	// This path bypasses normal startup, so it has to migrate for itself. It
	// did not, which made it useless for the one job it exists for: on a fresh
	// install there is no users table yet, so creating the first administrator
	// failed with "relation \"users\" does not exist" — and in the compose
	// stack the server waits on this step, so nothing came up at all.
	if cfg.Database.AutoMigrate {
		if err := database.RunMigrations(cfg.Database.URL); err != nil {
			return fmt.Errorf("failed to run migrations: %w", err)
		}
	}

	db, err := repository.NewDB(ctx, cfg.Database.URL, cfg.Database.MaxConns)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	defer db.Close()

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}

	users := repository.NewUserRepository(db)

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
	if err := ensureEveryoneGroup(ctx, db, user.ID, logger); err != nil {
		logger.Warn("could not ensure the Everyone group", "error", err)
	}

	logger.Info("created user", "email", email, "id", user.ID, "admin", isAdmin)
	return nil
}

// adminPasswordEnv is where -create-admin reads the password from.
const adminPasswordEnv = "FILEMONK_ADMIN_PASSWORD"

// ensureEveryoneGroup creates the default team if it is missing and puts every
// account in it. Idempotent: re-running -create-admin must not duplicate it.
func ensureEveryoneGroup(ctx context.Context, db *repository.DB, createdBy uuid.UUID, logger *slog.Logger) error {
	var id uuid.UUID
	err := db.Pool.QueryRow(ctx, `SELECT id FROM groups WHERE name = 'Everyone'`).Scan(&id)

	if errors.Is(err, pgx.ErrNoRows) {
		if err := db.Pool.QueryRow(ctx, `
			INSERT INTO groups (name, description, created_by)
			VALUES ('Everyone', 'Everybody with an account on this instance.', $1)
			RETURNING id`, createdBy).Scan(&id); err != nil {
			return fmt.Errorf("failed to create the Everyone group: %w", err)
		}
		logger.Info("created the Everyone group")
	} else if err != nil {
		return fmt.Errorf("failed to look up the Everyone group: %w", err)
	}

	// Membership is topped up rather than replaced, so an administrator who has
	// deliberately removed someone does not get them back on the next run.
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO group_members (group_id, user_id)
		SELECT $1, u.id FROM users u
		WHERE u.is_service_account = FALSE
		ON CONFLICT DO NOTHING`, id); err != nil {
		return fmt.Errorf("failed to add users to the Everyone group: %w", err)
	}

	return nil
}
