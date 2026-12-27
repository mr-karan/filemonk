package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestRedeemingATokenEndsExistingSessions is the property that makes a reset a
// reset.
//
// Setting a password from a token means the person either just arrived or just
// lost control of the account. In the second case the entire point is to evict
// whoever is already inside — and before this, a surviving refresh token meant
// they simply minted a new access token and carried on.
func TestRedeemingATokenEndsExistingSessions(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	victim := env.CreateUser("victim@test.com", "Victim", false)

	// Stand in for the attacker: a live session on the account.
	rr := env.Request(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "victim@test.com", "password": "password123"}, "")
	env.AssertStatus(rr, http.StatusOK)
	refresh := env.ParseResponse(rr)["data"].(map[string]interface{})["refresh_token"].(string)

	// It works, as it should, before the reset.
	rr = env.Request(http.MethodPost, "/api/v1/auth/refresh", map[string]any{"refresh_token": refresh}, "")
	env.AssertStatus(rr, http.StatusOK)

	// The owner recovers the account.
	_, token, err := env.UserRepo.CreateInvite(ctx, victim.ID, nil, time.Hour, repository.PurposeInvite, nil)
	if err != nil {
		t.Fatalf("could not issue a token: %v", err)
	}

	rr = env.Request(http.MethodPost, "/api/v1/auth/invite/redeem",
		map[string]any{"token": token, "password": "a-brand-new-password"}, "")
	env.AssertStatus(rr, http.StatusOK)

	// The attacker's session is dead.
	rr = env.Request(http.MethodPost, "/api/v1/auth/refresh", map[string]any{"refresh_token": refresh}, "")
	if rr.Code == http.StatusOK {
		t.Fatal("the old refresh token still works after a password reset — whoever held it keeps the account")
	}
}

