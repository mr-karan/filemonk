package listing

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type Surface string

const (
	Project Surface = "project"
	Shared  Surface = "shared"
	Public  Surface = "public"
)

// Viewer carries the route and capabilities resolved by the calling surface.
type Viewer struct {
	Surface      Surface
	Slug         string
	Token        string
	Capabilities authorization.Capabilities
	// Watched holds the folders the person watches. It is nil where nobody can
	// watch: on a public link and without a mail relay.
	Watched map[uuid.UUID]bool
}

func (v Viewer) CanWatch() bool { return v.Watched != nil && v.Surface != Public }

func (v Viewer) APIPath() string {
	switch v.Surface {
	case Project:
		return "/projects/" + v.Slug
	case Shared:
		return "/shared"
	case Public:
		return "/s/" + v.Token
	default:
		return ""
	}
}

func (v Viewer) FolderZIPURL(id uuid.UUID) string {
	return "/api/v1" + v.APIPath() + "/download-zip?item=folder:" + id.String()
}

func (v Viewer) FolderURL(id uuid.UUID) string {
	switch v.Surface {
	case Project:
		return "/p/" + v.Slug + "/folders/" + id.String()
	case Shared:
		return "/shared/folders/" + id.String()
	case Public:
		return "/s/" + v.Token + "?folder_id=" + id.String()
	default:
		return ""
	}
}

// Contents keeps the repository's file and folder shapes for the JSON
// endpoints. Entries projects the same records for HTML.
type Contents struct {
	Folders []*model.Folder
	Files   []*model.File
}

func Read(ctx context.Context, tree *repository.TreeStore, folder *model.Folder) (Contents, error) {
	folders, err := tree.ListByParent(ctx, folder.ProjectID, &folder.ID)
	if err != nil {
		return Contents{}, fmt.Errorf("list child folders: %w", err)
	}
	files, err := tree.ListByFolder(ctx, folder.ID)
	if err != nil {
		return Contents{}, fmt.Errorf("list folder files: %w", err)
	}
	return Contents{Folders: folders, Files: files}, nil
}

// maxWholeFolder is the largest folder that ReadPage returns in one answer.
const maxWholeFolder = 10_000

var ErrFolderTooLarge = errors.New("this folder has more than 10,000 entries; read it in pages with limit and offset")

type Page struct {
	Limit  int
	Offset int
}

// ReadPage reads one page in the order of Read, and counts the whole folder.
// Without a page it reads everything, and refuses a folder above the limit
// rather than return a part of it.
func ReadPage(ctx context.Context, tree *repository.TreeStore, folder *model.Folder, page *Page) (Contents, int, error) {
	folderCount, fileCount, err := tree.CountEntries(ctx, folder.ProjectID, folder.ID)
	if err != nil {
		return Contents{}, 0, err
	}
	total := folderCount + fileCount
	if page == nil {
		if total > maxWholeFolder {
			return Contents{}, 0, ErrFolderTooLarge
		}
		contents, err := Read(ctx, tree, folder)
		return contents, total, err
	}

	folders, err := tree.ListByParentPage(ctx, folder.ProjectID, folder.ID, &page.Limit, page.Offset)
	if err != nil {
		return Contents{}, 0, fmt.Errorf("list child folders: %w", err)
	}
	left := page.Limit - len(folders)
	files, err := tree.ListByFolderPage(ctx, folder.ID, &left, max(0, page.Offset-folderCount))
	if err != nil {
		return Contents{}, 0, fmt.Errorf("list folder files: %w", err)
	}
	return Contents{Folders: folders, Files: files}, total, nil
}

type Entry struct {
	ID          uuid.UUID
	RevisionID  uuid.UUID
	FolderID    uuid.UUID
	Name        string
	IsFolder    bool
	Kind        string
	Size        int64
	MimeType    string
	URL         string
	VersionsURL string
	Modified    time.Time
	ExpiresAt   *time.Time
	TTLDays     *int
	CanRename   bool
	CanMove     bool
	ZIPURL      string
	CanDelete   bool
	CanEditTTL  bool
	CanShare    bool
	CanDownload bool
	CanWatch    bool
	Watched     bool
}

