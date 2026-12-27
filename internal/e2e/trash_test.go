package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// trashEntry mirrors what the trash endpoint returns.
type trashEntry struct {
	ID           uuid.UUID `json:"id"`
	Kind         string    `json:"kind"`
	Name         string    `json:"name"`
	OriginalPath string    `json:"original_path"`
	SizeBytes    int64     `json:"size_bytes"`
	DeletedAt    time.Time `json:"deleted_at"`
}

func listTrash(t *testing.T, env *testutil.TestEnv, slug, token string) []trashEntry {
	t.Helper()

	rr := env.Request(http.MethodGet, "/api/v1/projects/"+slug+"/trash", nil, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("listing trash returned %d: %s", rr.Code, rr.Body.String())
	}

	var out struct {
		Data []trashEntry `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("failed to read trash listing: %v", err)
	}

	return out.Data
}

// listRoot returns the names of everything the project root lists.
func listRoot(t *testing.T, env *testutil.TestEnv, slug, token string) []string {
	t.Helper()

	rr := env.Request(http.MethodGet, "/api/v1/projects/"+slug+"/folders/", nil, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("listing the root returned %d: %s", rr.Code, rr.Body.String())
	}

	var out struct {
		Data struct {
			Folders []struct {
				Name string `json:"name"`
			} `json:"folders"`
			Files []struct {
				Name string `json:"name"`
			} `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("failed to read the root listing: %v", err)
	}

	names := make([]string, 0, len(out.Data.Folders)+len(out.Data.Files))
	for _, f := range out.Data.Folders {
		names = append(names, f.Name)
	}
	for _, f := range out.Data.Files {
		names = append(names, f.Name)
	}

	return names
}

func contains(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

// TestDeletedFileGoesToTrashAndKeepsItsObject is the promise the whole feature
// rests on: the row leaves every listing, and the bytes stay put. Restoring a
// row whose object had been deleted would hand back a file that fails on
// download, which is worse than not offering restore at all.
func TestDeletedFileGoesToTrashAndKeepsItsObject(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("trash-owner@test.com", "Owner", false)
	project := env.CreateProject(owner, "Trash", "trash")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "notes.txt", []byte("worth keeping"))
	token := env.GetToken(owner)

	rr := env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	t.Run("it is gone from the folder listing", func(t *testing.T) {
		if names := listRoot(t, env, project.Slug, token); contains(names, "notes.txt") {
			t.Errorf("a deleted file is still listed: %v", names)
		}
	})

	t.Run("fetching it directly is a 404", func(t *testing.T) {
		rr := env.Request(http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, token)
		env.AssertStatus(rr, http.StatusNotFound)
	})

	t.Run("its object survives", func(t *testing.T) {
		exists, err := env.StorageManager.GetDefaultBackend().Exists(ctx, file.StorageKey)
		if err != nil {
			t.Fatalf("failed to check the object: %v", err)
		}
		if !exists {
			t.Error("the object was deleted, so nothing could be restored from it")
		}
	})

	t.Run("the trash lists it with where it came from", func(t *testing.T) {
		entries := listTrash(t, env, project.Slug, token)
		if len(entries) != 1 {
			t.Fatalf("expected 1 trash entry, got %d", len(entries))
		}
		if entries[0].Name != "notes.txt" || entries[0].OriginalPath != "/notes.txt" {
			t.Errorf("trash entry = %+v, want notes.txt at /notes.txt", entries[0])
		}
	})
}

