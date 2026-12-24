package web

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/repository"
)

func (s *Server) AccountPage(w http.ResponseWriter, r *http.Request) {
	page := s.page(r, "Account", "account")
	stats, err := s.deps.UserRepo.StorageStats(r.Context(), []uuid.UUID{page.User.ID})
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	s.render(w, r, "page-account", struct {
		View
		MailConfigured    bool
		Storage           repository.UserStorageStats
		MinPasswordLength int
		MaxPasswordLength int
	}{
		View:              page,
		MailConfigured:    s.deps.Mail != nil && s.deps.Mail.Configured(r.Context()),
		Storage:           stats[page.User.ID],
		MinPasswordLength: auth.MinPasswordLength,
		MaxPasswordLength: auth.MaxPasswordLength,
	})
}
