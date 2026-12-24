package e2e

import (
	"testing"

	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestDirectorySearchTreatsWildcardsLiterally(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	owner := env.CreateUser("literal-percent@example.com", "Finance %_ team", true)
	env.CreateUser("plain-finance@example.com", "Finance XY team", false)
	group := env.CreateGroup(owner, "Finance %_ group")
	env.CreateGroup(owner, "Finance XY group")

	users, total, err := env.UserRepo.ListUsers(t.Context(), repository.UserFilter{Search: "%_"}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(users) != 1 || users[0].ID != owner.ID {
		t.Errorf("user search returned %d matches, want only the literal match", total)
	}

	groups, total, err := env.GroupRepo.List(t.Context(), "%_", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(groups) != 1 || groups[0].ID != group.ID {
		t.Errorf("group search returned %d matches, want only the literal match", total)
	}
}
