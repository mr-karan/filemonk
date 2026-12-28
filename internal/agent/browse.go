package agent

import (
	"context"
	"path"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/model"
)

const (
	defaultPage = 100
	maxPage     = 500
)

type browseIn struct {
	ID     string `json:"id,omitempty" jsonschema:"project, folder or file; leave out to list the projects and shared items"`
	Trash  bool   `json:"trash,omitempty" jsonschema:"list the trash of the project instead"`
	Limit  int    `json:"limit,omitempty" jsonschema:"entries to return, 100 unless set, at most 500"`
	Offset int    `json:"offset,omitempty" jsonschema:"entries to skip; use next_offset from the last call"`
}

type browseOut struct {
	Item       *Entry         `json:"item,omitempty" jsonschema:"the project, folder or file you asked for"`
	Entries    []Entry        `json:"entries"`
	Total      int            `json:"total"`
	NextOffset int            `json:"next_offset,omitempty" jsonschema:"set when there are more entries"`
	Versions   []Version      `json:"versions,omitempty"`
	SharedWith []Access       `json:"shared_with,omitempty"`
	Trash      []TrashedEntry `json:"trash,omitempty"`
}

type Version struct {
	ID       string `json:"version" jsonschema:"pass this as version to fetch or restore"`
	Number   int64  `json:"number"`
	Name     string `json:"name"`
	Size     int64  `json:"size_bytes"`
	By       string `json:"by"`
	Created  string `json:"created"`
	IsLatest bool   `json:"current,omitempty"`
}