func (v Viewer) Folder(f *model.Folder) Entry {
	entry := Entry{
		ID: f.ID, Name: f.Name, IsFolder: true, Kind: "folder", URL: v.FolderURL(f.ID),
		Modified: f.UpdatedAt, CanRename: v.Capabilities.CanRenameFolders, CanMove: v.Capabilities.CanMoveFolders, CanDelete: v.Capabilities.CanDeleteFolders,
		CanWatch: v.CanWatch(), Watched: v.Watched[f.ID],
	}
	if v.Surface != Public && v.Capabilities.CanDownload {
		entry.ZIPURL = v.FolderZIPURL(f.ID)
	}
	if v.Surface == Project {
		entry.TTLDays = f.DefaultTTLDays
		entry.CanEditTTL = v.Capabilities.CanEditFolderRetention
		entry.CanShare = v.Capabilities.CanCreateShares
	}
	return entry
}

func (v Viewer) File(f *model.File) Entry {
	entry := Entry{
		ID: f.ID, RevisionID: f.RevisionID, FolderID: f.FolderID, Name: f.Name,
		Kind: FileKind(f.MimeType, f.Name), Size: f.SizeBytes, MimeType: f.MimeType,
		URL:      "/api/v1" + v.APIPath() + "/files/" + f.ID.String() + "/download",
		Modified: f.UpdatedAt, CanRename: v.Capabilities.CanRenameFiles, CanMove: v.Capabilities.CanMoveFiles, CanDelete: v.Capabilities.CanDeleteFiles,
		CanDownload: v.Surface == Public || v.Capabilities.CanDownload,
	}
	if v.Surface == Project {
		entry.VersionsURL = "/p/" + v.Slug + "/files/" + f.ID.String() + "/versions"
		entry.ExpiresAt = f.ExpiresAt
		entry.CanEditTTL = v.Capabilities.CanEditFileMetadata
		entry.CanShare = v.Capabilities.CanCreateShares
	}
	return entry
}

func (c Contents) Entries(v Viewer, alphabetical bool) []Entry {
	entries := make([]Entry, 0, len(c.Folders)+len(c.Files))
	for _, folder := range c.Folders {
		entries = append(entries, v.Folder(folder))
	}
	for _, file := range c.Files {
		entries = append(entries, v.File(file))
	}
	if alphabetical {
		slices.SortStableFunc(entries, Compare)
	}
	return entries
}

// Sort orders a folder the way ui/src/js/table.js does: folders first in both
// directions, names without regard to case or accents and with numbers by
// value, ties left as they were.
func Sort(entries []Entry, key string, desc bool) {
	names := make(map[string][]byte)
	if key == "name" {
		collator := collate.New(language.Und, collate.Loose)
		for i := range entries {
			names[entries[i].Name] = nameKey(collator, entries[i].Name)
		}
	}
	slices.SortStableFunc(entries, func(a, b Entry) int {
		if a.IsFolder != b.IsFolder {
			if a.IsFolder {
				return -1
			}
			return 1
		}
		var order int
		switch key {
		case "name":
			order = bytes.Compare(names[a.Name], names[b.Name])
		case "size":
			order = cmp.Compare(a.Size, b.Size)
		case "modified":
			order = cmp.Compare(a.Modified.Unix(), b.Modified.Unix())
		}
		if desc {
			return -order
		}
		return order
	})
}

// nameKey writes each number as a digit's weight, its length and its digits.
// collate.Numeric would do that, but it puts "file0" after "file9".
func nameKey(collator *collate.Collator, name string) []byte {
	const digits = "0123456789"
	var buf collate.Buffer
	var key []byte
	for name != "" {
		text := strings.IndexAny(name, digits)
		if text < 0 {
			text = len(name)
		}
		key = append(key, collator.KeyFromString(&buf, name[:text])...)
		rest := strings.TrimLeft(name[text:], digits)
		if number := name[text : len(name)-len(rest)]; number != "" {
			number = strings.TrimLeft(number, "0")
			key = append(key, collator.KeyFromString(&buf, "0")...)
			key = append(key, byte(len(number)))
			key = append(key, number...)
		}
		name = rest
	}
	return key
}

func Compare(a, b Entry) int {
	if a.IsFolder != b.IsFolder {
		if a.IsFolder {
			return -1
		}
		return 1
	}
	if order := cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); order != 0 {
		return order
	}
	return cmp.Compare(a.Name, b.Name)
}
