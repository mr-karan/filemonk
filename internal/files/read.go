package files

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type FolderRead struct {
	listing.Contents
	Shared authorization.SharedFolderAccess
	// Total counts the whole folder. Only ReadFolderPage sets it.
	Total int
}

func (o *Operations) ReadFolder(ctx context.Context, actor Actor, project *model.Project, folder *model.Folder, includeContents bool) (FolderRead, error) {
	resource := authorization.FolderResource(project.ID, folder.ID)
	if folder.ProjectID != project.ID {
		if actor.Access == LinkAccess {
			return FolderRead{}, ErrOutsideLink
		}
		return FolderRead{}, repository.ErrEntryNotFound
	}

	var read FolderRead
	var err error
	if actor.Access == SharedAccess {
		read.Shared, err = o.deps.Authorizer.ReadSharedFolder(ctx, actor.Principal, resource)
	} else {
		_, err = o.require(ctx, actor, resource, authorization.ActionFolderRead)
	}
	if err != nil {
		return FolderRead{}, err
	}
	if includeContents {
		read.Contents, err = listing.Read(ctx, o.deps.Tree, folder)
	}
	return read, err
}

// ReadFolderPage reads a folder for an API answer. See listing.ReadPage.
func (o *Operations) ReadFolderPage(ctx context.Context, actor Actor, project *model.Project, folder *model.Folder, page *listing.Page) (FolderRead, error) {
	read, err := o.ReadFolder(ctx, actor, project, folder, false)
	if err != nil {
		return FolderRead{}, err
	}
	read.Contents, read.Total, err = listing.ReadPage(ctx, o.deps.Tree, folder, page)
	return read, err
}

func (o *Operations) ReadFile(ctx context.Context, actor Actor, project *model.Project, id uuid.UUID) error {
	_, err := o.require(ctx, actor, authorization.FileResource(project.ID, id), authorization.ActionFileRead)
	return err
}

var ErrOutsideLink = errors.New("resource is not in this share")

// A link actor carries a link resolved for the request after password checks.
// Scope is checked here against the live tree, independently of path or ID input.
// AuthorizeNewLink requires what the link will let strangers do, so that nobody
// can publish what they cannot open themselves.
func (o *Operations) AuthorizeNewLink(ctx context.Context, actor Actor, projectID uuid.UUID, kind model.ResourceType, dropsFiles bool) error {
	action, additional := authorization.ActionFileDownload, []authorization.Action{authorization.ActionFileRead}
	switch {
	case dropsFiles:
		action, additional = authorization.ActionFileUpload, nil
	case kind == model.ResourceTypeFolder:
		additional = append(additional, authorization.ActionFolderRead)
	}
	_, err := o.require(ctx, actor, authorization.ProjectResource(projectID), action, additional...)
	return err
}

func (o *Operations) requireLink(ctx context.Context, actor Actor, resource authorization.Resource, action authorization.Action) error {
	link := actor.Link
	if link == nil {
		return ErrShareLinkNoLongerUsable
	}
	if resource.ProjectID != link.ProjectID {
		return ErrOutsideLink
	}
	if action == authorization.ActionFileUpload {
		if link.AllowUpload && link.ResourceType == model.ResourceTypeFolder && resource.Kind == authorization.ResourceFolder && resource.ID == link.ResourceID {
			return nil
		}
		return ErrShareLinkNoLongerUsable
	}
	if link.AllowUpload {
		return ErrShareLinkNoLongerUsable
	}
	switch action {
	case authorization.ActionFolderRead, authorization.ActionFileRead, authorization.ActionFileDownload:
	default:
		return ErrOutsideLink
	}

	if model.ResourceType(resource.Kind) == link.ResourceType && resource.ID == link.ResourceID {
		return nil
	}
	if link.ResourceType != model.ResourceTypeFolder {
		return ErrOutsideLink
	}

	folderID := resource.ID
	if resource.Kind == authorization.ResourceFile {
		file, err := o.deps.Tree.GetProjectFile(ctx, resource.ID, link.ProjectID)
		if err != nil {
			return err
		}
		if file == nil {
			return ErrOutsideLink
		}
		folderID = file.FolderID
	}
	root, err := o.deps.Tree.GetProjectFolder(ctx, link.ResourceID, link.ProjectID)
	if err != nil {
		return err
	}
	if root == nil {
		return repository.ErrEntryNotFound
	}
	if folderID == root.ID {
		return nil
	}
	folder, err := o.deps.Tree.GetProjectFolder(ctx, folderID, link.ProjectID)
	if err != nil {
		return err
	}
	if folder == nil || !repository.PathWithin(folder.Path, root.Path) {
		return ErrOutsideLink
	}
	return nil
}
