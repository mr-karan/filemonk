package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// FolderWatchHandler manages the folders that the person who asks watches.
type FolderWatchHandler struct {
	watches *service.FolderWatchService
}

func NewFolderWatchHandler(watches *service.FolderWatchService) *FolderWatchHandler {
	return &FolderWatchHandler{watches: watches}
}

func (h *FolderWatchHandler) RegisterRoutes(r chi.Router) {
	r.Use(requirePerson)
	r.Get("/", h.List)
	r.Put("/{folder_id}", h.Watch)
	r.Delete("/{folder_id}", h.Stop)
}

func requirePerson(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if middleware.User(r.Context()).IsServiceAccount {
			Forbidden(w, "service accounts cannot watch folders")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type watchedFolder struct {
	FolderID          uuid.UUID          `json:"folder_id"`
	IncludeSubfolders bool               `json:"include_subfolders"`
	CreatedAt         time.Time          `json:"created_at"`
	CanOpen           bool               `json:"can_open"`
	FolderName        string             `json:"folder_name,omitempty"`
	FolderPath        string             `json:"folder_path,omitempty"`
	Project           *SharedProjectInfo `json:"project,omitempty"`
}

func (h *FolderWatchHandler) List(w http.ResponseWriter, r *http.Request) {
	folders, err := h.watches.List(r.Context(), authorization.PrincipalFromUser(middleware.User(r.Context())))
	if err != nil {
		InternalError(w, "failed to list watched folders")
		return
	}
	answer := make([]watchedFolder, len(folders))
	for i, folder := range folders {
		answer[i] = watchedFolder{
			FolderID: folder.ID, IncludeSubfolders: folder.IncludeSubfolders, CreatedAt: folder.Since,
			CanOpen: folder.Page != "", FolderName: folder.Name, FolderPath: folder.Path,
		}
		if answer[i].CanOpen {
			answer[i].Project = &SharedProjectInfo{ID: folder.ProjectID, Name: folder.ProjectName, Slug: folder.ProjectSlug}
		}
	}
	List(w, answer, nil)
}

func (h *FolderWatchHandler) Watch(w http.ResponseWriter, r *http.Request) {
	id, ok := watchedFolderID(w, r)
	if !ok {
		return
	}
	var req struct {
		IncludeSubfolders *bool `json:"include_subfolders"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.IncludeSubfolders == nil {
		BadRequest(w, "include_subfolders must be true or false")
		return
	}
	err := h.watches.Watch(r.Context(), authorization.PrincipalFromUser(middleware.User(r.Context())), id, *req.IncludeSubfolders)
	switch {
	case errors.Is(err, repository.ErrSMTPNotConfigured):
		Conflict(w, "this server does not send email, so folders cannot be watched")
	case errors.Is(err, repository.ErrEntryNotFound):
		NotFound(w, "folder")
	case errors.Is(err, repository.ErrFolderWatchLimit):
		Conflict(w, fmt.Sprintf("you can watch at most %d folders", repository.MaxFolderWatches))
	case err != nil:
		InternalError(w, "failed to watch the folder")
	default:
		NoContent(w)
	}
}

func (h *FolderWatchHandler) Stop(w http.ResponseWriter, r *http.Request) {
	id, ok := watchedFolderID(w, r)
	if !ok {
		return
	}
	err := h.watches.Stop(r.Context(), middleware.User(r.Context()).ID, id)
	switch {
	case errors.Is(err, repository.ErrFolderWatchNotFound):
		httpx.Fail(w, http.StatusNotFound, "folder_watch_not_found", "you do not watch this folder", nil)
	case err != nil:
		InternalError(w, "failed to stop watching the folder")
	default:
		NoContent(w)
	}
}

func watchedFolderID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "folder_id"))
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return uuid.Nil, false
	}
	return id, true
}
