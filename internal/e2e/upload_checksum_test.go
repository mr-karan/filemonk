package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestChecksumSurvivesAFailedFinalization covers a corruption that a retry
// produced deterministically, not occasionally.
//
// The final chunk is hashed, then the session is marked finalizing, then the
// object is written and the file row created. Marking the session used to save
// the checksum state as well — the state that already included the final chunk
// — while deliberately leaving the offset before that chunk, because the chunk
// is not durable yet.
//
// Those two facts contradict each other. The invariant that makes resumption
// work is that the stored hash state describes exactly offset_bytes bytes. On
// retry the handler restored a hash that already contained the final chunk,
// seeked back to the old offset, and hashed the resent chunk on top: for a file
// split 5+5, the published checksum described first||final||final over bytes
// that were only first||final.
//
// Nothing detected it. The bytes were right, the length was right, and the
// checksum was wrong — so integrity verification would later condemn a file
// that was perfectly intact.
//
// This drives the real HTTP upload path. The earlier repository-level test
// passed nil checksum state straight to the database and so never touched the
// hashing code at all.
func TestChecksumSurvivesAFailedFinalization(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	// A backend that can be told to fail the finalizing Put exactly once.
	inner := env.StorageManager.GetDefaultBackend()
	faulty := storagetest.NewFaultyBackend(inner)
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, faulty)

	owner := env.CreateUser("checksum@test.com", "Owner", true)
	project := env.CreateProject(owner, "Checksums", "checksums")
	token := env.GetToken(owner)

	content := []byte("first-halfsecond-half")
	half := len(content) / 2

	root := env.GetRootFolder(project)

	// Create the TUS session.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/upload/", nil)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", strconv.Itoa(len(content)))
	req.Header.Set("Upload-Metadata", tusMetadata(map[string]string{
		"filename":  "split.bin",
		"folder_id": root.ID.String(),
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

	patch := func(offset int, chunk []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPatch, location, bytes.NewReader(chunk))
		r.Header.Set("Tus-Resumable", "1.0.0")
		r.Header.Set("Upload-Offset", strconv.Itoa(offset))
		r.Header.Set("Content-Type", "application/offset+octet-stream")
		r.Header.Set("Authorization", "Bearer "+token)
		r.ContentLength = int64(len(chunk))

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, r)
		return w
	}

	// First chunk lands normally.
	if got := patch(0, content[:half]); got.Code != http.StatusNoContent {
		t.Fatalf("first chunk failed: %d %s", got.Code, got.Body.String())
	}

	// The final chunk hashes, marks the session finalizing, and then fails to
	// store. This is the crash window the status exists for.
	faulty.FailNext("Put", 1)
	if got := patch(half, content[half:]); got.Code == http.StatusNoContent {
		t.Fatal("the finalizing Put was supposed to fail")
	}

	// The client re-reads the offset and resends the final chunk, which is
	// exactly what a TUS client does.
	head := httptest.NewRequest(http.MethodHead, location, nil)
	head.Header.Set("Tus-Resumable", "1.0.0")
	head.Header.Set("Authorization", "Bearer "+token)
	hw := httptest.NewRecorder()
	env.Router.ServeHTTP(hw, head)

	resumeAt, err := strconv.Atoi(hw.Header().Get("Upload-Offset"))
	if err != nil {
		t.Fatalf("could not read the resume offset: %v (%q)", err, hw.Header().Get("Upload-Offset"))
	}
	if resumeAt != half {
		t.Fatalf("resume offset = %d, want %d — a failed finalization must leave "+
			"the client something to resend", resumeAt, half)
	}

	if got := patch(resumeAt, content[resumeAt:]); got.Code != http.StatusNoContent {
		t.Fatalf("the retry failed: %d %s", got.Code, got.Body.String())
	}

	// The file is published. Its checksum must describe its bytes.
	files, err := env.Tree.ListByFolder(ctx, root.ID)
	if err != nil {
		t.Fatalf("failed to list files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	file := files[0]

	want := sha256.Sum256(content)
	wantHex := hex.EncodeToString(want[:])

	if file.ChecksumSHA256 != wantHex {
		t.Errorf("checksum = %s\n     want %s\n"+
			"the stored bytes are correct but the recorded checksum is not, so "+
			"integrity verification would condemn an intact file",
			file.ChecksumSHA256, wantHex)
	}

	if file.SizeBytes != int64(len(content)) {
		t.Errorf("size = %d, want %d", file.SizeBytes, len(content))
	}

	// And the bytes themselves really are the ones we sent.
	reader, err := inner.Get(ctx, file.StorageKey)
	if err != nil {
		t.Fatalf("failed to read the stored object: %v", err)
	}
	defer func() { _ = reader.Close() }()

	var stored bytes.Buffer
	if _, err := stored.ReadFrom(reader); err != nil {
		t.Fatalf("failed to read object: %v", err)
	}
	if !bytes.Equal(stored.Bytes(), content) {
		t.Errorf("stored bytes = %q, want %q", stored.String(), content)
	}
}

// tusMetadata encodes the Upload-Metadata header: a comma-separated list of
// "key base64(value)" pairs.
func tusMetadata(kv map[string]string) string {
	parts := make([]string, 0, len(kv))
	for k, v := range kv {
		parts = append(parts, k+" "+base64.StdEncoding.EncodeToString([]byte(v)))
	}
	return strings.Join(parts, ",")
}
