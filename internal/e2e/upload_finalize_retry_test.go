package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// errSpentUpload is what an object store says when a multipart upload id is
// used after it has been completed or aborted. S3 calls it NoSuchUpload.
var errSpentUpload = errors.New("no such multipart upload")

// multipartTestBackend adds multipart support to a Backend that has none.
//
// The local backend deliberately does not implement MultipartBackend, so no
// test could reach the multipart half of the upload handler at all — which is
// the half where finalization is irreversible. The one behaviour that matters
// here is the one S3 has and a naive fake would not: an upload id stops
// existing the moment it is completed, so a retry cannot add parts to it.
type multipartTestBackend struct {
	storage.Backend

	mu   sync.Mutex
	next int
	open map[string]map[int32][]byte
}

func newMultipartTestBackend(inner storage.Backend) *multipartTestBackend {
	return &multipartTestBackend{
		Backend: inner,
		open:    make(map[string]map[int32][]byte),
	}
}

func (b *multipartTestBackend) CreateMultipartUpload(ctx context.Context, key, contentType string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.next++
	id := fmt.Sprintf("mpu-%d", b.next)
	b.open[id] = make(map[int32][]byte)
	return id, nil
}

func (b *multipartTestBackend) UploadPart(ctx context.Context, key, uploadID string, partNumber int32, reader io.Reader, size int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(reader, size))
	if err != nil {
		return "", err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	parts, ok := b.open[uploadID]
	if !ok {
		return "", errSpentUpload
	}
	parts[partNumber] = data
	return fmt.Sprintf("etag-%s-%d", uploadID, partNumber), nil
}

func (b *multipartTestBackend) CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []storage.CompletedPart) error {
	b.mu.Lock()
	stored, ok := b.open[uploadID]
	if !ok {
		b.mu.Unlock()
		return errSpentUpload
	}

	numbers := make([]int, 0, len(stored))
	for n := range stored {
		numbers = append(numbers, int(n))
	}
	sort.Ints(numbers)

	var assembled bytes.Buffer
	for _, n := range numbers {
		assembled.Write(stored[int32(n)])
	}

	// Spent from here on, exactly as it would be against S3.
	delete(b.open, uploadID)
	b.mu.Unlock()

	return b.Put(ctx, key, bytes.NewReader(assembled.Bytes()), int64(assembled.Len()), "application/octet-stream")
}

func (b *multipartTestBackend) AbortMultipartUpload(ctx context.Context, key, uploadID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.open, uploadID)
	return nil
}

// tusSession drives the TUS endpoints for one upload.
type tusSession struct {
	t        *testing.T
	env      *testutil.TestEnv
	token    string
	location string
}

func startTusUpload(t *testing.T, env *testutil.TestEnv, token string, project *model.Project, folderID uuid.UUID, filename string, size int) *tusSession {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/upload/", nil)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", strconv.Itoa(size))
	req.Header.Set("Upload-Metadata", tusMetadata(map[string]string{
		"filename":  filename,
		"folder_id": folderID.String(),
	}))
	req.Header.Set("Authorization", "Bearer "+token)

	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create upload failed: %d %s", rr.Code, rr.Body.String())
	}

	location := rr.Header().Get("Location")
	if location == "" {
		t.Fatal("no Location header on the created upload")
	}
	return &tusSession{t: t, env: env, token: token, location: location}
}

func (s *tusSession) patch(offset int, chunk []byte) *httptest.ResponseRecorder {
	s.t.Helper()

	r := httptest.NewRequest(http.MethodPatch, s.location, bytes.NewReader(chunk))
	r.Header.Set("Tus-Resumable", "1.0.0")
	r.Header.Set("Upload-Offset", strconv.Itoa(offset))
	r.Header.Set("Content-Type", "application/offset+octet-stream")
	r.Header.Set("Authorization", "Bearer "+s.token)
	r.ContentLength = int64(len(chunk))

	w := httptest.NewRecorder()
	s.env.Router.ServeHTTP(w, r)
	return w
}

func (s *tusSession) offset() int {
	s.t.Helper()

	r := httptest.NewRequest(http.MethodHead, s.location, nil)
	r.Header.Set("Tus-Resumable", "1.0.0")
	r.Header.Set("Authorization", "Bearer "+s.token)

	w := httptest.NewRecorder()
	s.env.Router.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		s.t.Fatalf("HEAD failed: %d %s", w.Code, w.Body.String())
	}

	offset, err := strconv.Atoi(w.Header().Get("Upload-Offset"))
	if err != nil {
		s.t.Fatalf("unreadable resume offset %q: %v", w.Header().Get("Upload-Offset"), err)
	}
	return offset
}

func (s *tusSession) id() uuid.UUID {
	s.t.Helper()

	id, err := uuid.Parse(s.location[len(s.location)-36:])
	if err != nil {
		s.t.Fatalf("could not read the upload id out of %q: %v", s.location, err)
	}
	return id
}

