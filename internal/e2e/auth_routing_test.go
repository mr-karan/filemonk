package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestBearerAuthRoutesTokensByPrefix(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("bearer-routing@test.com", "Bearer routing", false)
	_, pat, err := env.PATRepo.Create(t.Context(), user.ID, "CLI", nil)
	if err != nil {
		t.Fatal(err)
	}
	const signingKey = "bearer-routing-test"
	jwt := auth.NewJWTManager(signingKey, time.Hour, time.Hour)
	valid, err := jwt.GenerateAccessToken(user)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := auth.NewJWTManager(signingKey, -time.Hour, time.Hour).GenerateAccessToken(user)
	if err != nil {
		t.Fatal(err)
	}

	var patLookups int
	env.DB.Queries = sqlc.New(queryRowHook{DBTX: env.DB.Pool, queryRow: func(ctx context.Context, sql string, args ...any) pgx.Row {
		if strings.HasPrefix(sql, "-- name: GetPATByHash ") {
			patLookups++
		}
		return env.DB.Pool.QueryRow(ctx, sql, args...)
	}})
	mux := middleware.NewAuthMiddleware(jwt, env.UserRepo, env.PATRepo).Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := middleware.GetUserFromContext(r.Context()); got == nil || got.ID != user.ID {
			t.Error("authenticated request did not load the token owner")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	for _, tc := range []struct {
		name, token        string
		status, patLookups int
	}{
		{"expired JWT", expired, http.StatusUnauthorized, 0},
		{"valid JWT", valid, http.StatusNoContent, 0},
		{"valid PAT", pat, http.StatusNoContent, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patLookups = 0
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if rr.Code != tc.status || patLookups != tc.patLookups {
				t.Fatalf("status %d, PAT lookups %d, want status %d and %d PAT lookups", rr.Code, patLookups, tc.status, tc.patLookups)
			}
		})
	}
}

type queryRowHook struct {
	sqlc.DBTX
	queryRow func(context.Context, string, ...any) pgx.Row
}

func (h queryRowHook) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return h.queryRow(ctx, sql, args...)
}
