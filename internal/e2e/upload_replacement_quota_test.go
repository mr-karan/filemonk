package e2e

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestTUSReplacementQuotaAfterPruning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		quotaAtCreate int
		size          int
		wantCreate    int
		wantPublish   int
	}{
		{"quota in effect at creation", 100, 80, http.StatusCreated, http.StatusNoContent},
		{"quota reduced before publication", 200, 80, http.StatusCreated, http.StatusNoContent},
		{"replacement exceeds quota at creation", 100, 101, http.StatusInsufficientStorage, 0},
		{"replacement exceeds quota at publication", 200, 101, http.StatusCreated, http.StatusInsufficientStorage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.NewTestEnv(t)
			defer env.Close()
			owner := env.CreateUser("replacement-quota@test.com", "Owner", false)
			project := env.CreateProject(owner, "Replacement quota", "replacement-quota")
			file := env.CreateFile(env.GetRootFolder(project), owner, "replace.bin", []byte(strings.Repeat("x", 80)))
			settings := env.Settings.Get()
			settings.FileVersionLimit = 1
			if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
				t.Fatal(err)
			}
			setQuota := func(quota int) {
				t.Helper()
				if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE projects SET storage_quota_bytes = $2 WHERE id = $1`, project.ID, quota); err != nil {
					t.Fatal(err)
				}
			}
			setQuota(tc.quotaAtCreate)
			token := env.GetToken(owner)
			request := func(req *http.Request, want int) *httptest.ResponseRecorder {
				t.Helper()
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Tus-Resumable", "1.0.0")
				rr := httptest.NewRecorder()
				env.Router.ServeHTTP(rr, req)
				if rr.Code != want {
					t.Fatalf("%s returned %d, want %d: %s", req.Method, rr.Code, want, rr.Body.String())
				}
				return rr
			}
			create := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.Slug+"/upload/", nil)
			create.Header.Set("Upload-Length", strconv.Itoa(tc.size))
			create.Header.Set("Upload-Metadata", tusMetadata(map[string]string{
				"filename": file.Name, "conflict_policy": "replace", "replace_file_id": file.ID.String(), "expected_revision_id": file.RevisionID.String(),
			}))
			location := request(create, tc.wantCreate).Header().Get("Location")
			if tc.wantCreate == http.StatusCreated {
				setQuota(100)
				published := request(limitTUSPatch(location, token, 0, strings.Repeat("y", tc.size)), tc.wantPublish)
				if tc.wantPublish == http.StatusNoContent && published.Header().Get("X-File-Id") != file.ID.String() {
					t.Fatal("replacement did not publish under the original file ID")
				}
			}
			used, err := env.ProjectRepo.GetStorageUsed(t.Context(), project.ID)
			if err != nil || used != 80 {
				t.Fatalf("project storage usage = %d, want 80: %v", used, err)
			}
		})
	}
}
