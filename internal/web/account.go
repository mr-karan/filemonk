package web

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

func (s *Server) AccountPage(w http.ResponseWriter, r *http.Request) {
	page := s.page(r, "Account", "account")
	stats, err := s.deps.UserRepo.StorageStats(r.Context(), []uuid.UUID{page.User.ID})
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	mail := s.deps.Mail != nil && s.deps.Mail.Configured(r.Context())
	var watches []service.WatchedFolder
	if mail {
		watches, err = s.deps.FolderWatches.List(r.Context(), authorization.PrincipalFromUser(page.User))
		if err != nil {
			s.handleError(w, r, err)
			return
		}
	}
	s.render(w, r, "page-account", struct {
		View
		MailConfigured    bool
		WatchedFolders    []service.WatchedFolder
		Storage           repository.UserStorageStats
		MinPasswordLength int
		MaxPasswordLength int
	}{
		View:              page,
		MailConfigured:    mail,
		WatchedFolders:    watches,
		Storage:           stats[page.User.ID],
		MinPasswordLength: auth.MinPasswordLength,
		MaxPasswordLength: auth.MaxPasswordLength,
	})
}
