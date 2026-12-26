package e2e

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestFileRevisions(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	user := env.CreateUser("versions@test.com", "Versions", false)
	project := env.CreateProject(user, "Versions", "versions")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, user, "report.txt", []byte("original"))
	token := env.GetToken(user)
	base := "/api/v1/projects/" + project.Slug
	settings := env.Settings.Get()
	settings.FileVersionLimit = 2
	if err := env.Settings.Save(t.Context(), settings, user.ID, nil); err != nil {
		t.Fatal(err)
	}
	current := func() *model.File {
		t.Helper()
		f, err := env.Tree.GetProjectFile(t.Context(), file.ID, project.ID)
		if err != nil || f == nil {
			t.Fatalf("current file: %v", err)
		}
		return f
	}
	create := func(expected uuid.UUID, size int) string {
		t.Helper()
		metadata := []string{}
		for key, value := range map[string]string{"filename": file.Name, "conflict_policy": "replace", "replace_file_id": file.ID.String(), "expected_revision_id": expected.String()} {
			metadata = append(metadata, key+" "+base64.StdEncoding.EncodeToString([]byte(value)))
		}
		req := httptest.NewRequest(http.MethodPost, base+"/upload/", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Length", strconv.Itoa(size))
		req.Header.Set("Upload-Metadata", strings.Join(metadata, ","))
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create replacement: %d %s", rr.Code, rr.Body.String())
		}
		return rr.Header().Get("Location")
	}
	request := func(method, location, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, location, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Offset", "0")
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		rr := httptest.NewRecorder()
		env.Router.ServeHTTP(rr, req)
		return rr
	}
	originalID := current().RevisionID
	first, second := create(originalID, 3), create(originalID, 3)
	var responses [2]*httptest.ResponseRecorder
	var workers sync.WaitGroup
	workers.Go(func() { responses[0] = request(http.MethodPatch, first, "one") })
	workers.Go(func() { responses[1] = request(http.MethodPatch, second, "two") })
	workers.Wait()
	winner := first
	if responses[0].Code != http.StatusNoContent {
		winner = second
		responses[0], responses[1] = responses[1], responses[0]
	}
	env.AssertStatus(responses[0], http.StatusNoContent)
	env.AssertStatus(responses[1], http.StatusConflict)
	if responses[1].Header().Get("Upload-Conflict") != "revision_conflict" {
		t.Fatal("stale replacement lacked conflict code")
	}
	head := request(http.MethodHead, winner, "")
	env.AssertStatus(head, http.StatusOK)
	if head.Header().Get("X-File-Id") != file.ID.String() {
		t.Fatal("receipt returned upload identity instead of file identity")
	}
	versions, err := env.Tree.Revisions(t.Context(), project.ID, file.ID)
	if err != nil || len(versions) != 2 {
		t.Fatalf("versions: %v %v", versions, err)
	}
	firstReplacementID := versions[0].ID.String()
	used, err := env.ProjectRepo.GetStorageUsed(t.Context(), project.ID)
	if err != nil || used != 11 {
		t.Fatalf("history quota: %d %v", used, err)
	}
	url := base + "/files/" + file.ID.String() + "/revisions/" + originalID.String()
	renameURL := base + "/files/" + file.ID.String() + "/name"
	env.AssertStatus(env.Request(http.MethodPatch, renameURL, map[string]string{"name": "renamed.txt"}, token), http.StatusOK)
	download := env.Request(http.MethodGet, url+"/download", nil, token)
	env.AssertStatus(download, http.StatusOK)
	if download.Body.String() != "original" {
		t.Fatal("old bytes changed")
	}
	env.AssertStatus(env.Request(http.MethodPatch, renameURL, map[string]string{"name": file.Name}, token), http.StatusOK)
	restore := env.Request(http.MethodPost, url+"/restore", map[string]string{"expected_revision_id": current().RevisionID.String()}, token)
	env.AssertStatus(restore, http.StatusOK)
	if current().RevisionNumber != 3 {
		t.Fatal("restore did not create a new version")
	}
	env.AssertStatus(env.Request(http.MethodGet, url+"/download", nil, token), http.StatusNotFound)
	data := env.Request(http.MethodGet, base+"/files/"+file.ID.String()+"/download?preview=1", nil, token)
	if data.Body.String() != "original" {
		t.Fatal("restored bytes differ")
	}
	var queued int
	if err := env.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pending_object_deletions WHERE storage_key=$1 AND delete_after > NOW()`, file.StorageKey).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("pruned version cleanup: %d %v", queued, err)
	}
	settings.FileVersionLimit = 1
	if err := env.Settings.Save(t.Context(), settings, user.ID, nil); err != nil {
		t.Fatal(err)
	}
	zero := create(current().RevisionID, 0)
	if request(http.MethodHead, zero, "").Header().Get("X-File-Id") != file.ID.String() {
		t.Fatal("empty replacement lost logical identity")
	}
	versions, err = env.Tree.Revisions(t.Context(), project.ID, file.ID)
	if err != nil || len(versions) != 1 || versions[0].SizeBytes != 0 {
		t.Fatalf("limit 1 or empty version failed: %v %v", versions, err)
	}
	used, err = env.ProjectRepo.GetStorageUsed(t.Context(), project.ID)
	if err != nil || used != 0 {
		t.Fatalf("pruned quota not released: %d %v", used, err)
	}
	env.UploadSessions.Wait()
	env.AuditService.Stop()
	downloads, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{
		ProjectID: &project.ID, ResourceID: &file.ID, Action: string(model.AuditFileRevisionDownload),
	})
	if err != nil || len(downloads) != 1 {
		t.Fatalf("revision downloads = %d: %v", len(downloads), err)
	}
	expected := model.JSONB{"name": "renamed.txt", "path": "/renamed.txt", "revision_name": "report.txt", "size_bytes": float64(8)}
	for key, want := range expected {
		if got := downloads[0].Metadata[key]; got != want {
			t.Errorf("revision download %s = %v, want %v", key, got, want)
		}
	}
	for _, action := range []model.AuditAction{model.AuditFileUpload, model.AuditFileRevisionCreate} {
		entries, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{
			ProjectID: &project.ID, ResourceID: &file.ID, Action: string(action),
		})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, entry := range entries {
			facts := entry.Metadata
			if facts["previous_revision_id"] != originalID.String() {
				continue
			}
			found = true
			want := model.JSONB{
				"name": "report.txt", "path": "/report.txt", "via": "tus",
				"size_bytes": float64(3), "revision_id": firstReplacementID,
				"revision_number": float64(2), "replaced": true,
			}
			if action == model.AuditFileUpload {
				want["conflict_policy"], want["conflict_outcome"] = "replace", "replaced"
			}
			for key, value := range want {
				if facts[key] != value {
					t.Errorf("%s %s = %v, want %v", action, key, facts[key], value)
				}
			}
		}
		if !found {
			t.Errorf("missing %s event for the first replacement", action)
		}
	}
}

func TestWebDAVFileReplacementMethods(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"COPY", "MOVE"} {
		t.Run(method, func(t *testing.T) {
			env := testutil.NewTestEnv(t)
			defer env.Close()
			user := env.CreateUser("dav-versions@test.com", "Writer", false)
			project := env.CreateProject(user, "DAV versions", "dav-versions")
			root := env.GetRootFolder(project)
			source := env.CreateFile(root, user, "source.txt", []byte("new bytes"))
			destination := env.CreateFile(root, user, "dest.txt", []byte("old bytes"))
			_, pat, err := env.PATRepo.Create(t.Context(), user.ID, "dav", nil, model.PATScope{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(method, "/dav/"+project.Slug+"/source.txt", nil)
			req.Header.Set("Destination", "http://example.com/dav/"+project.Slug+"/dest.txt")
			req.SetBasicAuth(user.Email, pat)
			rr := httptest.NewRecorder()
			env.Router.ServeHTTP(rr, req)
			env.AssertStatus(rr, http.StatusNoContent)
			versions, err := env.Tree.Revisions(t.Context(), project.ID, destination.ID)
			if err != nil || len(versions) != 2 {
				t.Fatalf("destination history: %v %v", versions, err)
			}
			token := env.GetToken(user)
			for i, want := range []string{"new bytes", "old bytes"} {
				url := fmt.Sprintf("/api/v1/projects/%s/files/%s/revisions/%s/download", project.Slug, destination.ID, versions[i].ID)
				result := env.Request(http.MethodGet, url, nil, token)
				if result.Code != http.StatusOK || !bytes.Equal(result.Body.Bytes(), []byte(want)) {
					t.Fatalf("version bytes: %d %s", result.Code, result.Body.String())
				}
			}
			live, err := env.Tree.GetFile(t.Context(), source.ID)
			if err != nil || (method == "MOVE" && live != nil) || (method == "COPY" && live == nil) {
				t.Fatalf("source state after %s: %v %v", method, live, err)
			}
		})
	}
}

func TestRevisionPermissionsQuotaAndPurge(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	user := env.CreateUser("revision-owner@test.com", "Owner", false)
	viewer := env.CreateUser("revision-viewer@test.com", "Viewer", false)
	project := env.CreateProject(user, "Revision access", "revision-access")
	ownerToken, viewerToken := env.GetToken(user), env.GetToken(viewer)
	base := "/api/v1/projects/" + project.Slug
	env.AssertStatus(env.Request(http.MethodPost, base+"/members", map[string]string{"email": viewer.Email, "role": "viewer"}, ownerToken), http.StatusCreated)
	_, pat, err := env.PATRepo.Create(t.Context(), user.ID, "dav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(davPut(t, env, project.Slug, "report.txt", user.Email, pat, []byte("old")), http.StatusCreated)
	env.AssertStatus(davPut(t, env, project.Slug, "report.txt", user.Email, pat, []byte("new")), http.StatusNoContent)
	root := env.GetRootFolder(project)
	file, err := env.Tree.GetByNameInFolder(t.Context(), root.ID, "report.txt")
	if err != nil || file == nil {
		t.Fatalf("file: %v", err)
	}
	versions, err := env.Tree.Revisions(t.Context(), project.ID, file.ID)
	if err != nil || len(versions) != 2 {
		t.Fatalf("versions: %v %v", versions, err)
	}
	fileURL := base + "/files/" + file.ID.String()
	oldObject, err := env.Tree.RevisionObject(t.Context(), project.ID, file.ID, versions[1].ID)
	if err != nil || oldObject == nil {
		t.Fatalf("old object: %v", err)
	}
	oldURL := fileURL + "/revisions/" + versions[1].ID.String()
	env.AssertStatus(env.Request(http.MethodGet, fileURL+"/revisions", nil, viewerToken), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, oldURL+"/download", nil, viewerToken), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodPost, oldURL+"/restore", map[string]string{"expected_revision_id": file.RevisionID.String()}, viewerToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodDelete, base+"/members/"+viewer.ID.String(), nil, ownerToken), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodGet, oldURL+"/download", nil, viewerToken), http.StatusForbidden)
	foreign := env.CreateProject(user, "Foreign", "revision-foreign")
	foreignURL := strings.Replace(oldURL, project.Slug, foreign.Slug, 1)
	env.AssertStatus(env.Request(http.MethodGet, foreignURL+"/download", nil, ownerToken), http.StatusNotFound)
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE projects SET storage_quota_bytes=6 WHERE id=$1`, project.ID); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(davPut(t, env, project.Slug, "report.txt", user.Email, pat, []byte("x")), http.StatusInsufficientStorage)
	retained, err := env.Tree.Revisions(t.Context(), project.ID, file.ID)
	if err != nil || len(retained) != 2 || retained[0].ID != file.RevisionID {
		t.Fatal("quota failure changed history")
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE files SET expires_at=NOW()-INTERVAL '1 second' WHERE id=$1`, file.ID); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodGet, oldURL+"/download", nil, ownerToken), http.StatusNotFound)
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE files SET expires_at=NULL WHERE id=$1`, file.ID); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodDelete, fileURL, nil, ownerToken), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodGet, oldURL+"/download", nil, ownerToken), http.StatusNotFound)
	env.AssertStatus(env.Request(http.MethodPost, base+"/trash/"+file.ID.String()+"/restore", nil, ownerToken), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, oldURL+"/download", nil, ownerToken), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodDelete, fileURL, nil, ownerToken), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodDelete, base+"/trash/"+file.ID.String(), nil, ownerToken), http.StatusNoContent)
	var queued int
	if err := env.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pending_object_deletions WHERE storage_key=$1 AND delete_after > NOW()`, file.StorageKey).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("current object purge: %d %v", queued, err)
	}
	var historical int
	if err := env.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pending_object_deletions WHERE storage_key=$1 AND delete_after > NOW()`, oldObject.StorageKey).Scan(&historical); err != nil || historical != 1 {
		t.Fatalf("historical object purge: %d %v", historical, err)
	}
	if err := env.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_logs WHERE action='file.revision.purge' AND resource_id=$1`, file.ID).Scan(&historical); err != nil || historical != 1 {
		t.Fatalf("historical purge audit: %d %v", historical, err)
	}
}
