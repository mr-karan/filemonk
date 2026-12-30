package middleware

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/repository"
)

type ProjectMiddleware struct {
	projectRepo *repository.ProjectRepository
	authorizer  *authorization.Evaluator
}

func NewProjectMiddleware(projectRepo *repository.ProjectRepository, authorizer *authorization.Evaluator) *ProjectMiddleware {
	return &ProjectMiddleware{
		projectRepo: projectRepo,
		authorizer:  authorizer,
	}
}

func (m *ProjectMiddleware) LoadProject(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slug := chi.URLParam(r, "slug")
		if slug == "" {
			httpx.Error(w, http.StatusBadRequest, "project slug required")
			return
		}

		project, err := m.projectRepo.GetBySlug(r.Context(), slug)
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		if project == nil {
			httpx.Fail(w, http.StatusNotFound, "project_not_found", "project not found", nil)
			return
		}

		if scope := patScope(r.Context()); scope != nil && scope.ProjectID != nil && *scope.ProjectID != project.ID {
			httpx.Error(w, http.StatusForbidden, "token is limited to its project")
			return
		}

		user := GetUserFromContext(r.Context())
		if user == nil {
			httpx.Error(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		err = m.authorizer.Require(
			r.Context(), authorization.PrincipalFromUser(user), authorization.ActionProjectRead, authorization.ProjectResource(project.ID),
		)
		if authorization.IsDenied(err) {
			httpx.Error(w, http.StatusForbidden, "access denied")
			return
		}
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}

		ctx := WithProject(r.Context(), project)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequireAction creates middleware that authorizes an action against the
// current project. Object handlers that need a narrower scope authorize the
// loaded folder or file themselves.
func (m *ProjectMiddleware) RequireAction(action authorization.Action) func(http.Handler) http.Handler {
	return m.RequireAnyAction(action)
}

// RequireAnyAction lets through a member who may do at least one of the
// actions. The handler must then check the one the request needs.
func (m *ProjectMiddleware) RequireAnyAction(actions ...authorization.Action) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := GetUserFromContext(r.Context())
			project := GetProjectFromContext(r.Context())
			if user == nil || project == nil {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
			var err error
			for _, action := range actions {
				err = m.authorizer.Require(
					r.Context(), authorization.PrincipalFromUser(user), action, authorization.ProjectResource(project.ID),
				)
				if !authorization.IsDenied(err) {
					break
				}
			}
			if authorization.IsDenied(err) {
				httpx.Error(w, http.StatusForbidden, "insufficient permissions")
				return
			}
			if err != nil {
				httpx.Error(w, http.StatusInternalServerError, "internal server error")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
