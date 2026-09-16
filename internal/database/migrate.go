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

// RunMigrations brings the schema up to the version embedded in this binary.
//
// It says what it did, which is the point. A migration that applies and one
// that was already applied used to look identical from outside — both silent —
// so the only way to tell whether a deploy had actually changed the schema was
// to query schema_migrations by hand. After a release that depends on a
// migration, "the new binary is serving" and "the new behaviour is live" are
// different claims, and the logs could not tell them apart.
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

	// Read before as well as after, so the log says what moved rather than only
	// where it landed. A fresh database has no version at all, which is not an
	// error and is reported as such.
	before, beforeDirty, err := m.Version()
	if err != nil && !errors.Is(err, migrate.ErrNilVersion) {
		return fmt.Errorf("failed to read current migration version: %w", err)
	}
	from := slog.Uint64("from", uint64(before))
	if errors.Is(err, migrate.ErrNilVersion) {
		from = slog.String("from", "empty")
	}

	// A database left dirty by an earlier failure is refused here rather than
	// migrated over. Loud, because it needs a person: golang-migrate cannot
	// know how far the failed statement got.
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
