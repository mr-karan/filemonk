package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestBearerAuthRoutesTokensByPrefix(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("bearer-routing@test.com", "Bearer routing", false)
	_, pat, err := env.PATRepo.Create(t.Context(), user.ID, "CLI", nil, model.PATScope{}, nil)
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

	tracer := &queryCounter{}
	poolConfig := env.DB.Pool.Config()
	poolConfig.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}

	db := &repository.DB{Pool: pool, Queries: sqlc.New(pool)}
	users := repository.NewUserRepository(db, nil)
	pats := repository.NewPersonalAccessTokenRepository(db)
	mux := middleware.NewAuthenticator(jwt, users, pats, nil, nil, "").Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := middleware.GetUserFromContext(r.Context()); got == nil || got.ID != user.ID {
			t.Error("authenticated request did not load the token owner")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	for _, tc := range []struct {
		name, token string
		status      int
		checkNoDB   bool
	}{
		{"expired JWT", expired, http.StatusUnauthorized, true},
		{"valid JWT", valid, http.StatusNoContent, false},
		{"valid PAT", pat, http.StatusNoContent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tracer.queries.Load()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if rr.Code != tc.status {
				t.Errorf("status = %d, want %d", rr.Code, tc.status)
			}
			if queries := tracer.queries.Load() - before; tc.checkNoDB && queries != 0 {
				t.Errorf("authentication sent %d database queries, want zero", queries)
			}
		})
	}
}

type queryCounter struct {
	queries atomic.Int32
}

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.queries.Add(1)
	return ctx
}

func (*queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type queryRowHook struct {
	sqlc.DBTX
	queryRow func(context.Context, string, ...any) pgx.Row
}

func (h queryRowHook) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return h.queryRow(ctx, sql, args...)
}
