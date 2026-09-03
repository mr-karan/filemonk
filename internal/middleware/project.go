package middleware

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// ProjectMiddleware provides project-related middleware
type ProjectMiddleware struct {
	projectRepo *repository.ProjectRepository
	memberRepo  *repository.MemberRepository
}

// NewProjectMiddleware creates a new ProjectMiddleware
func NewProjectMiddleware(projectRepo *repository.ProjectRepository, memberRepo *repository.MemberRepository) *ProjectMiddleware {
	return &ProjectMiddleware{
		projectRepo: projectRepo,
		memberRepo:  memberRepo,
	}
}

// LoadProject loads the project from the URL slug and verifies user access
func (m *ProjectMiddleware) LoadProject(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slug := chi.URLParam(r, "slug")
		if slug == "" {
			http.Error(w, `{"error": "project slug required"}`, http.StatusBadRequest)
			return
		}

		project, err := m.projectRepo.GetBySlug(r.Context(), slug)
		if err != nil {
			http.Error(w, `{"error": "internal server error"}`, http.StatusInternalServerError)
			return
		}
		if project == nil {
			http.Error(w, `{"error": "project not found"}`, http.StatusNotFound)
			return
		}

		user := GetUserFromContext(r.Context())
		if user == nil {
			http.Error(w, `{"error": "unauthorized"}`, http.StatusUnauthorized)
			return
		}

		role, hasAccess, err := EffectiveProjectRole(r.Context(), m.memberRepo, user, project.ID)
		if err != nil {
			http.Error(w, `{"error": "internal server error"}`, http.StatusInternalServerError)
			return
		}

		if !hasAccess {
			http.Error(w, `{"error": "access denied"}`, http.StatusForbidden)
			return
		}

		ctx := context.WithValue(r.Context(), ProjectContextKey, project)
		ctx = context.WithValue(ctx, RoleContextKey, role)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequirePermission creates middleware that requires a specific permission
func (m *ProjectMiddleware) RequirePermission(check func(model.Permission) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			role := GetRoleFromContext(r.Context())
			user := GetUserFromContext(r.Context())

			// System admins bypass permission checks
			if user != nil && user.IsAdmin {
				next.ServeHTTP(w, r)
				return
			}

			perms := model.GetPermissions(role)
			if !check(perms) {
				http.Error(w, `{"error": "insufficient permissions"}`, http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// CanView returns a permission check function for view access
func CanView(p model.Permission) bool {
	return p.CanView
}

// CanDownload returns a permission check function for download access
func CanDownload(p model.Permission) bool {
	return p.CanDownload
}

// CanUpload returns a permission check function for upload access
func CanUpload(p model.Permission) bool {
	return p.CanUpload
}

// CanCreateFolders returns a permission check function for folder creation
func CanCreateFolders(p model.Permission) bool {
	return p.CanCreateFolders
}

// CanRename returns a permission check function for rename access
func CanRename(p model.Permission) bool {
	return p.CanRename
}

// CanDelete returns a permission check function for delete access
func CanDelete(p model.Permission) bool {
	return p.CanDelete
}

// CanCreateShares returns a permission check function for share creation
func CanCreateShares(p model.Permission) bool {
	return p.CanCreateShares
}

// CanManageMembers returns a permission check function for member management
func CanManageMembers(p model.Permission) bool {
	return p.CanManageMembers
}

// CanDeleteProject returns a permission check function for project deletion
func CanDeleteProject(p model.Permission) bool {
	return p.CanDeleteProject
}

// CanViewAuditLogs returns a permission check function for audit log viewing
func CanViewAuditLogs(p model.Permission) bool {
	return p.CanViewAuditLogs
}
