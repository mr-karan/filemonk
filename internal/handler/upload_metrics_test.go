package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func tusRequests(env *testutil.TestEnv, projectSlug, token string) func(method, location, metadata, length, body string) *httptest.ResponseRecorder {
	return func(method, location, metadata, length, body string) *httptest.ResponseRecorder {
		if location == "" {
			location = "/api/v1/projects/" + projectSlug + "/upload/"
		}
		req := httptest.NewRequest(method, location, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		switch method {
		case http.MethodPost:
			req.Header.Set("Upload-Length", length)
			req.Header.Set("Upload-Metadata", metadata)
		case http.MethodPatch:
			req.Header.Set("Upload-Offset", "0")
			req.Header.Set("Content-Type", "application/offset+octet-stream")
		}
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		return res
	}
}

func TestUploadMetricsRecordTerminalRequestsOnce(t *testing.T) {
	testutil.Serial(t) // reads process-wide metrics
	env := handlerTestEnv(t)
	owner := env.CreateUser("upload-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Uploads", "upload-test")
	request := tusRequests(env, project.Slug, env.GetToken(owner))

	for _, tc := range []struct {
		name, filename, method, body string
		wantCompleted, wantCanceled  uint64
		wantRetry                    int
	}{
		{"completion", "Y29tcGxldGUudHh0", http.MethodPatch, "abc", 1, 0, http.StatusConflict},
		{"cancellation", "Y2FuY2VsLnR4dA==", http.MethodDelete, "", 0, 1, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completed := metrics.UploadOperations.WithLabelValues("tus", "completed")
			canceled := metrics.UploadOperations.WithLabelValues("tus", "canceled")
			completedBefore, canceledBefore := completed.Get(), canceled.Get()
			bytesBefore, activeBefore := metrics.UploadBytesTotal.Get(), metrics.ActiveUploads.Get()

			res := request(http.MethodPost, "", "filename "+tc.filename, "3", "")
			location := res.Header().Get("Location")
			if res.Code != http.StatusCreated || location == "" {
				t.Fatalf("upload creation = %d, Location = %q: %s", res.Code, location, res.Body.String())
			}
			if got := metrics.ActiveUploads.Get() - activeBefore; got != 1 {
				t.Fatalf("active upload gauge after creation = %v, want +1", got)
			}
			res = request(tc.method, location, "", "", tc.body)
			env.AssertStatus(res, http.StatusNoContent)
			if tc.method == http.MethodPatch && res.Header().Get("X-File-Id") == "" {
				t.Fatalf("upload completion did not publish a file: %s", res.Body.String())
			}

			env.AssertStatus(request(tc.method, location, "", "", tc.body), tc.wantRetry)
			if got := completed.Get() - completedBefore; got != tc.wantCompleted {
				t.Errorf("completed counter = +%d, want +%d", got, tc.wantCompleted)
			}
			if got := canceled.Get() - canceledBefore; got != tc.wantCanceled {
				t.Errorf("canceled counter = +%d, want +%d", got, tc.wantCanceled)
			}
			if got, want := metrics.UploadBytesTotal.Get()-bytesBefore, uint64(len(tc.body)); got != want {
				t.Errorf("upload bytes = +%d, want +%d", got, want)
			}
			if got := metrics.ActiveUploads.Get() - activeBefore; got != 0 {
				t.Errorf("active upload gauge after retry = %v, want no change", got)
			}
		})
	}
}
