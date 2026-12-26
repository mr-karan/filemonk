package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestPublicationOutlivesTheRequest covers the upload that could never finish
// from a browser.
//
// Assembling the final object ran inside the request that delivered the last
// chunk, bound to its context. The browser gives HEAD twenty seconds, so a
// file whose assembly took longer was cancelled by the client's own timeout,
// restarted from scratch by the recovery HEAD, cancelled again, and so on
// forever, leaving an aborted object behind each time. Publication now runs
// detached from the request; the request waits briefly and otherwise hands
// the client an offset to poll.
func TestPublicationOutlivesTheRequest(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	env.UploadSessions.WithPublishWait(50 * time.Millisecond)

	slow := storagetest.NewFaultyBackend(env.StorageManager.GetDefaultBackend())
	slow.Delay("Put", 300*time.Millisecond)
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, slow)

	owner := env.CreateUser("publish@test.com", "Owner", true)
	project := env.CreateProject(owner, "Publication", "publication")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	content := []byte("slow")

	create := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/upload/", nil)
	create.Header.Set("Authorization", "Bearer "+token)
	create.Header.Set("Tus-Resumable", "1.0.0")
	create.Header.Set("Upload-Length", strconv.Itoa(len(content)))
	create.Header.Set("Upload-Metadata", "filename "+base64.StdEncoding.EncodeToString([]byte("slow.bin"))+",folder_id "+base64.StdEncoding.EncodeToString([]byte(root.ID.String())))
	created := httptest.NewRecorder()
	env.Router.ServeHTTP(created, create)
	env.AssertStatus(created, http.StatusCreated)
	location := created.Header().Get("Location")

	const clientIP, userAgent = "192.0.2.42", "filemonk-tus-test/1.0"
	request := func(method string, body []byte) *httptest.ResponseRecorder {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, method, location, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Offset", "0")
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		if method == http.MethodPatch {
			req.RemoteAddr = clientIP + ":12345"
			req.Header.Set("User-Agent", userAgent)
		}
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		return rr
	}

	// The final chunk lands, but the assembly is slower than the wait: the
	// response reports the full offset and no file yet.
	size := strconv.Itoa(len(content))
	patched := request(http.MethodPatch, content)
	env.AssertStatus(patched, http.StatusNoContent)
	if patched.Header().Get("Upload-Offset") != size || patched.Header().Get("X-File-Id") != "" {
		t.Fatalf("final PATCH should hand off publication: offset=%q file=%q", patched.Header().Get("Upload-Offset"), patched.Header().Get("X-File-Id"))
	}

	// Polling while it runs is not a conflict; it is the same offset again.
	polled := request(http.MethodHead, nil)
	env.AssertStatus(polled, http.StatusOK)
	if polled.Header().Get("Upload-Offset") != size || polled.Header().Get("X-File-Id") != "" {
		t.Fatalf("HEAD during publication: offset=%q file=%q", polled.Header().Get("Upload-Offset"), polled.Header().Get("X-File-Id"))
	}

	deadline := time.Now().Add(5 * time.Second)
	var done *httptest.ResponseRecorder
	for done == nil || done.Header().Get("X-File-Id") == "" {
		if time.Now().After(deadline) {
			t.Fatal("publication never finished")
		}
		time.Sleep(100 * time.Millisecond)
		done = request(http.MethodHead, nil)
		env.AssertStatus(done, http.StatusOK)
	}

	files, err := env.Tree.ListByFolder(t.Context(), root.ID)
	if err != nil || len(files) != 1 || files[0].ID.String() != done.Header().Get("X-File-Id") {
		t.Fatalf("published file: %v %v", files, err)
	}
	if puts := slow.Calls("Put"); puts != 2 {
		t.Fatalf("expected one staged block and one assembly, got %d Puts", puts)
	}
	// Let publication enqueue the event, then drain the audit queue to disk.
	env.UploadSessions.Wait()
	env.AuditService.Stop()
	logs, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{
		ProjectID: &project.ID,
		Action:    "file.upload", ResourceID: &files[0].ID, Limit: 10,
	})
	if err != nil || len(logs) != 1 {
		t.Fatalf("upload audit entries = %d, want 1: %v", len(logs), err)
	}
	if logs[0].IPAddress != clientIP || logs[0].UserAgent != userAgent {
		t.Fatalf("upload audit IP and user agent = %q, %q, want %q, %q", logs[0].IPAddress, logs[0].UserAgent, clientIP, userAgent)
	}
	wantMetadata := model.JSONB{
		"name": "slow.bin", "path": "/slow.bin", "size_bytes": float64(4),
		"via": "tus", "revision_id": files[0].RevisionID.String(), "revision_number": float64(1),
		"replaced": false, "conflict_policy": "error", "conflict_outcome": "created",
	}
	for key, want := range wantMetadata {
		if got := logs[0].Metadata[key]; got != want {
			t.Errorf("upload metadata %s = %v, want %v", key, got, want)
		}
	}
}

