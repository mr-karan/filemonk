package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestZIPDownloadsAtOnceAreLimited(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("zip-slots@test.com", "Owner", false)
	member := env.CreateUser("zip-slots-member@test.com", "Member", false)
	project := env.CreateProject(owner, "ZIP slots", "zip-slots")
	env.AddMember(project.ID, member.ID, model.RoleViewer)
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Folder", &root.ID)
	env.CreateFile(folder, owner, "file.txt", []byte("content"))

	api := "/api/v1/projects/" + project.Slug
	items := "/download-zip?item=folder:" + folder.ID.String()
	ownerToken, memberToken := env.GetToken(owner), env.GetToken(member)
	link := createFolderLink(t, env, api+"/share-links", ownerToken, folder.ID, false)
	otherLink := createFolderLink(t, env, api+"/share-links", ownerToken, folder.ID, false)

	started := make(chan struct{}, 100)
	finish := make(chan struct{})
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, beforeReadBackend{
		Backend: env.StorageManager.GetDefaultBackend(),
		beforeRead: func(ctx context.Context) error {
			started <- struct{}{}
			select {
			case <-finish:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})

	asPerson := func(path, token string) func(context.Context) *http.Request {
		return func(ctx context.Context) *http.Request {
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			return req
		}
	}
	throughLink := func(token, address string) func(context.Context) *http.Request {
		return func(ctx context.Context) *http.Request {
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/s/"+token+"/download", nil)
			req.RemoteAddr = address + ":1234"
			return req
		}
	}
	type download struct {
		done   chan *httptest.ResponseRecorder
		cancel context.CancelFunc
	}
	start := func(who string, request func(context.Context) *http.Request) download {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		running := download{done: make(chan *httptest.ResponseRecorder, 1), cancel: cancel}
		go func() { running.done <- sendStorageRequest(env, request(ctx)) }()
		select {
		case <-started:
		case res := <-running.done:
			t.Fatalf("%s: download = %d %s, want it to start", who, res.Code, res.Body.String())
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: download did not start", who)
		}
		return running
	}
	refused := func(who, accept string, request func(context.Context) *http.Request) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		req := request(ctx)
		req.Header.Set("Accept", accept)
		res := sendStorageRequest(env, req)
		if res.Code != http.StatusTooManyRequests || res.Header().Get("Retry-After") == "" ||
			!strings.HasPrefix(res.Header().Get("Content-Type"), accept) ||
			!strings.Contains(res.Body.String(), "3 ZIP downloads are already running") {
			t.Fatalf("%s: download = %d, Retry-After %q, %s, want 429 as %s", who, res.Code, res.Header().Get("Retry-After"), res.Body.String(), accept)
		}
	}

	var running []download
	for range 3 {
		running = append(running, start("owner", asPerson(api+items, ownerToken)))
	}
	refused("owner's fourth", "application/json", asPerson(api+items, ownerToken))
	refused("owner's fourth in a browser", "text/html", asPerson(api+items, ownerToken))
	refused("owner's fourth from shared files", "application/json", asPerson("/api/v1/shared"+items, ownerToken))
	running = append(running, start("member", asPerson(api+items, memberToken)))

	for range 3 {
		running = append(running, start("link", throughLink(link, "192.0.2.10")))
	}
	refused("link's fourth", "application/json", throughLink(link, "192.0.2.10"))
	refused("link's fourth in a browser", "text/html", throughLink(link, "192.0.2.10"))
	running = append(running,
		start("link from another address", throughLink(link, "192.0.2.11")),
		start("another link", throughLink(otherLink, "192.0.2.10")))

	// A client that disconnects gives its place back.
	running[0].cancel()
	<-running[0].done
	running[0] = start("owner after a disconnect", asPerson(api+items, ownerToken))

	close(finish)
	for _, download := range running {
		if res := <-download.done; res.Code != http.StatusOK {
			t.Errorf("download that was let through = %d, want 200", res.Code)
		}
		download.cancel()
	}
	env.AssertStatus(sendStorageRequest(env, asPerson(api+items, ownerToken)(t.Context())), http.StatusOK)
}
