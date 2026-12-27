package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestPasswordResetChargesEveryRequestPerClientIP(t *testing.T) {
	env := testutil.NewTestEnv(t)
	mail := configuredResetMail(t, env)

	synctest.Test(t, func(t *testing.T) {
		var lookups atomic.Int32
		h, closeHandler := newPasswordResetHandler(env, mail, 2, func(context.Context) {
			lookups.Add(1)
		})
		defer closeHandler()

		var firstBody string
		for i, ip := range []string{"192.0.2.1", "192.0.2.1", "192.0.2.1", "192.0.2.2"} {
			body := requestPasswordReset(t, h, ip, i)
			if i == 0 {
				firstBody = body
			} else if body != firstBody {
				t.Fatalf("request %d response changed after throttling", i+1)
			}
		}
		synctest.Wait()
		if got := lookups.Load(); got != 3 {
			t.Fatalf("reset work reached the database %d times, want 3 (two requests from the first IP and one from the second)", got)
		}
	})
}

func TestPasswordResetBoundsConcurrentWorkAndWaitsAtShutdown(t *testing.T) {
	env := testutil.NewTestEnv(t)
	mail := configuredResetMail(t, env)

	synctest.Test(t, func(t *testing.T) {
		var started, finished atomic.Int32
		release := make(chan struct{})
		h, closeHandler := newPasswordResetHandler(env, mail, 0, func(ctx context.Context) {
			started.Add(1)
			select {
			case <-ctx.Done():
			case <-release:
			}
			finished.Add(1)
		})
		defer closeHandler()
		defer close(release)

		for i := range 4 {
			requestPasswordReset(t, h, "192.0.2.1", i)
		}
		synctest.Wait()
		if got := started.Load(); got != 1 {
			t.Fatalf("%d concurrent reset lookups reached the database, want 1", got)
		}
		closeHandler()
		if got := finished.Load(); got != 1 {
			t.Fatalf("shutdown returned after %d reset lookups finished, want 1", got)
		}
		if got := started.Load(); got != 1 {
			t.Fatalf("shutdown started queued work: %d reset lookups, want 1", got)
		}
	})
}

