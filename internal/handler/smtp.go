package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// SMTPHandler configures the mail relay. Admin only.
type SMTPHandler struct {
	repo         *repository.SMTPRepository
	users        *repository.UserRepository
	mail         *service.MailService
	auditService *service.AuditService
}

func NewSMTPHandler(repo *repository.SMTPRepository, users *repository.UserRepository, mailService *service.MailService, auditService *service.AuditService) *SMTPHandler {
	return &SMTPHandler{repo: repo, users: users, mail: mailService, auditService: auditService}
}

func (h *SMTPHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.Get)
	r.Put("/", h.Save)
	r.Delete("/", h.Delete)
	r.Get("/recipients", h.TestRecipients)
	r.Post("/test", h.Test)
}

// SMTPView is what an administrator may read back.
//
// There is no password field, and there must never be one. Whether a password
// is stored is the only thing worth saying about it — the same shape
// StorageLocationView uses, for the same reason.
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

// SMTPRequest is an administrator setting the relay up.
type SMTPRequest struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Username    string `json:"username"`
	FromAddress string `json:"from_address"`
	FromName    string `json:"from_name"`
	TLSMode     string `json:"tls_mode"`
	// Password is write-only. Omitted or empty keeps whatever is stored. A
	// sender-only change can be re-sealed internally; changing where the
	// credential is sent still requires re-entering it.
	Password *string `json:"password,omitempty"`
}

func (h *SMTPHandler) Get(w http.ResponseWriter, r *http.Request) {
	cfg, err := h.repo.Get(r.Context())
	if errors.Is(err, repository.ErrSMTPNotConfigured) {
		Success(w, SMTPView{Configured: false, Port: 587, TLSMode: repository.TLSStartTLS, FromName: "FileMonk"})
		return
	}
	if err != nil {
		InternalError(w, "failed to read the mail configuration")
		return
	}

	Success(w, SMTPView{
		Configured:         true,
		Host:               cfg.Host,
		Port:               cfg.Port,
		Username:           cfg.Username,
		FromAddress:        cfg.FromAddress,
		FromName:           cfg.FromName,
		TLSMode:            cfg.TLSMode,
		PasswordConfigured: cfg.Password != nil,
	})
}

func (h *SMTPHandler) Save(w http.ResponseWriter, r *http.Request) {
	actor := middleware.GetUserFromContext(r.Context())

	var req SMTPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	req.Host = strings.TrimSpace(req.Host)
	req.FromAddress = strings.TrimSpace(req.FromAddress)
	req.FromName = strings.TrimSpace(req.FromName)

	switch {
	case req.Host == "":
		BadRequest(w, "host is required")
		return
	case req.Port <= 0 || req.Port > 65535:
		BadRequest(w, "port must be between 1 and 65535")
		return
	case req.FromAddress == "":
		BadRequest(w, "from_address is required")
		return
	}

	if _, err := mail.ParseAddress(req.FromAddress); err != nil {
		BadRequest(w, "from_address is not a valid email address")
		return
	}

	// Rejected here as well as in the message builder. The builder is the
	// guarantee; this is so an administrator finds out while typing rather
	// than through mail that silently never sends.
	if strings.ContainsAny(req.FromName+req.FromAddress+req.Host+req.Username, "\r\n") {
		BadRequest(w, "line breaks are not allowed in any of these fields")
		return
	}

	switch req.TLSMode {
	case repository.TLSStartTLS, repository.TLSImplicit, repository.TLSNone:
	case "":
		req.TLSMode = repository.TLSStartTLS
	default:
		BadRequest(w, "tls_mode must be starttls, implicit or none")
		return
	}
	if req.FromName == "" {
		req.FromName = "FileMonk"
	}

	cfg := &repository.SMTPConfig{
		Host: req.Host, Port: req.Port, Username: req.Username,
		FromAddress: req.FromAddress, FromName: req.FromName, TLSMode: req.TLSMode,
	}
	if actor != nil {
		cfg.UpdatedBy = &actor.ID
	}

	existing, err := h.repo.Get(r.Context())
	hasExisting := err == nil

	switch {
	case req.Password != nil && *req.Password != "":
		sealed, err := h.mail.Seal(cfg, *req.Password)
		if err != nil {
			BadRequest(w, err.Error())
			return
		}
		cfg.Password = sealed

	case hasExisting && existing.Password != nil:
		// Never replay a credential to a changed relay identity. A sender-only
		// change is different: the connection and authentication target stay
		// put, so decrypt and re-seal entirely inside the mail service.
		if existing.Host != cfg.Host || existing.Port != cfg.Port || existing.Username != cfg.Username {
			BadRequest(w, "the stored password is tied to the previous host, port and username; re-enter it to change any of them")
			return
		}
		if existing.FromAddress != cfg.FromAddress {
			rebound, err := h.mail.RebindPassword(existing, cfg)
			if err != nil {
				BadRequest(w, "the stored password could not be re-sealed for this sender; re-enter it")
				return
			}
			cfg.Password = rebound
		} else {
			cfg.Password = existing.Password
		}
	}

	// A username with nothing to authenticate with is a relay this instance
	// cannot use. Saving it anyway makes Configured true, which puts "forgot
	// password?" on the sign-in page and turns every invitation into a
	// delivery that fails on the worker, out of sight of whoever triggered it.
	if cfg.Username != "" && cfg.Password == nil {
		BadRequest(w, "a username needs a password; leave the username empty for a relay that does not authenticate")
		return
	}

	if err := h.repo.Save(r.Context(), cfg); err != nil {
		InternalError(w, "failed to save the mail configuration")
		return
	}
	h.mail.Invalidate()

	h.auditService.LogWithRequest(r, &service.AuditEntry{
		UserID:       actorID(actor),
		Action:       "settings.smtp.update",
		ResourceType: "smtp",
		// Never the password, and never a field that could hold it.
		Metadata: model.JSONB{"host": cfg.Host, "port": cfg.Port, "from": cfg.FromAddress},
	})

	h.Get(w, r)
}

