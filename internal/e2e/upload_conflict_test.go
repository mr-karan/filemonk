package e2e

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestUploadConflictPolicies(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	user := env.CreateUser("conflicts@test.com", "Uploader", false)
	project := env.CreateProject(user, "Conflicts", "conflicts")
	root := env.GetRootFolder(project)
	token := env.GetToken(user)
	endpoint := "/api/v1/projects/" + project.Slug + "/upload/"
	create := func(name, policy string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, endpoint, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Length", "3")
		req.Header.Set("Upload-Metadata", "filename "+base64.StdEncoding.EncodeToString([]byte(name))+",conflict_policy "+base64.StdEncoding.EncodeToString([]byte(policy)))
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		return rr
	}
	request := func(method, url string) *httptest.ResponseRecorder {
		var body []byte
		if method == http.MethodPatch {
			body = []byte("new")
		}
		req := httptest.NewRequest(method, url, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Offset", "0")
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		return rr
	}
	env.CreateFile(root, user, "report.tar.gz", []byte("original"))
	t.Run("skip is explicit and does not create a session", func(t *testing.T) {
		rr := create("report.tar.gz", "skip")
		env.AssertStatus(rr, http.StatusConflict)
		if rr.Header().Get("Upload-Conflict") != "upload_skipped" || rr.Header().Get("Location") != "" {
			t.Fatal("missing skip outcome")
		}
	})
	t.Run("concurrent keep-both uploads preserve original bytes and get distinct names", func(t *testing.T) {
		first, second := create("report.tar.gz", "keep_both"), create("report.tar.gz", "keep_both")
		env.AssertStatus(first, http.StatusCreated)
		env.AssertStatus(second, http.StatusCreated)
		planned, _ := base64.StdEncoding.DecodeString(first.Header().Get("Upload-Filename"))
		if string(planned) != "report (1).tar.gz" {
			t.Fatalf("planned name: %s", planned)
		}
		locations := []string{first.Header().Get("Location"), second.Header().Get("Location")}
		responses := make([]*httptest.ResponseRecorder, 2)
		var workers sync.WaitGroup
		for index := range locations {
			workers.Go(func() { responses[index] = request(http.MethodPatch, locations[index]) })
		}
		workers.Wait()
		names := map[string]bool{}
		for index, response := range responses {
			env.AssertStatus(response, http.StatusNoContent)
			name, _ := base64.StdEncoding.DecodeString(response.Header().Get("Upload-Filename"))
			names[string(name)] = true
			head := request(http.MethodHead, locations[index])
			if head.Header().Get("Upload-Filename") != response.Header().Get("Upload-Filename") {
				t.Fatal("receipt lost final name")
			}
		}
		if !names["report (1).tar.gz"] || !names["report (2).tar.gz"] {
			t.Fatalf("wrong names: %v", names)
		}
		used, err := env.ProjectRepo.GetStorageUsed(t.Context(), project.ID)
		if err != nil || used != 14 {
			t.Fatalf("wrong quota accounting: %d, %v", used, err)
		}
	})
	t.Run("a collision appearing after creation is skipped at publication", func(t *testing.T) {
		created := create("late.txt", "skip")
		env.AssertStatus(created, http.StatusCreated)
		env.CreateFile(root, user, "late.txt", []byte("old"))
		location := created.Header().Get("Location")
		rr := request(http.MethodPatch, location)
		env.AssertStatus(rr, http.StatusConflict)
		if rr.Header().Get("Upload-Conflict") != "upload_skipped" {
			t.Fatal("late conflict not skipped")
		}
		env.AssertStatus(request(http.MethodDelete, location), http.StatusNoContent)
	})
	t.Run("folder names also conflict", func(t *testing.T) {
		env.CreateFolder(project, user, "folder.txt", &root.ID)
		env.AssertStatus(create("folder.txt", "skip"), http.StatusConflict)
		created := create("folder.txt", "keep_both")
		env.AssertStatus(created, http.StatusCreated)
		rr := request(http.MethodPatch, created.Header().Get("Location"))
		env.AssertStatus(rr, http.StatusNoContent)
		name, _ := base64.StdEncoding.DecodeString(rr.Header().Get("Upload-Filename"))
		if string(name) != "folder (1).txt" {
			t.Fatalf("wrong folder collision name: %s", name)
		}
	})
	t.Run("replace requires a target and unknown policies are rejected", func(t *testing.T) {
		env.AssertStatus(create("report.tar.gz", "replace"), http.StatusBadRequest)
		env.AssertStatus(create("report.tar.gz", "unrecognized"), http.StatusBadRequest)
	})
	t.Run("folder creation and upload publication cannot claim the same name", func(t *testing.T) {
		created := create("racing.txt", "keep_both")
		env.AssertStatus(created, http.StatusCreated)
		var upload, folder *httptest.ResponseRecorder
		var workers sync.WaitGroup
		workers.Go(func() { upload = request(http.MethodPatch, created.Header().Get("Location")) })
		workers.Go(func() {
			folder = env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/folders", struct {
				Name     string `json:"name"`
				ParentID string `json:"parent_id"`
			}{Name: "racing.txt", ParentID: root.ID.String()}, token)
		})
		workers.Wait()
		env.AssertStatus(upload, http.StatusNoContent)
		name, _ := base64.StdEncoding.DecodeString(upload.Header().Get("Upload-Filename"))
		if folder.Code == http.StatusCreated {
			if string(name) != "racing (1).txt" {
				t.Fatalf("folder collision was missed: %s", name)
			}
		} else {
			env.AssertStatus(folder, http.StatusConflict)
			if string(name) != "racing.txt" {
				t.Fatalf("unexpected filename: %s", name)
			}
		}
		duplicate := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/folders", struct {
			Name     string `json:"name"`
			ParentID string `json:"parent_id"`
		}{Name: string(name), ParentID: root.ID.String()}, token)
		env.AssertStatus(duplicate, http.StatusConflict)
	})
}
