package e2e

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// afterWriteBackend calls after once an object is stored. An error from it is
// a write that succeeded and was reported as failed.
type afterWriteBackend struct {
	storage.Backend
	after func(key string) error
}

func (b afterWriteBackend) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if err := b.Backend.Put(ctx, key, body, size, contentType); err != nil {
		return err
	}
	return b.after(key)
}

func (b afterWriteBackend) Copy(ctx context.Context, source, key string) error {
	if err := b.Backend.Copy(ctx, source, key); err != nil {
		return err
	}
	return b.after(key)
}

func afterWrites(t *testing.T, env *testutil.TestEnv, after func(key string) error) {
	t.Helper()
	backend := env.StorageManager.GetDefaultBackend()
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, afterWriteBackend{backend, after})
	t.Cleanup(func() { env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend) })
}

const (
	refuseFileCommit  = `CONSTRAINT TRIGGER test_refuse AFTER INSERT OR UPDATE OR DELETE ON files DEFERRABLE INITIALLY DEFERRED`
	refuseBlockCommit = `CONSTRAINT TRIGGER test_refuse AFTER UPDATE ON upload_blocks DEFERRABLE INITIALLY DEFERRED`
	refuseQueueing    = `TRIGGER test_refuse BEFORE INSERT ON pending_object_deletions`
)

