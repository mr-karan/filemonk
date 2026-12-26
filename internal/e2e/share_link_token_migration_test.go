package e2e

import (
	"context"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/repository"
)

func TestShareLinkTokenMigration(t *testing.T) {
	connStr := freshDatabase(t)
	migrations, err := migrate.New("file://../database/migrations", connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = migrations.Close() }()
	if err := migrations.Migrate(7); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	const token = "Zm9v_LWJhcg-existing-link-token-0123456789A"
	if _, err := conn.Exec(ctx, `
		INSERT INTO users (email, name) VALUES ('owner@example.test', 'Owner');
		INSERT INTO projects (name, slug, owner_id) SELECT 'Project', 'project', id FROM users;
		INSERT INTO folders (project_id, name, path, created_by) SELECT id, 'root', '/', owner_id FROM projects;
		INSERT INTO share_links (token, resource_type, resource_id, created_by, project_id)
		SELECT '`+token+`', 'folder', id, created_by, project_id FROM folders;
	`); err != nil {
		t.Fatal(err)
	}

	if err := migrations.Migrate(8); err != nil {
		t.Fatal(err)
	}
	var stored string
	var active bool
	if err := conn.QueryRow(ctx, "SELECT token_hash, is_active FROM share_links").Scan(&stored, &active); err != nil {
		t.Fatal(err)
	}
	if stored != repository.HashToken(token) || !active {
		t.Errorf("after the upgrade the link is %q, active %t; want the hash the server looks up, active", stored, active)
	}

	if err := migrations.Migrate(7); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, "SELECT is_active FROM share_links").Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active {
		t.Error("the downgrade left a link active, so its stored hash would open it")
	}
}
