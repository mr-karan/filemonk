package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

type HealthHandler struct {
	db             *repository.DB
	storageManager *storage.Manager
	startTime      time.Time
	version        string
}

// NewHealthHandler exposes the build version injected by ldflags so deployments can
// be verified with one request.
func NewHealthHandler(db *repository.DB, storageManager *storage.Manager, version string) *HealthHandler {
	return &HealthHandler{
		db:             db,
		storageManager: storageManager,
		startTime:      time.Now(),
		version:        version,
	}
}

type HealthResponse struct {
	Status    string            `json:"status"`
	Version   string            `json:"version"`
	Uptime    string            `json:"uptime"`
	Checks    map[string]string `json:"checks,omitempty"`
	Timestamp time.Time         `json:"timestamp"`
}

func (h *HealthHandler) Health(w http.ResponseWriter, r *http.Request) {
	h.writeResponse(w, http.StatusOK, "ok", nil)
}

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
	if h.storageManager == nil || storage.Probe(ctx, h.storageManager.GetDefaultBackend()) != nil {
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
