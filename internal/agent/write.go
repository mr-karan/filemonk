package agent

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

const maxWrite = 1 << 20

type writeIn struct {
	Path       string  `json:"path" jsonschema:"where to write, such as reports/2026/plan.md, or the id of the file to replace"`
	Content    *string `json:"content,omitempty" jsonschema:"the whole new text, up to 1 MB"`
	Version    string  `json:"version,omitempty" jsonschema:"version you read; needed to replace an existing file"`
	UploadLink bool    `json:"upload_link,omitempty" jsonschema:"return a link to upload to instead of writing content"`
}

type writeOut struct {
	File      *Entry `json:"file,omitempty"`
	Replaced  bool   `json:"replaced,omitempty"`
	UploadURL string `json:"upload_url,omitempty" jsonschema:"send the file here with PUT within five minutes, for example: curl -T plan.pdf URL"`
}

func (s *session) writeFile(ctx context.Context, in writeIn) (writeOut, error) {
	at, err := s.aim(ctx, in.Path)
	if err != nil {
		return writeOut{}, err
	}
	switch at.existing.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		return writeOut{}, refuse("There is a folder at this path. Add a file name.")
	case service.ResourceFile:
		if in.Version == "" {
			return writeOut{}, refuse("A file with this name exists. To replace it, read it with fetch and pass its version. Otherwise use another name.")
		}
		if in.Version != at.existing.File.RevisionID.String() {
			return writeOut{}, refuse("The file has changed since that version. Read it again before you replace it.")
		}
	default:
		if in.Version != "" {
			return writeOut{}, refuse("There is no file at this path to replace. Leave out version to create it.")
		}
	}

	if in.UploadLink {
		if in.Content != nil {
			return writeOut{}, refuse("Set content or upload_link, not both.")
		}
		if _, err := s.Files.AuthorizeUpload(ctx, at.actor, at.project.ID, at.parent.ID); err != nil {
			return writeOut{}, err
		}
		if err := s.Files.ValidateUploadName(at.name); err != nil {
			return writeOut{}, err
		}
		link, err := s.uploadLink(at)
		return writeOut{UploadURL: link}, err
	}
	if in.Content == nil {
		return writeOut{}, refuse("Give the content, or set upload_link.")
	}
	if len(*in.Content) > maxWrite {
		return writeOut{}, refuse("The content is over 1 MB. Set upload_link and send the file there.")
	}
	file, err := s.put(ctx, at, files.Upload{Size: int64(len(*in.Content)), Body: strings.NewReader(*in.Content), MimeType: "text/plain; charset=utf-8"})
	if err != nil {
		return writeOut{}, err
	}
	entry := s.fileEntry(at.actor, at.project, file, at.parent.Path, true)
	return writeOut{File: &entry, Replaced: at.existing.File != nil}, nil
}

// put creates the file, or replaces the version that aim found. input.MimeType
// is for a name that does not tell the type.
func (s *session) put(ctx context.Context, at *spot, input files.Upload) (*model.File, error) {
	input.FolderID, input.FolderPath, input.Name = at.parent.ID, at.parent.Path, at.name
	if known := handler.ContentType(at.name); known != "application/octet-stream" || input.MimeType == "" {
		input.MimeType = known
	}
	if at.existing.File != nil {
		return s.Files.ReplaceUpload(ctx, at.actor, at.project, at.existing.File, input)
	}
	file, _, err := s.Files.Upload(ctx, at.actor, at.project, input)
	return file, err
}

type folderIn struct {
	Path string `json:"path" jsonschema:"folder to create, such as reports/2026/q1"`
}

type folderOut struct {
	Folder  Entry `json:"folder"`
	Created bool  `json:"created" jsonschema:"false when the folder was already there"`
}

// maxDepth keeps one call from creating an unbounded chain of folders.
const maxDepth = 20

func (s *session) createFolder(ctx context.Context, in folderIn) (folderOut, error) {
	var missing []string
	target := strings.Trim(strings.TrimSpace(in.Path), "/")
	var above *place
	for {
		found, rel, err := s.locate(ctx, target)
		if err != nil {
			return folderOut{}, err
		}
		if found.Kind != service.ResourceNotFound {
			above = found
			break
		}
		if len(missing) == maxDepth {
			if found.actor.Access == files.SharedAccess {
				return folderOut{}, notFound(in.Path)
			}
			return folderOut{}, refuse("Too many of the folders above this path are missing.")
		}
		missing = append(missing, path.Base(rel))
		target = path.Dir(target)
	}
	if err := s.readable(ctx, above, in.Path); err != nil {
		return folderOut{}, err
	}
	if above.isFile() {
		return folderOut{}, refuse("There is a file in the way at " + path.Join(above.project.Slug, above.Parent.Path, above.File.Name) + ".")
	}
	folder := above.Folder
	for i := len(missing) - 1; i >= 0; i-- {
		created, err := s.Files.CreateFolderAt(ctx, above.actor, above.project, &folder.ID, folder.Path, missing[i], nil)
		if err != nil {
			return folderOut{}, err
		}
		folder = created
	}
	return folderOut{Folder: s.folderEntry(above.actor, above.project, folder), Created: len(missing) > 0}, nil
}

type moveIn struct {
	ID string `json:"id" jsonschema:"file or folder to move or rename"`
	To string `json:"to" jsonschema:"new path including the name, or an existing folder to move it into"`
}

type itemOut struct {
	Item Entry `json:"item"`
}

