package handler

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

type UploadHandler struct {
	sessions *files.UploadSessions
}

func NewUploadHandler(sessions *files.UploadSessions) *UploadHandler {
	return &UploadHandler{sessions: sessions}
}

func (h *UploadHandler) RegisterRoutes(r chi.Router) {
	r.Use(h.tusProtocol)
	r.Options("/", h.Options)
	r.Options("/{id}", h.Options)
	r.Post("/", h.Create)
	r.Head("/{id}", h.GetOffset)
	r.Patch("/{id}", h.Upload)
	r.Delete("/{id}", h.Cancel)
}

func (h *UploadHandler) Create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	project := middleware.GetProjectFromContext(ctx)
	if project == nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}
	if middleware.GetUserFromContext(ctx) == nil {
		Unauthorized(w, "not authenticated")
		return
	}
	actor := requestActor(r, files.ProjectAccess)
	size, err := strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
	if err != nil || size < 0 {
		http.Error(w, "invalid Upload-Length", http.StatusBadRequest)
		return
	}
	metadata, err := parseUploadMetadata(r.Header.Get("Upload-Metadata"))
	if err != nil {
		// A size rejection takes precedence over malformed metadata.
		if sizeErr := h.sessions.CheckSize(ctx, actor, project.ID, size); sizeErr != nil {
			writeUploadError(w, r, sizeErr)
			return
		}
		http.Error(w, "invalid Upload-Metadata", http.StatusBadRequest)
		return
	}

	clearTTL, ok := metadataBool(w, metadata, "clear_ttl")
	if !ok {
		return
	}
	createParents, ok := metadataBool(w, metadata, "create_parents")
	if !ok {
		return
	}
	var folderPath *string
	if value, sent := metadata["folder_path"]; sent {
		folderPath = &value
	}
	switch {
	case clearTTL && metadata["ttl_days"] != "":
		conflictingParameters(w, "send ttl_days or clear_ttl, not both")
		return
	case folderPath != nil && metadata["folder_id"] != "":
		conflictingParameters(w, "send folder_id or folder_path, not both")
		return
	case createParents && folderPath == nil:
		conflictingParameters(w, "create_parents needs folder_path")
		return
	}

	mimeType := metadata["content_type"]
	if mimeType == "" {
		mimeType = metadata["filetype"]
	}
	session, plannedName, err := h.sessions.Start(ctx, actor, project, files.StartUploadSession{
		Size: size, Filename: metadata["filename"], MimeType: mimeType, FolderID: metadata["folder_id"],
		FolderPath: folderPath, CreateParents: createParents,
		TTLDays: metadata["ttl_days"], ClearTTL: clearTTL,
		ConflictPolicy: model.UploadConflictPolicy(metadata["conflict_policy"]),
		ReplaceFileID:  metadata["replace_file_id"], ExpectedRevisionID: metadata["expected_revision_id"],
	})
	if plannedName != "" {
		w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(plannedName)))
	}
	if session != nil {
		w.Header().Set("Location", fmt.Sprintf("/api/v1/projects/%s/upload/%s", project.Slug, session.ID))
	}
	if err != nil {
		writeUploadError(w, r, err)
		return
	}
	defer session.Release()
	if size == 0 {
		file, err := session.Publish(ctx)
		if err != nil {
			respondUploadPublicationError(w, r, err)
			return
		}
		setPublishedHeaders(w, file)
		w.Header().Set("Upload-Offset", "0")
	}
	setUploadExpiry(w, session)
	w.WriteHeader(http.StatusCreated)
}

func (h *UploadHandler) GetOffset(w http.ResponseWriter, r *http.Request) {
	session := h.claimSession(w, r, files.ReadUploadSession)
	if session == nil {
		return
	}
	defer session.Release()
	if session.OffsetBytes == session.SizeBytes {
		file, err := session.Publish(r.Context())
		if err != nil {
			respondUploadPublicationError(w, r, err)
			return
		}
		setPublishedHeaders(w, file)
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(session.OffsetBytes, 10))
	w.Header().Set("Upload-Length", strconv.FormatInt(session.SizeBytes, 10))
	setUploadExpiry(w, session)
	w.WriteHeader(http.StatusOK)
}

