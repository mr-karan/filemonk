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

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/source/file"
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

func TestPersonalWorkspaceUpgradeExpiresJoinedAccountInvites(t *testing.T) {
	connStr := freshDatabase(t)
	m, err := migrate.New("file://../database/migrations", connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Migrate(3); err != nil {
		t.Fatal(err)
	}

	db, err := repository.NewDB(t.Context(), connStr, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Pool.Exec(t.Context(), `
		INSERT INTO users (email, name, password_hash, oidc_provider, oidc_subject, last_sign_in_at)
		VALUES ('password@example.test', 'Password', 'existing-hash', NULL, NULL, NULL),
		       ('oidc@example.test', 'OIDC', '', 'sso', 'oidc-subject', NULL),
		       ('unlinked@example.test', 'Unlinked', '', NULL, NULL, NOW()),
		       ('pending@example.test', 'Pending', '', NULL, NULL, NULL),
		       ('reset@example.test', 'Reset', 'existing-hash', NULL, NULL, NULL)
	`); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		account string
		purpose repository.TokenPurpose
		wantErr error
	}{
		{"password", repository.PurposeInvite, repository.ErrInviteNotRedeemable},
		{"oidc", repository.PurposeInvite, repository.ErrInviteNotRedeemable},
		{"unlinked", repository.PurposeInvite, repository.ErrInviteNotRedeemable},
		{"pending", repository.PurposeInvite, nil},
		{"reset", repository.PurposePasswordReset, nil},
	}
	for _, tc := range cases {
		token := tc.account + "-" + string(tc.purpose)
		if _, err := db.Pool.Exec(t.Context(), `
			INSERT INTO user_invites (user_id, token_hash, expires_at, purpose)
			VALUES ((SELECT id FROM users WHERE email = $1), $2, NOW() + INTERVAL '1 hour', $3)
		`, tc.account+"@example.test", repository.HashToken(token), tc.purpose); err != nil {
			t.Fatal(err)
		}
	}

	if err := database.RunMigrations(slog.New(slog.DiscardHandler), connStr); err != nil {
		t.Fatal(err)
	}

	users := repository.NewUserRepository(db, nil)
	for _, tc := range cases {
		token := tc.account + "-" + string(tc.purpose)
		t.Run(token, func(t *testing.T) {
			user, purpose, err := users.RedeemInvite(t.Context(), token, "replacement-hash", nil, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("redeeming token after upgrade returned %v, want %v", err, tc.wantErr)
			}
			if err == nil && (user == nil || user.Email != tc.account+"@example.test" || purpose != tc.purpose) {
				t.Fatalf("redeeming token returned user %v and purpose %q", user, purpose)
			}
		})
	}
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
