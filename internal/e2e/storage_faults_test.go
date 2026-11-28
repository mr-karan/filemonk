package e2e

import (
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestStorageFaultsLeaveNoDebris(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("faults@test.com", "Owner", true)
	project := env.CreateProject(owner, "Faults", "faults")
	root := env.GetRootFolder(project)
	pat := davMovePAT(t, env, owner)
	token := env.GetToken(owner)
	backend := env.StorageManager.GetDefaultBackend()

	t.Run("a refused storage write does not publish a file", func(t *testing.T) {
		faulty := storagetest.NewFaultyBackend(backend)
		faulty.FailNext("Put", 1)
		env.StorageManager.RegisterBackend(model.StorageBackendLocal, faulty)
		t.Cleanup(func() { env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend) })

		const filename = "failed.txt"
		w := davPut(t, env, project.Slug, filename, owner.Email, pat, []byte("never lands"))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("failed PUT returned %d, want 500: %s", w.Code, w.Body.String())
		}
		file, err := env.Tree.GetByNameInFolder(t.Context(), root.ID, filename)
		if err != nil || file != nil {
			t.Fatalf("failed upload published file %q: present=%v err=%v", filename, file != nil, err)
		}
	})

	t.Run("downloading a missing object reports a storage error", func(t *testing.T) {
		file := env.CreateFile(root, owner, "orphan.txt", []byte("content"))
		path := "/api/v1/projects/" + project.Slug + "/files/" + file.ID.String() + "/download"
		w := env.Request(http.MethodGet, path, nil, token)
		if w.Code != http.StatusOK || w.Body.String() != "content" {
			t.Fatalf("download returned %d with %q, want 200 with content", w.Code, w.Body.String())
		}

		if err := backend.Delete(t.Context(), file.StorageKey); err != nil {
			t.Fatalf("failed to remove object: %v", err)
		}
		w = env.Request(http.MethodGet, path, nil, token)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("missing-object download returned %d, want 500: %s", w.Code, w.Body.String())
		}
	})
}
