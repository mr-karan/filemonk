package web

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

// shareView is the data for a public share link page.
type shareView struct {
	View
	Token string
	Name  string
	Kind  string
	Size  int64
	// IsFolder switches the page between a single-file card and a listing.
	IsFolder bool
	// NeedsPassword gates the page behind a password prompt.
	NeedsPassword bool
	// AllowUpload turns the page into a file drop instead of a download.
	AllowUpload   bool
	ExpiresAt     *time.Time
	DownloadsLeft *int
	// InitialEntries is populated for an unlocked folder so its first paint is
	// useful even before Alpine starts. The API remains the source of truth for
	// subsequent navigation.
	InitialEntries []entry
	InitialFolders []*model.Folder
	InitialFiles   []*model.File
	InitialListing bool
}

// SharePage renders a public share link.
//
// It deliberately reveals as little as possible before the password is
// entered: an unverified visitor sees only that a link exists, never the
// file's name, size or type.
func (s *Server) SharePage(w http.ResponseWriter, r *http.Request) {
	// The same kill switch the API routes use. Without it, disabling share
	// links still left every existing URL rendering the file's name, size,
	// expiry and download allowance — the switch only stopped the download.
	if !s.settings.Get().ShareLinksEnabled {
		s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
			"This share link doesn't exist, has expired, or has been revoked.")
		return
	}

	token := chi.URLParam(r, "token")

	share, err := s.linkRepo.GetByToken(r.Context(), token)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	// Every rejection reason renders the same page, so a probe can't tell a
	// wrong token from an expired or exhausted one.
	//
	// The password requirement is one of those reasons. It used to bind only at
	// creation, so switching it on left every existing passwordless link
	// serving — the API enforces it on the public routes now, and this page has
	// to agree or the switch is half-off again.
	if share == nil || !share.IsActive ||
		(s.settings.Get().ShareRequirePassword && share.PasswordHash == nil) ||
		(share.ExpiresAt != nil && time.Now().After(*share.ExpiresAt)) ||
		(share.MaxDownloads != nil && share.DownloadCount >= *share.MaxDownloads) {
		s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
			"This share link doesn't exist, has expired, or has been revoked.")
		return
	}

	data := shareView{
		View:          NewView("Shared file", "", middleware.GetUserFromContext(r.Context())),
		Token:         token,
		IsFolder:      share.ResourceType == model.ResourceTypeFolder,
		NeedsPassword: share.HasPassword,
		AllowUpload:   share.AllowUpload && s.settings.Get().ShareAllowUploadLinks,
		ExpiresAt:     share.ExpiresAt,
	}

	if share.MaxDownloads != nil {
		left := *share.MaxDownloads - share.DownloadCount
		data.DownloadsLeft = &left
	}

	// Resource details are withheld until the password check passes; the
	// page fetches them over the API once unlocked.
	if !share.HasPassword {
		switch share.ResourceType {
		case model.ResourceTypeFile:
			file, err := s.fileRepo.GetByID(r.Context(), share.ResourceID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			if file == nil {
				s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
					"The file behind this link no longer exists.")
				return
			}
			data.Name = file.Name
			data.Size = file.SizeBytes
			data.Kind = FileKind(file.MimeType, file.Name)

		case model.ResourceTypeFolder:
			folder, err := s.folderRepo.GetByID(r.Context(), share.ResourceID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			if folder == nil {
				s.errorPage(w, r, http.StatusNotFound, "Link unavailable",
					"The folder behind this link no longer exists.")
				return
			}
			data.Name = folder.Name
			data.Kind = "folder"

			folders, err := s.folderRepo.ListByParent(r.Context(), folder.ProjectID, &folder.ID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			files, err := s.fileRepo.ListByFolder(r.Context(), folder.ID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			data.InitialFolders = folders
			data.InitialFiles = files
			data.InitialListing = true
			for _, child := range folders {
				data.InitialEntries = append(data.InitialEntries, entry{
					ID: child.ID, Name: child.Name, IsFolder: true, Kind: "folder",
					URL: "/api/v1/s/" + token + "/contents?folder_id=" + child.ID.String(), Modified: child.UpdatedAt,
				})
			}
			for _, child := range files {
				data.InitialEntries = append(data.InitialEntries, entry{
					ID: child.ID, Name: child.Name, Size: child.SizeBytes, MimeType: child.MimeType,
					Kind: FileKind(child.MimeType, child.Name),
					URL:  "/api/v1/s/" + token + "/files/" + child.ID.String() + "/download", Modified: child.UpdatedAt,
				})
			}
			sort.SliceStable(data.InitialEntries, func(i, j int) bool {
				if data.InitialEntries[i].IsFolder != data.InitialEntries[j].IsFolder {
					return data.InitialEntries[i].IsFolder
				}
				return strings.ToLower(data.InitialEntries[i].Name) < strings.ToLower(data.InitialEntries[j].Name)
			})
		}

		data.Title = data.Name
	}

	s.render(w, r, "page-share", data)
}
