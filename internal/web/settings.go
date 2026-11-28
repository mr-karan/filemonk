package web

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

func (s *Server) AdminSettingsStoragePage(w http.ResponseWriter, r *http.Request) {
	locations, err := s.deps.StorageConfig.List(r.Context())
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	s.render(w, r, "page-settings-storage", struct {
		View
		Locations []service.StorageLocationView
	}{View: s.page(r, "Storage", "admin.settings.storage"), Locations: locations})
}

func (s *Server) AdminSettingsMailPage(w http.ResponseWriter, r *http.Request) {
	data := struct {
		View
		Relay      service.SMTPView
		Recipients []model.User
		TestTo     string
	}{View: s.page(r, "Mail", "admin.settings.mail")}

	relay, err := s.deps.Mail.RelayView(r.Context())
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	data.Relay = relay
	if relay.Configured {
		admins, err := s.deps.UserRepo.MailableAdmins(r.Context())
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		data.Recipients = derefAll(admins)
		if len(data.Recipients) > 0 {
			data.TestTo = data.Recipients[0].Email
			for _, admin := range data.Recipients {
				if admin.ID == data.User.ID {
					data.TestTo = admin.Email
					break
				}
			}
		}
	}

	s.render(w, r, "page-settings-mail", data)
}

func (s *Server) AdminSettingsSystemPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "page-settings-system", struct {
		View
		Sections []service.SystemSection
	}{View: s.page(r, "System", "admin.settings.system"), Sections: s.deps.SystemInfo.Sections})
}
