package web

import (
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/oauth"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// maxConsentProjects bounds the list on the approval page.
const maxConsentProjects = 500

type authorizeView struct {
	View
	App      *oauth.Client
	Redirect string
	Loopback bool
	Write    bool
	Projects []model.Project
	// Action is this request, so that the answer goes through the same checks.
	Action string
	Error  string
}

type authorizeDoneView struct {
	View
	Heading string
	Detail  string
	App     string
	// Return goes back to the app.
	Return string
}

// AuthorizePage asks the person whether an app may use their files.
func (s *Server) AuthorizePage(w http.ResponseWriter, r *http.Request) {
	if req := s.authorizeRequest(w, r); req != nil {
		s.askConsent(w, r, req, http.StatusOK, "")
	}
}

// authorizeRequest answers the request itself and returns nil if it is not
// valid. It never redirects then: anyone can make a link with a mistake in it,
// and the app's address must not be somewhere FileMonk sends people unasked.
func (s *Server) authorizeRequest(w http.ResponseWriter, r *http.Request) *oauth.Request {
	user := middleware.User(r.Context())
	if !s.deps.AppRequests.Allow(user.ID.String()) {
		s.errorPage(w, r, http.StatusTooManyRequests, "Too many attempts", "Wait a few minutes, then connect the app again.")
		return nil
	}
	base := s.deps.BaseURLs.For(r)
	req, err := s.deps.AppClients.ParseRequest(r.Context(), base, base+middleware.MCPPath, r.URL.Query())
	var refusal *oauth.Error
	switch {
	case err == nil:
		return req
	case req != nil && errors.As(err, &refusal):
		s.authorizeDone(w, r, http.StatusBadRequest, authorizeDoneView{
			Heading: "This app cannot be connected", Detail: "Its request was not valid: " + refusal.Description + ".",
			App: req.Client.Name, Return: req.Refusal(refusal),
		})
	case errors.Is(err, oauth.ErrClient):
		s.errorPage(w, r, http.StatusBadRequest, "This app cannot be connected", "FileMonk refused it: "+oauth.Reason(err)+".")
	default:
		s.handleError(w, r, err)
	}
	return nil
}

func (s *Server) askConsent(w http.ResponseWriter, r *http.Request, req *oauth.Request, status int, message string) {
	user := middleware.User(r.Context())
	// An agent has no administrator rights, so list what it could open.
	principal := authorization.PrincipalFromUser(user)
	principal.IsInstanceAdmin = false
	projects, _, err := authorization.ListAccessibleProjects(r.Context(), s.deps.ProjectRepo, principal, maxConsentProjects, 0)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	data := authorizeView{
		View: View{Title: "Connect " + req.Client.Name, User: user},
		App:  req.Client, Redirect: oauth.Host(req.RedirectURI), Loopback: oauth.IsLoopback(req.RedirectURI),
		Write: req.Write, Projects: derefAll(projects), Action: "/oauth/authorize?" + r.URL.RawQuery, Error: message,
	}
	if err := s.renderer.HTML(w, status, "page-authorize", data); err != nil {
		s.handleError(w, r, err)
	}
}

// AuthorizeSubmit records the person's answer and takes them back to the app.
func (s *Server) AuthorizeSubmit(w http.ResponseWriter, r *http.Request) {
	req := s.authorizeRequest(w, r)
	if req == nil {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "Bad request", "The form could not be read.")
		return
	}
	if r.PostForm.Get("decision") != "allow" {
		s.returnToApp(w, r, authorizeDoneView{
			Heading: "Not connected", Detail: req.Client.Name + " did not get access.",
			App: req.Client.Name, Return: req.Refusal(oauth.ErrDenied),
		})
		return
	}

	// The app describes itself again for this request, and may have changed.
	if r.PostForm.Get("app") != req.Client.Name {
		s.askConsent(w, r, req, http.StatusConflict, "The app changed its name. Check it again.")
		return
	}

	user := middleware.User(r.Context())
	app := model.ConnectedApp{UserID: user.ID, ClientID: req.Client.ID, Name: req.Client.Name, ReadOnly: true}
	switch r.PostForm.Get("access") {
	case "read":
	case "write":
		if !req.Write {
			s.askConsent(w, r, req, http.StatusBadRequest, "This app asked only to read files.")
			return
		}
		app.ReadOnly = false
	default:
		s.askConsent(w, r, req, http.StatusBadRequest, "Choose what the app may do.")
		return
	}
	if raw := r.PostForm.Get("project"); raw != "all" {
		id, err := s.consentProject(r, user, raw)
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		if id == nil {
			s.askConsent(w, r, req, http.StatusBadRequest, "Choose a project you can open.")
			return
		}
		app.ProjectID = id
	}

	facts := middleware.RequestFacts(r.Context())
	code, err := s.deps.AppRepo.Connect(r.Context(), app, user.PasswordVersion, req.RedirectURI, req.Challenge, func(app *model.ConnectedApp) *model.AuditLog {
		metadata := app.AuditMetadata(user.Name)
		metadata["redirect_uri"] = req.RedirectURI
		return service.NewAuditLog(facts, service.AuditEntry{
			Action: model.AuditAppConnect, ResourceType: "app", ResourceID: app.ID, Metadata: metadata,
		})
	})
	if errors.Is(err, repository.ErrPasswordChanged) || errors.Is(err, repository.ErrUserNotFound) {
		err = errUnauthorized
	}
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	s.returnToApp(w, r, authorizeDoneView{
		Heading: "Connected", Detail: req.Client.Name + " can now use your files.",
		App: req.Client.Name, Return: req.Grant(code),
	})
}

// consentProject returns nil if the person cannot open the project.
func (s *Server) consentProject(r *http.Request, user *model.User, raw string) (*uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil, nil
	}
	principal := authorization.PrincipalFromUser(user)
	principal.IsInstanceAdmin = false
	err = s.deps.Authorizer.Require(r.Context(), principal, authorization.ActionProjectRead, authorization.ProjectResource(id))
	if authorization.IsDenied(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// returnToApp leaves through a page. The form-action policy also covers the
// redirects that follow a form, so a redirect to the app would be blocked.
func (s *Server) returnToApp(w http.ResponseWriter, r *http.Request, data authorizeDoneView) {
	w.Header().Set("Refresh", "0; url="+data.Return)
	s.authorizeDone(w, r, http.StatusOK, data)
}

func (s *Server) authorizeDone(w http.ResponseWriter, r *http.Request, status int, data authorizeDoneView) {
	// The next address must not learn this one, which holds the app's request.
	w.Header().Set("Referrer-Policy", "no-referrer")
	data.View = View{Title: data.Heading}
	if err := s.renderer.HTML(w, status, "page-authorize-done", data); err != nil {
		s.handleError(w, r, err)
	}
}
