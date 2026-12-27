package e2e

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// lostReply marks a transaction whose COMMIT succeeds without the application
// learning it. A deferred trigger raises it, so it opens the reply to COMMIT.
const lostReply = "lose the reply to this commit"

// commitRelay passes connections on to PostgreSQL. It holds back a marked
// reply, waits until PostgreSQL has committed and then drops the connection.
type commitRelay struct {
	server string
	lost   atomic.Int32
}

func startCommitRelay(t *testing.T, databaseURL string) (*commitRelay, string) {
	t.Helper()
	address, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	relay := &commitRelay{server: address.Host}
	address.Host = listener.Addr().String()
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go relay.serve(client)
		}
	}()
	return relay, address.String()
}

func (r *commitRelay) serve(client net.Conn) {
	defer func() { _ = client.Close() }()
	server, err := net.Dial("tcp", r.server)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	go func() {
		_, _ = io.Copy(server, client)
		_ = server.Close()
	}()

	var held []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := server.Read(buf)
		if err != nil {
			return
		}
		if held == nil && !bytes.Contains(buf[:n], []byte(lostReply)) {
			if _, err := client.Write(buf[:n]); err != nil {
				return
			}
			continue
		}
		held = append(held, buf[:n]...)
		if bytes.Contains(held, []byte("COMMIT\x00")) {
			r.lost.Add(1)
			return
		}
	}
}

// The application must not clean up after a commit that it only believes to
// have failed: the file is saved, and its object is the only copy.
func TestLostCommitReplyKeepsRowsAndObjectsInStep(t *testing.T) {
	testutil.Serial(t) // reads process-wide metrics
	var relay *commitRelay
	env := testutil.NewTestEnv(t, func(cfg *config.Config) {
		relay, cfg.Database.URL = startCommitRelay(t, cfg.Database.URL)
	})
	defer env.Close()

	owner := env.CreateUser("lost-commit@test.com", "Owner", false)
	project := env.CreateProject(owner, "Lost commit", "lost-commit")
	root := env.GetRootFolder(project)
	pat, token := davMovePAT(t, env, owner), env.GetToken(owner)
	base := "/api/v1/projects/" + project.Slug
	target := env.CreateFile(root, owner, "target.txt", []byte("old"))
	trashed := env.CreateFile(root, owner, "trashed.txt", []byte("trashed"))
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+trashed.ID.String(), nil, token), http.StatusNoContent)

	put := func(name string) *httptest.ResponseRecorder {
		return davPut(t, env, project.Slug, name, owner.Email, pat, []byte("content"))
	}
	// loseReply runs one request whose commit reply is lost.
	loseReply := func(t *testing.T, send func() *httptest.ResponseRecorder) {
		t.Helper()
		before := relay.lost.Load()
		remove := raise(t, env, "NOTICE '"+lostReply+"'", onFileCommit)
		w := send()
		remove()
		if lost := relay.lost.Load() - before; w.Code < 500 || lost != 1 {
			t.Fatalf("status = %d after %d lost replies, want a server error after 1: %s", w.Code, lost, w.Body.String())
		}
	}
	requireContent := func(t *testing.T, name string) string {
		t.Helper()
		file := storageTestFile(t, env, root.ID, name)
		w := env.Request(http.MethodGet, base+"/files/"+file.ID.String()+"/download", nil, token)
		if w.Code != http.StatusOK || w.Body.String() != "content" {
			t.Errorf("download of %s = %d %q, want the saved content", name, w.Code, w.Body.String())
		}
		return file.ID.String()
	}

	t.Run("put", func(t *testing.T) {
		loseReply(t, func() *httptest.ResponseRecorder { return put("new.txt") })
		requireObjectsMatchRows(t, env)
		requireContent(t, "new.txt")
	})
	t.Run("put over a file", func(t *testing.T) {
		loseReply(t, func() *httptest.ResponseRecorder { return put(target.Name) })
		requireObjectsMatchRows(t, env)
		requireContent(t, target.Name)
		if versions, err := env.Tree.Revisions(t.Context(), project.ID, target.ID); err != nil || len(versions) != 2 {
			t.Errorf("versions = %v, %v, want 2", versions, err)
		}
	})
	t.Run("resumable upload", func(t *testing.T) {
		completed := metrics.UploadOperations.WithLabelValues("tus", "completed")
		completedBefore, bytesBefore, activeBefore := completed.Get(), metrics.UploadBytesTotal.Get(), metrics.ActiveUploads.Get()
		started := sendStorageRequest(env, limitTUSStart(base, token, map[string]string{"filename": "resumable.txt"}))
		env.AssertStatus(started, http.StatusCreated)
		session := started.Header().Get("Location")
		loseReply(t, func() *httptest.ResponseRecorder {
			return sendStorageRequest(env, limitTUSPatch(session, token, 0, "content"))
		})
		requireObjectsMatchRows(t, env)
		fileID := requireContent(t, "resumable.txt")

		again := httptest.NewRequest(http.MethodHead, session, nil)
		again.Header.Set("Authorization", "Bearer "+token)
		again.Header.Set("Tus-Resumable", "1.0.0")
		w := sendStorageRequest(env, again)
		if w.Code != http.StatusOK || w.Header().Get("Upload-Offset") != "7" || w.Header().Get("X-File-Id") != fileID {
			t.Errorf("asking again = %d %v, want the finished file %s", w.Code, w.Header(), fileID)
		}
		if got := completed.Get() - completedBefore; got != 1 {
			t.Errorf("completed counter = +%d, want +1", got)
		}
		if got := metrics.UploadBytesTotal.Get() - bytesBefore; got != 7 {
			t.Errorf("upload bytes = +%d, want +7", got)
		}
		if got := metrics.ActiveUploads.Get() - activeBefore; got != 0 {
			t.Errorf("active upload gauge changed by %v, want no change", got)
		}
	})
	t.Run("purge", func(t *testing.T) {
		loseReply(t, func() *httptest.ResponseRecorder {
			return env.Request(http.MethodDelete, base+"/trash/"+trashed.ID.String(), nil, token)
		})
		if entries := listTrash(t, env, project.Slug, token); len(entries) != 0 {
			t.Errorf("the trash still holds %d entries", len(entries))
		}
		requireObjectsMatchRows(t, env)
	})
}
