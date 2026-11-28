package web

import (
	"errors"
	"net/http"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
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

type mailRelayView struct {
	Configured         bool   `json:"configured"`
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	FromAddress        string `json:"from_address"`
	FromName           string `json:"from_name"`
	TLSMode            string `json:"tls_mode"`
	PasswordConfigured bool   `json:"password_configured"`
}

func (s *Server) AdminSettingsMailPage(w http.ResponseWriter, r *http.Request) {
	data := struct {
		View
		Relay      mailRelayView
		Recipients []model.User
		TestTo     string
	}{View: s.page(r, "Mail", "admin.settings.mail")}

	relay, err := s.deps.SMTPRepo.Get(r.Context())
	switch {
	case errors.Is(err, repository.ErrSMTPNotConfigured):
		data.Relay = mailRelayView{Port: 587, TLSMode: repository.TLSStartTLS, FromName: "FileMonk"}
	case err != nil:
		s.handleError(w, r, err)
		return
	default:
		data.Relay = mailRelayView{
			Configured: true, Host: relay.Host, Port: relay.Port, Username: relay.Username,
			FromAddress: relay.FromAddress, FromName: relay.FromName, TLSMode: relay.TLSMode,
			PasswordConfigured: relay.Password != nil,
		}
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
		Sections []config.SystemSection
	}{View: s.page(r, "System", "admin.settings.system"), Sections: s.deps.SystemInfo.Sections})
}