func (s *session) move(ctx context.Context, in moveIn) (itemOut, error) {
	from, err := s.open(ctx, in.ID)
	if err != nil {
		return itemOut{}, err
	}
	at, err := s.destination(ctx, from, in.To)
	if err != nil {
		return itemOut{}, err
	}
	if _, err := s.Files.Move(ctx, from.actor, from.project, from.ResolveResult, files.Destination{
		Parent: at.parent, Name: at.name, Existing: at.existing,
	}); err != nil {
		return itemOut{}, err
	}
	kind, id := from.resource()
	entry, err := s.refresh(ctx, string(kind)+":"+id.String())
	return itemOut{entry}, err
}

// destination finds where a move ends. Someone who has only a share may rename
// an item and not move it: that could take it away from the others who have the
// share. The refusal is the same for every other destination, so it does not
// tell what exists there.
func (s *session) destination(ctx context.Context, from *place, to string) (*spot, error) {
	name, folderID := "", uuid.Nil
	if from.isFile() {
		name, folderID = from.File.Name, from.File.FolderID
	} else if name = from.Folder.Name; from.Folder.ParentID != nil {
		folderID = *from.Folder.ParentID
	}
	shared := from.actor.Access == files.SharedAccess
	renameOnly := refuse("The user can rename this item but not move it. To rename it, change only the last part of its path.")

	target, rel, err := s.locate(ctx, to)
	if _, refused := errors.AsType[refusal](err); refused && shared {
		return nil, renameOnly
	}
	if err != nil {
		return nil, err
	}
	at := &spot{project: target.project, actor: target.actor, existing: target.ResolveResult}
	switch {
	case target.Folder != nil && (from.isFile() || target.Folder.ID != from.Folder.ID):
		if !shared {
			if err := s.readable(ctx, target, to); err != nil {
				return nil, err
			}
		}
		at.parent, at.name = target.Folder, name
		if at.existing, err = s.paths.Resolve(ctx, target.project, path.Join(target.Folder.Path, name), target.project.OwnerID); err != nil {
			return nil, err
		}
	case shared:
		if at.parent, at.name, err = s.paths.ResolveParent(ctx, target.project, rel, target.project.OwnerID); err != nil {
			return nil, err
		}
	default:
		if at, err = s.aim(ctx, to); err != nil {
			return nil, err
		}
	}
	if shared {
		if at.parent == nil || at.parent.ID != folderID {
			return nil, renameOnly
		}
		return at, nil
	}
	if at.project.ID != from.project.ID {
		return nil, refuse("Items cannot move between projects.")
	}
	return at, nil
}

type trashIn struct {
	ID string `json:"id" jsonschema:"file or folder to move to the trash"`
}

type trashOut struct {
	RestoreID string `json:"restore_id" jsonschema:"pass this to restore to bring the item back"`
	Path      string `json:"path" jsonschema:"where it was"`
}

func (s *session) trash(ctx context.Context, in trashIn) (trashOut, error) {
	at, err := s.open(ctx, in.ID)
	if err != nil {
		return trashOut{}, err
	}
	out := trashOut{Path: s.entry(at).Path}
	_, id := at.resource()
	if at.isFile() {
		err = s.Files.TrashFileAt(ctx, at.actor, at.project, at.File, at.Parent.Path)
	} else {
		err = s.Files.TrashFolder(ctx, at.actor, at.project, at.Folder)
	}
	if err != nil {
		return trashOut{}, err
	}
	out.RestoreID = trashID(at.project, &repository.TrashEntry{ID: id})
	return out, nil
}

type restoreIn struct {
	ID      string `json:"id" jsonschema:"trash id from trash or browse, or a file whose older version you want back"`
	Version string `json:"version,omitempty" jsonschema:"older version of the file to make current"`
}

func (s *session) restore(ctx context.Context, in restoreIn) (itemOut, error) {
	raw := strings.TrimSpace(in.ID)
	if !strings.HasPrefix(raw, trashRef) {
		return s.restoreVersion(ctx, in)
	}
	slug, rawID, _ := strings.Cut(strings.TrimPrefix(raw, trashRef), "/")
	id, err := uuid.Parse(rawID)
	if err != nil {
		return itemOut{}, notFound(in.ID)
	}
	at, err := s.open(ctx, slug)
	if err != nil {
		return itemOut{}, err
	}
	entry, err := s.Tree.GetTrashEntry(ctx, at.project.ID, id)
	if err != nil {
		return itemOut{}, err
	}
	if _, err := s.Files.Restore(ctx, at.actor, at.project, entry); err != nil {
		return itemOut{}, err
	}
	item, err := s.refresh(ctx, string(entry.Kind)+":"+id.String())
	return itemOut{item}, err
}

func (s *session) restoreVersion(ctx context.Context, in restoreIn) (itemOut, error) {
	at, err := s.open(ctx, in.ID)
	if err != nil {
		return itemOut{}, err
	}
	if !at.isFile() || in.Version == "" {
		return itemOut{}, refuse("This item is not in the trash. To bring back older contents, pass a file and a version.")
	}
	id, err := uuid.Parse(in.Version)
	if err != nil || at.actor.Access == files.SharedAccess {
		return itemOut{}, refuse("This file has no such version. Call browse with its id to list the versions.")
	}
	if id == at.File.RevisionID {
		return itemOut{}, refuse("This is already the current version.")
	}
	revision, err := s.Tree.RevisionObject(ctx, at.project.ID, at.File.ID, id)
	if err != nil {
		return itemOut{}, err
	}
	if revision == nil {
		return itemOut{}, refuse("This file has no such version. Call browse with its id to list the versions.")
	}
	if _, err := s.Files.RestoreRevision(ctx, at.actor, at.project, revision, at.File.RevisionID); err != nil {
		return itemOut{}, err
	}
	item, err := s.refresh(ctx, fileRef+at.File.ID.String())
	return itemOut{item}, err
}
