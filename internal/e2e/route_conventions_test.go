package e2e

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// eachRoute visits every registered route under prefix.
func eachRoute(t *testing.T, env *testutil.TestEnv, prefix string, visit func(method, route string)) {
	t.Helper()
	visited := 0
	err := chi.Walk(env.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, prefix) {
			visited++
			visit(method, route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if visited == 0 {
		t.Fatalf("the router has no routes under %s; has the path changed?", prefix)
	}
}

var routeParam = regexp.MustCompile(`\{[^}]+\}`)

// routePath fills a route pattern with slug as its project and an unknown ID
// for every other parameter.
func routePath(route, slug string) string {
	return routeParam.ReplaceAllString(strings.Replace(route, "{slug}", slug, 1), uuid.NewString())
}

// Membership alone opens the project and nothing inside it. Every other
// project route names the action it needs with RequireAction, so a route
// registered without one is open to every member whatever their role.
func TestEveryProjectRouteRequiresAnAction(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("gate-admin@test.com", "Admin", true)
	owner := env.CreateUser("gate-owner@test.com", "Owner", false)
	member := env.CreateUser("gate-member@test.com", "Member", false)
	env.CreateProject(owner, "Gates", "gates")

	role := createRole(t, env, env.GetToken(admin), map[string]any{
		"slug":         "member_only",
		"scope":        "project",
		"display_name": "Member only",
		"permissions":  []string{"project.read"},
	})
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/gates/members", map[string]any{
		"email": member.Email, "role_id": role.ID,
	}, env.GetToken(owner)), http.StatusCreated)
	token := env.GetToken(member)

	const project = "/api/v1/projects/{slug}/"
	eachRoute(t, env, project, func(method, route string) {
		res := env.Request(method, routePath(route, "gates"), nil, token)
		// LoadProject has already required project.read, the one permission
		// this member holds.
		if method == http.MethodGet && route == project {
			env.AssertStatus(res, http.StatusOK)
			return
		}
		if res.Code != http.StatusForbidden {
			t.Errorf("%s %s answered %d to a member whose role grants only project.read; gate the route with RequireAction",
				method, route, res.Code)
		}
	})
}

// A lookup that finds nothing is the client's mistake. A handler that passes
// the miss to InternalError, or dereferences the nil row, reports it as ours.
func TestUnknownIDsAreNotServerErrors(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("unknown-admin@test.com", "Admin", true)
	env.CreateProject(admin, "Unknown", "unknown")
	token := env.GetToken(admin)

	eachRoute(t, env, "/api/v1/", func(method, route string) {
		// {slug} names the project that exists, so only a route with another
		// parameter has an ID to miss.
		if !strings.Contains(strings.Replace(route, "{slug}", "", 1), "{") {
			return
		}
		res := env.Request(method, routePath(route, "unknown"), nil, token)
		if res.Code >= http.StatusInternalServerError {
			t.Errorf("%s %s answered %d to an ID that does not exist; answer 404: %s", method, route, res.Code, res.Body.String())
		}
	})
}
