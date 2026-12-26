package e2e

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type beforeReadBackend struct {
	storage.Backend
	beforeRead func(context.Context) error
}

func (b beforeReadBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := b.beforeRead(ctx); err != nil {
		return nil, err
	}
	return b.Backend.Get(ctx, key)
}

func TestShareFolderDownloadErrorsAreJSON(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("share-zip@test.com", "Owner", true)
	project := env.CreateProject(owner, "Share ZIP", "share-zip")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "document.txt", []byte("contents"))

	path := "/api/v1/projects/" + project.Slug + "/share-links"
	createDownload := func(t *testing.T) *model.ShareLink {
		t.Helper()
		res := env.Request(http.MethodPost, path, map[string]any{
			"resource_type": "folder", "resource_id": root.ID, "max_downloads": 1,
		}, env.GetToken(owner))
		if res.Code != http.StatusCreated {
			t.Fatalf("creating folder link returned %d: %s", res.Code, res.Body.String())
		}
		var created struct{ Data model.ShareLink }
		if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		return &created.Data
	}

	t.Run("available object", func(t *testing.T) {
		link := createDownload(t)
		res := env.Request(http.MethodGet, "/api/v1/s/"+link.Token+"/download", nil, "")
		if res.Code != http.StatusOK {
			t.Fatalf("folder download returned %d, want 200", res.Code)
		}
		z, err := zip.NewReader(bytes.NewReader(res.Body.Bytes()), int64(res.Body.Len()))
		if err != nil {
			t.Fatal(err)
		}
		if len(z.File) != 1 || z.File[0].Name != file.Name {
			t.Fatalf("download ZIP does not contain exactly one document")
		}
	})

	backend := env.StorageManager.GetBackendForProject(project)
	t.Run("last slot taken during download", func(t *testing.T) {
		link := createDownload(t)
		env.StorageManager.RegisterBackend(model.StorageBackendLocal, beforeReadBackend{
			Backend: backend,
			beforeRead: func(ctx context.Context) error {
				ok, err := env.ShareLinkRepo.TryIncrementDownloadCount(ctx, link.ID)
				if !ok || err != nil {
					return fmt.Errorf("claiming last download slot: claimed=%t, error=%v", ok, err) //nolint:errorlint // err is nil when the slot was not claimed
				}
				return nil
			},
		})
		defer env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)

		res := env.Request(http.MethodGet, "/api/v1/s/"+link.Token+"/download", nil, "")
		if res.Code != http.StatusNotFound || !json.Valid(res.Body.Bytes()) || res.Header().Get("Content-Disposition") != "" {
			t.Errorf("folder download returned %d, valid JSON=%t, attachment=%q; want plain JSON 404",
				res.Code, json.Valid(res.Body.Bytes()), res.Header().Get("Content-Disposition"))
		}
	})

	t.Run("missing object", func(t *testing.T) {
		if err := backend.Delete(ctx, file.StorageKey); err != nil {
			t.Fatal(err)
		}
		link := createDownload(t)
		res := env.Request(http.MethodGet, "/api/v1/s/"+link.Token+"/download", nil, "")
		if res.Code != http.StatusInternalServerError || !json.Valid(res.Body.Bytes()) || res.Header().Get("Content-Disposition") != "" {
			t.Errorf("folder download returned %d, valid JSON=%t, attachment=%q; want plain JSON 500",
				res.Code, json.Valid(res.Body.Bytes()), res.Header().Get("Content-Disposition"))
		}
	})
}

func TestShareDownloadRechecksLinkAtReservation(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("share-reservation@test.com", "Owner", true)
	project := env.CreateProject(owner, "Reservation", "share-reservation")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "download.txt", []byte("download"))
	backend := env.StorageManager.GetBackendForProject(project)

	limit := 1
	for _, tc := range []struct {
		name  string
		limit *int
		end   func(context.Context, *model.ShareLink) error
	}{
		{
			name: "revoked limited link", limit: &limit,
			end: func(ctx context.Context, link *model.ShareLink) error {
				return env.ShareLinkRepo.Revoke(ctx, link.ID, nil)
			},
		},
		{
			name: "expired unlimited link",
			end: func(ctx context.Context, link *model.ShareLink) error {
				_, err := env.DB.Pool.Exec(ctx, `UPDATE share_links SET expires_at = clock_timestamp() WHERE id = $1`, link.ID)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := &model.ShareLink{
				Token: tc.name, ResourceType: model.ResourceTypeFile, ResourceID: file.ID,
				CreatedBy: owner.ID, MaxDownloads: tc.limit,
			}
			if err := env.ShareLinkRepo.Create(ctx, link, nil); err != nil {
				t.Fatal(err)
			}
			env.StorageManager.RegisterBackend(model.StorageBackendLocal, beforeReadBackend{
				Backend: backend,
				beforeRead: func(ctx context.Context) error {
					return tc.end(ctx, link)
				},
			})
			defer env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)

			res := env.Request(http.MethodGet, "/api/v1/s/"+url.PathEscape(link.Token)+"/download", nil, "")
			if res.Code != http.StatusNotFound {
				t.Errorf("download returned %d after link became unavailable, want 404", res.Code)
			}
			current, err := env.ShareLinkRepo.GetByToken(ctx, link.Token)
			if err != nil {
				t.Fatal(err)
			}
			if current.DownloadCount != 0 {
				t.Errorf("download count = %d after link became unavailable, want 0", current.DownloadCount)
			}
		})
	}
}
