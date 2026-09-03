package repository

import (
	"regexp"
	"strconv"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
)

// TestRoleRankSQLMatchesModel keeps the one ordering that cannot call
// model.Role.Rank honest.
//
// roleRankSQL runs inside a query, so it restates the tiers as a CASE
// expression. That restatement is the whole risk: a role added to the model
// without being added here ranks 0 in SQL, below viewer, and the failure is
// silent — a user holding both an uploader and an editor grant would find the
// weaker one selected, but only on the endpoints that resolve the role in the
// database. That is precisely how the middleware copy came to omit 'uploader'.
//
// So rather than trusting a comment to keep them in step, this parses the SQL
// constant and asserts it agrees with the model tier for tier, in both
// directions: every known role must appear with the rank Go gives it, and the
// SQL must not name a role the model does not have.
func TestRoleRankSQLMatchesModel(t *testing.T) {
	pairs := regexp.MustCompile(`WHEN '([a-z]+)' THEN (\d+)`).FindAllStringSubmatch(roleRankSQL, -1)
	if len(pairs) == 0 {
		t.Fatalf("could not parse any WHEN clauses out of roleRankSQL: %s", roleRankSQL)
	}

	inSQL := make(map[model.Role]int, len(pairs))
	for _, p := range pairs {
		rank, err := strconv.Atoi(p[2])
		if err != nil {
			t.Fatalf("rank for %q is not a number: %v", p[1], err)
		}
		inSQL[model.Role(p[1])] = rank
	}

	for _, role := range []model.Role{
		model.RoleViewer,
		model.RoleUploader,
		model.RoleEditor,
		model.RoleAdmin,
	} {
		got, ok := inSQL[role]
		if !ok {
			t.Errorf("roleRankSQL never mentions %q, so the database ranks it 0 — below viewer", role)
			continue
		}
		if want := role.Rank(); got != want {
			t.Errorf("roleRankSQL ranks %q as %d, model.Role.Rank says %d", role, got, want)
		}
		delete(inSQL, role)
	}

	for role := range inSQL {
		t.Errorf("roleRankSQL ranks %q, which is not a role the model defines", role)
	}

	// The ELSE arm is what makes an unrecognised value lose every comparison
	// rather than win one.
	if !regexp.MustCompile(`ELSE 0`).MatchString(roleRankSQL) {
		t.Error("roleRankSQL must fall back to ELSE 0 so an unknown role ranks below every real tier")
	}
}
