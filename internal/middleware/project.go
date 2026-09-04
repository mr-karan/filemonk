package middleware

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// ProjectMiddleware provides project-related middleware
type ProjectMiddleware struct {
	projectRepo *repository.ProjectRepository
	authorizer  *authorization.Evaluator
}

// NewProjectMiddleware creates a new ProjectMiddleware
func NewProjectMiddleware(projectRepo *repository.ProjectRepository, authorizer *authorization.Evaluator) *ProjectMiddleware {
	return &ProjectMiddleware{
		projectRepo: projectRepo,
		authorizer:  authorizer,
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

		decision, err := m.authorizer.Authorize(
			r.Context(), PrincipalFromUser(user), authorization.ActionProjectRead, authorization.ProjectResource(project.ID),
		)
		if err != nil {
			http.Error(w, `{"error": "internal server error"}`, http.StatusInternalServerError)
			return
		}
		if !decision.Allow {
			http.Error(w, `{"error": "access denied"}`, http.StatusForbidden)
			return
		}

		ctx := context.WithValue(r.Context(), ProjectContextKey, project)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequireAction creates middleware that authorizes an action against the
// current project. Object handlers that need a narrower scope authorize the
// loaded folder or file themselves.
func (m *ProjectMiddleware) RequireAction(action authorization.Action) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := GetUserFromContext(r.Context())
			project := GetProjectFromContext(r.Context())
			if user == nil || project == nil {
				http.Error(w, `{"error": "access denied"}`, http.StatusForbidden)
				return
			}
			decision, err := m.authorizer.Authorize(
				r.Context(), PrincipalFromUser(user), action, authorization.ProjectResource(project.ID),
			)
			if err != nil {
				http.Error(w, `{"error": "internal server error"}`, http.StatusInternalServerError)
				return
			}
			if !decision.Allow {
				http.Error(w, `{"error": "insufficient permissions"}`, http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// PrincipalFromUser converts a database-backed authenticated user into the
// trusted authorization identity. Request fields and JWT claims never decide
// an authorization flag here.
func PrincipalFromUser(user *model.User) authorization.Principal {
	if user == nil {
		return authorization.Principal{}
	}
	return authorization.Principal{
		ID:               user.ID,
		IsInstanceAdmin:  user.IsAdmin,
		IsServiceAccount: user.IsServiceAccount,
	}
}
