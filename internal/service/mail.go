package service

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/repository"
)

// MailCredentials carries the relay password and nothing else.
//
// The redaction methods below are the only thing between it and a log line;
// see StorageCredentials for the same pattern and the same reasoning.
type MailCredentials struct {
	Password string
}

var (
	_ fmt.Stringer   = MailCredentials{}
	_ fmt.GoStringer = MailCredentials{}
	_ slog.LogValuer = MailCredentials{}
)

func (c MailCredentials) String() string       { return "MailCredentials{redacted}" }
func (c MailCredentials) GoString() string     { return "service.MailCredentials{redacted}" }
func (c MailCredentials) LogValue() slog.Value { return slog.StringValue("redacted") }

// mailAAD binds the sealed password to the relay it was issued for.
//
// Same reasoning as the storage credential binding: an attacker who can edit
// the smtp_config row to point at their own server does not get the password
// mailed to them, because a password sealed against one host does not decrypt
// under another. It fails closed rather than replaying the secret.
//
// Assembled in a fixed order rather than marshalled from a map, because Go
// sorts map keys and the bytes are what already-sealed passwords are bound to.
func mailAAD(c *repository.SMTPConfig) []byte {
	b, _ := json.Marshal([]string{
		"filemonk/smtp/v1",
		c.Host,
		fmt.Sprintf("%d", c.Port),
		c.Username,
		c.FromAddress,
	})
	return b
}

// MailService queues onboarding and self-service mail. Admin-triggered resets
// and SMTP tests wait for the relay to accept the message.
type MailService struct {
	repo   *repository.SMTPRepository
	keys   *EncryptionKeyring
	logger *slog.Logger

	baseURL string

	queue chan mailJob
	wg    sync.WaitGroup
	// undelivered counts queued messages that the relay did not take. Nothing
	// sends them again.
	undelivered atomic.Int64

	// sendMu guards the queue's lifetime. Enqueuing holds it for read and
	// closing holds it for write, so a send can never land on a closed
	// channel — which would panic, and the likeliest caller is the detached
	// goroutine a password reset leaves running past its request.
	sendMu sync.RWMutex
	closed bool

	mu        sync.RWMutex
	expiresAt time.Time
	relay     *repository.SMTPConfig
	// gen counts invalidations. A cache fill that began before an
	// administrator changed the relay must not install what it read: see
	// Relay.
	gen uint64
}

// mailQueueDepth is small on purpose. A backlog here means the relay is down,
// and the useful behaviour then is to drop with a loud log rather than grow a
// queue nobody will drain.
const mailQueueDepth = 64

const smtpTimeout = 15 * time.Second

func NewMailService(repo *repository.SMTPRepository, keys *EncryptionKeyring, baseURL string, logger *slog.Logger) *MailService {
	s := &MailService{
		repo:    repo,
		keys:    keys,
		baseURL: strings.TrimRight(baseURL, "/"),
		logger:  logger.With("component", "mail"),
		queue:   make(chan mailJob, mailQueueDepth),
	}

	s.wg.Add(1)
	go s.run()

	return s
}

// closeGrace bounds shutdown.
//
// The queue holds up to mailQueueDepth messages and the worker sends them one
// at a time with smtpTimeout each, so draining a full queue against a relay
// that has stopped answering is sixteen minutes — long past any graceful
// shutdown, and spent on mail nobody is waiting for. Past this the worker is
// abandoned and the process exits.
const closeGrace = 10 * time.Second

func (s *MailService) Close() {
	s.sendMu.Lock()
	if s.closed {
		s.sendMu.Unlock()
		return
	}
	s.closed = true
	close(s.queue)
	s.sendMu.Unlock()

	drained := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(drained)
	}()

	select {
	case <-drained:
	case <-time.After(closeGrace):
		s.logger.Warn("gave up waiting for the mail queue to drain")
	}
}

func (s *MailService) run() {
	defer s.wg.Done()
	for job := range s.queue {
		metrics.MailQueueDepth.Set(float64(len(s.queue)))
		ctx, cancel := context.WithTimeout(context.Background(), smtpTimeout)
		cfg, err := s.Relay(ctx)
		if err == nil {
			err = job.run(ctx, cfg)
		}
		cancel()
		if err != nil && !errors.Is(err, repository.ErrSMTPNotConfigured) {
			s.undelivered.Add(1)
			s.logger.Error("could not deliver a message", "kind", job.kind, "error", err)
		}
	}
}

// Undelivered returns how many queued messages failed since the server started.
func (s *MailService) Undelivered() int64 { return s.undelivered.Load() }

// Configured reports whether mail can be sent at all. The login page uses this
// to decide whether offering a password reset would be a lie.
func (s *MailService) Configured(ctx context.Context) bool {
	_, err := s.Relay(ctx)
	return err == nil
}