// TestRestoreBringsAFileBack covers both landings: into the folder it came
// from, and — when that folder is itself in the trash — into the project root.
func TestRestoreBringsAFileBack(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("restore@test.com", "Owner", false)
	project := env.CreateProject(owner, "Restore", "restore")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	t.Run("into the folder it came from", func(t *testing.T) {
		file := env.CreateFile(root, owner, "back.txt", []byte("returning"))

		rr := env.Request(http.MethodDelete,
			fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, token)
		env.AssertStatus(rr, http.StatusNoContent)

		rr = env.Request(http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, file.ID), nil, token)
		env.AssertStatus(rr, http.StatusOK)

		if names := listRoot(t, env, project.Slug, token); !contains(names, "back.txt") {
			t.Errorf("the restored file is not listed: %v", names)
		}
	})

	t.Run("into a deleted parent, landing at the root", func(t *testing.T) {
		folder := env.CreateFolder(project, owner, "reports", &root.ID)
		file := env.CreateFile(folder, owner, "q3.txt", []byte("quarterly"))

		// The file goes first, then its folder: two separate deletes, so the
		// file is its own trash entry and can be restored on its own.
		rr := env.Request(http.MethodDelete,
			fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, token)
		env.AssertStatus(rr, http.StatusNoContent)

		rr = env.Request(http.MethodDelete,
			fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, folder.ID), nil, token)
		env.AssertStatus(rr, http.StatusNoContent)

		rr = env.Request(http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, file.ID), nil, token)
		env.AssertStatus(rr, http.StatusOK)

		if names := listRoot(t, env, project.Slug, token); !contains(names, "q3.txt") {
			t.Errorf("a file restored into a deleted parent did not land at the root: %v", names)
		}
	})
}

// TestRestoreSuffixesOnCollision pins the rule that a name already taken by
// something live is not a reason to refuse a restore. Refusing would leave the
// user with a file they cannot get back and no way to fix it short of renaming
// something they may not own.
func TestRestoreSuffixesOnCollision(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("collide@test.com", "Owner", false)
	project := env.CreateProject(owner, "Collide", "collide")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	original := env.CreateFile(root, owner, "report.pdf", []byte("the first one"))

	rr := env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, original.ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	// Same name, made while the first sits in the trash — which the partial
	// unique index has to allow, or the delete would block the next upload.
	env.CreateFile(root, owner, "report.pdf", []byte("the replacement"))

	rr = env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, original.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	var out struct {
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("failed to read the restore response: %v", err)
	}
	if out.Data.Name != "report (1).pdf" {
		t.Errorf("restored as %q, want the suffixed name with its extension intact", out.Data.Name)
	}

	names := listRoot(t, env, project.Slug, token)
	if !contains(names, "report.pdf") || !contains(names, "report (1).pdf") {
		t.Errorf("both files should be listed, got %v", names)
	}
}

