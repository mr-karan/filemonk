package e2e

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// newMailFixture builds a MailService pointed at a port nothing is listening
// on, so the worker fails fast and predictably. These tests are about the
// queue's lifetime, not about delivery.
func newMailFixture(t *testing.T, env *testutil.TestEnv) *service.MailService {
	t.Helper()

	repo := repository.NewSMTPRepository(env.DB)
	if err := repo.Save(context.Background(), &repository.SMTPConfig{
		Host: "127.0.0.1", Port: 1, FromAddress: "filemonk@example.test",
		FromName: "FileMonk", TLSMode: repository.TLSNone,
	}, nil); err != nil {
		t.Fatalf("could not save a relay: %v", err)
	}

	keys, err := service.NewEncryptionKeyring("0000000000000000000000000000000000000000000=", "")
	if err != nil {
		t.Fatalf("could not build a keyring: %v", err)
	}

	return service.NewMailService(repo, keys, "https://files.example.test",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// TestMailQueueSurvivesShutdownUnderLoad covers Close racing enqueue.
//
// A password reset answers the caller and then does its work in a detached
// goroutine, so a message can be handed to the queue at any moment — including
// after shutdown has begun. Closing the channel while that is in flight sends
// on a closed channel, which panics the process during the one operation that
// is supposed to be orderly.
//
// Run with -race, this also pins the fields Close and enqueue share.
func TestMailQueueSurvivesShutdownUnderLoad(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	mail := newMailFixture(t, env)

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			mail.SendInvite(context.Background(), "invited@example.test", "token", 7*24*time.Hour)
		})
	}

	// Shutdown arrives in the middle of that.
	mail.Close()
	wg.Wait()

	// Closing twice is what happens when shutdown is triggered from two
	// places; it must not panic either.
	mail.Close()

	// And a message arriving after the door is shut is dropped, not fatal.
	mail.SendInvite(context.Background(), "late@example.test",
		"token", 7*24*time.Hour)
}

// TestUnknownTLSModeRefusesToSend covers the sender failing closed.
//
// The column is constrained and the handler validates, so reaching this state
// means the row was written by something other than this application. The
// wrong response is to treat an unrecognised mode as "no TLS" and put the
// relay password and a reset token on the wire in the clear.
func TestUnknownTLSModeRefusesToSend(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	addr, received := smtpSink(t)
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := env.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// Bypass the constraint inside the transaction to model an invalid relay
	// setting without leaving the test database's schema changed.
	if _, err := tx.Exec(ctx, "ALTER TABLE smtp_config DROP CONSTRAINT IF EXISTS smtp_config_tls_mode_check"); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewSMTPRepository(&repository.DB{Queries: sqlc.New(tx)})
	// Each service reads the relay for itself, because a service caches it.
	mailWithMode := func(mode string) *service.MailService {
		t.Helper()
		if err := sqlc.New(tx).UpsertSMTPConfig(ctx, sqlc.UpsertSMTPConfigParams{
			Host: host, Port: int32(port), FromAddress: "filemonk@example.test", TlsMode: mode,
		}); err != nil {
			t.Fatal(err)
		}
		mail := service.NewMailService(repo, nil, "https://files.example.test", slog.New(slog.DiscardHandler))
		t.Cleanup(func() { mail.Close() })
		return mail
	}
	const recipient = "admin@example.test"
	if err := mailWithMode("unknown-mode").SendTest(ctx, recipient); err == nil {
		t.Fatal("mail was sent using an unknown TLS mode")
	}

	// The same relay must accept the message once its mode is supported.
	if err := mailWithMode(repository.TLSNone).SendTest(ctx, recipient); err != nil {
		t.Fatalf("valid relay could not send after the invalid mode was refused: %v", err)
	}
	select {
	case msg := <-received:
		if !strings.Contains(msg, recipient) {
			t.Errorf("the relay received a message without recipient %s", recipient)
		}
	case <-ctx.Done():
		t.Fatal("the relay did not receive the test message")
	}
}

// smtpSink is a relay that accepts one message and hands back what it received.
// Enough SMTP to be talked to, and nothing more.
func smtpSink(t *testing.T) (addr string, received <-chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("could not listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	out := make(chan string, 8)
	receive := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		say := func(s string) { _, _ = fmt.Fprint(conn, s+"\r\n") }

		say("220 sink ESMTP")
		var body strings.Builder
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(cmd, "EHLO"):
				say("250-sink")
				say("250 8BITMIME")
			case cmd == "DATA":
				say("354 go ahead")
				for {
					l, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimSpace(l) == "." {
						break
					}
					body.WriteString(l)
				}
				out <- body.String()
				say("250 queued")
			case cmd == "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			receive(conn)
		}
	}()

	return ln.Addr().String(), out
}

