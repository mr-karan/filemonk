package files

import (
	"context"
	"errors"
	"path"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func (o *Operations) CreateFolder(ctx context.Context, actor Actor, project *model.Project, parentID *uuid.UUID, name string, ttl *int) (*model.Folder, error) {
	return o.CreateFolderAt(ctx, actor, project, parentID, "", name, ttl)
}

func (o *Operations) CreateFolderAt(ctx context.Context, actor Actor, project *model.Project, parentID *uuid.UUID, parentPath, name string, ttl *int) (*model.Folder, error) {
	if name == "" {
		return nil, ErrMissingName
	}
	if !ValidName(name) {
		return nil, ErrInvalidName
	}
	if err := o.validateFolderTTL(project, ttl); err != nil {
		return nil, err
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
	audit := func(folder *model.Folder) *model.AuditLog {
		metadata := folder.AuditMetadata()
		if ttl != nil {
			metadata["default_ttl_days"] = *ttl
		}
		return auditLog(actor, project, role, model.AuditFolderCreate, authorization.FolderResource(project.ID, folder.ID), metadata)
	}
	if err := o.deps.Tree.CreateFolder(ctx, folder, atFolder(parentPath, folderCheck(actor, permission)), audit); err != nil {
		return nil, err
	}
	return folder, nil
}

func (o *Operations) validateFolderTTL(project *model.Project, ttl *int) error {
	if err := o.deps.Limits.ValidateProjectTTLDays(project, ttl); err != nil {
		return err
	}
	if ttl != nil && *ttl <= 0 {
		return ErrInvalidTTL
	}
	return nil
}

func fileChangeActions(changes repository.FileChanges) []authorization.Action {
	var actions []authorization.Action
	if changes.Name != nil {
		actions = append(actions, authorization.ActionFileRename)
	}
	if changes.FolderID != nil {
		actions = append(actions, authorization.ActionFileMove)
	}
	if changes.Metadata != nil || changes.TTLDays != nil || changes.ExpiresAt != nil || changes.ClearTTL {
		actions = append(actions, authorization.ActionFileMetadataEdit)
	}
	return actions
}

func (o *Operations) ChangeFile(ctx context.Context, actor Actor, project *model.Project, previous *model.File, changes repository.FileChanges) (*model.File, error) {
	return o.ChangeFileAt(ctx, actor, project, previous, "", changes)
}

// ChangeFileAt fails if the file is no longer in the folder at parentPath. An
// empty parentPath allows any folder.
func (o *Operations) ChangeFileAt(ctx context.Context, actor Actor, project *model.Project, previous *model.File, parentPath string, changes repository.FileChanges) (*model.File, error) {
	actions := fileChangeActions(changes)
	if len(actions) == 0 {
		return nil, ErrNoChanges
	}
	role, err := o.require(ctx, actor, authorization.FileResource(project.ID, previous.ID), actions[0], actions[1:]...)
	if err != nil {
		return nil, err
	}
	return o.applyFileChanges(ctx, actor, project, previous, parentPath, changes, nil, role, actions)
}

func (o *Operations) applyFileChanges(ctx context.Context, actor Actor, project *model.Project, previous *model.File, parentPath string, changes repository.FileChanges, move *repository.EntryMove, role string, actions []authorization.Action) (*model.File, error) {
	if changes.Name != nil && !ValidName(*changes.Name) {
		return nil, ErrInvalidName
	}
	if changes.TTLDays != nil {
		if err := o.deps.Limits.ValidateProjectTTLDays(project, changes.TTLDays); err != nil {
			return nil, err
		}
		if *changes.TTLDays <= 0 {
			return nil, ErrInvalidFileTTL
		}
		if changes.ExpiresAt != nil || changes.ClearTTL {
			return nil, ErrConflictingFileExpiry
		}
		at := time.Now().UTC().AddDate(0, 0, *changes.TTLDays)
		changes.ExpiresAt = &at
	} else if err := o.deps.Limits.ValidateFileExpiry(project, changes.ExpiresAt, changes.ClearTTL); err != nil {
		return nil, err
	}
	policy := o.UploadPolicy()
	check := fileCheck(actor, actions[0], actions[1:]...)
	audit := func(file *repository.FileChangeResult) *model.AuditLog {
		action := model.AuditFileMetadata
		metadata := file.AuditMetadata(file.DestinationFolderPath)
		metadata["old_name"], metadata["new_name"] = file.SourceName, file.Name
		if changes.Metadata != nil {
			metadata["metadata_changed"] = true
		}
		if changes.ExpiresAt != nil || changes.ClearTTL {
			metadata["expires_at"] = file.ExpiresAt
		}
		switch {
		case changes.FolderID != nil || move != nil:
			action = model.AuditFileMove
		case changes.Name != nil:
			action = model.AuditFileRename
		}
		if action != model.AuditFileMetadata {
			metadata["from"], metadata["to"] = file.SourcePath, metadata["path"]
		}
		return auditLog(actor, project, role, action, authorization.FileResource(project.ID, file.ID), metadata)
	}
	var file *repository.FileChangeResult
	var err error
	if move != nil {
		check = authorization.AllFileMutationChecks(check, atFile(previous, path.Dir(move.SourcePath)))
		file, err = o.deps.Tree.MoveFile(ctx, project.ID, previous.ID, *move, policy.Allows, check, audit)
	} else {
		if parentPath != "" {
			check = authorization.AllFileMutationChecks(check, atFile(previous, parentPath))
		}
		changes.NameAllowed = policy.Allows
		file, err = o.deps.Tree.UpdateFile(ctx, project.ID, previous.ID, changes, check, audit)
		if errors.Is(err, repository.ErrMovePathChanged) {
			err = ErrFolderMoved
		}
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
	return file.File, nil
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
	return o.ChangeFolderAt(ctx, actor, project, previous, "", changes)
}

// ChangeFolderAt fails if the folder is no longer at folderPath. An empty
// folderPath allows any place.
func (o *Operations) ChangeFolderAt(ctx context.Context, actor Actor, project *model.Project, previous *model.Folder, folderPath string, changes repository.FolderChanges) (*model.Folder, error) {
	resource := authorization.FolderResource(project.ID, previous.ID)
	actions := folderChangeActions(changes)
	if len(actions) == 0 {
		return nil, ErrNoChanges
	}
	role, err := o.require(ctx, actor, resource, actions[0], actions[1:]...)
	if err != nil {
		return nil, err
	}
	return o.applyFolderChanges(ctx, actor, project, previous, folderPath, changes, nil, role, actions)
}

func (o *Operations) applyFolderChanges(ctx context.Context, actor Actor, project *model.Project, previous *model.Folder, folderPath string, changes repository.FolderChanges, move *repository.EntryMove, role string, actions []authorization.Action) (*model.Folder, error) {
	if changes.Name != nil && !ValidName(*changes.Name) {
		return nil, ErrInvalidName
	}
	if err := o.deps.Limits.ValidateProjectTTLDays(project, changes.DefaultTTLDays); err != nil {
		return nil, err
	}
	if !changes.ClearTTL && changes.DefaultTTLDays != nil && *changes.DefaultTTLDays <= 0 {
		return nil, ErrInvalidTTL
	}
	check := atFolder(folderPath, folderCheck(actor, actions[0], actions[1:]...))
	audit := func(folder *repository.FolderChangeResult) *model.AuditLog {
		action := model.AuditFolderMetadata
		if changes.Name != nil {
			action = model.AuditFolderRename
		}
		if changes.ParentID != nil || move != nil {
			action = model.AuditFolderMove
		}
		metadata := folder.AuditMetadata()
		if action != model.AuditFolderMetadata {
			metadata["from"], metadata["to"] = folder.SourcePath, folder.Path
		}
		if changes.DefaultTTLDays != nil || changes.ClearTTL {
			metadata["default_ttl_days"] = folder.DefaultTTLDays
		}
		return auditLog(actor, project, role, action, authorization.FolderResource(project.ID, folder.ID), metadata)
	}
	var folder *repository.FolderChangeResult
	var err error
	if move != nil {
		folder, err = o.deps.Tree.MoveFolder(ctx, project.ID, previous.ID, *move, check, audit)
	} else {
		folder, err = o.deps.Tree.UpdateFolder(ctx, project.ID, previous.ID, changes, check, audit)
		if errors.Is(err, repository.ErrMovePathChanged) {
			err = ErrFolderMoved
		}
	}
	if err != nil {
		return nil, err
	}
	return folder.Folder, nil
}

func (o *Operations) TrashFile(ctx context.Context, actor Actor, project *model.Project, file *model.File) error {
	return o.TrashFileAt(ctx, actor, project, file, "")
}

func (o *Operations) TrashFileAt(ctx context.Context, actor Actor, project *model.Project, file *model.File, parentPath string) error {
	const permission = authorization.ActionFileDelete
	resource := authorization.FileResource(project.ID, file.ID)
	role, err := o.require(ctx, actor, resource, permission)
	if err != nil {
		return err
	}
	check := fileCheck(actor, permission)
	if parentPath != "" {
		check = authorization.AllFileMutationChecks(check, atFile(file, parentPath))
	}
	return o.deps.Tree.TrashFile(ctx, project.ID, file.ID, actor.Principal.ID, check, func(file *repository.FileWithPath) *model.AuditLog {
		return auditLog(actor, project, role, model.AuditFileDelete, resource, file.AuditMetadata(file.FolderPath))
	})
}

func (o *Operations) deleteFolderCheck(actor Actor) authorization.FolderMutationCheck {
	if actor.Access == ProjectAccess {
		return folderCheck(actor, authorization.ActionFolderDelete)
	}
	return o.deps.Authorizer.FolderDeleteCheck(actor.Principal, actor.Access == SharedAccess)
}

func (o *Operations) TrashFolder(ctx context.Context, actor Actor, project *model.Project, folder *model.Folder) error {
	resource := authorization.FolderResource(project.ID, folder.ID)
	role, err := o.require(ctx, actor, resource, authorization.ActionFolderDelete)
	if err != nil {
		return err
	}
	return o.deps.Tree.TrashFolder(ctx, project.ID, folder.ID, actor.Principal.ID, atFolder(folder.Path, o.deleteFolderCheck(actor)), func(folder *model.Folder) *model.AuditLog {
		return auditLog(actor, project, role, model.AuditFolderDelete, resource, folder.AuditMetadata())
	})
}

func (o *Operations) Restore(ctx context.Context, actor Actor, project *model.Project, entry *repository.TrashEntry) (string, error) {
	const permission = authorization.ActionTrashRestore
	resource := authorization.Resource{Kind: authorization.ResourceKind(entry.Kind), ProjectID: project.ID, ID: entry.ID}
	if _, err := o.require(ctx, actor, resource, permission); err != nil {
		return "", err
	}
	action := model.AuditFileRestore
	if entry.Kind == model.ResourceTypeFolder {
		action = model.AuditFolderRestore
	}
	restored, err := o.deps.Tree.RestoreTrashEntry(ctx, project.ID, entry.ID, entry.Kind, o.deps.Limits.FileExpiryLimit(project), func(ctx context.Context, access authorization.TxAccess) error {
		return mutationCheck(ctx, actor, authorization.ProjectResource(project.ID), access, permission)
	}, func(restored repository.RestoredEntry) *model.AuditLog {
		return auditLog(actor, project, "", action, resource, model.JSONB{"name": restored.Name, "path": restored.Path, "from": entry.OriginalPath, "to": restored.Path})
	})
	if err != nil {
		return "", err
	}
	return restored.Name, nil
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
	action := model.AuditFilePurge
	if entry.Kind == model.ResourceTypeFolder {
		action = model.AuditFolderPurge
	}
	resource := authorization.Resource{Kind: authorization.ResourceKind(entry.Kind), ProjectID: project.ID, ID: id}
	return o.deps.Tree.Purge(ctx, project.ID, id, entry.Kind, func(ctx context.Context, access authorization.TxAccess) error {
		return mutationCheck(ctx, actor, authorization.ProjectResource(project.ID), access, permission)
	}, func(keys []string) *model.AuditLog {
		return auditLog(actor, project, "", action, resource, model.JSONB{"name": entry.Name, "path": entry.OriginalPath, "objects": len(keys)})
	})
}