func TestRestoreFolderSuffixesOnFileCollision(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("folder-collision@test.com", "Owner", false)
	project := env.CreateProject(owner, "Folder collision", "folder-collision")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	folder := env.CreateFolder(project, owner, "report", &root.ID)
	projectURL := "/api/v1/projects/" + project.Slug

	rr := env.Request(http.MethodDelete, projectURL+"/folders/"+folder.ID.String(), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	env.CreateFile(root, owner, "report", []byte("replacement"))
	env.CreateFolder(project, owner, "report (1)", &root.ID)

	rr = env.Request(http.MethodPost, projectURL+"/trash/"+folder.ID.String()+"/restore", nil, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("restoring folder returned %d, want 200: %s", rr.Code, rr.Body.String())
	}

	names := listRoot(t, env, project.Slug, token)
	if !contains(names, "report") || !contains(names, "report (1)") || !contains(names, "report (2)") {
		t.Errorf("root listing = %v, want report, report (1), and report (2)", names)
	}
}

func TestRestoreFolderClearsOnlyElapsedFileExpiry(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("folder-expiry@test.com", "Owner", false)
	project := env.CreateProject(owner, "Folder expiry", "folder-expiry")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	folder := env.CreateFolder(project, owner, "archive", &root.ID)
	child := env.CreateFolder(project, owner, "reports", &folder.ID)
	expired := env.CreateFile(child, owner, "expired.txt", []byte("elapsed TTL"))
	future := env.CreateFile(child, owner, "future.txt", []byte("future TTL"))
	projectURL := "/api/v1/projects/" + project.Slug

	rr := env.Request(http.MethodDelete, projectURL+"/folders/"+folder.ID.String(), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	ctx := context.Background()
	futureExpiry := time.Now().UTC().Truncate(time.Second).Add(24 * time.Hour)
	if _, err := env.DB.Pool.Exec(ctx, `UPDATE files SET expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, expired.ID); err != nil {
		t.Fatalf("failed to backdate the TTL: %v", err)
	}
	if _, err := env.DB.Pool.Exec(ctx, `UPDATE files SET expires_at = $2 WHERE id = $1`, future.ID, futureExpiry); err != nil {
		t.Fatalf("failed to set the future TTL: %v", err)
	}

	rr = env.Request(http.MethodPost, projectURL+"/trash/"+folder.ID.String()+"/restore", nil, token)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request(http.MethodGet, projectURL+"/files/"+expired.ID.String(), nil, token)
	if rr.Code != http.StatusOK {
		t.Errorf("fetching the restored file with an elapsed TTL returned %d, want 200: %s", rr.Code, rr.Body.String())
	}

	rr = env.Request(http.MethodGet, projectURL+"/files/"+future.ID.String(), nil, token)
	env.AssertStatus(rr, http.StatusOK)
	var out struct {
		Data model.File `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("failed to read restored file metadata: %v", err)
	}
	if out.Data.ExpiresAt == nil || !out.Data.ExpiresAt.Equal(futureExpiry) {
		t.Errorf("restored file expiry = %v, want %v", out.Data.ExpiresAt, futureExpiry)
	}
}

// TestFolderDeleteTrashesTheWholeSubtree checks that one delete takes the
// whole tree and shows up as one thing to put back, rather than a page of
// entries the user has to restore one at a time.
func TestFolderDeleteTrashesTheWholeSubtree(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("subtree@test.com", "Owner", false)
	project := env.CreateProject(owner, "Subtree", "subtree")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	parent := env.CreateFolder(project, owner, "archive", &root.ID)
	child := env.CreateFolder(project, owner, "2024", &parent.ID)
	top := env.CreateFile(parent, owner, "index.txt", []byte("top level"))
	nested := env.CreateFile(child, owner, "deep.txt", []byte("nested"))

	rr := env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, parent.ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	t.Run("every row in the subtree is stamped", func(t *testing.T) {
		var trashedFolders, trashedFiles int
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM folders WHERE id = ANY($1) AND deleted_at IS NOT NULL`,
			[]uuid.UUID{parent.ID, child.ID}).Scan(&trashedFolders); err != nil {
			t.Fatalf("failed to count trashed folders: %v", err)
		}
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM files WHERE id = ANY($1) AND deleted_at IS NOT NULL`,
			[]uuid.UUID{top.ID, nested.ID}).Scan(&trashedFiles); err != nil {
			t.Fatalf("failed to count trashed files: %v", err)
		}
		if trashedFolders != 2 || trashedFiles != 2 {
			t.Errorf("trashed %d/2 folders and %d/2 files — the subtree was not taken as one",
				trashedFolders, trashedFiles)
		}
	})

	t.Run("the trash shows one entry, not four", func(t *testing.T) {
		entries := listTrash(t, env, project.Slug, token)
		if len(entries) != 1 {
			t.Fatalf("expected the folder as one entry, got %d: %+v", len(entries), entries)
		}
		if entries[0].Kind != "folder" || entries[0].OriginalPath != "/archive" {
			t.Errorf("entry = %+v, want the folder at /archive", entries[0])
		}
	})

	t.Run("restoring it brings the subtree back", func(t *testing.T) {
		rr := env.Request(http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, parent.ID), nil, token)
		env.AssertStatus(rr, http.StatusOK)

		var live int
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM files WHERE id = ANY($1) AND deleted_at IS NULL`,
			[]uuid.UUID{top.ID, nested.ID}).Scan(&live); err != nil {
			t.Fatalf("failed to count restored files: %v", err)
		}
		if live != 2 {
			t.Errorf("%d/2 files came back — a folder restored without its contents is its own data loss", live)
		}
	})
}

// TestPurgeRemovesTheObject is the other half of the promise: when the user
// says "for good", the bytes go too.
func TestPurgeRemovesTheObject(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("purge@test.com", "Owner", false)
	project := env.CreateProject(owner, "Purge", "purge")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	folder := env.CreateFolder(project, owner, "old", &root.ID)
	loose := env.CreateFile(root, owner, "loose.txt", []byte("purge me"))
	inside := env.CreateFile(folder, owner, "inside.txt", []byte("purge me too"))

	backend := env.StorageManager.GetDefaultBackend()

	for _, target := range []struct {
		what string
		id   uuid.UUID
		path string
	}{
		{"files", loose.ID, "files"},
		{"folders", folder.ID, "folders"},
	} {
		rr := env.Request(http.MethodDelete,
			fmt.Sprintf("/api/v1/projects/%s/%s/%s", project.Slug, target.path, target.id), nil, token)
		env.AssertStatus(rr, http.StatusNoContent)

		rr = env.Request(http.MethodDelete,
			fmt.Sprintf("/api/v1/projects/%s/trash/%s", project.Slug, target.id), nil, token)
		env.AssertStatus(rr, http.StatusNoContent)
	}

	for _, file := range []*model.File{loose, inside} {
		env.DrainObjectDeletions(t)

		if exists, err := backend.Exists(ctx, file.StorageKey); err != nil || exists {
			t.Errorf("object %s survived the purge (exists=%v err=%v)", file.Name, exists, err)
		}
	}

	if entries := listTrash(t, env, project.Slug, token); len(entries) != 0 {
		t.Errorf("the trash still holds %d purged entries", len(entries))
	}
}

// TestTrashedContentIsInvisibleEverywhere is the sweep in test form. Each of
// these read a different query, and missing the predicate in any one of them
// makes a deleted file reappear in exactly one place — which reads to a user
// as the delete having half worked.
func TestTrashedContentIsInvisibleEverywhere(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("invisible@test.com", "Owner", false)
	project := env.CreateProject(owner, "Invisible", "invisible")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	folder := env.CreateFolder(project, owner, "shared", &root.ID)
	doomed := env.CreateFile(folder, owner, "doomed.txt", make([]byte, 4096))
	env.CreateFile(folder, owner, "kept.txt", []byte("still here"))

	rr := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links",
		map[string]any{"resource_type": "folder", "resource_id": folder.ID.String()}, token)
	env.AssertStatus(rr, http.StatusCreated)

	var created struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("failed to read the created link: %v", err)
	}

	usedBefore := storageUsed(t, env, project.Slug, token)

	rr = env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, doomed.ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	t.Run("search does not find it", func(t *testing.T) {
		rr := env.Request(http.MethodGet,
			"/api/v1/projects/"+project.Slug+"/search?q=doomed", nil, token)
		env.AssertStatus(rr, http.StatusOK)

		var out struct {
			Data struct {
				Files []struct {
					Name string `json:"name"`
				} `json:"files"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("failed to read search results: %v", err)
		}
		if len(out.Data.Files) != 0 {
			t.Errorf("search returned %d deleted file(s)", len(out.Data.Files))
		}
	})

	t.Run("a share link's contents do not include it", func(t *testing.T) {
		rr := env.Request(http.MethodGet, "/api/v1/s/"+created.Data.Token+"/contents", nil, "")
		env.AssertStatus(rr, http.StatusOK)

		var out struct {
			Data struct {
				Files []struct {
					Name string `json:"name"`
				} `json:"files"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("failed to read share contents: %v", err)
		}
		for _, f := range out.Data.Files {
			if f.Name == "doomed.txt" {
				t.Error("a deleted file is still served through the share link it was in")
			}
		}
	})

	t.Run("it stops counting against storage used", func(t *testing.T) {
		used := storageUsed(t, env, project.Slug, token)
		if used != usedBefore-doomed.SizeBytes {
			t.Errorf("storage used = %d, want %d — a deleted file is still billed to the project",
				used, usedBefore-doomed.SizeBytes)
		}
	})
}

// storageUsed reads what the project reports as consumed.
func storageUsed(t *testing.T, env *testutil.TestEnv, slug, token string) int64 {
	t.Helper()

	rr := env.Request(http.MethodGet, "/api/v1/projects/"+slug, nil, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("reading the project returned %d: %s", rr.Code, rr.Body.String())
	}

	var out struct {
		Data struct {
			StorageUsed int64 `json:"storage_used"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("failed to read the project: %v", err)
	}

	return out.Data.StorageUsed
}

// TestRetentionPurgesPastTheWindow covers the pass that stops the trash from
// being a place bytes go to be paid for forever — and its restraint: an entry
// inside the window is left alone.
func TestRetentionPurgesPastTheWindow(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("retention@test.com", "Owner", true)
	project := env.CreateProject(owner, "Retention", "retention")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	old := env.CreateFile(root, owner, "old.txt", []byte("past the window"))
	recent := env.CreateFile(root, owner, "recent.txt", []byte("still inside it"))

	for _, file := range []*model.File{old, recent} {
		rr := env.Request(http.MethodDelete,
			fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, token)
		env.AssertStatus(rr, http.StatusNoContent)
	}

	settings := env.Settings.Get()
	settings.TrashRetentionDays = 30
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatalf("failed to set retention: %v", err)
	}

	// Backdate one of them past the window. Waiting thirty days is not an
	// option, and the sweep reads deleted_at and nothing else.
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE files SET deleted_at = NOW() - INTERVAL '31 days' WHERE id = $1`, old.ID,
	); err != nil {
		t.Fatalf("failed to backdate the deletion: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reaper := jobs.NewTTLReaperJob(env.Tree, env.Settings.TrashRetentionDays, logger)

	if _, err := reaper.Run(ctx); err != nil {
		t.Fatalf("the reaper failed: %v", err)
	}

	env.DrainObjectDeletions(t)

	backend := env.StorageManager.GetDefaultBackend()

	if exists, err := backend.Exists(ctx, old.StorageKey); err != nil || exists {
		t.Errorf("the expired entry's object survived retention (exists=%v, err=%v)", exists, err)
	}

	if exists, err := backend.Exists(ctx, recent.StorageKey); err != nil || !exists {
		t.Errorf("an entry inside the window was purged early (exists=%v, err=%v)", exists, err)
	}

	entries := listTrash(t, env, project.Slug, token)
	if len(entries) != 1 || entries[0].Name != "recent.txt" {
		t.Errorf("trash after the sweep = %+v, want only recent.txt", entries)
	}
}

// TestTrashPermissions pins the three gates: viewing is a read, restoring is a
// delete-level act, and purging — the one irreversible thing here — is not
// something an editor can do.
func TestTrashPermissions(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("gate-owner@test.com", "Owner", false)
	editor := env.CreateUser("gate-editor@test.com", "Editor", false)
	viewer := env.CreateUser("gate-viewer@test.com", "Viewer", false)

	project := env.CreateProject(owner, "Gates", "gates")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)

	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "gated.txt", []byte("who can do what"))

	rr := env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, env.GetToken(owner))
	env.AssertStatus(rr, http.StatusNoContent)

	rr = env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug+"/trash", nil, env.GetToken(viewer))
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s", project.Slug, file.ID), nil, env.GetToken(editor))
	env.AssertStatus(rr, http.StatusForbidden)

	rr = env.Request(http.MethodDelete, "/api/v1/projects/"+project.Slug+"/trash/not-a-uuid", nil, env.GetToken(viewer))
	env.AssertStatus(rr, http.StatusForbidden)

	rr = env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, file.ID), nil, env.GetToken(viewer))
	env.AssertStatus(rr, http.StatusForbidden)

	rr = env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, file.ID), nil, env.GetToken(editor))
	env.AssertStatus(rr, http.StatusOK)
}

// TestEveryDeleteSurfaceUsesTheTrash covers three doors that destroyed instead
// of trashing.
//
// Deleting a file through the web interface was recoverable. Deleting the same
// file from a mounted drive, or through a share grant, destroyed the row and
// the object outright — and nothing at the keyboard distinguished the two acts.
//
// The folder case over WebDAV was worse than inconsistent: it collected objects
// to remove from the *live* file listing and then cascaded the subtree away, so
// a file already in that folder's trash lost its row while its object was never
// in the list. Bytes left in the bucket, referenced by nothing, invisible to
// the reconciler because it walks rows.
func TestEveryDeleteSurfaceUsesTheTrash(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("surfaces@test.com", "Owner", true)
	project := env.CreateProject(owner, "Delete Surfaces", "delete-surfaces")
	root := env.GetRootFolder(project)

	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatalf("failed to create a token: %v", err)
	}

	trashedCount := func(t *testing.T) int {
		t.Helper()
		var n int
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM files f
			 JOIN folders fo ON fo.id = f.folder_id
			 WHERE fo.project_id = $1 AND f.deleted_at IS NOT NULL`, project.ID).Scan(&n); err != nil {
			t.Fatalf("failed to count: %v", err)
		}
		return n
	}

	t.Run("WebDAV file delete goes to the trash and keeps the object", func(t *testing.T) {
		file := env.CreateFile(root, owner, "via-webdav.txt", []byte("recoverable"))
		before := trashedCount(t)

		req := httptest.NewRequest(http.MethodDelete, "/dav/"+project.Slug+"/via-webdav.txt", nil)
		req.SetBasicAuth(owner.Email, pat)

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusNoContent && w.Code != http.StatusOK {
			t.Fatalf("DELETE returned %d: %s", w.Code, w.Body.String())
		}

		if got := trashedCount(t); got != before+1 {
			t.Errorf("trashed count %d, want %d — a mounted drive was the one "+
				"place where deleting was permanent", got, before+1)
		}

		// And the bytes are still there, which is what makes restore possible.
		backend := env.StorageManager.GetDefaultBackend()
		if _, err := backend.Get(ctx, file.StorageKey); err != nil {
			t.Errorf("the object was destroyed: %v", err)
		}
	})

	t.Run("WebDAV folder delete does not strand an already-trashed file", func(t *testing.T) {
		folder := env.CreateFolder(project, owner, "doomed", &root.ID)
		trashed := env.CreateFile(folder, owner, "already-binned.txt", []byte("in the trash"))
		live := env.CreateFile(folder, owner, "still-live.txt", []byte("about to be"))

		// Put one of them in the trash first — this is the file whose object
		// used to be left behind with nothing referencing it.
		if err := env.Tree.TrashFile(ctx, project.ID, trashed.ID, owner.ID, testutil.AllowFileMutation, nil); err != nil {
			t.Fatalf("failed to trash: %v", err)
		}

		req := httptest.NewRequest(http.MethodDelete, "/dav/"+project.Slug+"/doomed", nil)
		req.SetBasicAuth(owner.Email, pat)

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusNoContent && w.Code != http.StatusOK {
			t.Fatalf("DELETE returned %d: %s", w.Code, w.Body.String())
		}

		// Both rows must survive as trash, and both objects must still exist.
		for _, f := range []struct {
			name string
			id   uuid.UUID
			key  string
		}{{"already-binned.txt", trashed.ID, trashed.StorageKey}, {"still-live.txt", live.ID, live.StorageKey}} {
			var deletedAt *time.Time
			if err := env.DB.Pool.QueryRow(ctx,
				`SELECT deleted_at FROM files WHERE id = $1`, f.id).Scan(&deletedAt); err != nil {
				t.Errorf("%s: row is gone entirely — its object is now stranded: %v", f.name, err)
				continue
			}
			if deletedAt == nil {
				t.Errorf("%s: still live after its folder was deleted", f.name)
			}

			backend := env.StorageManager.GetDefaultBackend()
			if _, err := backend.Get(ctx, f.key); err != nil {
				t.Errorf("%s: object destroyed, so restore is impossible: %v", f.name, err)
			}
		}
	})
}

