package web

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

type publicShareView struct {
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
	data := folderView{
		ProjectView: ProjectView{View: s.page(r, "Shared file", "")},
		Viewer:      listing.Viewer{Surface: listing.Public, Token: token},
		Public:      &public,
	}

	if !public.NeedsPassword {
		if public.IsFolder {
			folder, err := s.deps.Tree.GetFolder(r.Context(), share.ResourceID)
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
				contents, err := listing.Read(r.Context(), s.deps.Tree, folder)
				if err != nil {
					s.handleError(w, r, err)
					return
				}
				data.Entries = contents.Entries(data.Viewer, true)
			}
		} else {
			file, err := s.deps.Tree.GetFile(r.Context(), share.ResourceID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			if file == nil {
				s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
					"The file behind this link no longer exists.")
				return
			}
			public.Name, public.File = file.Name, file
		}
		data.Title = public.Name
	}

	s.render(w, r, "page-folder", data)
}

// RenderPublicContents renders the same markup for the initial page and for
// client-side navigation after the contents endpoint authorizes the request.
func (s *Server) RenderPublicContents(w http.ResponseWriter, share *model.ShareLink, name string, contents listing.Contents, file *model.File) error {
	public := shareDetails(share)
	public.Name, public.File = name, file
	view := folderView{
		Viewer: listing.Viewer{Surface: listing.Public, Token: share.Token},
		Public: &public,
	}
	view.Entries = contents.Entries(view.Viewer, true)
	return s.renderer.HTML(w, http.StatusOK, "public-contents", view)
}

func shareDetails(share *model.ShareLink) publicShareView {
	view := publicShareView{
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
