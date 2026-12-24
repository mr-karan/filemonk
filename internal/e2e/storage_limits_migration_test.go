package e2e

import (
	"context"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5"
)

func TestStorageLimitsMigrationRoundTrip(t *testing.T) {
	connStr := freshDatabase(t)
	migrations, err := migrate.New("file://../database/migrations", connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = migrations.Close() }()
	if err := migrations.Migrate(4); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, `
		INSERT INTO users (email, name) VALUES ('creator@example.test', 'Creator'), ('editor@example.test', 'Editor');
		INSERT INTO projects (name, slug, owner_id)
		SELECT 'Project', 'project', id FROM users WHERE name = 'Creator';
		INSERT INTO folders (project_id, name, path, created_by)
		SELECT id, 'root', '/', owner_id FROM projects;
		INSERT INTO files (folder_id, name, storage_key, size_bytes, uploaded_by, revision_number)
		SELECT folders.id, 'versioned.txt', 'current', 7, users.id, 2
		FROM folders CROSS JOIN users WHERE users.name = 'Editor';
		INSERT INTO file_revisions (
			id, file_id, project_id, revision_number, name, storage_key,
			storage_backend, size_bytes, mime_type, checksum_sha256, uploaded_by, created_at
		)
		SELECT gen_random_uuid(), f.id, fo.project_id, 1, f.name, 'previous',
			'local', 3, f.mime_type, f.checksum_sha256, fo.created_by, now()
		FROM files f JOIN folders fo ON fo.id = f.folder_id;
	`); err != nil {
		t.Fatal(err)
	}
	check := func(query string, want int64) {
		t.Helper()
		var got int64
		if err := conn.QueryRow(ctx, query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, %v; want %d", query, got, err, want)
		}
	}
	checkColumns := func(want int64) {
		t.Helper()
		check(`SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public'
			AND ((table_name, column_name) IN (('projects', 'default_ttl_days'), ('users', 'storage_quota_bytes'),
			    ('users', 'personal_quota_bytes'), ('incomplete_uploads', 'quota_reserved_bytes'),
			    ('pending_object_deletions', 'quota_user_id'), ('pending_object_deletions', 'quota_reserved_bytes')))`, want)
	}

	if err := migrations.Up(); err != nil {
		t.Fatal(err)
	}
	checkColumns(6)
	check("SELECT user_storage_used(id) FROM users WHERE name = 'Creator'", 3)
	check("SELECT user_storage_used(id) FROM users WHERE name = 'Editor'", 7)
	check("SELECT user_storage_quota(id) FROM users WHERE name = 'Creator'", 0)

	if err := migrations.Migrate(4); err != nil {
		t.Fatal(err)
	}
	checkColumns(0)
	check("SELECT count(*) FROM files WHERE name = 'versioned.txt'", 1)
	check("SELECT count(*) FROM file_revisions", 1)
	check("SELECT count(*) FROM projects p CROSS JOIN LATERAL project_limits(p.id)", 1)
	if err := migrations.Up(); err != nil {
		t.Fatal(err)
	}
	checkColumns(6)
	check("SELECT user_storage_used(id) FROM users WHERE name = 'Creator'", 3)
}