func (h *SMTPHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if err := h.repo.Delete(r.Context()); err != nil {
		InternalError(w, "failed to remove the mail configuration")
		return
	}
	h.mail.Invalidate()

	actor := middleware.GetUserFromContext(r.Context())
	h.auditService.LogWithRequest(r, &service.AuditEntry{
		UserID:       actorID(actor),
		Action:       "settings.smtp.delete",
		ResourceType: "smtp",
	})

	NoContent(w)
}

// TestRecipient is one address a test message may be sent to.
type TestRecipient struct {
	Email string `json:"email"`
	Name  string `json:"name"`
	Self  bool   `json:"self"`
}

// TestRecipients lists who a test message may go to: administrators, and
// nobody else.
//
// It exists so the dropdown is populated from the same query that enforces the
// choice. A list built from /users and filtered in the browser would be a
// second definition of "eligible", and the two would eventually disagree —
// which is how a client-side restriction becomes no restriction.
func (h *SMTPHandler) TestRecipients(w http.ResponseWriter, r *http.Request) {
	actor := middleware.GetUserFromContext(r.Context())

	admins, err := h.users.MailableAdmins(r.Context())
	if err != nil {
		InternalError(w, "failed to list administrators")
		return
	}

	out := make([]TestRecipient, 0, len(admins))
	for _, a := range admins {
		out = append(out, TestRecipient{
			Email: a.Email,
			Name:  a.Name,
			Self:  actor != nil && a.ID == actor.ID,
		})
	}
	Success(w, out)
}

// TestRequest names who the test message should go to. Empty means the caller.
type TestRequest struct {
	To string `json:"to"`
}

// Test sends a message to an administrator, and to nobody else.
//
// Synchronously, unlike every other send, so a misconfiguration surfaces here
// rather than in an invitation that quietly never arrives.
//
// The recipient is checked against MailableAdmins rather than trusted from the
// request. Without that this endpoint is a way for one administrator to send
// instance-branded mail to any address they can type — a phish with the right
// envelope — and the dropdown in the UI would be the only thing standing in the
// way, which is to say nothing at all.
func (h *SMTPHandler) Test(w http.ResponseWriter, r *http.Request) {
	actor := middleware.GetUserFromContext(r.Context())
	if actor == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	// A body is optional: with none, the test goes to the caller.
	var req TestRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	to := strings.ToLower(strings.TrimSpace(req.To))
	if to == "" {
		to = actor.Email
	}

	admins, err := h.users.MailableAdmins(r.Context())
	if err != nil {
		InternalError(w, "failed to check the recipient")
		return
	}
	allowed := false
	for _, a := range admins {
		if strings.EqualFold(a.Email, to) {
			allowed = true
			break
		}
	}
	if !allowed {
		BadRequest(w, "a test message may only be sent to an administrator of this instance")
		return
	}

	// Recorded before the attempt, so a relay that accepts mail and then
	// discovers it cannot deliver still leaves a trace of who asked and where
	// it was pointed.
	h.auditService.LogWithRequest(r, &service.AuditEntry{
		UserID:       actorID(actor),
		Action:       "settings.smtp.test",
		ResourceType: "smtp",
		Metadata:     model.JSONB{"to": to},
	})

	if err := h.mail.SendTest(r.Context(), to); err != nil {
		// The reason is useful here — it is an administrator debugging their
		// own relay, not an anonymous caller.
		BadRequest(w, "could not send: "+err.Error())
		return
	}

	Success(w, map[string]string{"message": "Sent to " + to})
}

func actorID(u *model.User) *uuid.UUID {
	if u == nil {
		return nil
	}
	return &u.ID
}
