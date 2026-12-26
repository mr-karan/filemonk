package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestWebDAVMoveDecodesDestination(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("dav-move@test.com", "Owner", true)
	project := env.CreateProject(owner, "Move", "dav-move")
	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatalf("failed to create a token: %v", err)
	}
	if w := davPut(t, env, project.Slug, "old.txt", owner.Email, pat, []byte("content")); w.Code != http.StatusCreated {
		t.Fatalf("setup PUT returned %d: %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest("MOVE", "/dav/"+project.Slug+"/old.txt", nil)
	req.SetBasicAuth(owner.Email, pat)
	req.Header.Set("Destination", "/dav/"+project.Slug+"/space%20%E6%96%87%E6%A1%A3.txt")
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, req)
	if response.Code != http.StatusCreated {
		t.Fatalf("MOVE returned %d: %s", response.Code, response.Body.String())
	}

	root := env.GetRootFolder(project)
	files, err := env.Tree.ListByFolder(ctx, root.ID)
	if err != nil {
		t.Fatalf("failed to list moved file: %v", err)
	}
	if len(files) != 1 || files[0].Name != "space 文档.txt" {
		t.Fatalf("files after MOVE = %+v, want one Unicode/space-renamed file", files)
	}
}

func TestWebDAVRejectsDisallowedDestinationBeforeOverwrite(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("dav-policy@test.com", "Owner", true)
	project := env.CreateProject(owner, "Policy", "dav-policy")
	root := env.GetRootFolder(project)

	settings := env.Settings.Get()
	settings.AllowedFileExtensions = []string{".txt"}
	if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
		t.Fatalf("save extension policy: %v", err)
	}

	// Create these directly to model files that were stored before the policy
	// became active. The existing target must survive rejected MOVE and COPY.
	source := env.CreateFile(root, owner, "source.txt", []byte("source"))
	target := env.CreateFile(root, owner, "blocked.sh", []byte("keep me"))
	copyTarget := env.CreateFile(root, owner, "copy-blocked.sh", []byte("keep copy"))

	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}

	for _, method := range []string{"MOVE", "COPY"} {
		destination := "blocked.sh"
		wantID := target.ID
		wantName := target.Name
		if method == "COPY" {
			destination = "copy-blocked.sh"
			wantID = copyTarget.ID
			wantName = copyTarget.Name
		}

		req := httptest.NewRequest(method, "/dav/"+project.Slug+"/"+source.Name, nil)
		req.SetBasicAuth(owner.Email, pat)
		req.Header.Set("Destination", "/dav/"+project.Slug+"/"+destination)
		response := httptest.NewRecorder()
		env.Router.ServeHTTP(response, req)
		if response.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("%s returned %d, want 415: %s", method, response.Code, response.Body.String())
		}

		stillThere, err := env.Tree.GetFile(ctx, wantID)
		if err != nil {
			t.Fatalf("%s target lookup: %v", method, err)
		}
		if stillThere == nil || stillThere.Name != wantName {
			t.Fatalf("%s removed disallowed overwrite target: %+v", method, stillThere)
		}
	}
}

func TestWebDAVRejectsCrossOriginDestinations(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("dav-origin@example.com", "Owner", true)
	project := env.CreateProject(owner, "DAV Origin", "dav-origin")
	root := env.GetRootFolder(project)
	env.CreateFile(root, owner, "source.txt", []byte("source"))
	_, pat, err := env.PATRepo.Create(t.Context(), owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	path := "/dav/" + project.Slug + "/"
	for _, method := range []string{"COPY", "MOVE"} {
		t.Run(method, func(t *testing.T) {
			for _, origin := range []string{"http://elsewhere.example", "https://dav.example"} {
				req := httptest.NewRequest(method, "http://dav.example"+path+"source.txt", nil)
				req.SetBasicAuth(owner.Email, pat)
				req.Header.Set("Destination", origin+path+"target.txt")
				response := httptest.NewRecorder()
				env.Router.ServeHTTP(response, req)
				if response.Code != http.StatusBadGateway {
					t.Fatalf("Destination %s returned %d, want 502: %s", origin, response.Code, response.Body)
				}
			}
		})
	}
}

func TestWebDAVMKCOLRejectsProjectRoot(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("dav-root@example.com", "Owner", true)
	project := env.CreateProject(owner, "DAV Root", "dav-root")
	_, pat, err := env.PATRepo.Create(t.Context(), owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("MKCOL", "/dav/"+project.Slug+"/", nil)
	req.SetBasicAuth(owner.Email, pat)
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, req)
	env.AssertStatus(response, http.StatusMethodNotAllowed)
}
