package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

// ShareGrantHandler manages authenticated grants to users and groups.
type ShareGrantHandler struct {
	grants     *service.ShareGrants
	operations *files.Operations
}

func NewShareGrantHandler(operations *files.Operations, grants *service.ShareGrants) *ShareGrantHandler {
	return &ShareGrantHandler{grants: grants, operations: operations}
}

type CreateShareGrantRequest struct {
	ResourcePath *string                `json:"resource_path,omitempty"`
	ResourceType model.ResourceType     `json:"resource_type"`
	ResourceID   uuid.UUID              `json:"resource_id"`
	Role         model.Role             `json:"role"`
	RoleID       *uuid.UUID             `json:"role_id,omitempty"`
	Subjects     []service.GrantSubject `json:"subjects"`
}

func (h *ShareGrantHandler) Create(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	var req CreateShareGrantRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	if req.ResourcePath != nil {
		var ok bool
		req.ResourceType, req.ResourceID, ok = resourceAtPath(w, r, h.operations, project, *req.ResourcePath, req.ResourceType != "" || req.ResourceID != uuid.Nil)
		if !ok {
			return
		}
	}
	grants, err := h.grants.Create(r.Context(), user, middleware.RequestFacts(r.Context()), project, service.GrantRequest{
		ResourceType: req.ResourceType, ResourceID: req.ResourceID,
		Role: req.Role, RoleID: req.RoleID, Subjects: req.Subjects,
	})
	if err != nil {
		writeGrantError(w, err, "failed to create share grants")
		return
	}

	Created(w, grants)
}

func writeGrantError(w http.ResponseWriter, err error, fallback string) {
	refusal, ok := errors.AsType[*service.GrantError](err)
	switch {
	case !ok:
		InternalError(w, fallback)
	case errors.Is(refusal, service.ErrGrantDenied):
		Forbidden(w, refusal.Message)
	case errors.Is(refusal, service.ErrGrantMissing):
		httpx.Fail(w, http.StatusNotFound, strings.ReplaceAll(refusal.Missing, " ", "_")+"_not_found", refusal.Message, nil)
	default:
		BadRequest(w, refusal.Message)
	}
}

type ShareGrantSubjectResponse struct {
	Type  model.ShareSubjectType `json:"type"`
	User  *model.User            `json:"user,omitempty"`
	Group *model.Group           `json:"group,omitempty"`
}

type ShareGrantResponse struct {
	ID           uuid.UUID                 `json:"id"`
	ResourceType model.ResourceType        `json:"resource_type"`
	ResourceID   uuid.UUID                 `json:"resource_id"`
	RoleID       uuid.UUID                 `json:"role_id"`
	Role         model.Role                `json:"role"`
	RoleName     string                    `json:"role_name,omitempty"`
	Subject      ShareGrantSubjectResponse `json:"subject"`
	CreatedAt    time.Time                 `json:"created_at"`
}

func (h *ShareGrantHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project")
		return
	}

	query := r.URL.Query()
	resourceType, byID := model.ResourceType(query.Get("resource_type")), query.Has("resource_type") || query.Has("resource_id")
	resourceID, err := uuid.Parse(query.Get("resource_id"))
	if query.Has("resource_path") {
		var ok bool
		if resourceType, resourceID, ok = resourceAtPath(w, r, h.operations, project, query.Get("resource_path"), byID); !ok {
			return
		}
	} else if err != nil || !resourceType.IsValid() {
		BadRequest(w, "send resource_path, or resource_type and resource_id")
		return
	}

	belongs, err := h.resourceBelongsToProject(r, project.ID, resourceType, resourceID)
	if err != nil {
		slog.ErrorContext(r.Context(), "failed to get resource for share grants", "error", err)
		InternalError(w, "failed to get resource")
		return
	}
	if !belongs {
		NotFound(w, "resource")
		return
	}

	grants, err := h.grants.Grants.ListByResource(r.Context(), resourceType, resourceID)
	if err != nil {
		InternalError(w, "failed to list share grants")
		return
	}

	userIDSet := make(map[uuid.UUID]struct{})
	groupIDSet := make(map[uuid.UUID]struct{})
	for _, grant := range grants {
		switch grant.SubjectType {
		case model.ShareSubjectUser:
			userIDSet[grant.SubjectID] = struct{}{}
		case model.ShareSubjectGroup:
			groupIDSet[grant.SubjectID] = struct{}{}
		}
	}

	userIDs := make([]uuid.UUID, 0, len(userIDSet))
	for id := range userIDSet {
		userIDs = append(userIDs, id)
	}
	groupIDs := make([]uuid.UUID, 0, len(groupIDSet))
	for id := range groupIDSet {
		groupIDs = append(groupIDs, id)
	}

	users, err := h.grants.Users.GetByIDs(r.Context(), userIDs)
	if err != nil {
		InternalError(w, "failed to load share users")
		return
	}

	groups, err := h.grants.Groups.GetByIDs(r.Context(), groupIDs)
	if err != nil {
		InternalError(w, "failed to load share groups")
		return
	}

	responses := make([]*ShareGrantResponse, 0, len(grants))
	for _, grant := range grants {
		resp := &ShareGrantResponse{
			ID:           grant.ID,
			ResourceType: grant.ResourceType,
			ResourceID:   grant.ResourceID,
			RoleID:       grant.RoleID,
			Role:         grant.Role,
			RoleName:     grant.RoleName,
			CreatedAt:    grant.CreatedAt,
			Subject:      ShareGrantSubjectResponse{Type: grant.SubjectType},
		}

		switch grant.SubjectType {
		case model.ShareSubjectUser:
			if user := users[grant.SubjectID]; user != nil {
				resp.Subject.User = user
			} else {
				continue
			}
		case model.ShareSubjectGroup:
			if group := groups[grant.SubjectID]; group != nil {
				resp.Subject.Group = group
			} else {
				continue
			}
		}

		responses = append(responses, resp)
	}

	List(w, responses, nil)
}

func (h *ShareGrantHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid share grant ID")
		return
	}

	if err := h.grants.Revoke(r.Context(), user, middleware.RequestFacts(r.Context()), project, id); err != nil {
		writeGrantError(w, err, "failed to delete share grant")
		return
	}

	NoContent(w)
}

func (h *ShareGrantHandler) resourceBelongsToProject(r *http.Request, projectID uuid.UUID, resourceType model.ResourceType, resourceID uuid.UUID) (bool, error) {
	switch resourceType {
	case model.ResourceTypeFile:
		file, err := h.grants.Tree.GetFile(r.Context(), resourceID)
		if err != nil || file == nil {
			return false, err
		}
		folder, err := h.grants.Tree.GetFolder(r.Context(), file.FolderID)
		if err != nil || folder == nil {
			return false, err
		}
		return folder.ProjectID == projectID, nil
	case model.ResourceTypeFolder:
		folder, err := h.grants.Tree.GetFolder(r.Context(), resourceID)
		if err != nil || folder == nil {
			return false, err
		}
		return folder.ProjectID == projectID, nil
	default:
		return false, nil
	}
}
