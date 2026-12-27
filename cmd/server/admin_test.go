package main

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const commandPassword = "a-replacement-password"

func newCommandEnv(t *testing.T) *testutil.TestEnv {
	t.Helper()
	testutil.Serial(t)
	env := testutil.NewTestEnv(t)
	t.Setenv("FILEMONK_DATABASE__URL", env.DatabaseURL)
	t.Setenv("FILEMONK_DATABASE__AUTO_MIGRATE", "false")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "http://localhost:8080")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv(config.AdminPasswordEnv, commandPassword)
	return env
}

// The command must not report a failure after it changed the password.
func TestFailedCreateAdminKeepsThePassword(t *testing.T) {
	env := newCommandEnv(t)
	logger := slog.New(slog.DiscardHandler)

	only := env.CreateUser("only-admin@test.com", "Only", true)
	if err := createAdmin(logger, only.Email, "", false); !errors.Is(err, repository.ErrLastInstanceAdmin) {
		t.Fatalf("createAdmin() = %v, want %v", err, repository.ErrLastInstanceAdmin)
	}
	after, err := env.UserRepo.GetByID(t.Context(), only.ID)
	if err != nil || after == nil {
		t.Fatalf("read the account: %+v, %v", after, err)
	}
	if after.PasswordHash != only.PasswordHash || !after.IsAdmin {
		t.Errorf("the failed command changed the password (%v) or the admin rights (%v)", after.PasswordHash != only.PasswordHash, !after.IsAdmin)
	}

	member := env.CreateUser("member@test.com", "Member", false)
	if err := createAdmin(logger, member.Email, "", true); err != nil {
		t.Fatal(err)
	}
	promoted, err := env.UserRepo.GetByID(t.Context(), member.ID)
	if err != nil || promoted == nil {
		t.Fatalf("read the account: %+v, %v", promoted, err)
	}
	if promoted.PasswordHash == member.PasswordHash || !promoted.IsAdmin || promoted.Name != member.Name {
		t.Errorf("account = %+v, want a new password, admin rights and the old name", promoted)
	}
}

func TestCreateAdminLeavesEvents(t *testing.T) {
	env := newCommandEnv(t)
	member := env.CreateUser("member@test.com", "Member", false)
	for _, test := range []struct {
		name, email string
		isAdmin     bool
		want        []string
	}{
		{"a new account", "created@test.com", true, []string{"user.create"}},
		{"promote an account", member.Email, true, []string{"user.admin.grant", "user.password.change"}},
		{"only the password", member.Email, true, []string{"user.password.change"}},
		{"demote an account", member.Email, false, []string{"user.admin.revoke", "user.password.change"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if err := createAdmin(slog.New(slog.DiscardHandler), test.email, "", test.isAdmin); err != nil {
				t.Fatal(err)
			}
			account, err := env.UserRepo.GetByEmail(t.Context(), test.email)
			if err != nil || account == nil {
				t.Fatalf("read the account: %+v, %v", account, err)
			}
			after, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			known := make(map[uuid.UUID]bool)
			for _, entry := range before {
				known[entry.ID] = true
			}
			var got []string
			for _, entry := range after {
				if known[entry.ID] {
					continue
				}
				got = append(got, entry.Action)
				if entry.UserID != nil || entry.ActorLabel != "Command line" || entry.ResourceID == nil || *entry.ResourceID != account.ID || entry.Metadata["email"] != account.Email {
					t.Errorf("event = %+v, want the account and the command line", entry)
				}
				if text := fmt.Sprint(entry.Metadata); strings.Contains(text, commandPassword) || strings.Contains(text, account.PasswordHash) {
					t.Errorf("%s holds the password", entry.Action)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, test.want) {
				t.Errorf("events = %v, want %v", got, test.want)
			}
		})
	}
}
