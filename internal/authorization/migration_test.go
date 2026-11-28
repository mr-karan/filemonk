package authorization_test

import (
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestMigratedDatabaseHasEveryCataloguePermission(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to run database-backed authorization tests")
	}
	env := testutil.NewTestEnv(t)
	rows, err := env.DB.Pool.Query(t.Context(), "SELECT slug FROM rbac_permissions ORDER BY slug")
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, permission := range authorization.Catalogue("") {
		want = append(want, string(permission.Code))
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("migrated permissions = %v, want %v", got, want)
	}
}
