package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/repository"
)

func TestMigrationsReportWhatTheyDid(t *testing.T) {
	connStr := freshDatabase(t)

	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// The first run applies the baseline to an empty database.
	if err := database.RunMigrations(logger, connStr); err != nil {
		t.Fatalf("first migration run failed: %v", err)
	}

	first := findLog(t, logs.String(), "applied database migrations")
	if first["from"] != "empty" {
		t.Errorf(`first run reported from=%v, want "empty"`, first["from"])
	}
	conn, err := pgx.Connect(t.Context(), connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var version int
	var dirty bool
	if err := conn.QueryRow(t.Context(), "SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty); err != nil {
		t.Fatal(err)
	}
	if version <= 0 || dirty {
		t.Fatalf("migrated schema version = %d, dirty = %v", version, dirty)
	}
	if first["to"] != float64(version) {
		t.Errorf("first run reported to=%v, want applied version %d", first["to"], version)
	}

	// The second run reports that the schema is current.
	logs.Reset()
	if err := database.RunMigrations(logger, connStr); err != nil {
		t.Fatalf("second migration run failed: %v", err)
	}

	second := findLog(t, logs.String(), "database schema already current")
	if second["version"] != float64(version) {
		t.Errorf("second run reported version=%v, want applied version %d", second["version"], version)
	}

	if strings.Contains(logs.String(), "applied database migrations") {
		t.Error("the second run claimed to have applied migrations")
	}
}

// findLog returns the first structured record with the given message.
func findLog(t *testing.T, output, msg string) map[string]any {
	t.Helper()

	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			continue
		}
		if record["msg"] == msg {
			return record
		}
	}

	t.Fatalf("no log line said %q. Output was:\n%s", msg, output)
	return nil
}

// freshDatabase creates an empty database for this test and drops it after.
func freshDatabase(t *testing.T) string {
	t.Helper()

	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://filemonk:devpassword@localhost:5432/filemonk_test?sslmode=disable"
	}

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("failed to parse the test database URL: %v", err)
	}

	name := "filemonk_migrate_" + strings.ReplaceAll(repository.NewUUID().String(), "-", "")[:24]

	admin := *u
	admin.Path = "/postgres"

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin.String())
	if err != nil {
		t.Fatalf("no database available for the migration reporting test: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %q", name)); err != nil {
		t.Fatalf("failed to create the scratch database: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		c, err := pgx.Connect(cleanupCtx, admin.String())
		if err != nil {
			return
		}
		defer func() { _ = c.Close(cleanupCtx) }()
		_, _ = c.Exec(cleanupCtx, fmt.Sprintf("DROP DATABASE IF EXISTS %q WITH (FORCE)", name))
	})

	fresh := *u
	fresh.Path = "/" + name
	return fresh.String()
}

func TestPersonalWorkspaceDowngradeRefusesWithoutHistory(t *testing.T) {
	connStr := freshDatabase(t)
	if err := database.RunMigrations(slog.New(slog.DiscardHandler), connStr); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(t.Context(), connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	// Seed a workspace without a history record to exercise the project guard.
	if _, err := conn.Exec(t.Context(), `
		WITH owner AS (
			INSERT INTO users (email, name) VALUES ('workspace@example.test', 'Owner')
			RETURNING id
		)
		INSERT INTO projects (name, slug, owner_id, personal_owner_id)
		SELECT 'My files', 'my-files~' || id::text, id, id FROM owner`); err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("../database/migrations/000004_personal_workspaces.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(t.Context(), string(down))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Message != "cannot downgrade after using personal workspaces or account deactivation" {
		t.Fatalf("downgrade returned %v, want the personal workspace guard error", err)
	}
}
