package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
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
	env.UploadHandler.WithPublishWait(50 * time.Millisecond)

	slow := storage.NewFaultyBackend(env.StorageManager.GetDefaultBackend())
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

	files, err := env.FileRepo.ListByFolder(t.Context(), root.ID)
	if err != nil || len(files) != 1 || files[0].ID.String() != done.Header().Get("X-File-Id") {
		t.Fatalf("published file: %v %v", files, err)
	}
	if puts := slow.Calls("Put"); puts != 2 {
		t.Fatalf("expected one staged block and one assembly, got %d Puts", puts)
	}
	// Let publication enqueue the event, then drain the audit queue to disk.
	env.UploadHandler.Wait()
	env.AuditService.Start(t.Context())
	env.AuditService.Stop()
	logs, _, err := env.AuditRepo.List(t.Context(), project.ID, repository.AuditFilter{
		Action: "file.upload", ResourceID: &files[0].ID, Limit: 10,
	})
	if err != nil || len(logs) != 1 {
		t.Fatalf("upload audit entries = %d, want 1: %v", len(logs), err)
	}
	if logs[0].IPAddress != clientIP || logs[0].UserAgent != userAgent {
		t.Fatalf("upload audit IP and user agent = %q, %q, want %q, %q", logs[0].IPAddress, logs[0].UserAgent, clientIP, userAgent)
	}
}