func (s *MailService) Relay(ctx context.Context) (*repository.SMTPConfig, error) {
	now := time.Now()
	s.mu.RLock()
	expiresAt, cached, gen := s.expiresAt, s.relay, s.gen
	s.mu.RUnlock()
	if now.Before(expiresAt) {
		if cached == nil {
			return nil, repository.ErrSMTPNotConfigured
		}
		return cached, nil
	}

	// Read outside the lock: this is a database round trip and holding a lock
	// across it would serialise every send behind it.
	cfg, err := s.repo.Get(ctx)
	if err != nil && !errors.Is(err, repository.ErrSMTPNotConfigured) {
		return nil, err
	}

	s.mu.Lock()
	// But only install it if nothing changed while we were reading. Without
	// this check a read that started before an administrator removed the
	// relay, and finished after, would put the old one back — and it would
	// stay there, because the invalidation that was supposed to remove it has
	// already happened. Every later invitation and reset token would go on
	// travelling through a relay believed to be gone.
	expiresAt = now.Add(runtimeConfigTTL)
	if s.gen == gen && expiresAt.After(s.expiresAt) {
		s.expiresAt, s.relay = expiresAt, cfg
	}
	s.mu.Unlock()
	return cfg, err
}

// SMTPView exposes whether a password exists. It must never expose the password
// itself.
type SMTPView struct {
	Configured         bool   `json:"configured"`
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	FromAddress        string `json:"from_address"`
	FromName           string `json:"from_name"`
	TLSMode            string `json:"tls_mode"`
	PasswordConfigured bool   `json:"password_configured"`
}

func (s *MailService) RelayView(ctx context.Context) (SMTPView, error) {
	cfg, err := s.Relay(ctx)
	if errors.Is(err, repository.ErrSMTPNotConfigured) {
		return SMTPView{Port: 587, TLSMode: repository.TLSStartTLS, FromName: "FileMonk"}, nil
	}
	if err != nil {
		return SMTPView{}, err
	}
	return SMTPView{
		Configured: true, Host: cfg.Host, Port: cfg.Port, Username: cfg.Username,
		FromAddress: cfg.FromAddress, FromName: cfg.FromName, TLSMode: cfg.TLSMode,
		PasswordConfigured: cfg.Password != nil,
	}, nil
}

// RotatePassword re-seals a password under the new key during startup.
func (s *MailService) RotatePassword(ctx context.Context) error {
	if s.keys == nil || s.keys.current == nil || s.keys.previous == nil {
		return nil
	}
	cfg, err := s.repo.Get(ctx)
	if errors.Is(err, repository.ErrSMTPNotConfigured) {
		return nil
	}
	if err != nil {
		return err
	}
	if cfg.Password == nil || cfg.Password.KeyID == s.keys.current.id {
		return nil
	}
	envelope, err := s.RebindPassword(cfg, cfg)
	if err != nil {
		return err
	}
	if err := s.repo.ReplacePasswordEnvelope(ctx, cfg.Password, envelope); err != nil {
		return err
	}
	s.invalidateRelay()
	return nil
}

func (s *MailService) SaveRelay(ctx context.Context, cfg *repository.SMTPConfig, audit repository.AuditEvent[*repository.SMTPConfig]) error {
	if err := s.repo.Save(ctx, cfg, audit); err != nil {
		return err
	}
	s.invalidateRelay()
	return nil
}

func (s *MailService) DeleteRelay(ctx context.Context, audit repository.AuditEvent[struct{}]) error {
	if err := s.repo.Delete(ctx, audit); err != nil {
		return err
	}
	s.invalidateRelay()
	return nil
}

func (s *MailService) invalidateRelay() {
	s.mu.Lock()
	s.expiresAt, s.relay = time.Time{}, nil
	s.gen++
	s.mu.Unlock()
}

func expiryDuration(ttl time.Duration) string {
	for _, unit := range []struct {
		duration time.Duration
		name     string
	}{
		{24 * time.Hour, "day"},
		{time.Hour, "hour"},
		{time.Minute, "minute"},
	} {
		if ttl > 0 && ttl%unit.duration == 0 {
			n := ttl / unit.duration
			if n == 1 {
				return "1 " + unit.name
			}
			return fmt.Sprintf("%d %ss", n, unit.name)
		}
	}
	return ttl.String()
}

// SendTest delivers a message to the administrator who asked for it, and does
// so synchronously so a misconfiguration is discovered here rather than in a
// lost invitation.
func (s *MailService) SendTest(ctx context.Context, to string) error {
	return s.deliver(ctx, "test", func(context.Context) (string, message, error) {
		return to, s.testMessage(), nil
	})
}

