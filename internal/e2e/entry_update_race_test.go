package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// Run a real request against the tree before a concurrent transaction commits.
// Wait for the actual lock dependency so the race does not depend on timing.
func requestDuringEntryMutation(t *testing.T, env *testutil.TestEnv, projectID uuid.UUID, request func() *httptest.ResponseRecorder, change func(pgx.Tx)) *httptest.ResponseRecorder {
	t.Helper()
	return requestDuringTransaction(t, env, func(tx pgx.Tx) {
		if err := repository.LockProjectMutation(t.Context(), tx, projectID); err != nil {
			t.Fatal(err)
		}
	}, request, change)
}

// requestDuringTransaction sends the request while another transaction holds a
// lock, and lets that transaction change something once the request waits for it.
func requestDuringTransaction(t *testing.T, env *testutil.TestEnv, lock func(pgx.Tx), request func() *httptest.ResponseRecorder, change func(pgx.Tx)) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := env.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	lock(tx)
	pid := backendPID(t, tx)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- request() }()

	for {
		select {
		case response := <-done:
			t.Fatalf("request finished before the concurrent mutation: %d %s", response.Code, response.Body)
		default:
		}
		var waiting bool
		if err := env.DB.Pool.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))",
			pid).Scan(&waiting); err != nil {
			t.Fatalf("wait for request to reach the lock: %v", err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	change(tx)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-done:
		return response
	case <-ctx.Done():
		t.Fatal("request did not finish after lock release")
		return nil
	}
}

func TestEntryUpdatesPreserveConcurrentChanges(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()
	owner := env.CreateUser("entry-updates@test.com", "Owner", true)
	project := env.CreateProject(owner, "Entry updates", "entry-updates")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	api := "/api/v1/projects/" + project.Slug

	t.Run("file move refuses a trashed destination", func(t *testing.T) {
		file := env.CreateFile(root, owner, "move.txt", []byte("content"))
		dest := env.CreateFolder(project, owner, "dest", &root.ID)
		response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
			return env.Request(http.MethodPatch, api+"/files/"+file.ID.String()+"/move", map[string]any{"folder_id": dest.ID}, token)
		}, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, "UPDATE folders SET deleted_at = statement_timestamp() WHERE id = $1", dest.ID); err != nil {
				t.Fatal(err)
			}
		})
		if response.Code != http.StatusBadRequest {
			t.Errorf("move into concurrently trashed folder returned %d, want 400", response.Code)
		}
		current, err := env.Tree.GetProjectFile(ctx, file.ID, project.ID)
		if err != nil || current == nil || current.FolderID != root.ID {
			t.Fatalf("rejected move did not preserve the source: %+v, %v", current, err)
		}
	})

	t.Run("file metadata preserves name and expiry", func(t *testing.T) {
		file := env.CreateFile(root, owner, "metadata.txt", []byte("content"))
		expiry := time.Now().Add(time.Hour).Truncate(time.Second)
		response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
			return env.Request(http.MethodPatch, api+"/files/"+file.ID.String()+"/metadata", map[string]any{"metadata": map[string]any{"updated": true}}, token)
		}, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, "UPDATE files SET name = 'current.txt', expires_at = $1 WHERE id = $2", expiry, file.ID); err != nil {
				t.Fatal(err)
			}
		})
		if response.Code != http.StatusOK {
			t.Fatalf("metadata edit returned %d: %s", response.Code, response.Body)
		}
		current, err := env.Tree.GetProjectFile(ctx, file.ID, project.ID)
		if err != nil || current == nil {
			t.Fatalf("get updated file: %+v, %v", current, err)
		}
		if current.Name != "current.txt" || current.ExpiresAt == nil || !current.ExpiresAt.Equal(expiry) || current.Metadata["updated"] != true {
			t.Fatalf("metadata edit lost the concurrent name or expiry: name=%q expiry=%v metadata=%v", current.Name, current.ExpiresAt, current.Metadata)
		}
	})

	t.Run("file rename preserves a concurrent move", func(t *testing.T) {
		file := env.CreateFile(root, owner, "rename.txt", []byte("content"))
		dest := env.CreateFolder(project, owner, "file-parent", &root.ID)
		response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
			return env.Request(http.MethodPatch, api+"/files/"+file.ID.String()+"/name", map[string]any{"name": "renamed.txt"}, token)
		}, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, "UPDATE files SET folder_id = $1 WHERE id = $2", dest.ID, file.ID); err != nil {
				t.Fatal(err)
			}
		})
		if response.Code != http.StatusOK {
			t.Fatalf("file rename returned %d: %s", response.Code, response.Body)
		}
		current, err := env.Tree.GetByNameInFolder(ctx, dest.ID, "renamed.txt")
		if err != nil || current == nil || current.ID != file.ID {
			t.Fatalf("file rename lost the concurrent move: %+v, %v", current, err)
		}
	})

	t.Run("folder rename preserves a concurrent move and retention edit", func(t *testing.T) {
		folder := env.CreateFolder(project, owner, "rename-folder", &root.ID)
		dest := env.CreateFolder(project, owner, "folder-parent", &root.ID)
		response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
			return env.Request(http.MethodPatch, api+"/folders/"+folder.ID.String()+"/name", map[string]any{"name": "renamed"}, token)
		}, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, "UPDATE folders SET parent_id = $1, path = $2, default_ttl_days = 7 WHERE id = $3",
				dest.ID, dest.Path+"/"+folder.Name, folder.ID); err != nil {
				t.Fatal(err)
			}
		})
		if response.Code != http.StatusOK {
			t.Fatalf("folder rename returned %d: %s", response.Code, response.Body)
		}
		current, err := env.Tree.GetFolder(ctx, folder.ID)
		if err != nil || current == nil {
			t.Fatalf("get updated folder: %+v, %v", current, err)
		}
		if current.Path != dest.Path+"/renamed" || current.DefaultTTLDays == nil || *current.DefaultTTLDays != 7 {
			t.Fatalf("folder rename lost the concurrent move or retention: path=%q retention=%v", current.Path, current.DefaultTTLDays)
		}
	})
}
