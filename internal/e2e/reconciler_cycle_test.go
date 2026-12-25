package e2e

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestReconcilerGivesReplacedContentAGracePeriod(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()

	owner := env.CreateUser("recent-content@test.com", "Owner", true)
	project := env.CreateProject(owner, "Recent content", "recent-content")
	root := env.GetRootFolder(project)
	missing := env.CreateFile(root, owner, "missing.txt", []byte("original"))
	corrupt := env.CreateFile(root, owner, "corrupt.txt", []byte("original"))

	backend := env.StorageManager.GetDefaultBackend()
	if err := backend.Delete(ctx, missing.StorageKey); err != nil {
		t.Fatal(err)
	}
	if err := backend.Put(ctx, corrupt.StorageKey, strings.NewReader("replaced"), 8, "text/plain"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE files SET created_at = NOW() - INTERVAL '1 hour' WHERE folder_id = $1`, root.ID,
	); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	job := jobs.NewReconcilerJob(repository.NewJobRepository(env.DB.Pool), env.StorageManager, logger)
	if got, err := job.Run(ctx); err != nil || got != 0 {
		t.Errorf("fresh replacements produced %d findings, want 0 (err=%v)", got, err)
	}

	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE files SET content_created_at = created_at WHERE folder_id = $1`, root.ID,
	); err != nil {
		t.Fatal(err)
	}
	if got, err := job.Run(ctx); err != nil || got != 2 {
		t.Errorf("aged replacements produced %d findings, want 2 (err=%v)", got, err)
	}
	for message, fileID := range map[string]string{
		"file row has no object in storage":                         missing.ID.String(),
		"stored bytes do not match the checksum recorded at upload": corrupt.ID.String(),
	} {
		finding := findLog(t, logs.String(), message)
		if finding["file_id"] != fileID || finding["project_id"] != project.ID.String() {
			t.Errorf("%s: incorrect file or project ID", message)
		}
		for _, field := range []string{"name", "storage_key", "recorded", "actual"} {
			if _, ok := finding[field]; ok {
				t.Errorf("%s: unexpected %s in log", message, field)
			}
		}
	}
}

func TestReconcilerMetricsSurviveCleanBatches(t *testing.T) {
	testutil.Serial(t) // reads process-wide metrics
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()

	owner := env.CreateUser("reconcile-cycle@test.com", "Owner", true)
	project := env.CreateProject(owner, "Cycles", "reconcile-cycle")
	root := env.GetRootFolder(project)
	missing := env.CreateFile(root, owner, "missing.txt", []byte("original"))
	corrupt := env.CreateFile(root, owner, "corrupt.txt", []byte("original"))
	healthy := env.CreateFile(root, owner, "healthy.txt", []byte("healthy"))

	backend := env.StorageManager.GetDefaultBackend()
	if err := backend.Delete(ctx, missing.StorageKey); err != nil {
		t.Fatal(err)
	}
	if err := backend.Put(ctx, corrupt.StorageKey, strings.NewReader("replaced"), 8, "text/plain"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(ctx, `
		UPDATE files SET created_at = NOW() - INTERVAL '2 hours', content_created_at = NOW() - INTERVAL '2 hours'
		WHERE folder_id = $1`, root.ID,
	); err != nil {
		t.Fatal(err)
	}
	// The first batch finds both problems. The remaining rows point at the same healthy bytes.
	if _, err := env.DB.Pool.Exec(ctx, `
		INSERT INTO files (folder_id, uploaded_by, name, storage_key, size_bytes, checksum_sha256, created_at, content_created_at)
		SELECT f.folder_id, f.uploaded_by, 'healthy-' || n, f.storage_key, f.size_bytes,
		       CASE WHEN n <= $3::integer THEN f.checksum_sha256 ELSE '' END,
		       NOW() - INTERVAL '1 hour', NOW() - INTERVAL '1 hour'
		FROM files f CROSS JOIN generate_series(1, $2::integer) n WHERE f.id = $1`,
		healthy.ID, jobs.ReconcilerBatchSize, jobs.ReconcilerVerifyBatch-2,
	); err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.DiscardHandler)
	run := func(want int) {
		t.Helper()
		job := jobs.NewReconcilerJob(repository.NewJobRepository(env.DB.Pool), env.StorageManager, logger)
		if got, err := job.Run(ctx); err != nil || got != want {
			t.Fatalf("reconciler produced %d findings, want %d (err=%v)", got, want, err)
		}
	}
	checkMetrics := func(want float64) {
		t.Helper()
		if got := metrics.ReconcilerMissingObjects.Get(); got != want {
			t.Errorf("missing-object gauge = %v, want %v", got, want)
		}
		if got := metrics.ReconcilerChecksumMismatches.Get(); got != want {
			t.Errorf("checksum mismatch gauge = %v, want %v", got, want)
		}
	}

	run(2)
	checkMetrics(1)
	run(0)
	checkMetrics(1)

	for _, key := range []string{missing.StorageKey, corrupt.StorageKey} {
		if err := backend.Put(ctx, key, strings.NewReader("original"), 8, "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	run(0)
	run(0)
	checkMetrics(0)
}
