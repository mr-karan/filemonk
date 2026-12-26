package e2e

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type observedObjectWriter struct {
	*storagetest.FaultyBackend
	beforeWrite func(string)
	afterWrite  func()
}

func (b *observedObjectWriter) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	b.beforeWrite(key)
	if err := b.FaultyBackend.Put(ctx, key, body, size, contentType); err != nil {
		return err
	}
	b.afterWrite()
	return nil
}

func (b *observedObjectWriter) Copy(ctx context.Context, source, key string) error {
	b.beforeWrite(key)
	if err := b.FaultyBackend.Copy(ctx, source, key); err != nil {
		return err
	}
	b.afterWrite()
	return nil
}

func TestNewObjectWritesAreReapedAfterPublicationFails(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()

	owner := env.CreateUser("write-reaper-owner@test.com", "Owner", true)
	editor := env.CreateUser("write-reaper-editor@test.com", "Editor", false)
	project := env.CreateProject(owner, "Object writes", "object-writes")
	root := env.GetRootFolder(project)
	inbox := env.CreateFolder(project, owner, "inbox", &root.ID)
	content := []byte("payload")
	source := env.CreateFile(root, owner, "source.txt", content)

	if err := env.CreateShareGrant(ctx, &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: inbox.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: editor.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatalf("failed to grant folder access: %v", err)
	}
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatalf("failed to enable drop links: %v", err)
	}
	link := &model.ShareLink{
		Token: "object-write-test", ResourceType: model.ResourceTypeFolder, ResourceID: inbox.ID,
		AllowUpload: true, CreatedBy: owner.ID,
	}
	if err := env.ShareLinkRepo.Create(ctx, link, nil); err != nil {
		t.Fatalf("failed to create drop link: %v", err)
	}
	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatalf("failed to create WebDAV token: %v", err)
	}
	editorToken := env.GetToken(editor)
	dav := "/dav/" + project.Slug + "/"

	setQuota := func(t *testing.T, limit *int64) {
		t.Helper()
		project.StorageQuotaBytes = limit
		if err := env.ProjectRepo.Update(ctx, project); err != nil {
			t.Fatalf("failed to update quota: %v", err)
		}
	}
	inner := env.StorageManager.GetDefaultBackend()

	for _, tc := range []struct {
		name    string
		request func(*testing.T, string) *http.Request
	}{
		{"shared-upload", func(t *testing.T, name string) *http.Request {
			req := multipartObjectWrite(t, "/api/v1/shared/folders/"+inbox.ID.String()+"/files", name, content)
			req.Header.Set("Authorization", "Bearer "+editorToken)
			return req
		}},
		{"drop-link", func(t *testing.T, name string) *http.Request {
			return multipartObjectWrite(t, "/api/v1/s/"+link.Token+"/upload", name, content)
		}},
		{"webdav-put", func(t *testing.T, name string) *http.Request {
			req := httptest.NewRequest(http.MethodPut, dav+"inbox/"+name, bytes.NewReader(content))
			req.SetBasicAuth(owner.Email, pat)
			return req
		}},
		{"webdav-copy", func(t *testing.T, name string) *http.Request {
			req := httptest.NewRequest("COPY", dav+source.Name, nil)
			req.Header.Set("Destination", dav+"inbox/"+name)
			req.SetBasicAuth(owner.Email, pat)
			return req
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var key string
			faulty := storagetest.NewFaultyBackend(inner)
			backend := &observedObjectWriter{
				FaultyBackend: faulty,
				beforeWrite: func(storageKey string) {
					key = storageKey
					var queued bool
					if err := env.DB.Pool.QueryRow(ctx, `
						SELECT EXISTS (SELECT 1 FROM pending_object_deletions WHERE storage_key = $1 AND storage_backend = $2)
					`, key, project.StorageBackend).Scan(&queued); err != nil {
						t.Fatalf("failed to check deletion queue: %v", err)
					}
					if !queued {
						t.Error("storage write started before its deletion was queued")
					}
				},
				// An admin lowers the quota while storage is writing. The
				// initial check passes, and the publication transaction fails.
				afterWrite: func() {
					limit := source.SizeBytes
					setQuota(t, &limit)
				},
			}
			env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)
			t.Cleanup(func() {
				env.StorageManager.RegisterBackend(model.StorageBackendLocal, inner)
				setQuota(t, nil)
			})

			faulty.FailNext("Delete", 1)
			rejected := httptest.NewRecorder()
			env.Router.ServeHTTP(rejected, tc.request(t, "rejected.txt"))
			if rejected.Code != http.StatusInsufficientStorage || key == "" {
				t.Fatalf("expected the write to reach storage and fail at quota, got %d: %s", rejected.Code, rejected.Body.String())
			}
			if file, err := env.Tree.GetByNameInFolder(ctx, inbox.ID, "rejected.txt"); err != nil || file != nil {
				t.Fatalf("rejected file was published: %v, %v", file, err)
			}
			if exists, err := inner.Exists(ctx, key); err != nil || !exists {
				t.Fatalf("expected rejected bytes to be left for the reaper: %v, %v", exists, err)
			}
			if calls := faulty.Calls("Delete"); calls != 0 {
				t.Errorf("request attempted %d storage deletes before the reaper ran", calls)
			}

			// The backend recovers before the object becomes eligible for cleanup.
			faulty.FailNext("Delete", 0)
			env.DrainObjectDeletions(t)
			if exists, err := inner.Exists(ctx, key); err != nil || exists {
				t.Errorf("object reaper did not reclaim rejected bytes: exists=%v, err=%v", exists, err)
			}

			setQuota(t, nil)
			backend.afterWrite = func() {}
			name := tc.name + ".txt"
			accepted := httptest.NewRecorder()
			env.Router.ServeHTTP(accepted, tc.request(t, name))
			if accepted.Code != http.StatusCreated {
				t.Fatalf("expected the write to publish, got %d: %s", accepted.Code, accepted.Body.String())
			}
			env.DrainObjectDeletions(t)
			if exists, err := inner.Exists(ctx, key); err != nil || !exists {
				t.Errorf("published bytes did not survive the object reaper: exists=%v, err=%v", exists, err)
			}
		})
	}
}

func multipartObjectWrite(t *testing.T, path, name string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		t.Fatalf("failed to create form part: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("failed to write form part: %v", err)
	}
	if err := form.Close(); err != nil {
		t.Fatalf("failed to close form: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	return req
}

func TestObjectReaperSkipsLockedDeletion(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()

	const key = "object-with-publication-in-flight"
	if err := env.ObjectDeletionRepo.EnqueueAt(ctx, model.StorageBackendLocal, []string{key}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("failed to enqueue deletion: %v", err)
	}
	tx, err := env.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("failed to begin publication transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A publisher claimed the row before the deadline and has yet to commit.
	if _, err := tx.Exec(ctx, "DELETE FROM pending_object_deletions WHERE storage_key = $1", key); err != nil {
		t.Fatalf("failed to claim object: %v", err)
	}

	due, err := env.ObjectDeletionRepo.Due(ctx, time.Now(), nil, 1)
	if err != nil || len(due) != 0 {
		t.Fatalf("reaper selected an object that a publication had claimed: %v, %v", due, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("failed to roll back publication: %v", err)
	}
	due, err = env.ObjectDeletionRepo.Due(ctx, time.Now(), nil, 1)
	if err != nil || len(due) != 1 || due[0].StorageKey != key {
		t.Fatalf("reaper could not select the object after publication rolled back: %v, %v", due, err)
	}
}
