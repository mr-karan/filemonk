package database

import (
	"embed"
	"errors"
	"fmt"
	"log/slog"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// RunMigrations reports whether the embedded schema changed so operators can
// verify that a release's schema changes took effect.
func RunMigrations(logger *slog.Logger, databaseURL string) error {
	if logger == nil {
		logger = slog.Default()
	}

	source, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("failed to create migration source: %w", err)
	}

	m, err := migrate.NewWithSourceInstance("iofs", source, databaseURL)
	if err != nil {
		return fmt.Errorf("failed to create migrate instance: %w", err)
	}
	defer func() { _, _ = m.Close() }()

	// golang-migrate reports ErrNilVersion for a fresh database.
	before, beforeDirty, err := m.Version()
	if err != nil && !errors.Is(err, migrate.ErrNilVersion) {
		return fmt.Errorf("failed to read current migration version: %w", err)
	}
	from := slog.Uint64("from", uint64(before))
	if errors.Is(err, migrate.ErrNilVersion) {
		from = slog.String("from", "empty")
	}

	// golang-migrate cannot tell how far a failed migration got. A dirty
	// schema needs manual repair.
	if beforeDirty {
		logger.Error("database schema is dirty and needs manual repair", "version", before)
		return fmt.Errorf("database is in dirty state at version %d", before)
	}

	upErr := m.Up()
	if upErr != nil && !errors.Is(upErr, migrate.ErrNoChange) {
		logger.Error("database migration failed", from, "error", upErr)
		return fmt.Errorf("failed to run migrations: %w", upErr)
	}

	version, dirty, err := m.Version()
	if err != nil && !errors.Is(err, migrate.ErrNilVersion) {
		return fmt.Errorf("failed to get migration version: %w", err)
	}

	if dirty {
		logger.Error("database left dirty by migration", "version", version)
		return fmt.Errorf("database is in dirty state at version %d", version)
	}

	if errors.Is(upErr, migrate.ErrNoChange) {
		logger.Info("database schema already current", "version", version)
		return nil
	}

	logger.Info("applied database migrations", from, "to", version)
	return nil
}
