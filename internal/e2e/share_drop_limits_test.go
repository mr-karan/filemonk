package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestAnonymousDropIsBounded covers the ways an unauthenticated file-drop link
// could consume more than it was allowed to.
//
// A drop link is a standing invitation to the internet, so every limit that
// applies to it has to hold without a user behind the request:
//
//   - The instance file-size limit defaults to zero, meaning "no limit". That
//     is a fine thing to say about people who have logged in; applied to
//     anonymous callers it meant no MaxBytesReader at all, so one request could
//     stream until the disk filled.
//   - Nothing bounded the *number* of submissions. A per-file size limit says
//     nothing about aggregate volume, and one link was enough to fill a
//     project's storage as fast as the network allowed.
func TestAnonymousDropIsBounded(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("drop@test.com", "Owner", true)
	project := env.CreateProject(owner, "Drops", "drops")
	root := env.GetRootFolder(project)
	inbox := env.CreateFolder(project, owner, "inbox", &root.ID)

	// Drop links are off by default; this test is about the limits that apply
	// once an admin turns them on.
	settings := env.Settings.Get()
	settings.ShareAllowUploadLinks = true
	if err := env.Settings.Save(context.Background(), settings, owner.ID, nil); err != nil {
		t.Fatalf("failed to enable drop links: %v", err)
	}

	token := env.GetToken(owner)

	rr := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links", map[string]interface{}{
		"resource_type": "folder",
		"resource_id":   inbox.ID.String(),
		"allow_upload":  true,
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	var created struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("failed to read created link: %v", err)
	}
	link := created.Data.Token

	drop := func(name string, content []byte) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatalf("failed to build form: %v", err)
		}
		if _, err := part.Write(content); err != nil {
			t.Fatalf("failed to write part: %v", err)
		}
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/s/"+link+"/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)
		return w
	}

	t.Run("a normal submission is accepted", func(t *testing.T) {
		if got := drop("hello.txt", []byte("a modest file")); got.Code != http.StatusCreated {
			t.Fatalf("drop failed: %d %s", got.Code, got.Body.String())
		}
	})

	t.Run("submissions are rate limited", func(t *testing.T) {
		// The allowance is per window and already partly spent by the test
		// above, so push well past it and require that the limiter engages.
		limited := false
		for i := 0; i < 60; i++ {
			got := drop(fmt.Sprintf("flood-%d.txt", i), []byte("x"))
			if got.Code == http.StatusTooManyRequests {
				limited = true
				break
			}
			if got.Code != http.StatusCreated {
				t.Fatalf("drop before throttling failed: %d %s", got.Code, got.Body.String())
			}
		}

		if !limited {
			t.Error("an anonymous drop link accepted 60 consecutive uploads without throttling")
		}
	})
}
