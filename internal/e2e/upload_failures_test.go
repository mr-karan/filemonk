package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// uploadLinkPath creates an upload link for a folder and returns its endpoint.
func uploadLinkPath(t *testing.T, env *testutil.TestEnv, owner *model.User, project *model.Project, folder *model.Folder) string {
	t.Helper()
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	rr := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links", map[string]any{
		"resource_type": "folder", "resource_id": folder.ID.String(), "allow_upload": true,
	}, env.GetToken(owner))
	env.AssertStatus(rr, http.StatusCreated)
	var created struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	return "/api/v1/s/" + created.Data.Token + "/upload"
}

// postUntypedFile uploads a file whose part carries no Content-Type.
func postUntypedFile(t *testing.T, env *testutil.TestEnv, path, name, token string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="` + name + `"`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("content")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)
	return rr
}

func TestUploadWithoutContentTypeIsStoredAsBinary(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("untyped@test.com", "Owner", true)
	project := env.CreateProject(owner, "Untyped", "untyped")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "inbox", &root.ID)
	grantee := env.CreateUser("untyped-grantee@test.com", "Grantee", false)
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: grantee.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, path, token string }{
		{"shared folder", "/api/v1/shared/folders/" + folder.ID.String() + "/files", env.GetToken(grantee)},
		{"upload link", uploadLinkPath(t, env, owner, project, folder), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env.AssertStatus(postUntypedFile(t, env, tc.path, tc.name, tc.token), http.StatusCreated)
			file, err := env.Tree.GetByNameInFolder(t.Context(), folder.ID, tc.name)
			if err != nil || file == nil {
				t.Fatalf("uploaded file missing: %v", err)
			}
			if file.MimeType != "application/octet-stream" {
				t.Errorf("stored content type = %q, want application/octet-stream", file.MimeType)
			}
		})
	}
}

// departingClientBackend cancels the request while its bytes are stored, as
// net/http does when the client disconnects.
type departingClientBackend struct {
	storage.Backend
	cancel context.CancelFunc
}

func (b departingClientBackend) Put(ctx context.Context, _ string, _ io.Reader, _ int64, _ string) error {
	b.cancel()
	<-ctx.Done()
	return ctx.Err()
}

func TestStorageFailureCountsAsFailedUpload(t *testing.T) {
	testutil.Serial(t) // reads process-wide metrics
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("failure-count@test.com", "Owner", true)
	project := env.CreateProject(owner, "Failure count", "failure-count")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	linkPath := uploadLinkPath(t, env, owner, project, root)
	pat := davMovePAT(t, env, owner)
	grantee := env.CreateUser("failure-count-grantee@test.com", "Grantee", false)
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: root.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: grantee.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	granteeToken := env.GetToken(grantee)
	local := env.StorageManager.GetDefaultBackend()
	useBackend := func(t *testing.T, backend storage.Backend) {
		env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)
		t.Cleanup(func() { env.StorageManager.RegisterBackend(model.StorageBackendLocal, local) })
	}
	refuseWrite := func(t *testing.T) {
		faulty := storagetest.NewFaultyBackend(local)
		faulty.FailNext("Put", 1)
		useBackend(t, faulty)
	}
	sendChunk := func(ctx context.Context) *httptest.ResponseRecorder {
		request := func(ctx context.Context, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader([]byte(body)))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Tus-Resumable", "1.0.0")
			for name, value := range headers {
				req.Header.Set(name, value)
			}
			rr := httptest.NewRecorder()
			env.Router.ServeHTTP(rr, req)
			return rr
		}
		created := request(t.Context(), http.MethodPost, "/api/v1/projects/"+project.Slug+"/upload/", "", map[string]string{
			"Upload-Length": "7", "Upload-Metadata": "filename Y2h1bmsudHh0",
		})
		env.AssertStatus(created, http.StatusCreated)
		return request(ctx, http.MethodPatch, created.Header().Get("Location"), "content", map[string]string{
			"Upload-Offset": "0", "Content-Type": "application/offset+octet-stream",
		})
	}
	countDuring := func(protocol, action string, run func()) uint64 {
		counter := metrics.UploadOperations.WithLabelValues(protocol, action)
		before := counter.Get()
		run()
		return counter.Get() - before
	}
	failuresDuring := func(protocol string, run func()) uint64 {
		return countDuring(protocol, "failure", run)
	}

	t.Run("resumable upload", func(t *testing.T) {
		refuseWrite(t)
		if got := failuresDuring("tus", func() {
			env.AssertStatus(sendChunk(t.Context()), http.StatusInternalServerError)
		}); got != 1 {
			t.Errorf("failure counter = +%d, want +1", got)
		}
	})
	for _, tc := range []struct {
		name string
		wait time.Duration
		want int
	}{
		{"publication that fails while the client waits", time.Minute, http.StatusServiceUnavailable},
		{"publication that fails after the wait", time.Millisecond, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env.UploadSessions.WithPublishWait(tc.wait)
			faulty := storagetest.NewFaultyBackend(local)
			faulty.Delay("Get", 200*time.Millisecond)
			faulty.FailNext("Get", 1)
			useBackend(t, faulty)
			if got := failuresDuring("tus", func() {
				env.AssertStatus(sendChunk(t.Context()), tc.want)
				env.UploadSessions.Wait()
			}); got != 1 {
				t.Errorf("failure counter = +%d, want +1", got)
			}
		})
	}
	for i, tc := range []struct {
		name, protocol string
		send           func(name string) *httptest.ResponseRecorder
	}{
		{"upload link", "share_link", func(name string) *httptest.ResponseRecorder {
			return postUntypedFile(t, env, linkPath, name, "")
		}},
		{"single request", "multipart", func(name string) *httptest.ResponseRecorder {
			return postUntypedFile(t, env, "/api/v1/projects/"+project.Slug+"/files", name, token)
		}},
		{"shared folder", "multipart", func(name string) *httptest.ResponseRecorder {
			return postUntypedFile(t, env, "/api/v1/shared/folders/"+root.ID.String()+"/files", name, granteeToken)
		}},
		{"WebDAV", "webdav", func(name string) *httptest.ResponseRecorder {
			return davPut(t, env, project.Slug, name, owner.Email, pat, []byte("content"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bytesBefore := metrics.UploadBytesTotal.Get()
			if got := countDuring(tc.protocol, "completed", func() {
				env.AssertStatus(tc.send("saved-"+tc.protocol+"-"+strconv.Itoa(i)), http.StatusCreated)
			}); got != 1 {
				t.Errorf("completed counter = +%d, want +1", got)
			}
			if got := metrics.UploadBytesTotal.Get() - bytesBefore; got != 7 {
				t.Errorf("upload bytes = +%d, want +7", got)
			}
			refuseWrite(t)
			if got := failuresDuring(tc.protocol, func() {
				env.AssertStatus(tc.send("failed-"+tc.protocol+"-"+strconv.Itoa(i)), http.StatusInternalServerError)
			}); got != 1 {
				t.Errorf("failure counter = +%d, want +1", got)
			}
		})
	}
	t.Run("a WebDAV body that breaks off is not a failure", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/dav/"+project.Slug+"/broken.txt",
			io.MultiReader(strings.NewReader("con"), iotest.ErrReader(io.ErrUnexpectedEOF)))
		req.ContentLength = 7
		req.SetBasicAuth(owner.Email, pat)
		if got := failuresDuring("webdav", func() {
			env.AssertStatus(sendStorageRequest(env, req), http.StatusInternalServerError)
		}); got != 0 {
			t.Errorf("failure counter = +%d, want no change", got)
		}
	})
	t.Run("a client that disconnects is not a failure", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		useBackend(t, departingClientBackend{local, cancel})
		if got := failuresDuring("tus", func() { sendChunk(ctx) }); got != 0 {
			t.Errorf("failure counter = +%d, want no change", got)
		}
	})
}
