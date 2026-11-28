package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestTUSStagedRecovery(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	owner := env.CreateUser("staging@test.com", "Uploader", false)
	other := env.CreateUser("staging-other@test.com", "Other uploader", false)
	project := env.CreateProject(owner, "Staging", "staging")
	root := env.GetRootFolder(project)
	if err := env.MemberRepo.Add(t.Context(), &model.ProjectMember{ProjectID: project.ID, UserID: other.ID, Role: model.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	token := env.GetToken(owner)
	otherToken := env.GetToken(other)
	endpoint := "/api/v1/projects/" + project.Slug + "/upload/"
	request := func(method, url, auth string, body []byte, offset int64, unknown bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Offset", strconv.FormatInt(offset, 10))
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		if unknown {
			req.ContentLength = -1
		}
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		return rr
	}
	create := func(t *testing.T, name string, size int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, endpoint, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Length", strconv.Itoa(size))
		req.Header.Set("Upload-Metadata", "filename "+base64.StdEncoding.EncodeToString([]byte(name))+",folder_id "+base64.StdEncoding.EncodeToString([]byte(root.ID.String())))
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
		}
		return rr.Header().Get("Location")
	}
	t.Run("single PATCH allocation stays bounded across blocks", func(t *testing.T) {
		const size = 20<<20 + 123
		data := bytes.Repeat([]byte("staged upload data"), size/len("staged upload data")+1)[:size]
		url := create(t, "allocation.bin", size)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		response := request(http.MethodPatch, url, token, data, 0, false)
		runtime.ReadMemStats(&after)

		if response.Code != http.StatusNoContent || response.Header().Get("X-File-Id") == "" {
			t.Fatalf("PATCH did not publish the file: %d %s", response.Code, response.Body.String())
		}
		file, err := env.FileRepo.GetByNameInFolder(t.Context(), root.ID, "allocation.bin")
		checksum := sha256.Sum256(data)
		if err != nil || file == nil || file.SizeBytes != size || file.ChecksumSHA256 != hex.EncodeToString(checksum[:]) {
			t.Fatalf("published file does not match uploaded bytes: %v, %v", file, err)
		}
		allocated := after.TotalAlloc - before.TotalAlloc
		t.Logf("allocated %d bytes per upload", allocated)
		// Leave 5 MiB for HTTP, database and storage overhead beyond the two block buffers.
		if allocated > 15<<20 {
			t.Fatalf("PATCH and publication allocated %d bytes, want at most %d", allocated, 15<<20)
		}
	})
	t.Run("OPTIONS works without a version and HEAD requires one", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, endpoint, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		env.AssertStatus(rr, http.StatusNoContent)
		if rr.Header().Get("Tus-Version") != "1.0.0" {
			t.Fatal("missing supported version")
		}
		url := create(t, "version.txt", 10)
		req = httptest.NewRequest(http.MethodHead, url, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rr = httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		env.AssertStatus(rr, http.StatusPreconditionFailed)
	})
	t.Run("small and unknown-length PATCHes retain exact bytes across block boundaries", func(t *testing.T) {
		data := bytes.Repeat([]byte("block-data-"), 600000)
		url := create(t, "blocks.txt", len(data))
		for _, method := range []string{http.MethodHead, http.MethodPatch, http.MethodDelete} {
			env.AssertStatus(request(method, url, otherToken, nil, 0, false), http.StatusNotFound)
		}
		env.AssertStatus(request(http.MethodPatch, url, token, nil, 0, false), http.StatusNoContent)
		offset := int64(0)
		for _, size := range []int64{1, 7, 5<<20 + 11, int64(len(data)) - (5<<20 + 19)} {
			rr := request(http.MethodPatch, url, token, data[offset:offset+size], offset, true)
			if rr.Code != http.StatusNoContent {
				t.Fatalf("patch at %d: %d %s", offset, rr.Code, rr.Body.String())
			}
			offset += size
			rr = request(http.MethodHead, url, token, nil, 0, false)
			env.AssertStatus(rr, http.StatusOK)
			if rr.Header().Get("Upload-Offset") != strconv.FormatInt(offset, 10) || rr.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("wrong HEAD: %v", rr.Header())
			}
		}
		// The final response may be lost. HEAD must still confirm completion.
		completed := request(http.MethodHead, url, token, nil, 0, false)
		env.AssertStatus(completed, http.StatusOK)
		if completed.Header().Get("X-File-Id") == "" {
			t.Fatal("completed upload has no receipt")
		}
		env.AssertStatus(request(http.MethodHead, url, otherToken, nil, 0, false), http.StatusNotFound)
		env.AssertStatus(request(http.MethodPatch, url, token, nil, offset, false), http.StatusNoContent)
		file, err := env.FileRepo.GetByNameInFolder(t.Context(), root.ID, "blocks.txt")
		if err != nil || file == nil {
			t.Fatal("completed file missing")
		}
		checksum := sha256.Sum256(data)
		if file.ChecksumSHA256 != hex.EncodeToString(checksum[:]) {
			t.Fatal("checksum differs from original")
		}
		var queued bool
		if err := env.DB.Pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pending_object_deletions WHERE storage_key = $1)`, file.StorageKey).Scan(&queued); err != nil || queued {
			t.Fatalf("published object queued for deletion: %v, %v", queued, err)
		}
		download := env.Request(http.MethodGet, "/api/v1/projects/"+project.Slug+"/files/"+file.ID.String()+"/download?preview=1", nil, token)
		if !bytes.Equal(download.Body.Bytes(), data) {
			t.Fatal("download differs from original")
		}
		var count int
		if err := env.DB.Pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM upload_blocks`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("completed staging records remain: %d, %v", count, err)
		}
	})
	t.Run("empty uploads retain a completion receipt", func(t *testing.T) {
		url := create(t, "empty.txt", 0)
		rr := request(http.MethodHead, url, token, nil, 0, false)
		env.AssertStatus(rr, http.StatusOK)
		if rr.Header().Get("Upload-Length") != "0" || rr.Header().Get("X-File-Id") == "" {
			t.Fatal("missing empty upload receipt")
		}
	})
	t.Run("publication failure can be retried with HEAD without retransmitting bytes", func(t *testing.T) {
		existing := env.CreateFile(root, owner, "conflict.txt", []byte("existing"))
		url := create(t, "conflict.txt", 3)
		env.AssertStatus(request(http.MethodPatch, url, token, []byte("new"), 0, false), http.StatusConflict)
		env.AssertStatus(request(http.MethodHead, url, token, nil, 0, false), http.StatusConflict)
		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/projects/"+project.Slug+"/files/"+existing.ID.String(), nil, token), http.StatusNoContent)
		rr := request(http.MethodHead, url, token, nil, 0, false)
		env.AssertStatus(rr, http.StatusOK)
		if rr.Header().Get("Upload-Offset") != "3" || rr.Header().Get("X-File-Id") == "" {
			t.Fatal("publication did not recover")
		}
	})
	t.Run("cancelling removes the session and durably queues partial objects", func(t *testing.T) {
		url := create(t, "cancel.txt", 10)
		env.AssertStatus(request(http.MethodPatch, url, token, []byte("part"), 0, false), http.StatusNoContent)
		env.AssertStatus(request(http.MethodDelete, url, token, nil, 0, false), http.StatusNoContent)
		env.AssertStatus(request(http.MethodHead, url, token, nil, 0, false), http.StatusNotFound)
		var count int
		if err := env.DB.Pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM upload_blocks`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("cancelled staging records remain: %d, %v", count, err)
		}
	})
	t.Run("HEAD cannot renew an expired session by acquiring its lease", func(t *testing.T) {
		url := create(t, "expired.txt", 10)
		env.AssertStatus(request(http.MethodPatch, url, token, []byte("part"), 0, false), http.StatusNoContent)
		if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE incomplete_uploads SET updated_at = NOW() - INTERVAL '2 days'
			WHERE filename = 'expired.txt' AND project_id = $1`, project.ID); err != nil {
			t.Fatal(err)
		}
		env.AssertStatus(request(http.MethodHead, url, token, nil, 0, false), http.StatusNotFound)
	})
}
