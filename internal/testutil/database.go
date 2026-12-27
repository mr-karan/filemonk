package testutil

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
)

const (
	defaultDatabaseURL = "postgres://filemonk:devpassword@localhost:5432/filemonk_test?sslmode=disable"

	// maxDatabases caps how many test databases one process uses at a time, so
	// parallel tests stay well inside PostgreSQL's default 100 connections.
	maxDatabases = 8

	// databaseLockKey is the first advisory lock key; database n uses key+n.
	databaseLockKey = 918273
)

// databases hands out one database per running test. The databases are named
// after the configured one with a number appended and are kept between runs, so
// only the first run pays for the migrations.
//
// A session advisory lock on the server's postgres database claims each number
// for this process. Other packages' test binaries, and other checkouts testing
// against the same server, get different numbers. PostgreSQL releases the
// locks when the process ends, however it ends.
var databases struct {
	slots chan struct{}

	mu    sync.Mutex
	locks *pgx.Conn
	next  int
	free  []string
}

func init() { databases.slots = make(chan struct{}, maxDatabases) }

// RequireDatabase skips the test when nobody configured a database and none
// answers at the default address. On CI the test goes on, and fails without one.
func RequireDatabase(t *testing.T) {
	t.Helper()
	if os.Getenv("CI") != "" || os.Getenv("TEST_DATABASE_URL") != "" {
		return
	}
	if err := defaultDatabaseError(); err != nil {
		t.Skipf("no test database: run 'just db-up' or set TEST_DATABASE_URL (%v)", err)
	}
}

var defaultDatabaseError = sync.OnceValue(func() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	base, err := url.Parse(defaultDatabaseURL)
	if err != nil {
		return err
	}
	conn, err := connectServer(ctx, base)
	if err != nil {
		return err
	}
	return conn.Close(ctx)
})

// connectServer connects to the server's own database, which exists even
// after docker compose down -v removed the configured one.
func connectServer(ctx context.Context, base *url.URL) (*pgx.Conn, error) {
	server := *base
	server.Path = "/postgres"
	return pgx.Connect(ctx, server.String())
}

func baseDatabaseURL() string {
	if connStr := os.Getenv("TEST_DATABASE_URL"); connStr != "" {
		return connStr
	}
	return defaultDatabaseURL
}

// acquireDatabase returns the URL of a migrated database that no other test
// uses until this one finishes. The caller empties it.
func acquireDatabase(t *testing.T) string {
	t.Helper()
	databases.slots <- struct{}{}
	t.Cleanup(func() { <-databases.slots })

	databases.mu.Lock()
	defer databases.mu.Unlock()
	var connStr string
	if n := len(databases.free); n > 0 {
		connStr, databases.free = databases.free[n-1], databases.free[:n-1]
	} else {
		var err error
		if connStr, err = claimDatabase(context.Background()); err != nil {
			t.Fatalf("Failed to prepare a test database: %v", err)
		}
	}
	t.Cleanup(func() {
		databases.mu.Lock()
		defer databases.mu.Unlock()
		databases.free = append(databases.free, connStr)
	})
	return connStr
}

// claimDatabase locks the next unclaimed number, then creates and migrates its
// database if needed. The caller holds databases.mu.
func claimDatabase(ctx context.Context) (string, error) {
	base, err := url.Parse(baseDatabaseURL())
	if err != nil {
		return "", fmt.Errorf("parse the test database URL: %w", err)
	}
	baseName := strings.TrimPrefix(base.Path, "/")
	if baseName == "" {
		return "", fmt.Errorf("the test database URL has no database name")
	}

	if databases.locks == nil {
		if databases.locks, err = connectServer(ctx, base); err != nil {
			return "", err
		}
	}

	for claimed := false; !claimed; {
		databases.next++
		if err := databases.locks.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`,
			databaseLockKey+databases.next).Scan(&claimed); err != nil {
			return "", fmt.Errorf("lock test database %d: %w", databases.next, err)
		}
	}

	name := fmt.Sprintf("%s_%d", baseName, databases.next)
	identifier := pgx.Identifier{name}.Sanitize()
	var exists bool
	if err := databases.locks.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists); err != nil {
		return "", err
	}
	if !exists {
		if _, err := databases.locks.Exec(ctx, `CREATE DATABASE `+identifier); err != nil {
			return "", fmt.Errorf("create %s: %w", name, err)
		}
		// The data is disposable, so commits need not wait for the disk.
		if _, err := databases.locks.Exec(ctx, `ALTER DATABASE `+identifier+` SET synchronous_commit = off`); err != nil {
			return "", err
		}
	}

	connStr := *base
	connStr.Path = "/" + name
	if err := database.RunMigrations(slog.New(slog.DiscardHandler), connStr.String()); err != nil {
		return "", fmt.Errorf("migrate %s: %w", name, err)
	}
	return connStr.String(), nil
}