func TestRefreshTokenRotationRejectsReplayAndRevokesFamily(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("rotation@test.com", "Rotation", false)
	rr := env.Request(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": user.Email, "password": "password123"}, "")
	env.AssertStatus(rr, http.StatusOK)
	first := env.ParseResponse(rr)["data"].(map[string]interface{})["refresh_token"].(string)

	rr = env.Request(http.MethodPost, "/api/v1/auth/refresh", map[string]any{"refresh_token": first}, "")
	env.AssertStatus(rr, http.StatusOK)
	second := env.ParseResponse(rr)["data"].(map[string]interface{})["refresh_token"].(string)
	if second == "" || second == first {
		t.Fatal("refresh endpoint did not issue a distinct replacement token")
	}

	// Move the spent token outside the narrow concurrency grace period. Reusing
	// it after that point is a theft signal, so the valid replacement must
	// die with it instead of leaving the attacker holding a live family member.
	if _, err := env.DB.Pool.Exec(context.Background(),
		`UPDATE refresh_tokens SET revoked_at = NOW() - INTERVAL '10 seconds' WHERE token_hash = $1`,
		repository.HashToken(first)); err != nil {
		t.Fatalf("failed to age spent refresh token: %v", err)
	}
	rr = env.Request(http.MethodPost, "/api/v1/auth/refresh", map[string]any{"refresh_token": first}, "")
	env.AssertStatus(rr, http.StatusUnauthorized)
	rr = env.Request(http.MethodPost, "/api/v1/auth/refresh", map[string]any{"refresh_token": second}, "")
	env.AssertStatus(rr, http.StatusUnauthorized)
}

func TestTokenCleanupKeepsReplayDetectionForRecentTokens(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := t.Context()
	user := env.CreateUser("token-cleanup@test.com", "Token Cleanup", false)
	token, expiry, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(ctx, user.ID, token, expiry, nil); err != nil {
		t.Fatal(err)
	}

	// The successor of the unexpired token expired long before it, as happens
	// after an operator shortens auth.refresh_token_expiry.
	var spent []string
	for _, expiresIn := range []string{"-9 days", "-8 days", "-6 days", "1 day", "-8 days"} {
		rotation, err := env.TokenRepo.RotateOrJoin(ctx, token, env.JWTManager.GenerateRefreshToken)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.DB.Pool.Exec(ctx, `
			UPDATE refresh_tokens SET expires_at = NOW() + $2::text::interval, revoked_at = NOW() - INTERVAL '10 seconds'
			WHERE token_hash = $1`, repository.HashToken(token), expiresIn); err != nil {
			t.Fatal(err)
		}
		spent = append(spent, token)
		token = rotation.Token
	}
	old, recent, unexpired, successor := spent[:2], spent[2], spent[3], spent[4]

	// Enough old tokens that one batch cannot delete them all.
	if _, err := env.DB.Pool.Exec(ctx, `
		INSERT INTO refresh_tokens (user_id, token_hash, expires_at, revoked_at, family_id, replaced_by)
		SELECT user_id, 'old-' || n, NOW() - INTERVAL '8 days', NOW() - INTERVAL '9 days', family_id, id
		FROM refresh_tokens, generate_series(1, 1000) n WHERE token_hash = $1`, repository.HashToken(token)); err != nil {
		t.Fatal(err)
	}

	if err := env.TokenRepo.CleanupExpired(ctx); err != nil {
		t.Fatal(err)
	}

	var kept int
	if err := env.DB.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_tokens`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 4 {
		t.Errorf("cleanup kept %d tokens, want 4: recent, unexpired, its successor and live", kept)
	}
	for _, raw := range []string{recent, unexpired, successor, token} {
		if _, err := env.TokenRepo.RefreshUserID(ctx, raw); err != nil {
			t.Errorf("cleanup removed a token it must keep: %v", err)
		}
	}

	for _, raw := range old {
		if _, err := env.TokenRepo.RotateOrJoin(ctx, raw, env.JWTManager.GenerateRefreshToken); !errors.Is(err, repository.ErrInvalidRefreshToken) {
			t.Errorf("replay of a deleted token = %v, want invalid", err)
		}
	}
	if live, err := env.TokenRepo.GetByToken(ctx, token); err != nil || !live.IsValid() {
		t.Fatalf("the live token must survive the cleanup and the old replays: %v", err)
	}

	if _, err := env.TokenRepo.RotateOrJoin(ctx, unexpired, env.JWTManager.GenerateRefreshToken); !errors.Is(err, repository.ErrRefreshTokenReplay) {
		t.Errorf("replay of an unexpired spent token = %v, want replay", err)
	}
	if live, err := env.TokenRepo.GetByToken(ctx, token); err != nil || live.IsValid() {
		t.Errorf("replay of an unexpired spent token left the family alive: %v", err)
	}
}

func TestRefreshTokenRotationAllowsConcurrentRetry(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("rotation-concurrent@test.com", "Concurrent Rotation", false)
	rr := env.Request(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": user.Email, "password": "password123"}, "")
	env.AssertStatus(rr, http.StatusOK)
	first := env.ParseResponse(rr)["data"].(map[string]interface{})["refresh_token"].(string)

	entered := make(chan struct{})
	release := make(chan struct{})
	generate := func() (string, time.Time, error) {
		close(entered)
		<-release
		return env.JWTManager.GenerateRefreshToken()
	}

	type result struct {
		rotation *repository.RefreshRotation
		err      error
	}
	results := make(chan result, 2)
	go func() {
		rotation, err := env.TokenRepo.RotateOrJoin(context.Background(), first, generate)
		results <- result{rotation: rotation, err: err}
	}()
	<-entered
	go func() {
		rotation, err := env.TokenRepo.RotateOrJoin(context.Background(), first, env.JWTManager.GenerateRefreshToken)
		results <- result{rotation: rotation, err: err}
	}()
	waitForGoroutine(t, "TestRefreshTokenRotationAllowsConcurrentRetry.func", "singleflight.(*Group).Do", "sync.(*WaitGroup).Wait")
	close(release)

	one, two := <-results, <-results
	if one.err != nil || two.err != nil {
		t.Fatalf("coalesced refresh failed: first=%v second=%v", one.err, two.err)
	}
	if one.rotation.Token != two.rotation.Token || one.rotation.Stored.ID != two.rotation.Stored.ID {
		t.Fatal("simultaneous refreshes created more than one successor")
	}

	rr = env.Request(http.MethodPost, "/api/v1/auth/refresh", map[string]any{"refresh_token": one.rotation.Token}, "")
	env.AssertStatus(rr, http.StatusOK)

	// Once the leader has returned, another use in the grace window gets no
	// credential and does not revoke the winning successor.
	rotation, err := env.TokenRepo.RotateOrJoin(context.Background(), first, env.JWTManager.GenerateRefreshToken)
	if rotation != nil || !errors.Is(err, repository.ErrRefreshTokenRotating) {
		t.Fatalf("recent duplicate = (%v, %v), want no token and retryable conflict", rotation, err)
	}
}

// waitForGoroutine returns once some goroutine's stack contains every frame.
func waitForGoroutine(t *testing.T, frames ...string) {
	t.Helper()
	buf := make([]byte, 16<<20)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for stack := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if !slices.ContainsFunc(frames, func(frame string) bool { return !strings.Contains(stack, frame) }) {
				return
			}
		}
	}
	t.Fatalf("no goroutine reached %s", strings.Join(frames, ", "))
}

func TestRefreshRotationSurvivesInitiatingRequestCancellation(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("rotation-cancel@test.com", "Rotation with cancellation", false)
	first, expiry, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(t.Context(), user.ID, first, expiry, nil); err != nil {
		t.Fatal(err)
	}

	requestCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rotation, err := env.TokenRepo.RotateOrJoin(requestCtx, first, func() (string, time.Time, error) {
		cancel()
		return env.JWTManager.GenerateRefreshToken()
	})
	if err != nil {
		t.Fatalf("initiating request canceled the shared refresh rotation: %v", err)
	}
	stored, err := env.TokenRepo.GetByToken(t.Context(), rotation.Token)
	if err != nil || !stored.IsValid() {
		t.Fatalf("replacement refresh token is unavailable: %v", err)
	}
}

func TestRefreshTokenRotationCannotOutracePasswordReset(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	user := env.CreateUser("refresh-reset-race@test.com", "Refresh Reset Race", false)
	rr := env.Request(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": user.Email, "password": "password123"}, "")
	env.AssertStatus(rr, http.StatusOK)
	refresh := env.ParseResponse(rr)["data"].(map[string]interface{})["refresh_token"].(string)

	// Hold the same account lock password redemption takes, then begin a
	// refresh. Rotation must wait before it can create a successor.
	tx, queries, err := env.DB.BeginTx(ctx)
	if err != nil {
		t.Fatalf("failed to begin reset transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := queries.LockActiveUser(ctx, user.ID); err != nil {
		t.Fatalf("failed to lock reset account: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := env.TokenRepo.RotateOrJoin(ctx, refresh, env.JWTManager.GenerateRefreshToken)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("refresh did not wait for password reset: %v", err)
	case <-time.After(250 * time.Millisecond):
	}

	if _, err := queries.UpdateUserPassword(ctx, sqlc.UpdateUserPasswordParams{ID: user.ID, PasswordHash: "reset-hash"}); err != nil {
		t.Fatalf("failed to update password: %v", err)
	}
	if err := queries.RevokeAllRefreshTokensForUser(ctx, user.ID); err != nil {
		t.Fatalf("failed to revoke sessions: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("failed to commit reset: %v", err)
	}

	select {
	case err := <-result:
		if !errors.Is(err, repository.ErrInvalidRefreshToken) {
			t.Fatalf("refresh survived password reset: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh stayed blocked after password reset committed")
	}
}

// A test cannot move the clock of the server, so this one moves the clock that
// the queries read in the other direction.
func TestRefreshReplayIsJudgedByTheDatabaseClock(t *testing.T) {
	t.Parallel()
	for name, databaseOffset := range map[string]string{
		"replica ahead":  "-1 minute",
		"replica behind": "1 minute",
	} {
		t.Run(name, func(t *testing.T) {
			env := testutil.NewTestEnv(t)
			ctx := t.Context()
			if _, err := env.DB.Pool.Exec(ctx, fmt.Sprintf(`
				CREATE SCHEMA shifted;
				CREATE FUNCTION shifted.now() RETURNS timestamptz LANGUAGE sql STABLE
					AS $$ SELECT pg_catalog.now() + INTERVAL '%[1]s' $$;
				CREATE FUNCTION shifted.statement_timestamp() RETURNS timestamptz LANGUAGE sql STABLE
					AS $$ SELECT pg_catalog.statement_timestamp() + INTERVAL '%[1]s' $$`, databaseOffset)); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := env.DB.Pool.Exec(context.Background(), `DROP SCHEMA shifted CASCADE`); err != nil {
					t.Error(err)
				}
			}()
			address, err := url.Parse(env.DatabaseURL)
			if err != nil {
				t.Fatal(err)
			}
			query := address.Query()
			query.Set("search_path", "shifted,public,pg_catalog")
			address.RawQuery = query.Encode()
			db, err := repository.NewDB(ctx, address.String(), 2)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			tokens := repository.NewTokenRepository(db)

			user := env.CreateUser("replica-clock@test.com", "Replica clock", false)
			first := newSession(t, env, user)
			rotation, err := tokens.RotateOrJoin(ctx, first, env.JWTManager.GenerateRefreshToken)
			if err != nil {
				t.Fatal(err)
			}

			repeat, err := tokens.RotateOrJoin(ctx, first, env.JWTManager.GenerateRefreshToken)
			if repeat != nil || !errors.Is(err, repository.ErrRefreshTokenRotating) {
				t.Errorf("immediate repeat = (%v, %v), want no token and a retryable conflict", repeat, err)
			}
			if !sessionLives(t, env, rotation.Token) {
				t.Error("an immediate repeat ended the session")
			}

			if _, err := env.DB.Pool.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = revoked_at - INTERVAL '10 seconds' WHERE token_hash = $1`,
				repository.HashToken(first)); err != nil {
				t.Fatal(err)
			}
			if _, err := tokens.RotateOrJoin(ctx, first, env.JWTManager.GenerateRefreshToken); !errors.Is(err, repository.ErrRefreshTokenReplay) {
				t.Errorf("repeat after 10 seconds = %v, want a replay", err)
			}
			if sessionLives(t, env, rotation.Token) {
				t.Error("the session survived a replay")
			}
		})
	}
}

