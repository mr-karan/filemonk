package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/repository"
)

type JobHandler struct {
	runner *jobs.Runner
	repo   *repository.JobRepository
}

func NewJobHandler(runner *jobs.Runner, repo *repository.JobRepository) *JobHandler {
	return &JobHandler{runner: runner, repo: repo}
}

func (h *JobHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Get("/{id}", h.Get)
	r.Post("/{id}/run", h.RunNow)
	r.Patch("/{id}", h.Update)
	r.Get("/{id}/runs", h.ListRuns)
}

func (h *JobHandler) List(w http.ResponseWriter, r *http.Request) {
	jobsList, err := h.runner.ListJobs(r.Context())
	if err != nil {
		InternalError(w, "failed to list jobs")
		return
	}

	List(w, jobsList, nil)
}

func (h *JobHandler) Get(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "id")

	job, err := h.runner.GetJob(r.Context(), jobID)
	if err != nil {
		InternalError(w, "failed to get job")
		return
	}
	if job == nil {
		NotFound(w, "job not found")
		return
	}

	Success(w, job)
}

func (h *JobHandler) RunNow(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "id")

	if err := h.runner.RunNow(r.Context(), jobID); err != nil {
		if errors.Is(err, jobs.ErrJobNotFound) {
			NotFound(w, "job not found")
			return
		}
		InternalError(w, "failed to trigger job")
		return
	}

	Success(w, map[string]string{"status": "triggered"})
}

type UpdateJobRequest struct {
	Enabled *bool `json:"enabled"`
}

func (h *JobHandler) Update(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "id")

	var req UpdateJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Enabled != nil {
		if err := h.repo.SetJobEnabled(r.Context(), jobID, *req.Enabled); err != nil {
			InternalError(w, "failed to update job")
			return
		}
	}

	job, err := h.runner.GetJob(r.Context(), jobID)
	if err != nil {
		InternalError(w, "failed to get job")
		return
	}
	if job == nil {
		NotFound(w, "job not found")
		return
	}

	Success(w, job)
}

func (h *JobHandler) ListRuns(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "id")

	limit, offset, ok := pageParams(w, r, 20, 100)
	if !ok {
		return
	}

	runs, total, err := h.repo.GetJobRuns(r.Context(), jobID, limit, offset)
	if err != nil {
		InternalError(w, "failed to list job runs")
		return
	}

	List(w, runs, &Page{Total: total, Limit: limit, Offset: offset})
}