func (h *UploadHandler) Upload(w http.ResponseWriter, r *http.Request) {
	session := h.claimSession(w, r, files.WriteUploadSession)
	if session == nil {
		return
	}
	defer session.Release()

	if err := session.CheckType(); err != nil {
		writeUploadError(w, r, err)
		return
	}
	if !checkPatchHeaders(w, r, session.OffsetBytes) {
		return
	}
	if err := session.Stage(r.Context(), r.Body, r.ContentLength); err != nil {
		writeUploadError(w, r, err)
		return
	}
	if session.OffsetBytes == session.SizeBytes {
		file, err := session.Publish(r.Context())
		if err != nil {
			respondUploadPublicationError(w, r, err)
			return
		}
		setPublishedHeaders(w, file)
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(session.OffsetBytes, 10))
	setUploadExpiry(w, session)
	w.WriteHeader(http.StatusNoContent)
}

func (h *UploadHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	session := h.claimSession(w, r, files.CancelUploadSession)
	if session == nil {
		return
	}
	defer session.Release()
	session.Discard(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

func (h *UploadHandler) claimSession(w http.ResponseWriter, r *http.Request, mode files.UploadSessionMode) *files.UploadSession {
	ctx := r.Context()
	project := middleware.GetProjectFromContext(ctx)
	if middleware.GetUserFromContext(ctx) == nil {
		Unauthorized(w, "not authenticated")
		return nil
	}
	if project == nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return nil
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, "invalid upload ID", http.StatusBadRequest)
		return nil
	}
	session, receipt, err := h.sessions.Claim(ctx, requestActor(r, files.ProjectAccess), project, id, mode)
	if err != nil {
		writeUploadError(w, r, err)
		return nil
	}
	if receipt != nil {
		serveUploadReceipt(w, r, receipt)
	}
	return session
}

func writeUploadError(w http.ResponseWriter, r *http.Request, err error) {
	if sessionErr, ok := errors.AsType[*files.UploadSessionError](err); ok {
		switch sessionErr.Issue {
		case files.UploadInvalid:
			http.Error(w, sessionErr.Message, http.StatusBadRequest)
		case files.UploadMissing:
			http.Error(w, sessionErr.Message, http.StatusNotFound)
		case files.UploadConflict:
			http.Error(w, sessionErr.Message, http.StatusConflict)
		case files.UploadOversize:
			http.Error(w, sessionErr.Message, http.StatusRequestEntityTooLarge)
		case files.UploadStateUnavailable:
			slog.ErrorContext(r.Context(), sessionErr.Message, "error", sessionErr.Cause)
			recordUploadFailure(r, "tus", http.StatusInternalServerError)
			http.Error(w, sessionErr.Message, http.StatusInternalServerError)
		default:
			slog.ErrorContext(r.Context(), sessionErr.Message, "error", sessionErr.Cause)
			recordUploadFailure(r, "tus", http.StatusInternalServerError)
			InternalError(w, sessionErr.Message)
		}
		return
	}
	switch {
	case errors.Is(err, files.ErrMissingName):
		http.Error(w, "filename required in Upload-Metadata", http.StatusBadRequest)
	case errors.Is(err, files.ErrUploadFolderID):
		http.Error(w, "invalid folder_id in Upload-Metadata", http.StatusBadRequest)
	case errors.Is(err, files.ErrInvalidName):
		http.Error(w, "invalid filename", http.StatusBadRequest)
	case errors.Is(err, files.ErrFileTooLarge):
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
	case errors.Is(err, files.ErrUploadConflictPolicy), errors.Is(err, files.ErrUploadReplacementIDs):
		BadRequest(w, err.Error())
	default:
		respondUploadPublicationError(w, r, err)
	}
}
