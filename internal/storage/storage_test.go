package storage

import (
	"sync"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
)

func TestManagerConcurrentRegistryAccess(t *testing.T) {
	m := NewManager(model.StorageBackendLocal)
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create local backend: %v", err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1_000 {
				m.RegisterBackend(model.StorageBackendLocal, backend)
			}
		})
	}
	for range 8 {
		wg.Go(func() {
			project := &model.Project{StorageBackend: model.StorageBackendLocal}
			for range 1_000 {
				_ = m.GetBackend(model.StorageBackendLocal)
				_ = m.GetDefaultBackend()
				_ = m.GetBackendForProject(project)
				_ = m.IsConfigured(model.StorageBackendLocal)
				_ = m.Configured()
			}
		})
	}
	wg.Wait()
}

func TestManager_RegisterAndGetBackend(t *testing.T) {
	m := NewManager(model.StorageBackendS3)
	if m.IsConfigured(model.StorageBackendS3) || m.GetDefaultBackend() != nil {
		t.Fatal("a new manager reported a configured backend")
	}

	cfg := t.TempDir()
	backend, err := NewLocalBackend(cfg)
	if err != nil {
		t.Fatalf("Failed to create local backend: %v", err)
	}

	m.RegisterBackend(model.StorageBackendS3, backend)

	got := m.GetBackend(model.StorageBackendS3)
	if got != backend {
		t.Error("GetBackend() did not return the registered backend")
	}

	defaultBackend := m.GetDefaultBackend()
	if defaultBackend != backend {
		t.Error("GetDefaultBackend() did not return the default backend")
	}
}

func TestManager_GetBackendForProject(t *testing.T) {
	m := NewManager(model.StorageBackendLocal)

	localCfg := t.TempDir()
	localBackend, err := NewLocalBackend(localCfg)
	if err != nil {
		t.Fatal(err)
	}
	m.RegisterBackend(model.StorageBackendLocal, localBackend)

	tests := []struct {
		name           string
		projectBackend model.StorageBackend
		wantBackend    Backend
	}{
		{
			name:           "project with local backend",
			projectBackend: model.StorageBackendLocal,
			wantBackend:    localBackend,
		},
		{
			name:           "project with unregistered backend falls back to default",
			projectBackend: model.StorageBackendS3,
			wantBackend:    localBackend,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project := &model.Project{StorageBackend: tt.projectBackend}
			got := m.GetBackendForProject(project)
			if got != tt.wantBackend {
				t.Errorf("GetBackendForProject() = %v, want %v", got, tt.wantBackend)
			}
		})
	}
}

type expiringBackend struct {
	Backend
}

func (expiringBackend) PresignedURLsExpire() bool { return true }

func TestCanExpirePresignedURLs(t *testing.T) {
	local, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create local backend: %v", err)
	}

	if CanExpirePresignedURLs(local) {
		t.Fatal("do not treat the local backend as expiring")
	}
	if !CanExpirePresignedURLs(expiringBackend{}) {
		t.Fatal("treat a backend that advertises expiring URLs as expiring")
	}
}