// TestExpiredFileGoesToTrashNotOblivion pins the lifetime of a file that runs
// out its TTL.
//
// Expiry used to destroy the row and the object in one pass, which made it the
// only deletion in the system with no undo: a file someone deleted got the
// retention window, a file that reached its TTL got nothing, and the trash page
// never admitted the difference. The two windows now stack — the TTL is the
// lifetime, the retention window is the undo.
func TestExpiredFileGoesToTrashNotOblivion(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("expiry@test.com", "Owner", true)
	project := env.CreateProject(owner, "Expiry", "expiry")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	expired := env.CreateFile(root, owner, "expired.txt", []byte("past its ttl"))
	living := env.CreateFile(root, owner, "living.txt", []byte("still current"))

	// Backdate one TTL rather than waiting it out. The reaper reads expires_at
	// and nothing else.
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE files SET expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, expired.ID,
	); err != nil {
		t.Fatalf("failed to backdate the TTL: %v", err)
	}
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE files SET expires_at = NOW() + INTERVAL '30 days' WHERE id = $1`, living.ID,
	); err != nil {
		t.Fatalf("failed to set a future TTL: %v", err)
	}

	settings := env.Settings.Get()
	settings.TrashRetentionDays = 30
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatalf("failed to set retention: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reaper := jobs.NewTTLReaperJob(env.Tree, env.Settings.TrashRetentionDays, logger)

	if _, err := reaper.Run(ctx); err != nil {
		t.Fatalf("the reaper failed: %v", err)
	}

	backend := env.StorageManager.GetDefaultBackend()

	// The bytes must still be there. This is the whole point: the file is
	// recoverable, so its object cannot have been destroyed with the row.
	if exists, err := backend.Exists(ctx, expired.StorageKey); err != nil || !exists {
		t.Fatalf("the expired file's object was destroyed instead of kept for the trash (exists=%v, err=%v)", exists, err)
	}

	entries := listTrash(t, env, project.Slug, token)
	if len(entries) != 1 || entries[0].Name != "expired.txt" {
		t.Fatalf("trash after expiry = %+v, want only expired.txt", entries)
	}

	// A second pass must not restart the retention window by re-stamping it,
	// or an expired file would sit in the trash forever.
	before := entries[0].DeletedAt
	if _, err := reaper.Run(ctx); err != nil {
		t.Fatalf("the second reaper pass failed: %v", err)
	}
	after := listTrash(t, env, project.Slug, token)
	if len(after) != 1 || !after[0].DeletedAt.Equal(before) {
		t.Errorf("a second pass re-stamped the entry: %v then %v", before, after)
	}

	// Restoring it hands back something usable. Without clearing the lapsed
	// TTL the file would come back invisible — every read filters on
	// expires_at > NOW() — and the next pass would trash it again.
	rr := env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, expired.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request(http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, expired.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	if _, err := reaper.Run(ctx); err != nil {
		t.Fatalf("the reaper failed after the restore: %v", err)
	}
	if entries := listTrash(t, env, project.Slug, token); len(entries) != 0 {
		t.Errorf("the restored file was expired again straight away: %+v", entries)
	}

	// And the file whose TTL has not passed was never touched.
	rr = env.Request(http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, living.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)
}

func TestFileTrashTimestampFollowsProjectLock(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("trash-clock@test.com", "Owner", false)
	project := env.CreateProject(owner, "Trash clock", "trash-clock")
	root := env.GetRootFolder(project)
	deleted := env.CreateFile(root, owner, "clock.txt", []byte("content"))
	moved := env.CreateFile(root, owner, "move.txt", []byte("new content"))
	token := env.GetToken(owner)

	pat := davMovePAT(t, env, owner)
	env.CreateFile(root, owner, "destination.txt", []byte("old content"))

	for _, tc := range []struct {
		name    string
		fileID  uuid.UUID
		request func() *httptest.ResponseRecorder
	}{
		{"REST delete", deleted.ID, func() *httptest.ResponseRecorder {
			return env.Request(http.MethodDelete, "/api/v1/projects/"+project.Slug+"/files/"+deleted.ID.String(), nil, token)
		}},
		{"WebDAV move over a file", moved.ID, func() *httptest.ResponseRecorder {
			return davMove(env, project, owner, pat, "/move.txt", "/destination.txt", "T")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var beforeRelease time.Time
			rr := requestDuringEntryMutation(t, env, project.ID, tc.request, func(tx pgx.Tx) {
				if err := tx.QueryRow(ctx, "SELECT statement_timestamp()").Scan(&beforeRelease); err != nil {
					t.Fatal(err)
				}
			})
			env.AssertStatus(rr, http.StatusNoContent)
			for _, entry := range listTrash(t, env, project.Slug, token) {
				if entry.ID == tc.fileID {
					if entry.DeletedAt.Before(beforeRelease) {
						t.Errorf("deleted_at = %s, before project lock release at %s", entry.DeletedAt, beforeRelease)
					}
					return
				}
			}
			t.Errorf("file %s missing from trash", tc.fileID)
		})
	}
}