func newSession(t *testing.T, env *testutil.TestEnv, user *model.User) string {
	t.Helper()
	raw, expiresAt, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(t.Context(), user.ID, raw, expiresAt, nil); err != nil {
		t.Fatal(err)
	}
	return raw
}

func sessionLives(t *testing.T, env *testutil.TestEnv, raw string) bool {
	t.Helper()
	stored, err := env.TokenRepo.GetByToken(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	return stored.IsValid()
}

func TestSigningOutWithASpentTokenEndsOnlyItsSession(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("spent-sign-out@test.com", "Signs out", false)
	colleague := env.CreateUser("spent-sign-out-colleague@test.com", "Colleague", false)
	replies := map[string]int{"API": http.StatusNoContent, "web": http.StatusSeeOther}

	for name, request := range signOuts(t) {
		t.Run(name, func(t *testing.T) {
			signOutWith := func(raw string) {
				t.Helper()
				if res := sendAuditedChange(t, env, request(raw)); res.Code != replies[name] {
					t.Errorf("sign out = %d, want %d", res.Code, replies[name])
				}
			}
			spent, otherDevice, otherPerson := newSession(t, env, user), newSession(t, env, user), newSession(t, env, colleague)
			rotation, err := env.TokenRepo.RotateOrJoin(t.Context(), spent, env.JWTManager.GenerateRefreshToken)
			if err != nil {
				t.Fatal(err)
			}
			expired := newSession(t, env, user)
			if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE refresh_tokens SET expires_at = NOW() - INTERVAL '1 day' WHERE token_hash = $1`,
				repository.HashToken(expired)); err != nil {
				t.Fatal(err)
			}

			signOutWith("unknown")
			signOutWith(expired)
			if !sessionLives(t, env, rotation.Token) {
				t.Fatal("an unknown or expired token ended another session")
			}

			signOutWith(spent)
			if sessionLives(t, env, rotation.Token) {
				t.Error("signing out left the renewed session alive")
			}
			if !sessionLives(t, env, otherDevice) {
				t.Error("signing out ended the session of another device")
			}
			if !sessionLives(t, env, otherPerson) {
				t.Error("signing out ended the session of another person")
			}
		})
	}
}

func TestSigningOutDuringARotationEndsTheSession(t *testing.T) {
	env := testutil.NewTestEnv(t)
	ctx := t.Context()
	user := env.CreateUser("sign-out-race@test.com", "Sign-out race", false)
	first := newSession(t, env, user)
	second, expiresAt, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}

	// Rotate by hand, to sign out while the new token is not committed yet.
	rotate := func(tx pgx.Tx) {
		queries := env.DB.Queries.WithTx(tx)
		if _, err := queries.LockActiveUser(ctx, user.ID); err != nil {
			t.Fatal(err)
		}
		parent, err := queries.GetRefreshTokenForUpdate(ctx, repository.HashToken(first))
		if err != nil {
			t.Fatal(err)
		}
		childID := repository.NewUUID()
		if _, err := queries.CreateRefreshToken(ctx, sqlc.CreateRefreshTokenParams{
			ID: childID, UserID: user.ID, TokenHash: repository.HashToken(second),
			ExpiresAt: repository.TimeToTimestamptz(expiresAt), FamilyID: parent.FamilyID,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := queries.MarkRefreshTokenReplaced(ctx, sqlc.MarkRefreshTokenReplacedParams{
			ID: parent.ID, ReplacedBy: repository.UUIDToNullable(&childID),
		}); err != nil {
			t.Fatal(err)
		}
	}
	signOut := func() *httptest.ResponseRecorder {
		return env.Request(http.MethodPost, "/api/v1/auth/logout", map[string]any{"refresh_token": first}, "")
	}
	env.AssertStatus(requestDuringTransaction(t, env, rotate, signOut, func(pgx.Tx) {}), http.StatusNoContent)
	if sessionLives(t, env, second) {
		t.Error("the session outlived a sign-out during its rotation")
	}
}

// TestResetDoesNotRetireAPendingInvite pins why tokens carry a purpose.
//
// If requesting a reset retired an outstanding invitation, anyone who knew a
// colleague's address could break their onboarding link on demand, without
// ever authenticating.
func TestResetDoesNotRetireAPendingInvite(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	joiner := env.CreateUser("joiner@test.com", "Joiner", false)

	_, invite, err := env.UserRepo.CreateInvite(ctx, joiner.ID, nil, time.Hour, repository.PurposeInvite, nil)
	if err != nil {
		t.Fatalf("could not issue the invitation: %v", err)
	}

	// A reset token for the same person.
	if _, _, err := env.UserRepo.CreateInvite(ctx, joiner.ID, nil, 45*time.Minute, repository.PurposePasswordReset, nil); err != nil {
		t.Fatalf("could not issue the reset: %v", err)
	}

	// The invitation still works.
	rr := env.Request(http.MethodPost, "/api/v1/auth/invite/redeem",
		map[string]any{"token": invite, "password": "the-password-they-chose"}, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("the invitation was collateral damage of a reset request: %d %s", rr.Code, rr.Body.String())
	}
}

// TestRedemptionRetiresEveryOtherToken covers the other half of purposed
// retirement.
//
// Issuance is scoped to one purpose so a reset request cannot cancel somebody's
// invitation. That scoping, on its own, leaves a way to take an account back:
// an administrator re-invites an established user, the link goes astray, the
// owner notices and resets their password — and the stray invitation is still
// live, because the reset only retired reset tokens. Redeeming it later sets
// the password again and hands the account over.
//
// Redemption therefore retires everything outstanding, whatever its purpose.
func TestRedemptionRetiresEveryOtherToken(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("owner@test.com", "Owner", false)

	// An invitation for an account that already exists — the re-invite an
	// administrator sends when somebody cannot get in and SMTP is not
	// configured. This one goes to the wrong place.
	_, stray, err := env.UserRepo.CreateInvite(ctx, owner.ID, nil, time.Hour, repository.PurposeInvite, nil)
	if err != nil {
		t.Fatalf("could not issue the invitation: %v", err)
	}

	// The owner recovers the account through the reset flow.
	_, reset, err := env.UserRepo.CreateInvite(ctx, owner.ID, nil, 45*time.Minute, repository.PurposePasswordReset, nil)
	if err != nil {
		t.Fatalf("could not issue the reset: %v", err)
	}
	rr := env.Request(http.MethodPost, "/api/v1/auth/invite/redeem",
		map[string]any{"token": reset, "password": "the-password-they-chose"}, "")
	env.AssertStatus(rr, http.StatusOK)

	// Whoever holds the stray link cannot use it to set a password of their own.
	rr = env.Request(http.MethodPost, "/api/v1/auth/invite/redeem",
		map[string]any{"token": stray, "password": "attacker-password"}, "")
	if rr.Code == http.StatusOK {
		t.Fatal("an invitation outstanding at the time of a reset still works — it takes the account back")
	}

	// And the password the owner set is the one that stands.
	rr = env.Request(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "owner@test.com", "password": "the-password-they-chose"}, "")
	env.AssertStatus(rr, http.StatusOK)
}

// TestLoginBlocksOnAnUncommittedReset pins the row lock specifically.
//
// Comparing the password hash on the way in is not on its own enough: under
// READ COMMITTED a reset that has written the new password but not yet
// committed is invisible, so an unlocked insert would read the old hash, match
// it, and commit a session the reset's revocation — which already ran against
// the rows it could see — will never touch.
//
// Selecting the user FOR UPDATE makes the insert wait for that transaction and
// then re-read the row it waited on. Remove the lock and this test creates a
// session that survives the reset.
func TestLoginBlocksOnAnUncommittedReset(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	user := env.CreateUser("locked@test.com", "Locked", false)
	oldHash := user.PasswordHash

	// A reset in flight: the new password is written and the row is locked, but
	// nothing is committed yet.
	tx, err := env.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("could not begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`UPDATE users SET password_hash = $2 WHERE id = $1`, user.ID, "$2a$10$reset"); err != nil {
		t.Fatalf("could not write the new password: %v", err)
	}

	refresh, expiresAt, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatalf("could not generate a refresh token: %v", err)
	}

	// The login, arriving with the hash it verified a moment ago. It must not
	// return while the reset holds the row.
	result := make(chan error, 1)
	go func() {
		_, err := env.TokenRepo.Create(ctx, user.ID, refresh, expiresAt, &oldHash)
		result <- err
	}()

	select {
	case err := <-result:
		t.Fatalf("the insert did not wait for the reset holding the row: %v", err)
	case <-time.After(250 * time.Millisecond):
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("could not commit the reset: %v", err)
	}

	// Released, it re-reads the row and finds a password it did not
	// authenticate against.
	select {
	case err := <-result:
		if !errors.Is(err, repository.ErrPasswordChanged) {
			t.Fatalf("a session was created against a password that had changed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the insert never returned after the reset committed")
	}

	// And no session exists for it.
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": refresh}, ""), http.StatusUnauthorized)
}

// TestDisallowedDomainSaysWhy covers what an administrator sees when the
// allowlist refuses an address.
//
// The chokepoint returns a specific error and nobody was reading it, so a
// mistyped domain came back as 500 "failed to create user" — indistinguishable
// from the database being down, and no hint that a setting on this instance is
// the reason.
func TestDisallowedDomainSaysWhy(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("boss@allowed.test", "Boss", true)
	token := env.GetToken(admin)

	current := env.Settings.Get()
	current.AllowedEmailDomains = []string{"allowed.test"}
	if err := env.Settings.Save(context.Background(), current, admin.ID, nil); err != nil {
		t.Fatalf("could not set the allowlist: %v", err)
	}

	rr := env.Request(http.MethodPost, "/api/v1/users",
		map[string]any{"email": "outsider@elsewhere.test", "name": "Outsider"}, token)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "elsewhere.test") {
		t.Fatalf("the message does not say which domain was refused: %s", rr.Body.String())
	}
}

// TestSuccessfulLoginsAreNotRationed covers who the login ceiling is for.
//
// The limiter is keyed on client address, and behind a company's egress
// address or an office NAT that is one key for everybody. Charging it for
// successful sign-ins therefore rations *logging in*: twenty colleagues
// arriving on a Monday would spend an allowance sized to stop one attacker
// guessing, and the people shut out would be the ones with the right password.
//
// Twenty is the configured limit, so thirty deliberately goes past it.
func TestSuccessfulLoginsAreNotRationed(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	env.CreateUser("busy@test.com", "Busy", false)

	for i := range 30 {
		rr := env.Request(http.MethodPost, "/api/v1/auth/login",
			map[string]any{"email": "busy@test.com", "password": "password123"}, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("sign-in %d of 30 was refused: %d %s", i+1, rr.Code, rr.Body.String())
		}
	}
}

// TestFailedLoginsAreRationed is the other half: the ceiling still exists.
func TestFailedLoginsAreRationed(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	env.CreateUser("target@test.com", "Target", false)

	throttled := false
	for range 40 {
		rr := env.Request(http.MethodPost, "/api/v1/auth/login",
			map[string]any{"email": "target@test.com", "password": "wrong-guess"}, "")
		if rr.Code == http.StatusTooManyRequests {
			throttled = true
			break
		}
	}
	if !throttled {
		t.Fatal("guessing was never throttled — the ceiling is not applied to failures")
	}

	// And the real password is refused too while the window holds: the limit is
	// on the address, not on the guess. That is the cost of keying on an
	// address, and it is bounded by the window rather than by anything an
	// attacker controls.
	rr := env.Request(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "target@test.com", "password": "password123"}, "")
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("expected the window to still be closed, got %d", rr.Code)
	}
}

// TestDeletingAndRedeemingInviteDoNotDeadlock exercises the shared lock order.
// Both paths must lock the account before either one changes an invite row.
func TestDeletingAndRedeemingInviteDoNotDeadlock(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	for i := range 16 {
		user := env.CreateUser(
			fmt.Sprintf("delete-redeem-%d@test.com", i),
			"Delete Redeem",
			false,
		)
		_, token, err := env.UserRepo.CreateInvite(
			ctx,
			user.ID,
			nil,
			time.Hour,
			repository.PurposeInvite,
			nil,
		)
		if err != nil {
			t.Fatalf("iteration %d: failed to create invite: %v", i, err)
		}

		start := make(chan struct{})
		results := make(chan error, 2)
		go func() {
			<-start
			results <- env.UserRepo.Delete(ctx, user.ID, model.RequestFacts{}, nil)
		}()
		go func() {
			<-start
			_, _, err := env.UserRepo.RedeemInvite(ctx, token, "replacement-hash", nil)
			if errors.Is(err, repository.ErrInviteNotRedeemable) {
				err = nil
			}
			results <- err
		}()
		close(start)

		for range 2 {
			if err := <-results; err != nil {
				t.Fatalf("iteration %d: concurrent delete/redemption failed: %v", i, err)
			}
		}
	}
}

func TestDeletedAccountMutationsReturnNotFound(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	user := env.CreateUser("deleted-mutation@test.com", "Deleted Mutation", false)
	if err := env.UserRepo.Delete(ctx, user.ID, model.RequestFacts{}, nil); err != nil {
		t.Fatalf("failed to delete account: %v", err)
	}

	if err := env.UserRepo.SetPassword(ctx, user.ID, "replacement-hash"); !errors.Is(err, repository.ErrUserNotFound) {
		t.Fatalf("SetPassword error = %v, want ErrUserNotFound", err)
	}

	user.Name = "Should Not Persist"
	if err := env.UserRepo.Update(ctx, user, repository.UserQuotaChanges{}); !errors.Is(err, repository.ErrUserNotFound) {
		t.Fatalf("Update error = %v, want ErrUserNotFound", err)
	}
}

// TestEmailAllowlistAppliesToEveryCreationPath is the chokepoint test.
//
// The rule lives on the repository rather than in a handler because four paths
// create accounts, and a rule enforced in one handler is a rule that holds on
// one path out of four.
func TestEmailAllowlistAppliesToEveryCreationPath(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	settings := env.Settings.Get()
	settings.AllowedEmailDomains = []string{"allowed.test"}
	if err := env.Settings.Save(ctx, settings, env.CreateUser("root@allowed.test", "Root", true).ID, nil); err != nil {
		t.Fatalf("could not set the allowlist: %v", err)
	}

	t.Run("the repository refuses an outside domain", func(t *testing.T) {
		err := env.UserRepo.Create(ctx, &model.User{
			Email: "outsider@elsewhere.test", Name: "Outsider",
		}, nil)
		if err == nil {
			t.Fatal("an address outside the allowlist was accepted")
		}
	})

	t.Run("it accepts one inside", func(t *testing.T) {
		if err := env.UserRepo.Create(ctx, &model.User{
			Email: "insider@allowed.test", Name: "Insider",
		}, nil); err != nil {
			t.Fatalf("an allowed address was refused: %v", err)
		}
	})

	t.Run("service accounts are constrained, not exempt", func(t *testing.T) {
		// Not on the human allowlist...
		if _, err := env.UserRepo.CreateServiceAccount(ctx, "bot", "bot@allowed.test", nil); err == nil {
			t.Error("a service account was allowed a real person's domain — that is a shadow account waiting for OIDC")
		}
		// ...but the synthetic domain is fine.
		if _, err := env.UserRepo.CreateServiceAccount(ctx, "bot",
			"bot-"+repository.NewUUID().String()+"@"+repository.ServiceAccountDomain, nil); err != nil {
			t.Errorf("a synthetic service-account address was refused: %v", err)
		}
	})

	t.Run("bootstrap bypasses it, so a bad setting cannot lock everyone out", func(t *testing.T) {
		if err := env.UserRepo.CreateBootstrap(ctx, &model.User{
			Email: "rescue@elsewhere.test", Name: "Rescue",
		}); err != nil {
			t.Errorf("the command-line bootstrap was blocked by the allowlist: %v", err)
		}
	})
}

// TestPasswordResetRevealsNothing is the whole point of the reset endpoint's
// shape.
//
// A company's addresses are guessable — first.last@company.com — so an
// endpoint that answers differently for an address with an account is a way to
// enumerate who works there and who to phish. The answer has to be identical
// for a real account, a stranger, a service account, and an invited person who
// never redeemed.
func TestPasswordResetRevealsNothing(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	env.CreateUser("real@test.com", "Real Person", false)

	invited := env.CreateUser("invited@test.com", "Never Redeemed", false)
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE users SET password_hash = '' WHERE id = $1`, invited.ID); err != nil {
		t.Fatalf("could not blank the password: %v", err)
	}

	var first string
	for _, email := range []string{
		"real@test.com",
		"nobody-at-all@test.com",
		"invited@test.com",
		"not even an address",
	} {
		rr := env.Request(http.MethodPost, "/api/v1/auth/password-reset/request",
			map[string]any{"email": email}, "")

		if rr.Code != http.StatusAccepted {
			t.Fatalf("%s answered %d; every address must get the same status", email, rr.Code)
		}
		body := rr.Body.String()
		if first == "" {
			first = body
			continue
		}
		if body != first {
			t.Errorf("%s got a different body:\n got: %s\nwant: %s", email, body, first)
		}
	}
}

// TestInviteLinkPutsTheTokenInAFragment pins where the token travels.
//
// Everything after the # stays in the browser: it is never sent to the server,
// so it cannot land in an access log, a proxy, or the Referer header of the
// next page. A query string would have put a working credential into
// Cloudflare's logs.
func TestInviteLinkPutsTheTokenInAFragment(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	token := env.GetToken(admin)

	rr := env.Request(http.MethodPost, "/api/v1/users",
		map[string]any{"email": "newjoiner@test.com", "name": "New Joiner"}, token)
	env.AssertStatus(rr, http.StatusCreated)

	data := env.ParseResponse(rr)["data"].(map[string]interface{})
	url, _ := data["invite_url"].(string)
	raw, _ := data["invite_token"].(string)

	if url == "" || raw == "" {
		t.Fatalf("expected both a token and a link, got %v", data)
	}

	hash := strings.Index(url, "#")
	if hash < 0 {
		t.Fatalf("the invite link has no fragment: %s", url)
	}
	if strings.Contains(url[:hash], raw) {
		t.Errorf("the token is in the part of the URL that reaches the server: %s", url)
	}
	if url[hash+1:] != raw {
		t.Errorf("fragment = %q, want the token", url[hash+1:])
	}
	if strings.Contains(url, "?") {
		t.Errorf("the link uses a query string, which is logged: %s", url)
	}
}

func TestDeactivatedAccountCannotRedeemOrReissueTokens(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("token-admin@example.test", "Admin", true)
	user := env.CreateUser("token-user@example.test", "User", false)
	adminToken := env.GetToken(admin)
	path := "/api/v1/users/" + user.ID.String()
	for _, purpose := range []repository.TokenPurpose{repository.PurposeInvite, repository.PurposePasswordReset} {
		t.Run(string(purpose), func(t *testing.T) {
			ctx := t.Context()
			_, token, err := env.UserRepo.CreateInvite(ctx, user.ID, &admin.ID, time.Hour, purpose, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res := env.Request(http.MethodPut, path+"/activation", map[string]bool{"active": false}, adminToken); res.Code != http.StatusOK {
				t.Fatalf("deactivating the account returned %d", res.Code)
			}

			res := env.Request(http.MethodPost, "/api/v1/auth/invite/redeem",
				map[string]string{"token": token, "password": "replacement password"}, "")
			if cookies := res.Result().Cookies(); res.Code != http.StatusBadRequest || len(cookies) != 0 {
				t.Errorf("redemption returned status %d and %d cookies, want 400 and no cookies", res.Code, len(cookies))
			}
			if _, _, err := env.UserRepo.RedeemInvite(ctx, token, user.PasswordHash, nil); !errors.Is(err, repository.ErrInviteNotRedeemable) {
				t.Errorf("redeeming directly in the repository: got %v, want ErrInviteNotRedeemable", err)
			}
			var unchanged bool
			if err := env.DB.Pool.QueryRow(ctx, `
				SELECT u.password_hash = $2 AND NOT EXISTS (SELECT 1 FROM refresh_tokens WHERE user_id = u.id)
				FROM users u WHERE u.id = $1`, user.ID, user.PasswordHash).Scan(&unchanged); err != nil || !unchanged {
				t.Errorf("password or sessions changed after denied redemption: %v", err)
			}
			if res := env.Request(http.MethodPost, path+"/invite", nil, adminToken); res.Code != http.StatusConflict {
				t.Errorf("admin re-invite returned %d, want 409", res.Code)
			}
			if res := env.Request(http.MethodPut, path+"/activation", map[string]bool{"active": true}, adminToken); res.Code != http.StatusOK {
				t.Fatalf("reactivating the account returned %d", res.Code)
			}
			if ok, err := env.UserRepo.TokenRedeemable(ctx, token); err != nil || !ok {
				t.Errorf("original token was spent while deactivated: redeemable=%t, err=%v", ok, err)
			}
		})
	}
}