// refuse makes the database reject a change until the returned function runs.
// A deferred trigger lets every statement pass and fails the commit.
func refuse(t *testing.T, env *testutil.TestEnv, trigger string) (allow func()) {
	t.Helper()
	if _, err := env.DB.Pool.Exec(t.Context(), `
		CREATE FUNCTION test_refuse() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected failure';
		END;
		$$;
		CREATE `+trigger+` FOR EACH ROW EXECUTE FUNCTION test_refuse()`); err != nil {
		t.Fatal(err)
	}
	allow = func() {
		if _, err := env.DB.Pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS test_refuse() CASCADE`); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(allow)
	return allow
}

// contentRows lists the object of every file and version. Files in the trash
// carry a mark.
func contentRows(t *testing.T, env *testutil.TestEnv) (rows, keys []string) {
	t.Helper()
	result, err := env.DB.Pool.Query(t.Context(), `
		SELECT storage_key, deleted_at IS NOT NULL FROM files
		UNION ALL SELECT storage_key, FALSE FROM file_revisions
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	for result.Next() {
		var key string
		var trashed bool
		if err := result.Scan(&key, &trashed); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
		if trashed {
			key += " (trash)"
		}
		rows = append(rows, key)
	}
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	return rows, keys
}

// requireObjectsMatchRows runs the object reaper. Then every row must have its
// object, and every other object must have been queued and removed.
func requireObjectsMatchRows(t *testing.T, env *testutil.TestEnv) {
	t.Helper()
	env.DrainObjectDeletions(t)
	var objects []string
	if err := filepath.WalkDir(env.StoragePath, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		key, err := filepath.Rel(env.StoragePath, path)
		objects = append(objects, filepath.ToSlash(key))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, keys := contentRows(t, env)
	for _, key := range keys {
		if !slices.Contains(objects, key) {
			t.Errorf("a file or version has lost its object %s", key)
		}
	}
	for _, key := range objects {
		if !slices.Contains(keys, key) {
			t.Errorf("object %s has no row and was never queued for deletion", key)
		}
	}
}

func isFinalObject(key string) bool { return !strings.HasPrefix(key, "uploads/") }

func TestFailedWritesKeepRowsAndObjectsInStep(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("write-faults@test.com", "Owner", false)
	project := env.CreateProject(owner, "Write faults", "write-faults")
	root := env.GetRootFolder(project)
	pat, token := davMovePAT(t, env, owner), env.GetToken(owner)
	base := "/api/v1/projects/" + project.Slug
	env.CreateFile(root, owner, "source.txt", []byte("source"))
	for _, body := range []string{"first", "second"} {
		if w := davPut(t, env, project.Slug, "target.txt", owner.Email, pat, []byte(body)); w.Code >= 300 {
			t.Fatalf("prepare target.txt: %d %s", w.Code, w.Body.String())
		}
	}
	target := storageTestFile(t, env, root.ID, "target.txt")
	versions, err := env.Tree.Revisions(t.Context(), project.ID, target.ID)
	if err != nil || len(versions) != 2 {
		t.Fatalf("versions = %v, %v, want 2", versions, err)
	}

	dav := func(method, destination string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/dav/"+project.Slug+"/source.txt", nil)
		req.Header.Set("Destination", "/dav/"+project.Slug+"/"+destination)
		req.SetBasicAuth(owner.Email, pat)
		return sendStorageRequest(env, req)
	}
	var session string
	resumable := func(fields map[string]string) *httptest.ResponseRecorder {
		started := sendStorageRequest(env, limitTUSStart(base, token, fields))
		session = started.Header().Get("Location")
		if started.Code != http.StatusCreated {
			t.Errorf("start upload: %d %s", started.Code, started.Body.String())
			return started
		}
		return sendStorageRequest(env, limitTUSPatch(session, token, 0, "content"))
	}
	writes := []struct {
		name string
		send func() *httptest.ResponseRecorder
	}{
		{"put", func() *httptest.ResponseRecorder {
			return davPut(t, env, project.Slug, "new.txt", owner.Email, pat, []byte("content"))
		}},
		{"put over a file", func() *httptest.ResponseRecorder {
			return davPut(t, env, project.Slug, "target.txt", owner.Email, pat, []byte("content"))
		}},
		{"copy", func() *httptest.ResponseRecorder { return dav("COPY", "new.txt") }},
		{"move over a file", func() *httptest.ResponseRecorder { return dav("MOVE", "target.txt") }},
		{"restore a version", func() *httptest.ResponseRecorder {
			return env.Request(http.MethodPost, base+"/files/"+target.ID.String()+"/revisions/"+versions[1].ID.String()+"/restore",
				map[string]string{"expected_revision_id": target.RevisionID.String()}, token)
		}},
		{"resumable upload", func() *httptest.ResponseRecorder {
			return resumable(map[string]string{"filename": "new.txt"})
		}},
		{"resumable upload over a file", func() *httptest.ResponseRecorder {
			return resumable(map[string]string{"filename": target.Name, "conflict_policy": "replace",
				"replace_file_id": target.ID.String(), "expected_revision_id": target.RevisionID.String()})
		}},
	}
	faults := []struct {
		name string
		arm  func(*testing.T) (after func() error)
	}{
		{"the store reports a failure after it kept the object", func(*testing.T) func() error {
			return func() error { return storagetest.ErrInjected }
		}},
		{"the commit fails", func(t *testing.T) func() error {
			refuse(t, env, refuseFileCommit)
			return func() error { return nil }
		}},
		// A writer that stalls loses its claim on the object. For a resumable
		// upload that is the session, which the cleanup of expired uploads removes.
		{"the reaper removes the object before it is published", func(t *testing.T) func() error {
			return func() error {
				_, err := env.DB.Pool.Exec(t.Context(), `DELETE FROM incomplete_uploads`)
				env.DrainObjectDeletions(t)
				return err
			}
		}},
	}
	before, _ := contentRows(t, env)
	for _, write := range writes {
		for _, fault := range faults {
			passed := t.Run(write.name+"/"+fault.name, func(t *testing.T) {
				reached := false
				after := fault.arm(t)
				afterWrites(t, env, func(key string) error {
					if !isFinalObject(key) {
						return nil
					}
					reached = true
					return after()
				})
				session = ""
				if w := write.send(); w.Code < 400 || !reached {
					t.Errorf("status = %d, object stored = %v, want a failure after the write: %s", w.Code, reached, w.Body.String())
				}
				if session != "" {
					// The client gives up.
					req := httptest.NewRequest(http.MethodDelete, session, nil)
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set("Tus-Resumable", "1.0.0")
					sendStorageRequest(env, req)
				}
				if rows, _ := contentRows(t, env); !slices.Equal(rows, before) {
					t.Errorf("the failed write changed the files:\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(before, "\n"))
				}
				requireObjectsMatchRows(t, env)
			})
			if !passed {
				return // the next cases need the files as they were
			}
		}
	}
}

// The deadline and the attempt count are how a writer learns that the reaper
// may already have asked the store to delete its object.
func TestObjectTheReaperMayHaveTakenIsNotPublished(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("late-writer@test.com", "Owner", false)
	project := env.CreateProject(owner, "Late writer", "late-writer")
	pat := davMovePAT(t, env, owner)
	for _, tc := range []struct{ name, queued string }{
		{"the deletion is due", `delete_after = NOW()`},
		{"a deletion was tried", `attempts = 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			afterWrites(t, env, func(string) error {
				_, err := env.DB.Pool.Exec(t.Context(), `UPDATE pending_object_deletions SET `+tc.queued)
				return err
			})
			w := davPut(t, env, project.Slug, "late.txt", owner.Email, pat, []byte("content"))
			if rows, _ := contentRows(t, env); w.Code < 400 || len(rows) != 0 {
				t.Errorf("status = %d and files = %v, want a failure and no file", w.Code, rows)
			}
			requireObjectsMatchRows(t, env)
		})
	}
}

func TestResentUploadBlockLeavesNoObjectBehind(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("block-faults@test.com", "Owner", false)
	project := env.CreateProject(owner, "Block faults", "block-faults")
	token := env.GetToken(owner)
	for _, tc := range []struct {
		name    string
		trigger string
		err     error
	}{
		{"the store reports a failure after it kept the block", "", storagetest.ErrInjected},
		{"the commit fails", refuseBlockCommit, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := sendStorageRequest(env, limitTUSStart("/api/v1/projects/"+project.Slug, token, map[string]string{"filename": tc.name}))
			env.AssertStatus(started, http.StatusCreated)
			allow := func() {}
			if tc.trigger != "" {
				allow = refuse(t, env, tc.trigger)
			}
			fault := tc.err
			afterWrites(t, env, func(string) error { return fault })
			patch := func() int {
				return sendStorageRequest(env, limitTUSPatch(started.Header().Get("Location"), token, 0, "content")).Code
			}
			if code := patch(); code < 400 {
				t.Errorf("status with the fault = %d, want a failure", code)
			}
			allow()
			fault = nil
			if code := patch(); code != http.StatusNoContent {
				t.Errorf("status when sent again = %d, want 204", code)
			}
			requireObjectsMatchRows(t, env)
		})
	}
}

func TestFailedPurgeKeepsRowsAndObjectsInStep(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("purge-faults@test.com", "Owner", false)
	project := env.CreateProject(owner, "Purge faults", "purge-faults")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	base := "/api/v1/projects/" + project.Slug
	folder := env.CreateFolder(project, owner, "folder", &root.ID)
	file := env.CreateFile(root, owner, "file.txt", []byte("file"))
	env.CreateFile(folder, owner, "inside.txt", []byte("inside"))
	env.CreateFile(root, owner, "live.txt", []byte("live"))
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+file.ID.String(), nil, token), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodDelete, base+"/folders/"+folder.ID.String(), nil, token), http.StatusNoContent)
	before, _ := contentRows(t, env)

	for _, purge := range []struct{ name, path string }{
		{"file", base + "/trash/" + file.ID.String()},
		{"folder", base + "/trash/" + folder.ID.String()},
		{"project", base},
	} {
		for _, fault := range []struct{ name, trigger string }{
			{"the commit fails", refuseFileCommit},
			{"the deletion cannot be queued", refuseQueueing},
		} {
			passed := t.Run(purge.name+"/"+fault.name, func(t *testing.T) {
				allow := refuse(t, env, fault.trigger)
				w := env.Request(http.MethodDelete, purge.path, nil, token)
				allow()
				if w.Code < 500 {
					t.Errorf("status = %d, want a server error: %s", w.Code, w.Body.String())
				}
				if rows, _ := contentRows(t, env); !slices.Equal(rows, before) {
					t.Errorf("files after the failed purge = %v, want %v", rows, before)
				}
				requireObjectsMatchRows(t, env)
			})
			if !passed {
				return // the next cases need the files as they were
			}
		}
	}
}

func TestDeletionWaitsForItsOwnBackend(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	const key = "in-s3"
	if err := env.ObjectDeletionRepo.EnqueueAt(t.Context(), model.StorageBackendS3, []string{key}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Local storage is the default backend here, and S3 is not configured.
	env.DrainObjectDeletions(t)
	if pending, err := env.ObjectDeletionRepo.Pending(t.Context()); err != nil || pending != 1 {
		t.Fatalf("pending deletions = %d, %v, want the S3 object to stay queued", pending, err)
	}
}