func (s *MailService) enqueue(job mailJob) bool {
	s.sendMu.RLock()
	defer s.sendMu.RUnlock()
	if s.closed {
		metrics.MailDropped.WithLabelValues(job.kind, "shutting_down").Inc()
		// Shutting down. A detached reset goroutine can still arrive here.
		return false
	}

	select {
	case s.queue <- job:
		metrics.MailQueueDepth.Set(float64(len(s.queue)))
		return true
	default:
		metrics.MailDropped.WithLabelValues(job.kind, "queue_full").Inc()
		// Full means the relay is not keeping up. Dropping loudly beats
		// blocking a request or growing without bound.
		s.logger.Error("mail queue is full, dropping a message",
			"kind", job.kind)
		return false
	}
}

func (s *MailService) sendWithRelay(ctx context.Context, cfg *repository.SMTPConfig, to string, m message) error {
	base, err := url.Parse(s.baseURL)
	if err != nil || base.Hostname() == "" {
		return errors.New("invalid mail base URL")
	}
	msg, err := buildMessage(cfg.FromName, cfg.FromAddress, to, base.Host, m)
	if err != nil {
		return err
	}

	// An unknown TLS mode can only come from outside the validated write
	// path. Falling through to plain SMTP would expose the relay password and
	// reset tokens.
	switch cfg.TLSMode {
	case repository.TLSImplicit, repository.TLSStartTLS, repository.TLSNone:
	default:
		return fmt.Errorf("relay is configured with an unrecognised TLS mode %q; refusing to send in the clear", cfg.TLSMode)
	}

	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))

	// Dialled with a deadline rather than through smtp.SendMail, which has no
	// timeout at all: a relay that accepts the connection and then says
	// nothing would hold the worker forever.
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("could not reach the relay at %s: %w", addr, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	if cfg.TLSMode == repository.TLSImplicit {
		conn = tls.Client(conn, &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12})
	}

	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("relay handshake failed: %w", err)
	}
	defer func() {
		if err := c.Quit(); err != nil {
			_ = c.Close()
		}
	}()

	if err := c.Hello(greetingName(base.Hostname())); err != nil {
		return fmt.Errorf("relay greeting failed: %w", err)
	}
	if cfg.TLSMode == repository.TLSStartTLS {
		// Certificate verification is on. A relay with a self-signed
		// certificate is a configuration to fix, not to work around silently —
		// the password and every reset token travel over this connection.
		if err := c.StartTLS(&tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("could not start TLS with the relay: %w", err)
		}
	}

	if cfg.Username != "" {
		password, err := s.password(cfg)
		if err != nil {
			return err
		}
		if err := c.Auth(smtp.PlainAuth("", cfg.Username, password, cfg.Host)); err != nil {
			return fmt.Errorf("the relay rejected our credentials: %w", err)
		}
	}

	if err := c.Mail(cfg.FromAddress); err != nil {
		return fmt.Errorf("relay refused the sender: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("relay refused the recipient: %w", err)
	}

	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("relay refused the message: %w", err)
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return fmt.Errorf("could not write the message: %w", err)
	}
	return w.Close()
}

// RFC 5321 wants an address in brackets where a name would go.
func greetingName(host string) string {
	ip := net.ParseIP(host)
	switch {
	case ip == nil:
		return host
	case ip.To4() != nil:
		return "[" + host + "]"
	default:
		return "[IPv6:" + host + "]"
	}
}

func (s *MailService) password(cfg *repository.SMTPConfig) (string, error) {
	if cfg.Password == nil {
		return "", errors.New("the relay wants a username but no password is stored")
	}
	plaintext, err := s.keys.open(cfg.Password, mailAAD(cfg))
	if err != nil {
		return "", fmt.Errorf("smtp password: %w", err)
	}
	return string(plaintext), nil
}

func (s *MailService) Seal(cfg *repository.SMTPConfig, password string) (*repository.SealedSecret, error) {
	return s.keys.seal([]byte(password), mailAAD(cfg))
}

// RebindPassword moves an existing seal to a different sender address without
// exposing the plaintext outside this service. Host, port and username may not
// change: allowing any of those would let somebody point the configuration at
// their own relay and have FileMonk replay a credential issued elsewhere.
//
// The sender remains in the AAD so editing the database out of band still
// invalidates the ciphertext. This is the narrow, audited application path for
// changing it safely.
func (s *MailService) RebindPassword(existing, next *repository.SMTPConfig) (*repository.SealedSecret, error) {
	if existing == nil || existing.Password == nil {
		return nil, errors.New("no stored smtp password to rebind")
	}
	if existing.Host != next.Host || existing.Port != next.Port || existing.Username != next.Username {
		return nil, errors.New("refusing to rebind an smtp password to a different relay identity")
	}

	plaintext, err := s.keys.open(existing.Password, mailAAD(existing))
	if err != nil {
		return nil, fmt.Errorf("open existing smtp password: %w", err)
	}
	return s.keys.seal(plaintext, mailAAD(next))
}

// InviteLink places the token in the fragment so it is available only to the
// browser during navigation to the redemption page.
func (s *MailService) InviteLink(token string) string {
	return s.baseURL + "/invite#" + token
}
