package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestResumeAfterScratchFileIsLost is about silent corruption, not about
// resumability.
//
// A local-backend upload assembles into a scratch file on the server's disk
// while its progress is recorded in Postgres. Those two stores have different
// lifetimes: a container redeploy mid-upload, /tmp on tmpfs, a tmp-reaper
// aging out a paused upload, or a second replica taking the next chunk all
// leave the database claiming progress the disk cannot account for.
//
// The chunk writer used to open that file with O_CREATE and seek straight to
// the recorded offset. With the file gone it made an empty one and seeked into
// a hole, so the finished upload was exactly the right length, passed every
// size check, and contained zeros wherever the missing prefix had been. The
// stored checksum was computed from the real bytes and nothing ever compared it
// against the object, so the file was quietly wrong forever.
//
// The only correct outcome is to refuse: the prefix is unrecoverable, so the
// session rewinds and the client sends it again.
func TestResumeAfterScratchFileIsLost(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("scratch@test.com", "Owner", true)
	project := env.CreateProject(owner, "Scratch", "scratch")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	first := bytes.Repeat([]byte("A"), 2048)
	second := bytes.Repeat([]byte("B"), 2048)
	whole := append(append([]byte{}, first...), second...)

	session := startTusUpload(t, env, token, project, root.ID, "resumed.bin", len(whole))

	if got := session.patch(0, first); got.Code != http.StatusNoContent {
		t.Fatalf("first chunk failed: %d %s", got.Code, got.Body.String())
	}
	if got := session.offset(); got != len(first) {
		t.Fatalf("offset after the first chunk = %d, want %d", got, len(first))
	}

	// The server loses the partial upload. This is the deploy-restart case,
	// reproduced directly.
	scratch := filepath.Join(os.TempDir(), "filemonk_uploads", session.id().String())
	if _, err := os.Stat(scratch); err != nil {
		t.Fatalf("expected a scratch file at %s: %v", scratch, err)
	}
	if err := os.Remove(scratch); err != nil {
		t.Fatalf("could not remove the scratch file: %v", err)
	}

	// The client resumes where the server told it to. It must not be allowed
	// to succeed, because the first 2048 bytes no longer exist anywhere.
	got := session.patch(len(first), second)
	if got.Code != http.StatusConflict {
		t.Fatalf("resuming onto a lost scratch file returned %d, want 409 — "+
			"anything else publishes a file with zeros where the prefix was. Body: %s",
			got.Code, got.Body.String())
	}

	// And the session says so, so the client restarts rather than retrying
	// into the same hole.
	if got := session.offset(); got != 0 {
		t.Fatalf("resume offset after the rewind = %d, want 0", got)
	}

	// Re-uploading from the beginning produces the real file.
	if got := session.patch(0, whole); got.Code != http.StatusNoContent {
		t.Fatalf("restarting the upload failed: %d %s", got.Code, got.Body.String())
	}

	fileID := got.Header().Get("X-File-Id")
	if fileID == "" {
		fileID = session.id().String()
	}

	rr := env.Request(http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/files/%s/download", project.Slug, fileID), nil, token)
	if rr.Code != http.StatusOK && rr.Code != http.StatusFound {
		t.Fatalf("download after the restart returned %d: %s", rr.Code, rr.Body.String())
	}

	file, err := env.FileRepo.GetByID(ctx, session.id())
	if err != nil || file == nil {
		t.Fatalf("the restarted upload published no file: %v", err)
	}

	backend := env.StorageManager.GetDefaultBackend()
	reader, err := backend.Get(ctx, file.StorageKey)
	if err != nil {
		t.Fatalf("could not read the stored object: %v", err)
	}
	defer func() { _ = reader.Close() }()

	stored := make([]byte, len(whole))
	if _, err := io.ReadFull(reader, stored); err != nil {
		t.Fatalf("could not read the stored bytes: %v", err)
	}

	if !bytes.Equal(stored, whole) {
		zeros := 0
		for _, b := range stored {
			if b == 0 {
				zeros++
			}
		}
		t.Fatalf("the stored object is not what was uploaded (%d zero bytes of %d)", zeros, len(stored))
	}
}

// TestZeroByteUploadPublishesAFile covers the file with nothing in it.
//
// A TUS session was created for it like any other, but every PATCH rejects a
// zero-length body, so the row could never be written. A client sees offset 0
// equal to length 0, calls the upload complete without sending a PATCH, and
// reports success — and the file existed nowhere. Empty files are ordinary:
// marker files, touched placeholders, a document nobody has typed into yet.
func TestZeroByteUploadPublishesAFile(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("empty@test.com", "Owner", true)
	project := env.CreateProject(owner, "Empty", "empty")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	// Creation alone, with no PATCH — which is all a client sends for an empty
	// file.
	session := startTusUpload(t, env, token, project, root.ID, "placeholder.txt", 0)

	file, err := env.FileRepo.GetByID(ctx, session.id())
	if err != nil || file == nil {
		t.Fatalf("an empty upload published no file at all: %v", err)
	}
	if file.SizeBytes != 0 {
		t.Errorf("size = %d, want 0", file.SizeBytes)
	}
	if file.Name != "placeholder.txt" {
		t.Errorf("name = %q, want placeholder.txt", file.Name)
	}

	// It has to be readable, not just present.
	rr := env.Request(http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	backend := env.StorageManager.GetDefaultBackend()
	if exists, err := backend.Exists(ctx, file.StorageKey); err != nil || !exists {
		t.Errorf("the empty file has no object behind it (exists=%v err=%v)", exists, err)
	}
}