// TestMultipartFinalizationIsRetryable covers the window a multipart upload
// cannot re-enter by itself.
//
// CompleteMultipartUpload spends the upload id. Everything after it — the file
// row, deleting the session — can still fail, and a TUS client's answer to a
// failed PATCH is to re-read the offset and re-send the last chunk. That retry
// called UploadPart against the spent id and failed there, before reaching any
// of the recovery the handler already had, so an upload that was one database
// write from finished could never be finished at all. The bytes were in the
// bucket and the client could do nothing with them.
func TestMultipartFinalizationIsRetryable(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	inner := env.StorageManager.GetDefaultBackend()
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, newMultipartTestBackend(inner))

	owner := env.CreateUser("mpu@test.com", "Owner", true)
	project := env.CreateProject(owner, "Multipart", "multipart")
	token := env.GetToken(owner)
	root := env.GetRootFolder(project)

	content := []byte("multipart-content-that-completes-in-one-part")
	sum := sha256.Sum256(content)
	wantChecksum := hex.EncodeToString(sum[:])

	t.Run("a file row that fails to write can be written on the retry", func(t *testing.T) {
		// Stands in for the transient database failure: a name already taken in
		// this folder makes the file row fail after the object is complete,
		// which is the state the retry has to cope with.
		blocker := env.CreateFile(root, owner, "retry.bin", []byte("in the way"))

		session := startTusUpload(t, env, token, project, root.ID, "retry.bin", len(content))

		// A name collision reports the conflict rather than a server error, but
		// keeps the session and the object — which is what lets the retry below
		// finish once the name is free.
		if got := session.patch(0, content); got.Code != http.StatusConflict {
			t.Fatalf("the file row was supposed to fail: %d %s", got.Code, got.Body.String())
		}

		upload, err := env.UploadRepo.GetByID(ctx, session.id())
		if err != nil || upload == nil {
			t.Fatalf("the session must survive a failed finalization: %v", err)
		}
		if upload.Status != "finalizing" {
			t.Fatalf("session status = %q, want finalizing", upload.Status)
		}

		exists, err := inner.Exists(ctx, upload.StorageKey)
		if err != nil || !exists {
			t.Fatalf("the completed object must be kept for the retry to finish from (exists=%v err=%v)", exists, err)
		}

		// The transient failure clears. Trashing is how a name is freed in
		// production — the live-name index ignores trashed rows — so the retry
		// is proved against the same state a user deleting the file produces.
		if err := env.TrashRepo.TrashFile(ctx, project.ID, blocker.ID, owner.ID); err != nil {
			t.Fatalf("failed to remove the blocking file: %v", err)
		}

		if got := session.offset(); got != 0 {
			t.Fatalf("resume offset = %d, want 0", got)
		}

		if got := session.patch(0, content); got.Code != http.StatusNoContent {
			t.Fatalf("the retry failed: %d %s\nthe multipart id is spent, so re-uploading the "+
				"chunk can never work — the retry has to finish from the object that is already there",
				got.Code, got.Body.String())
		}

		file, err := env.FileRepo.GetByID(ctx, session.id())
		if err != nil || file == nil {
			t.Fatalf("the retry published no file: %v", err)
		}
		if file.ChecksumSHA256 != wantChecksum {
			t.Errorf("checksum = %s, want %s", file.ChecksumSHA256, wantChecksum)
		}
		if file.SizeBytes != int64(len(content)) {
			t.Errorf("size = %d, want %d", file.SizeBytes, len(content))
		}

		if left, err := env.UploadRepo.GetByID(ctx, session.id()); err != nil || left != nil {
			t.Errorf("a finished upload left its session behind: %v %v", left, err)
		}
	})

	t.Run("a crash after the file row is published still resolves", func(t *testing.T) {
		// What a crash between creating the file row and deleting the session
		// leaves: the file is live, the session still points at it, and the
		// multipart id it names has long since been spent.
		live := env.CreateFile(root, owner, "crashed.bin", content)

		if _, err := env.DB.Pool.Exec(ctx, `
			INSERT INTO incomplete_uploads (
				id, project_id, folder_id, filename, size_bytes, offset_bytes,
				mime_type, storage_key, multipart_upload_id, part_size, uploaded_by, status
			) VALUES ($1, $2, $3, $4, $5, 0, $6, $7, 'mpu-spent', $8, $9, 'finalizing')`,
			live.ID, project.ID, root.ID, live.Name, live.SizeBytes,
			live.MimeType, live.StorageKey, 5*1024*1024, owner.ID,
		); err != nil {
			t.Fatalf("failed to recreate the crashed session: %v", err)
		}

		session := &tusSession{
			t:        t,
			env:      env,
			token:    token,
			location: "/api/v1/projects/" + project.Slug + "/upload/" + live.ID.String(),
		}

		got := session.patch(0, content)
		if got.Code != http.StatusNoContent {
			t.Fatalf("the retry failed: %d %s", got.Code, got.Body.String())
		}
		if got.Header().Get("X-File-Id") != live.ID.String() {
			t.Errorf("X-File-Id = %q, want the already published file %s",
				got.Header().Get("X-File-Id"), live.ID)
		}

		if left, err := env.UploadRepo.GetByID(ctx, live.ID); err != nil || left != nil {
			t.Errorf("the resolved session should be gone: %v %v", left, err)
		}
	})
}

