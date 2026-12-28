package agent

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// An id names one item:
//
//	file:<uuid>            a file
//	folder:<uuid>          a folder
//	folder:<uuid>/a/b.txt  a path inside a folder
//	reports/a/b.txt        a path that starts with the project
const (
	fileRef   = "file:"
	folderRef = "folder:"
	trashRef  = "trash:"
)

// place is an item the user may read, and how they reach it.
type place struct {
	project *model.Project
	actor   files.Actor
	*service.ResolveResult
}

func (p *place) isFile() bool { return p.File != nil }

func (p *place) resource() (model.ResourceType, uuid.UUID) {
	if p.isFile() {
		return model.ResourceTypeFile, p.File.ID
	}
	return model.ResourceTypeFolder, p.Folder.ID
}

// notFound also stands for "not allowed", so an agent cannot learn what exists
// where the user has no access.
func notFound(id string) error {
	return refuse(fmt.Sprintf("There is nothing at %q, or the user cannot open it.", id))
}

// locate resolves an id without checking access to the item. Its result has
// ResourceNotFound for a path with nothing at its end. rel is the path inside
// the project.
func (s *session) locate(ctx context.Context, id string) (found *place, rel string, err error) {
	var project *model.Project
	var result *service.ResolveResult
	switch raw := strings.TrimSpace(id); {
	case raw == "":
		return nil, "", refuse("An id is required. Call browse without an id to list the projects.")
	case strings.HasPrefix(raw, trashRef):
		return nil, "", refuse("This item is in the trash. Restore it first.")
	case strings.HasPrefix(raw, fileRef):
		fileID, err := uuid.Parse(strings.TrimPrefix(raw, fileRef))
		if err != nil {
			return nil, "", notFound(id)
		}
		file, err := s.Tree.GetFileWithProject(ctx, fileID)
		if err != nil {
			return nil, "", err
		}
		if file == nil {
			return nil, "", notFound(id)
		}
		parent, err := s.Tree.GetFolder(ctx, file.File.FolderID)
		if err != nil {
			return nil, "", err
		}
		if parent == nil {
			return nil, "", notFound(id)
		}
		project, rel = file.Project, path.Join(file.FolderPath, file.File.Name)
		result = &service.ResolveResult{Kind: service.ResourceFile, File: file.File, Parent: parent}
	default:
		if project, rel, err = s.locatePath(ctx, raw); err != nil {
			return nil, "", err
		}
		if project == nil {
			return nil, "", notFound(id)
		}
		if result, err = s.paths.Resolve(ctx, project, rel, project.OwnerID); err != nil {
			return nil, "", err
		}
	}

	actor, err := s.enter(ctx, project)
	if authorization.IsDenied(err) {
		return nil, "", notFound(id)
	}
	if err != nil {
		return nil, "", err
	}
	return &place{project: project, actor: actor, ResolveResult: result}, rel, nil
}

func (s *session) locatePath(ctx context.Context, raw string) (*model.Project, string, error) {
	first, rest, _ := strings.Cut(strings.Trim(raw, "/"), "/")
	for _, part := range strings.Split(rest, "/") {
		if part == ".." || part == "." {
			return nil, "", refuse(`A path cannot contain "." or "..".`)
		}
	}
	if !strings.HasPrefix(first, folderRef) {
		project, err := s.Projects.GetBySlug(ctx, first)
		return project, "/" + rest, err
	}
	folderID, err := uuid.Parse(strings.TrimPrefix(first, folderRef))
	if err != nil {
		return nil, "", nil
	}
	folder, err := s.Tree.GetFolder(ctx, folderID)
	if err != nil || folder == nil {
		return nil, "", err
	}
	project, err := s.Projects.GetByID(ctx, folder.ProjectID)
	return project, path.Join(folder.Path, rest), err
}

// enter decides how the user reaches a project: through a role in it, or only
// through items shared from it. A token limited to a project reaches nothing
// else, and no shared items.
func (s *session) enter(ctx context.Context, project *model.Project) (files.Actor, error) {
	facts := s.facts
	facts.ProjectID, facts.ProjectLabel = project.ID, project.Name
	actor := files.Actor{Principal: s.principal(), Facts: facts, Access: files.ResourceAccess}
	if s.scope.ProjectID != nil && *s.scope.ProjectID != project.ID {
		return actor, &authorization.DeniedError{Action: authorization.ActionProjectRead, Resource: authorization.ProjectResource(project.ID), Reason: authorization.DenialNoBinding}
	}
	err := s.Authorizer.Require(ctx, actor.Principal, authorization.ActionProjectRead, authorization.ProjectResource(project.ID))
	if authorization.IsDenied(err) && s.scope.ProjectID == nil {
		actor.Access = files.SharedAccess
		return actor, nil
	}
	return actor, err
}

