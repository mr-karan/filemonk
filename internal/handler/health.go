package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

// HealthHandler handles health endpoints
type HealthHandler struct {
	db             *repository.DB
	storageManager *storage.Manager
	startTime      time.Time
	version        string
}

// NewHealthHandler creates a new HealthHandler. The version is the build's
// ldflags-injected git describe string; carrying it here means a deploy can
// be verified with one request instead of by reading allocation logs.
func NewHealthHandler(db *repository.DB, storageManager *storage.Manager, version string) *HealthHandler {
	return &HealthHandler{
		db:             db,
		storageManager: storageManager,
		startTime:      time.Now(),
		version:        version,
	}
}

// HealthResponse represents the health check response
type HealthResponse struct {
	Status    string            `json:"status"`
	Version   string            `json:"version"`
	Uptime    string            `json:"uptime"`
	Checks    map[string]string `json:"checks,omitempty"`
	Timestamp time.Time         `json:"timestamp"`
}

// Health returns a lightweight liveness response.
func (h *HealthHandler) Health(w http.ResponseWriter, r *http.Request) {
	h.writeResponse(w, http.StatusOK, "ok", nil)
}

// Readiness validates critical dependencies.
func (h *HealthHandler) Readiness(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	checks := map[string]string{}
	status := http.StatusOK
	ready := true

	dbStatus := "healthy"
	if h.db == nil || h.db.Pool == nil {
		dbStatus = "unhealthy"
		ready = false
		status = http.StatusServiceUnavailable
	} else if err := h.db.Pool.Ping(ctx); err != nil {
		dbStatus = "unhealthy"
		ready = false
		status = http.StatusServiceUnavailable
	}
	checks["database"] = dbStatus

	storageStatus := "healthy"
	if err := h.checkStorage(ctx); err != nil {
		storageStatus = "unhealthy"
		ready = false
		status = http.StatusServiceUnavailable
	}
	checks["storage"] = storageStatus

	state := "ready"
	if !ready {
		state = "unready"
	}
	h.writeResponse(w, status, state, checks)
}

func (h *HealthHandler) writeResponse(w http.ResponseWriter, status int, state string, checks map[string]string) {
	response := HealthResponse{
		Status:    state,
		Version:   h.version,
		Uptime:    time.Since(h.startTime).String(),
		Checks:    checks,
		Timestamp: time.Now(),
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response)
}

func (h *HealthHandler) checkStorage(ctx context.Context) error {
	if h.storageManager == nil {
		return errors.New("storage manager not configured")
	}
	backend := h.storageManager.GetDefaultBackend()
	if backend == nil {
		return errors.New("default storage backend not configured")
	}
	key := fmt.Sprintf(".healthcheck/%d", time.Now().UnixNano())
	exists, err := backend.Exists(ctx, key)
	if err != nil {
		return err
	}
	if exists {
		return errors.New("storage healthcheck key unexpectedly exists")
	}
	return nil
}
