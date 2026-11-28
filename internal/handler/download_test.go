package handler_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
)

type failedPresignBackend struct{ storage.Backend }

func (failedPresignBackend) PresignedURLsExpire() bool { return true }

func (failedPresignBackend) GetPresignedURL(context.Context, string, string, time.Duration) (string, error) {
	return "", errors.New("presigner unavailable")
}

func (b failedPresignBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	reader, err := b.Backend.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return struct{ io.ReadCloser }{reader}, nil
}

func TestDownloadStreamsWhenPresigningFails(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("presign-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Downloads", "presign-test")
	file := env.CreateFile(env.GetRootFolder(project), owner, "report.txt", []byte("report"))
	backend := env.StorageManager.GetDefaultBackend()
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, failedPresignBackend{backend})
	path := "/api/v1/projects/" + project.Slug + "/files/" + file.ID.String() + "/download"
	token := env.GetToken(owner)

	for _, tc := range []struct {
		name, rangeHeader, body string
		status                  int
	}{
		{"full", "", "report", http.StatusOK},
		{"range", "bytes=1-3", "epo", http.StatusPartialContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Range", tc.rangeHeader)
			w := httptest.NewRecorder()
			env.Router.ServeHTTP(w, req)
			if w.Code != tc.status || w.Body.String() != tc.body {
				t.Fatalf("download = %d %q, want %d %q", w.Code, w.Body.String(), tc.status, tc.body)
			}
		})
	}
}
