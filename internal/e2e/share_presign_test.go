package e2e

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestShareDownloadLimitSurvivesPresigning covers a limit that was enforced on
// the wrong side of the redirect.
//
// For a link with no password, the server issued a presigned URL valid for an
// hour and incremented the counter once, on the way past. The bytes then came
// from object storage directly. Anyone holding that URL could fetch it as many
// times as they liked without the server seeing another request, so a link
// created with max_downloads=1 served unlimited downloads for an hour — and
// revoking the link did nothing to the URL already handed out.
//
// A download limit is only enforceable on the path the bytes actually take, so
// a limited link is now streamed through the server. The test uses a local
// backend configured with a base URL, which is the only local configuration
// that presigns at all — and which, as the last case here records, must not be
// redirected to either, because it cannot expire what it hands out.
func TestShareDownloadLimitSurvivesPresigning(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	// Swap in a backend that presigns. Without a base URL the local backend
	// refuses to, so the redirect branch would never be reached and this test
	// would pass against the bug.
	presigning, err := storage.NewLocalBackend(env.StoragePath, "https://cdn.example.com/objects")
	if err != nil {
		t.Fatalf("failed to build a presigning backend: %v", err)
	}
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, presigning)

	owner := env.CreateUser("presign@test.com", "Owner", true)
	project := env.CreateProject(owner, "Presign", "presign")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "limited.txt", []byte("one download only"))

	token := env.GetToken(owner)

	createLink := func(t *testing.T, body map[string]interface{}) string {
		t.Helper()

		rr := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links", body, token)
		env.AssertStatus(rr, http.StatusCreated)

		var created struct {
			Data struct {
				Token string `json:"token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
			t.Fatalf("failed to read created link: %v", err)
		}
		if created.Data.Token == "" {
			t.Fatal("created link has no token")
		}
		return created.Data.Token
	}

	t.Run("a limited link is streamed, not redirected", func(t *testing.T) {
		link := createLink(t, map[string]interface{}{
			"resource_type": "file",
			"resource_id":   file.ID.String(),
			"max_downloads": 1,
		})

		rr := env.Request(http.MethodGet, "/api/v1/s/"+link+"/download", nil, "")

		if rr.Code == http.StatusTemporaryRedirect || rr.Code == http.StatusFound {
			t.Fatalf("a download-limited link redirected to %q — the counter cannot "+
				"see fetches of that URL, so the limit is unenforceable",
				rr.Header().Get("Location"))
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("download failed: %d %s", rr.Code, rr.Body.String())
		}
		if got := rr.Body.String(); got != "one download only" {
			t.Errorf("body = %q, want the file contents", got)
		}
	})

	t.Run("the second download of a one-download link is refused", func(t *testing.T) {
		link := createLink(t, map[string]interface{}{
			"resource_type": "file",
			"resource_id":   file.ID.String(),
			"max_downloads": 1,
		})

		first := env.Request(http.MethodGet, "/api/v1/s/"+link+"/download", nil, "")
		env.AssertStatus(first, http.StatusOK)

		second := env.Request(http.MethodGet, "/api/v1/s/"+link+"/download", nil, "")
		if second.Code == http.StatusOK || second.Code == http.StatusTemporaryRedirect {
			t.Fatalf("second download of a max_downloads=1 link succeeded: %d", second.Code)
		}
	})

	t.Run("a backend that cannot expire a URL is never redirected to", func(t *testing.T) {
		link := createLink(t, map[string]interface{}{
			"resource_type": "file",
			"resource_id":   file.ID.String(),
		})

		rr := env.Request(http.MethodGet, "/api/v1/s/"+link+"/download", nil, "")

		// The local backend builds a static path under its base URL and ignores
		// the lifetime it is handed. Redirecting there would give out a
		// permanent unauthenticated link that outlives link expiry, revocation
		// and the kill switch — none of which are consulted again once the
		// browser holds the URL. So it streams, however unlimited the link is.
		//
		// The earlier version of this test asserted the opposite and claimed the
		// lifetime was checked elsewhere. It was not checked anywhere.
		if rr.Code == http.StatusTemporaryRedirect || rr.Code == http.StatusFound {
			t.Fatalf("redirected to %q on a backend that cannot expire URLs",
				rr.Header().Get("Location"))
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("download failed: %d %s", rr.Code, rr.Body.String())
		}
	})
}
