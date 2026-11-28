package web

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/auth"
)

func (s *Server) AccountPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "page-account", struct {
		View
		MinPasswordLength int
		MaxPasswordLength int
	}{
		View:              s.page(r, "Account", "account"),
		MinPasswordLength: auth.MinPasswordLength,
		MaxPasswordLength: auth.MaxPasswordLength,
	})
}