// TestTestMessageReachesTheRelay covers the send path end to end.
//
// Everything else about mail is tested by how it fails. This is the one that
// asserts a message actually arrives, and that what arrives has the headers
// buildMessage is supposed to put on it — the sender, the recipient and a
// subject, in a message the relay accepted rather than one it hung up on.
func TestTestMessageReachesTheRelay(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	addr, received := smtpSink(t)
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("could not split the sink address: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("could not parse the sink port: %v", err)
	}

	repo := repository.NewSMTPRepository(env.DB)
	// No username, so no authentication, and tls_mode none because the sink
	// speaks plain SMTP — the encrypted paths are covered by the sender
	// refusing an unrecognised mode and by verification having no override.
	if err := repo.Save(context.Background(), &repository.SMTPConfig{
		Host: host, Port: port, FromAddress: "filemonk@example.test",
		FromName: "FileMonk", TLSMode: repository.TLSNone,
	}, nil); err != nil {
		t.Fatalf("could not save a relay: %v", err)
	}

	keys, err := service.NewEncryptionKeyring("0000000000000000000000000000000000000000000=", "")
	if err != nil {
		t.Fatalf("could not build a keyring: %v", err)
	}
	mail := service.NewMailService(repo, keys, "https://files.example.test",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer mail.Close()

	if err := mail.SendTest(context.Background(), "boss@example.test"); err != nil {
		t.Fatalf("the test message did not go out: %v", err)
	}

	select {
	case msg := <-received:
		// Addresses are quoted and bracketed by buildMessage, which is what
		// keeps a display name containing a comma or a colon from being read
		// as more addresses than it is.
		for _, want := range []string{
			`From: "FileMonk" <filemonk@example.test>`,
			"To: <boss@example.test>",
			"Subject: FileMonk test message",
			"MIME-Version: 1.0",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("the delivered message is missing %q:\n%s", want, msg)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing reached the relay")
	}
}

func TestMailClosesConnectionWhenRelayRejectsQuit(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	relayResult := make(chan error, 1)
	go func() {
		relayResult <- func() error {
			conn, err := ln.AcceptTCP()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			reader := bufio.NewReader(conn)
			if _, err := io.WriteString(conn, "220 sink ESMTP\r\n"); err != nil {
				return err
			}
			for _, exchange := range []struct{ command, reply string }{
				{"EHLO files.example.com\r\n", "250 sink\r\n"},
				{"MAIL FROM:", "550 sender refused\r\n"},
				{"QUIT\r\n", "500 quit refused\r\n"},
			} {
				line, err := reader.ReadString('\n')
				if err != nil {
					return err
				}
				if !strings.HasPrefix(line, exchange.command) {
					return fmt.Errorf("received %q, want command %q", line, exchange.command)
				}
				if _, err := io.WriteString(conn, exchange.reply); err != nil {
					return err
				}
			}
			if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				return err
			}
			if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
				return fmt.Errorf("client did not close after rejected QUIT (read error: %v)", err) //nolint:errorlint // err is nil when the client sent more data
			}
			return nil
		}()
	}()

	repo := repository.NewSMTPRepository(env.DB)
	addr := ln.Addr().(*net.TCPAddr)
	if err := repo.Save(t.Context(), &repository.SMTPConfig{
		Host: addr.IP.String(), Port: addr.Port, FromAddress: "filemonk@example.test",
		TLSMode: repository.TLSNone,
	}, nil); err != nil {
		t.Fatalf("save relay config: %v", err)
	}
	mail := service.NewMailService(repo, nil, "https://files.example.com:8443", slog.New(slog.DiscardHandler))
	defer mail.Close()

	var smtpErr *textproto.Error
	if err := mail.SendTest(t.Context(), "boss@example.test"); !errors.As(err, &smtpErr) || smtpErr.Code != 550 {
		t.Fatalf("SendTest error = %v, want sender refusal", err)
	}
	if err := <-relayResult; err != nil {
		t.Fatal(err)
	}
}

// TestTestMessageGoesToAdminsOnly covers who a test message may be sent to.
//
// The UI offers a dropdown, and a dropdown is a suggestion. Without the check
// behind it this endpoint sends instance-branded mail, from the instance's own
// relay and sender address, to any address an administrator can type — a phish
// with a real envelope, and a way to use the relay's reputation.
//
// The list the dropdown is built from and the list the check consults are the
// same query, so the two cannot drift.
func TestTestMessageGoesToAdminsOnly(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("boss@test.com", "Boss", true)
	env.CreateUser("staff@test.com", "Staff", false)
	token := env.GetToken(admin)

	// Only the administrator is offered.
	rr := env.Request(http.MethodGet, "/api/v1/admin/settings/smtp/recipients", nil, token)
	env.AssertStatus(rr, http.StatusOK)
	body := rr.Body.String()
	if !strings.Contains(body, "boss@test.com") {
		t.Errorf("the administrator is not offered as a recipient: %s", body)
	}
	if strings.Contains(body, "staff@test.com") {
		t.Errorf("a non-administrator is offered as a recipient: %s", body)
	}

	// And naming somebody else is refused, whatever the dropdown showed.
	for _, to := range []string{"staff@test.com", "outsider@elsewhere.test"} {
		rr := env.Request(http.MethodPost, "/api/v1/admin/settings/smtp/test",
			map[string]any{"to": to}, token)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("a test message to %s was not refused: %d %s", to, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "administrator") {
			t.Errorf("refused %s for the wrong reason: %s", to, rr.Body.String())
		}
	}
}
