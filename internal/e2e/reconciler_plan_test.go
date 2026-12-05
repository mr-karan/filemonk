package e2e

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type reconciliationQueryTracer struct {
	queries []pgx.TraceQueryStartData
}

func (t *reconciliationQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: ListFilesFor") && strings.Contains(data.SQL, "Reconciliation :many") {
		data.Args = slices.Clone(data.Args)
		t.queries = append(t.queries, data)
	}
	return ctx
}

func (*reconciliationQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestReconcilerSeeksFromSavedCursor(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()

	owner := env.CreateUser("reconcile-plan@test.com", "Owner", true)
	project := env.CreateProject(owner, "Plan", "reconcile-plan")
	root := env.GetRootFolder(project)
	if _, err := env.DB.Pool.Exec(ctx, `
		INSERT INTO files (folder_id, name, storage_key, size_bytes, checksum_sha256, uploaded_by, created_at, content_created_at)
		SELECT $1, 'plan-' || n, 'current-' || n, 16, repeat('0', 64), $2,
		       TIMESTAMPTZ '2025-01-01T00:00:00Z' + n * INTERVAL '1 second',
		       TIMESTAMPTZ '2025-01-01T00:00:00Z' + n * INTERVAL '1 second'
		FROM generate_series(1, 120000) n`, root.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(ctx, `
		INSERT INTO file_revisions (id, file_id, project_id, revision_number, name, storage_key, storage_backend,
		                            size_bytes, mime_type, checksum_sha256, uploaded_by, created_at)
		SELECT gen_random_uuid(), id, $1, 1, name, 'revision-' || name, 'local',
		       size_bytes, mime_type, checksum_sha256, uploaded_by, created_at - INTERVAL '500 milliseconds'
		FROM files WHERE folder_id = $2`, project.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(ctx, `
		ANALYZE files;
		ANALYZE file_revisions;
		ANALYZE folders;
		ANALYZE projects;
		INSERT INTO reconciliation_cursors (name, last_created_at, last_id)
		SELECT name, TIMESTAMPTZ '2025-01-02T06:33:20Z', '00000000-0000-0000-0000-000000000000'
		FROM (VALUES ('missing_objects'), ('checksum')) AS cursors(name)
		ON CONFLICT (name) DO UPDATE SET last_created_at = EXCLUDED.last_created_at, last_id = EXCLUDED.last_id`); err != nil {
		t.Fatal(err)
	}

	tracer := &reconciliationQueryTracer{}
	config := env.DB.Pool.Config()
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	job := jobs.NewReconcilerJob(repository.NewJobRepository(pool), storage.NewManager("local"), slog.New(slog.DiscardHandler))
	if _, err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(tracer.queries) != 2 {
		t.Fatalf("captured %d reconciliation queries, want 2", len(tracer.queries))
	}
	for _, query := range tracer.queries {
		rows, err := env.DB.Pool.Query(ctx, "EXPLAIN (COSTS OFF) "+query.SQL, query.Args...)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}

		seeks := 0
		fullScan := false
		for _, line := range plan {
			if strings.Contains(line, "Index Cond:") && strings.Contains(line, "ROW(") {
				seeks++
			}
			if strings.Contains(line, "Seq Scan on files ") {
				fullScan = true
			}
		}
		if seeks != 2 || fullScan {
			t.Errorf("%s has %d cursor index seeks and full file scan=%v, want 2 seeks and no full file scan\n%s",
				strings.SplitN(query.SQL, "\n", 2)[0], seeks, fullScan, strings.Join(plan, "\n"))
		}
	}
}
