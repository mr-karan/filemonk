package main

import (
	"log/slog"
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// The command must not report a failure after it changed the password.
func TestFailedCreateAdminKeepsThePassword(t *testing.T) {
	testutil.Serial(t)
	env := testutil.NewTestEnv(t)
	t.Setenv("FILEMONK_DATABASE__URL", env.DatabaseURL)
	t.Setenv("FILEMONK_DATABASE__AUTO_MIGRATE", "false")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv(config.AdminPasswordEnv, "a-replacement-password")
	logger := slog.New(slog.DiscardHandler)

	only := env.CreateUser("only-admin@test.com", "Only", true)
	if err := createAdmin(logger, only.Email, "", false); err == nil {
		t.Fatal("the command removed the rights of the only administrator")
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
