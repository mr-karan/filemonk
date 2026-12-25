package web

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

type publicShareView struct {
	View
	Viewer  listing.Viewer
	Entries []listing.Entry
	Page    pageNav
	Public  shareDetailsView
}

type shareDetailsView struct {
	Name          string
	File          *model.File
	IsFolder      bool
	NeedsPassword bool
	AllowUpload   bool
	ExpiresAt     *time.Time
	DownloadsLeft *int
}

// SharePage withholds resource details until the password check passes.
func (s *Server) SharePage(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	share, err := service.ResolvePublicShareLink(r.Context(), s.deps.LinkRepo.GetByToken, s.deps.Settings.Get(), token, service.ShareLinkInfo)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if share == nil {
		s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
			"This share link doesn't exist, has expired, or has been revoked.")
		return
	}

	public := shareDetails(share)
	public.NeedsPassword = share.HasPassword
	data := publicShareView{
		View:   View{Title: "Shared file"},
		Viewer: listing.Viewer{Surface: listing.Public, Token: token},
	}

	if !public.NeedsPassword {
		actor := files.Actor{Access: files.LinkAccess, Link: share}
		if public.IsFolder {
			folder, err := s.deps.Tree.GetProjectFolder(r.Context(), share.ResourceID, share.ProjectID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			if folder == nil {
				s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
					"The folder behind this link no longer exists.")
				return
			}
			public.Name = folder.Name
			if !public.AllowUpload {
				project, err := s.deps.ProjectRepo.GetByID(r.Context(), share.ProjectID)
				if err != nil {
					s.handleError(w, r, err)
					return
				}
				if project == nil {
					s.handleError(w, r, errNotFound)
					return
				}
				contents, err := s.deps.Files.ReadFolder(r.Context(), actor, project, folder, true)
				if err != nil {
					s.handleError(w, r, err)
					return
				}
				data.Entries, data.Page = folderPage(r, contents.Entries(data.Viewer, true))
			}
		} else {
			result, err := s.deps.Tree.GetFileWithProject(r.Context(), share.ResourceID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			if result == nil {
				s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
					"The file behind this link no longer exists.")
				return
			}
			if err := s.deps.Files.ReadFile(r.Context(), actor, result.Project, result.File.ID); err != nil {
				s.handleError(w, r, err)
				return
			}
			public.Name, public.File = result.File.Name, result.File
		}
		data.Title = public.Name
	}

	data.Public = public
	s.render(w, r, "page-share", data)
}

// RenderPublicContents renders the same markup for the initial page and for
// client-side navigation after the contents endpoint authorizes the request.
func (s *Server) RenderPublicContents(w http.ResponseWriter, r *http.Request, share *model.ShareLink, name string, contents listing.Contents, file *model.File) error {
	public := shareDetails(share)
	public.Name, public.File = name, file
	view := publicShareView{
		Viewer: listing.Viewer{Surface: listing.Public, Token: share.Token},
		Public: public,
	}
	view.Entries, view.Page = folderPage(r, contents.Entries(view.Viewer, true))
	view.Page.InPlace = true
	return s.renderer.HTML(w, http.StatusOK, "public-contents", view)
}

func shareDetails(share *model.ShareLink) shareDetailsView {
	view := shareDetailsView{
		IsFolder:    share.ResourceType == model.ResourceTypeFolder,
		AllowUpload: share.AllowUpload,
		ExpiresAt:   share.ExpiresAt,
	}
	if share.MaxDownloads != nil {
		left := *share.MaxDownloads - share.DownloadCount
		view.DownloadsLeft = &left
	}
	return view
}