type TrashedEntry struct {
	ID        string `json:"id" jsonschema:"pass this to restore"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Path      string `json:"path" jsonschema:"where it was"`
	Deleted   string `json:"deleted"`
	DeletedBy string `json:"deleted_by,omitempty"`
}

func (s *session) browse(ctx context.Context, in browseIn) (browseOut, error) {
	limit, offset := in.Limit, max(0, in.Offset)
	if limit <= 0 {
		limit = defaultPage
	}
	limit = min(limit, maxPage)

	out := browseOut{Entries: []Entry{}}
	var err error
	switch {
	case in.ID == "" && in.Trash:
		return out, refuse("Name the project whose trash you want.")
	case in.ID == "":
		out.Entries, out.Total, err = s.home(ctx, limit, offset)
	default:
		var at *place
		if at, err = s.open(ctx, in.ID); err != nil {
			return out, err
		}
		item := s.entry(at)
		out.Item = &item
		switch {
		case in.Trash:
			err = s.listTrash(ctx, at, limit, offset, &out)
		case at.isFile():
			err = s.listVersions(ctx, at, &out)
		default:
			err = s.listFolder(ctx, at, limit, offset, &out)
		}
		if err == nil && !in.Trash {
			out.SharedWith, err = s.sharedWith(ctx, at)
		}
	}
	if err != nil {
		return browseOut{Entries: []Entry{}}, err
	}
	if next := offset + len(out.Entries) + len(out.Trash); next < out.Total {
		out.NextOffset = next
	}
	return out, nil
}

// home lists projects first, then shared folders, then shared files, as one
// list with one offset.
func (s *session) home(ctx context.Context, limit, offset int) ([]Entry, int, error) {
	if s.scope.ProjectID != nil {
		project, err := s.Projects.GetByID(ctx, *s.scope.ProjectID)
		if err != nil || project == nil {
			return []Entry{}, 0, err
		}
		if _, err := s.enter(ctx, project); authorization.IsDenied(err) {
			return []Entry{}, 0, nil
		} else if err != nil {
			return nil, 0, err
		}
		if offset > 0 {
			return []Entry{}, 1, nil
		}
		return []Entry{s.projectEntry(project, "")}, 1, nil
	}

	entries, total := []Entry{}, 0
	for _, source := range []func(context.Context, int, int) ([]Entry, int, error){s.listProjects, s.listSharedFolders, s.listSharedFiles} {
		found, count, err := source(ctx, limit-len(entries), max(0, offset-total))
		if err != nil {
			return nil, 0, err
		}
		entries = append(entries, found...)
		total += count
	}
	return entries, total, nil
}

func (s *session) projectEntry(project *model.Project, role string) Entry {
	return Entry{
		ID: project.Slug, Type: "project", Name: project.Name, Path: project.Slug,
		URL: s.baseURL + "/p/" + project.Slug, Role: role,
	}
}

func (s *session) listProjects(ctx context.Context, limit, offset int) ([]Entry, int, error) {
	projects, total, err := s.Projects.ListAccessibleWithRoles(ctx, s.user.ID, limit, offset)
	entries := make([]Entry, 0, len(projects))
	for _, p := range projects {
		entries = append(entries, s.projectEntry(p.Project, p.RoleName))
	}
	return entries, total, err
}

var viaShare = files.Actor{Access: files.SharedAccess}

func (s *session) listSharedFolders(ctx context.Context, limit, offset int) ([]Entry, int, error) {
	folders, total, err := s.Grants.Grants.ListSharedFolders(ctx, s.user.ID, limit, offset)
	entries := make([]Entry, 0, len(folders))
	for _, f := range folders {
		entry := s.folderEntry(viaShare, &model.Project{Slug: f.ProjectSlug, Name: f.ProjectName}, f.Folder)
		entry.Role = f.RoleName
		entries = append(entries, entry)
	}
	return entries, total, err
}

func (s *session) listSharedFiles(ctx context.Context, limit, offset int) ([]Entry, int, error) {
	shared, total, err := s.Grants.Grants.ListSharedFiles(ctx, s.user.ID, limit, offset)
	entries := make([]Entry, 0, len(shared))
	for _, f := range shared {
		entry := s.fileEntry(viaShare, &model.Project{Slug: f.ProjectSlug}, f.File, f.FolderPath, false)
		entry.Role = f.RoleName
		entries = append(entries, entry)
	}
	return entries, total, err
}

func (s *session) listFolder(ctx context.Context, at *place, limit, offset int, out *browseOut) error {
	read, err := s.Files.ReadFolderPage(ctx, at.actor, at.project, at.Folder, &listing.Page{Limit: limit, Offset: offset})
	if err != nil {
		return err
	}
	for _, folder := range read.Folders {
		out.Entries = append(out.Entries, s.folderEntry(at.actor, at.project, folder))
	}
	for _, file := range read.Files {
		out.Entries = append(out.Entries, s.fileEntry(at.actor, at.project, file, at.Folder.Path, true))
	}
	out.Total = read.Total
	return nil
}

// listVersions leaves out the history of an item reached only through a share,
// as the web interface does.
func (s *session) listVersions(ctx context.Context, at *place, out *browseOut) error {
	if at.actor.Access == files.SharedAccess {
		return nil
	}
	versions, err := s.Tree.Revisions(ctx, at.project.ID, at.File.ID)
	for _, v := range versions {
		out.Versions = append(out.Versions, Version{
			ID: v.ID.String(), Number: v.RevisionNumber, Name: v.Name, Size: v.SizeBytes,
			By: v.UploaderName, Created: timestamp(v.CreatedAt), IsLatest: v.IsCurrent,
		})
	}
	return err
}

func (s *session) listTrash(ctx context.Context, at *place, limit, offset int, out *browseOut) error {
	if err := s.Authorizer.Require(ctx, s.principal(), authorization.ActionTrashRead, authorization.ProjectResource(at.project.ID)); err != nil {
		return err
	}
	total, err := s.Tree.CountTrash(ctx, at.project.ID)
	if err != nil {
		return err
	}
	trashed, err := s.Tree.ListTrash(ctx, at.project.ID, limit, offset)
	if err != nil {
		return err
	}
	for _, t := range trashed {
		entry := TrashedEntry{
			ID: trashID(at.project, t), Type: string(t.Kind), Name: t.Name,
			Path: path.Join(at.project.Slug, t.OriginalPath), Deleted: timestamp(t.DeletedAt),
		}
		if t.DeletedByName != nil {
			entry.DeletedBy = *t.DeletedByName
		}
		out.Trash = append(out.Trash, entry)
	}
	out.Total = total
	return nil
}
