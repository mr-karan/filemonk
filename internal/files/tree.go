package files

import (
	"context"
	"errors"
	"path"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func (o *Operations) CreateFolder(ctx context.Context, actor Actor, project *model.Project, parentID *uuid.UUID, name string, ttl *int) (*model.Folder, error) {
	if name == "" {
		return nil, ErrMissingName
	}
	if !ValidName(name) {
		return nil, ErrInvalidName
	}
	if ttl != nil && *ttl <= 0 {
		return nil, ErrInvalidTTL
	}
	if parentID == nil {
		if _, err := o.require(ctx, actor, authorization.ProjectResource(project.ID), authorization.ActionFolderCreate); err != nil {
			return nil, err
		}
		root, err := o.deps.Tree.GetRootFolder(ctx, project.ID, actor.Principal.ID)
		if err != nil {
			return nil, err
		}
		parentID = &root.ID
	}

	const permission = authorization.ActionFolderCreate
	role, err := o.require(ctx, actor, authorization.FolderResource(project.ID, *parentID), permission)
	if err != nil {
		return nil, err
	}
	folder := &model.Folder{ProjectID: project.ID, ParentID: parentID, Name: name, DefaultTTLDays: ttl, CreatedBy: actor.Principal.ID}
	if err := o.deps.Tree.CreateFolder(ctx, folder, folderCheck(actor, permission)); err != nil {
		return nil, err
	}
	o.record(actor, project, role, model.AuditFolderCreate, authorization.FolderResource(project.ID, folder.ID), model.JSONB{"name": folder.Name, "path": folder.Path})
	return folder, nil
}

func fileChangeActions(changes repository.FileChanges) []authorization.Action {
	var actions []authorization.Action
	if changes.Name != nil {
		actions = append(actions, authorization.ActionFileRename)
	}
	if changes.FolderID != nil {
		actions = append(actions, authorization.ActionFileMove)
	}
	if changes.Metadata != nil || changes.ExpiresAt != nil || changes.ClearTTL {
		actions = append(actions, authorization.ActionFileMetadataEdit)
	}
	return actions
}

func (o *Operations) ChangeFile(ctx context.Context, actor Actor, project *model.Project, previous *model.File, changes repository.FileChanges) (*model.File, error) {
	actions := fileChangeActions(changes)
	if len(actions) == 0 {
		return nil, ErrNoChanges
	}
	role, err := o.require(ctx, actor, authorization.FileResource(project.ID, previous.ID), actions[0], actions[1:]...)
	if err != nil {
		return nil, err
	}
	return o.applyFileChanges(ctx, actor, project, previous, changes, nil, role, actions)
}

func (o *Operations) applyFileChanges(ctx context.Context, actor Actor, project *model.Project, previous *model.File, changes repository.FileChanges, move *repository.EntryMove, role string, actions []authorization.Action) (*model.File, error) {
	if changes.Name != nil && !ValidName(*changes.Name) {
		return nil, ErrInvalidName
	}
	policy := o.UploadPolicy()
	check := fileCheck(actor, actions[0], actions[1:]...)
	var file *model.File
	var err error
	if move != nil {
		file, err = o.deps.Tree.MoveFile(ctx, project.ID, previous.ID, *move, policy.Allows, check)
	} else {
		changes.NameAllowed = policy.Allows
		file, err = o.deps.Tree.UpdateFile(ctx, project.ID, previous.ID, changes, check)
	}
	if errors.Is(err, repository.ErrFileNameNotAllowed) {
		name := changes.Name
		if move != nil {
			name = &move.Name
		}
		return nil, &FileTypeError{Name: *name, Policy: policy}
	}
	if err != nil {
		return nil, err
	}

	action := model.AuditFileMetadata
	metadata := model.JSONB{"old_name": previous.Name, "new_name": file.Name}
	switch {
	case move != nil:
		action = model.AuditFileMove
		metadata["from"], metadata["to"] = move.SourcePath, path.Join(move.ParentPath, move.Name)
	case changes.FolderID != nil:
		action = model.AuditFileMove
	case changes.Name != nil:
		action = model.AuditFileRename
	}
	o.record(actor, project, role, action, authorization.FileResource(project.ID, file.ID), metadata)
	return file, nil
}

func folderChangeActions(changes repository.FolderChanges) []authorization.Action {
	var actions []authorization.Action
	if changes.Name != nil {
		actions = append(actions, authorization.ActionFolderRename)
	}
	if changes.ParentID != nil {
		actions = append(actions, authorization.ActionFolderMove)
	}
	if changes.DefaultTTLDays != nil || changes.ClearTTL {
		actions = append(actions, authorization.ActionFolderRetentionEdit)
	}
	return actions
}

func (o *Operations) ChangeFolder(ctx context.Context, actor Actor, project *model.Project, previous *model.Folder, changes repository.FolderChanges) (*model.Folder, error) {
	resource := authorization.FolderResource(project.ID, previous.ID)
	actions := folderChangeActions(changes)
	if len(actions) == 0 {
		return nil, ErrNoChanges
	}
	role, err := o.require(ctx, actor, resource, actions[0], actions[1:]...)
	if err != nil {
		return nil, err
	}
	return o.applyFolderChanges(ctx, actor, project, previous, changes, nil, role, actions)
}

func (o *Operations) applyFolderChanges(ctx context.Context, actor Actor, project *model.Project, previous *model.Folder, changes repository.FolderChanges, move *repository.EntryMove, role string, actions []authorization.Action) (*model.Folder, error) {
	resource := authorization.FolderResource(project.ID, previous.ID)
	if changes.Name != nil && !ValidName(*changes.Name) {
		return nil, ErrInvalidName
	}
	if !changes.ClearTTL && changes.DefaultTTLDays != nil && *changes.DefaultTTLDays <= 0 {
		return nil, ErrInvalidTTL
	}
	check := folderCheck(actor, actions[0], actions[1:]...)
	var folder *model.Folder
	var err error
	if move != nil {
		folder, err = o.deps.Tree.MoveFolder(ctx, project.ID, previous.ID, *move, check)
	} else {
		folder, err = o.deps.Tree.UpdateFolder(ctx, project.ID, previous.ID, changes, check)
	}
	if err != nil {
		return nil, err
	}

	action := model.AuditFolderRename
	if changes.ParentID != nil || move != nil {
		action = model.AuditFolderMove
	}
	metadata := model.JSONB{"old_name": previous.Name, "new_name": folder.Name, "old_path": previous.Path, "new_path": folder.Path}
	if move != nil {
		metadata["from"], metadata["to"] = move.SourcePath, folder.Path
	}
	o.record(actor, project, role, action, resource, metadata)
	return folder, nil
}

func (o *Operations) TrashFile(ctx context.Context, actor Actor, project *model.Project, file *model.File) error {
	const permission = authorization.ActionFileDelete
	resource := authorization.FileResource(project.ID, file.ID)
	role, err := o.require(ctx, actor, resource, permission)
	if err != nil {
		return err
	}
	if err := o.deps.Tree.TrashFile(ctx, project.ID, file.ID, actor.Principal.ID, fileCheck(actor, permission)); err != nil {
		return err
	}
	o.record(actor, project, role, model.AuditFileDelete, resource, model.JSONB{"name": file.Name, "size_bytes": file.SizeBytes})
	return nil
}

func (o *Operations) deleteFolderCheck(actor Actor) authorization.FolderMutationCheck {
	if actor.Access == ProjectAccess {
		return folderCheck(actor, authorization.ActionFolderDelete)
	}
	return o.deps.Authorizer.FolderDeleteCheck(actor.Principal)
}

func (o *Operations) TrashFolder(ctx context.Context, actor Actor, project *model.Project, folder *model.Folder) error {
	resource := authorization.FolderResource(project.ID, folder.ID)
	role, err := o.require(ctx, actor, resource, authorization.ActionFolderDelete)
	if err != nil {
		return err
	}
	if err := o.deps.Tree.TrashFolder(ctx, project.ID, folder.ID, actor.Principal.ID, o.deleteFolderCheck(actor)); err != nil {
		return err
	}
	o.record(actor, project, role, model.AuditFolderDelete, resource, model.JSONB{"name": folder.Name, "path": folder.Path})
	return nil
}

func (o *Operations) Restore(ctx context.Context, actor Actor, project *model.Project, entry *repository.TrashEntry) (string, error) {
	const permission = authorization.ActionTrashRestore
	resource := authorization.Resource{Kind: authorization.ResourceKind(entry.Kind), ProjectID: project.ID, ID: entry.ID}
	if _, err := o.require(ctx, actor, resource, permission); err != nil {
		return "", err
	}
	name, err := o.deps.Tree.RestoreTrashEntry(ctx, project.ID, entry.ID, entry.Kind, func(ctx context.Context, access authorization.TxAccess) error {
		return authorization.RequireMutation(ctx, actor.Principal, authorization.ProjectResource(project.ID), access, permission)
	})
	if err != nil {
		return "", err
	}
	action := model.AuditFileRestore
	if entry.Kind == model.ResourceTypeFolder {
		action = model.AuditFolderRestore
	}
	o.record(actor, project, "", action, resource, model.JSONB{"original_path": entry.OriginalPath, "restored_as": name})
	return name, nil
}

func (o *Operations) Purge(ctx context.Context, actor Actor, project *model.Project, id uuid.UUID) error {
	const permission = authorization.ActionTrashPurge
	if _, err := o.require(ctx, actor, authorization.ProjectResource(project.ID), permission); err != nil {
		return err
	}
	entry, err := o.deps.Tree.GetTrashEntry(ctx, project.ID, id)
	if err != nil {
		return err
	}
	keys, err := o.deps.Tree.Purge(ctx, project.ID, id, entry.Kind, func(ctx context.Context, access authorization.TxAccess) error {
		return authorization.RequireMutation(ctx, actor.Principal, authorization.ProjectResource(project.ID), access, permission)
	})
	if err != nil {
		return err
	}
	action := model.AuditFilePurge
	if entry.Kind == model.ResourceTypeFolder {
		action = model.AuditFolderPurge
	}
	resource := authorization.Resource{Kind: authorization.ResourceKind(entry.Kind), ProjectID: project.ID, ID: id}
	o.record(actor, project, "", action, resource, model.JSONB{"original_path": entry.OriginalPath, "objects": len(keys)})
	return nil
}