func TestPasswordResetAuditsRequestFacts(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	owner := env.CreateUser("reset-audit@test.com", "Owner", true)

	addr, _ := smtpSink(t)
	host, portString, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.NewSMTPRepository(env.DB).Save(t.Context(), &repository.SMTPConfig{
		Host: host, Port: port, FromAddress: "filemonk@example.test", TLSMode: repository.TLSNone,
	}, nil); err != nil {
		t.Fatal(err)
	}

	const ip, agent = "192.0.2.10", "FileMonk reset test"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/auth/password-reset/request",
		strings.NewReader(fmt.Sprintf(`{"email":%q}`, owner.Email)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", agent)
	req.RemoteAddr = ip + ":1234"
	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)
	cancel()
	if rr.Code != http.StatusAccepted {
		t.Fatalf("reset returned %d, want 202: %s", rr.Code, rr.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		logs, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: "user.password.reset_requested"})
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) > 0 {
			if logs[0].IPAddress != ip || logs[0].UserAgent != agent {
				t.Fatalf("reset audit IP and user agent = %q, %q, want %q, %q", logs[0].IPAddress, logs[0].UserAgent, ip, agent)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("password reset was not audited")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func configuredResetMail(t *testing.T, env *testutil.TestEnv) *service.MailService {
	t.Helper()
	repo := repository.NewSMTPRepository(env.DB)
	mail := service.NewMailService(repo, nil, "http://localhost:8080", slog.New(slog.DiscardHandler))
	t.Cleanup(mail.Close)
	if err := mail.SaveRelay(t.Context(), &repository.SMTPConfig{
		Host: "relay.example.test", Port: 25, FromAddress: "filemonk@example.test", TLSMode: repository.TLSNone,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mail.Relay(t.Context()); err != nil {
		t.Fatal(err)
	}
	return mail
}

func newPasswordResetHandler(env *testutil.TestEnv, mail *service.MailService, reqLimit int, onLookup func(context.Context)) (*handler.AuthHandler, func()) {
	// Intercept the account lookup so each admitted reset reaches the probe.
	// No matching account means there is no socket I/O inside synctest.
	db := &repository.DB{Pool: env.DB.Pool, Queries: sqlc.New(queryRowHook{
		DBTX: env.DB.Pool,
		queryRow: func(ctx context.Context, sql string, args ...any) pgx.Row {
			if strings.HasPrefix(sql, "-- name: GetActiveUserByEmail ") {
				onLookup(ctx)
				return noResetAccountRow{}
			}
			return env.DB.Pool.QueryRow(ctx, sql, args...)
		},
	})}
	logger := slog.New(slog.DiscardHandler)
	login := service.PasswordLogin{Users: env.UserRepo, Tokens: env.TokenRepo, JWT: env.JWTManager, Attempts: ratelimit.New(10, time.Minute)}
	h := handler.NewAuthHandler(nil, service.OIDCLogin{}, env.JWTManager, repository.NewUserRepository(db, nil), env.TokenRepo, env.AuditService, httpx.NewBaseURLs("http://localhost:8080"),
		login, ratelimit.New(reqLimit, time.Minute), ratelimit.New(3, time.Minute), mail, logger)
	return h, h.Close
}

type noResetAccountRow struct{}

func (noResetAccountRow) Scan(...any) error { return pgx.ErrNoRows }

func requestPasswordReset(t *testing.T, h *handler.AuthHandler, ip string, n int) string {
	t.Helper()
	body := strings.NewReader(fmt.Sprintf(`{"email":"reset-%d@test.com"}`, n))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password-reset/request", body)
	req.RemoteAddr = ip + ":1234"
	rr := httptest.NewRecorder()
	middleware.RequestInfo(http.HandlerFunc(h.RequestPasswordReset)).ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("request %d returned %d, want 202", n+1, rr.Code)
	}
	return rr.Body.String()
}

func TestPasswordResetSkipsDeactivatedAccountsBeforeCooldown(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) {
		cfg.RateLimit.PasswordResets = 1
	})
	admin := env.CreateUser("reset-admin@example.test", "Admin", true)
	user := env.CreateUser("reset-user@example.test", "User", false)
	adminToken := env.GetToken(admin)
	path := "/api/v1/users/" + user.ID.String() + "/activation"
	setActive := func(active bool) {
		t.Helper()
		res := env.Request(http.MethodPut, path, map[string]bool{"active": active}, adminToken)
		if res.Code != http.StatusOK {
			t.Fatalf("set active=%t: status %d", active, res.Code)
		}
	}

	addr, received := smtpSink(t)
	host, portString, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.NewSMTPRepository(env.DB).Save(t.Context(), &repository.SMTPConfig{
		Host: host, Port: port, FromAddress: "filemonk@example.test", TLSMode: repository.TLSNone,
	}, nil); err != nil {
		t.Fatal(err)
	}

	request := func(email string) string {
		t.Helper()
		res := env.Request(http.MethodPost, "/api/v1/auth/password-reset/request", map[string]string{"email": email}, "")
		if res.Code != http.StatusAccepted {
			t.Fatalf("password reset request returned %d, want 202", res.Code)
		}
		return res.Body.String()
	}
	tokenCount := func() int {
		t.Helper()
		var count int
		if err := env.DB.Pool.QueryRow(t.Context(), `
			SELECT count(*) FROM user_invites WHERE user_id = $1 AND purpose = 'password_reset'`, user.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	setActive(false)
	if request(user.Email) != request(admin.Email) {
		t.Error("password reset response changed for a deactivated account")
	}
	// The worker handles requests in order. Delivery to the admin proves it
	// finished handling the deactivated user's request.
	select {
	case msg := <-received:
		if !strings.Contains(msg, admin.Email) {
			t.Fatal("the deactivated account received a password reset")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the active control account never received a password reset")
	}
	if count := tokenCount(); count != 0 {
		t.Errorf("deactivated account has %d reset tokens, want 0", count)
	}

	setActive(true)
	request(user.Email)
	deadline := time.Now().Add(5 * time.Second)
	for tokenCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("deactivated request consumed the account's reset cooldown")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