// A request can read the session just before a publication deletes it. It must
// then report the finished file, or the client starts the whole upload again.
func TestPublicationFinishesBetweenReadAndLease(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("finish@test.com", "Owner", true)
	project := env.CreateProject(owner, "Finish", "finish")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	for _, tc := range []struct {
		method    string
		published bool
		want      int
	}{
		{http.MethodHead, true, http.StatusOK},
		{http.MethodPatch, true, http.StatusNoContent},
		{http.MethodPatch, false, http.StatusNotFound},
	} {
		upload := &model.IncompleteUpload{
			ProjectID: project.ID, FolderID: root.ID, Filename: "finish.bin", SizeBytes: 4, OffsetBytes: 4,
			StorageKey: "finish", UploadedBy: owner.ID,
		}
		if err := env.UploadRepo.Create(t.Context(), upload, env.Settings.Get().FileVersionLimit); err != nil {
			t.Fatal(err)
		}
		tx, err := env.DB.Pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var pid int
		if err := tx.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		// The delete stays invisible until the commit, so the request still
		// reads the session and then waits for it.
		if _, err := tx.Exec(t.Context(), `DELETE FROM incomplete_uploads WHERE id = $1`, upload.ID); err != nil {
			t.Fatal(err)
		}
		fileID := uuid.New()
		if tc.published {
			if _, err := tx.Exec(t.Context(), `INSERT INTO upload_receipts (id, project_id, uploaded_by, size_bytes, filename, file_id)
				VALUES ($1, $2, $3, 4, 'finish.bin', $4)`, upload.ID, project.ID, owner.ID, fileID); err != nil {
				t.Fatal(err)
			}
		}

		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequest(tc.method, "/api/v1/projects/"+project.Slug+"/upload/"+upload.ID.String(), nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Tus-Resumable", "1.0.0")
			req.Header.Set("Upload-Offset", "4")
			req.Header.Set("Content-Type", "application/offset+octet-stream")
			rr := httptest.NewRecorder()
			env.Router.ServeHTTP(rr, req)
			answered <- rr
		}()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var waiting bool
			if err := env.DB.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never waited for the session", tc.method)
			}
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		rr := <-answered
		if rr.Code != tc.want {
			t.Errorf("%s with published=%v returned %d, want %d: %s", tc.method, tc.published, rr.Code, tc.want, rr.Body.String())
		}
		if got := rr.Header().Get("X-File-Id"); tc.published && got != fileID.String() {
			t.Errorf("%s X-File-Id = %q, want %s", tc.method, got, fileID)
		}
	}
}

type pausedAssemblyBackend struct {
	storage.Backend
	started chan<- struct{}
	resume  <-chan struct{}
}

func (b pausedAssemblyBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	b.started <- struct{}{}
	select {
	case <-b.resume:
		return b.Backend.Get(ctx, key)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestUploadReplacementRechecksPermissionAtPublication(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	env.UploadSessions.WithPublishWait(50 * time.Millisecond)

	owner := env.CreateUser("owner@publication.test", "Owner", false)
	editor := env.CreateUser("editor@publication.test", "Editor", false)
	project := env.CreateProject(owner, "Publication", "publication")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	file := env.CreateFile(env.GetRootFolder(project), owner, "report.txt", []byte("original"))

	token := env.GetToken(editor)
	request := func(req *http.Request) *httptest.ResponseRecorder {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		return rr
	}
	base := "/api/v1/projects/" + project.Slug
	create := httptest.NewRequest(http.MethodPost, base+"/upload/", nil)
	create.Header.Set("Upload-Length", "3")
	create.Header.Set("Upload-Metadata", tusMetadata(map[string]string{
		"filename": file.Name, "conflict_policy": "replace", "replace_file_id": file.ID.String(), "expected_revision_id": file.RevisionID.String(),
	}))
	created := request(create)
	env.AssertStatus(created, http.StatusCreated)

	started, resume := make(chan struct{}, 1), make(chan struct{})
	backend := env.StorageManager.GetDefaultBackend()
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, pausedAssemblyBackend{backend, started, resume})
	release := sync.OnceFunc(func() { close(resume) })
	defer func() {
		release()
		env.UploadSessions.Wait()
	}()

	patch := httptest.NewRequest(http.MethodPatch, created.Header().Get("Location"), strings.NewReader("new"))
	patch.Header.Set("Upload-Offset", "0")
	patch.Header.Set("Content-Type", "application/offset+octet-stream")
	patched := request(patch)
	env.AssertStatus(patched, http.StatusNoContent)
	if patched.Header().Get("Upload-Offset") != "3" || patched.Header().Get("X-File-Id") != "" {
		t.Fatalf("expected completed upload awaiting publication, got %v", patched.Header())
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("publication never started assembling")
	}
	if err := env.MemberRepo.Remove(t.Context(), project.ID, editor.ID); err != nil {
		t.Fatal(err)
	}
	release()
	env.UploadSessions.Wait()

	env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)
	download := env.Request(http.MethodGet, base+"/files/"+file.ID.String()+"/download", nil, env.GetToken(owner))
	env.AssertStatus(download, http.StatusOK)
	if got := download.Body.String(); got != "original" {
		t.Fatalf("download after permission revocation = %q, want original", got)
	}
}