// open finds an item that exists and that the user may read.
func (s *session) open(ctx context.Context, id string) (*place, error) {
	found, _, err := s.locate(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.readable(ctx, found, id); err != nil {
		return nil, err
	}
	return found, nil
}

// readable refuses an item that does not exist or that the user may not read.
// asked is the id from the agent: a refusal that names anything else would tell
// what exists.
func (s *session) readable(ctx context.Context, found *place, asked string) error {
	var err error
	switch {
	case found.Kind == service.ResourceNotFound:
		return notFound(asked)
	case found.isFile():
		err = s.Files.ReadFile(ctx, found.actor, found.project, found.File.ID)
	default:
		_, err = s.Files.ReadFolder(ctx, found.actor, found.project, found.Folder, false)
	}
	if authorization.IsDenied(err) {
		return notFound(asked)
	}
	return err
}

// spot is where a write goes. existing is nil when the name is free.
type spot struct {
	project  *model.Project
	actor    files.Actor
	parent   *model.Folder
	name     string
	existing *service.ResolveResult
}

// aim resolves the destination of a write. The folder above it must exist and
// be readable.
func (s *session) aim(ctx context.Context, id string) (*spot, error) {
	target, rel, err := s.locate(ctx, id)
	if err != nil {
		return nil, err
	}
	at := &spot{project: target.project, actor: target.actor, existing: target.ResolveResult}
	if target.isFile() {
		at.parent, at.name = target.Parent, target.File.Name
	} else if at.parent, at.name, err = s.paths.ResolveParent(ctx, target.project, rel, target.project.OwnerID); err != nil {
		return nil, err
	}
	if at.parent == nil {
		if target.actor.Access == files.SharedAccess {
			return nil, notFound(id)
		}
		return nil, refuse("The folder above this path does not exist. Create it with create_folder.")
	}
	if _, err := s.Files.ReadFolder(ctx, at.actor, at.project, at.parent, false); authorization.IsDenied(err) {
		// A file can be shared without its folder. The user knows that it exists.
		if target.isFile() && s.readable(ctx, target, id) == nil {
			return nil, err
		}
		return nil, notFound(id)
	} else if err != nil {
		return nil, err
	}
	return at, nil
}

// Entry describes a project, folder or file.
type Entry struct {
	ID       string `json:"id" jsonschema:"pass this to other tools"`
	Type     string `json:"type" jsonschema:"project, folder or file"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	URL      string `json:"url" jsonschema:"page in FileMonk for people"`
	Size     *int64 `json:"size_bytes,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Modified string `json:"modified,omitempty"`
	Version  string `json:"version,omitempty" jsonschema:"current version of a file"`
	Expires  string `json:"expires,omitempty" jsonschema:"when the file is deleted automatically"`
	Role     string `json:"role,omitempty" jsonschema:"what the user may do here"`
}

func timestamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func (s *session) folderURL(actor files.Actor, project *model.Project, id uuid.UUID) string {
	if actor.Access == files.SharedAccess {
		return s.baseURL + "/shared/folders/" + id.String()
	}
	return s.baseURL + "/p/" + project.Slug + "/folders/" + id.String()
}

func (s *session) folderEntry(actor files.Actor, project *model.Project, folder *model.Folder) Entry {
	entry := Entry{
		ID: folderRef + folder.ID.String(), Type: "folder", Name: folder.Name,
		Path: path.Join(project.Slug, folder.Path), URL: s.folderURL(actor, project, folder.ID),
		Modified: timestamp(folder.UpdatedAt),
	}
	if folder.ParentID == nil {
		entry.Type, entry.Name = "project", project.Name
	}
	return entry
}

// fileEntry links to the folder that holds the file. inFolder says that the
// user may open that folder; a file shared on its own has no such page.
func (s *session) fileEntry(actor files.Actor, project *model.Project, file *model.File, folderPath string, inFolder bool) Entry {
	url := s.baseURL + "/shared"
	if inFolder || actor.Access != files.SharedAccess {
		url = s.folderURL(actor, project, file.FolderID)
	}
	entry := Entry{
		ID: fileRef + file.ID.String(), Type: "file", Name: file.Name,
		Path: path.Join(project.Slug, folderPath, file.Name), URL: url,
		Size: &file.SizeBytes, MimeType: file.MimeType,
		Modified: timestamp(file.UpdatedAt), Version: file.RevisionID.String(),
	}
	if file.ExpiresAt != nil {
		entry.Expires = timestamp(*file.ExpiresAt)
	}
	return entry
}

func (s *session) entry(at *place) Entry {
	if at.isFile() {
		return s.fileEntry(at.actor, at.project, at.File, at.Parent.Path, false)
	}
	return s.folderEntry(at.actor, at.project, at.Folder)
}

// refresh describes an item after a change to it.
func (s *session) refresh(ctx context.Context, id string) (Entry, error) {
	at, err := s.open(ctx, id)
	if err != nil {
		return Entry{}, err
	}
	return s.entry(at), nil
}

func trashID(project *model.Project, entry *repository.TrashEntry) string {
	return trashRef + project.Slug + "/" + entry.ID.String()
}