// TestExpiredFinalizingUploadDoesNotLeakItsObject covers the other end of the
// same window: the client never comes back.
//
// Expiry deletes the session row, and for a multipart upload it aborts the
// upload id — which does nothing once completing has spent it. The row was the
// only record that a finished object existed, so the bytes stayed in the bucket
// with nothing referencing them and nothing left that could find them.
func TestExpiredFinalizingUploadDoesNotLeakItsObject(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	inner := env.StorageManager.GetDefaultBackend()
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, newMultipartTestBackend(inner))

	owner := env.CreateUser("expiry@test.com", "Owner", true)
	project := env.CreateProject(owner, "Expiry", "expiry")
	root := env.GetRootFolder(project)

	// A handler of its own, with an expiry short enough that everything is
	// already expired. The router's handler keeps a 24 hour TTL, and reaching
	// its cleanup would mean waiting for it.
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cleaner := handler.NewUploadHandler(
		env.FileRepo, env.FolderRepo, env.ProjectRepo, env.UploadRepo,
		repository.NewUploadPartRepository(env.DB), env.StorageManager,
		service.NewAuditService(env.AuditRepo, logger), env.Settings,
		authorization.NewEvaluator(env.AuthorizationRepo), service.NewLimitsService(env.ProjectRepo, env.FolderRepo, env.Settings, logger), time.Nanosecond, logger,
	)

	content := []byte("bytes that would otherwise be paid for forever")

	t.Run("an abandoned object is removed with its session", func(t *testing.T) {
		// A session that completed its object and then lost the process before
		// it could write the file row. The multipart id is spent, so the abort
		// expiry performs is a no-op, and the object is referenced by nothing
		// but this row.
		uploadID := uuid.New()
		storageKey := project.ID.String() + "/" + uploadID.String() + "/abandoned.bin"
		if err := inner.Put(ctx, storageKey, bytes.NewReader(content), int64(len(content)), "application/octet-stream"); err != nil {
			t.Fatalf("failed to place the completed object: %v", err)
		}

		if _, err := env.DB.Pool.Exec(ctx, `
			INSERT INTO incomplete_uploads (
				id, project_id, folder_id, filename, size_bytes, offset_bytes,
				mime_type, storage_key, multipart_upload_id, part_size, uploaded_by, status
			) VALUES ($1, $2, $3, 'abandoned.bin', $4, 0, 'application/octet-stream', $5,
			          'mpu-spent', $6, $7, 'finalizing')`,
			uploadID, project.ID, root.ID, len(content), storageKey, 5*1024*1024, owner.ID,
		); err != nil {
			t.Fatalf("failed to recreate the crashed session: %v", err)
		}

		cleaner.CleanupExpired(ctx)

		if left, err := env.UploadRepo.GetByID(ctx, uploadID); err != nil || left != nil {
			t.Fatalf("the expired session should be gone: %v %v", left, err)
		}

		exists, err := inner.Exists(ctx, storageKey)
		if err != nil {
			t.Fatalf("failed to check the object: %v", err)
		}
		if exists {
			t.Error("the object outlived the only row that knew it existed — " +
				"nothing will ever find it again, and the bucket keeps billing for it")
		}
	})

	t.Run("a published file is not mistaken for debris", func(t *testing.T) {
		file := env.CreateFile(root, owner, "published.bin", content)

		// The session a crash leaves behind after the file row is written.
		if _, err := env.DB.Pool.Exec(ctx, `
			INSERT INTO incomplete_uploads (
				id, project_id, folder_id, filename, size_bytes, offset_bytes,
				mime_type, storage_key, uploaded_by, status
			) VALUES ($1, $2, $3, $4, $5, 0, $6, $7, $8, 'finalizing')`,
			file.ID, project.ID, root.ID, file.Name, file.SizeBytes,
			file.MimeType, file.StorageKey, owner.ID,
		); err != nil {
			t.Fatalf("failed to recreate the crashed session: %v", err)
		}

		cleaner.CleanupExpired(ctx)

		exists, err := inner.Exists(ctx, file.StorageKey)
		if err != nil {
			t.Fatalf("failed to check the object: %v", err)
		}
		if !exists {
			t.Error("cleanup deleted the bytes of a published file: it lists in the UI " +
				"and 500s on download, which reads to a user as data loss")
		}
	})
}
