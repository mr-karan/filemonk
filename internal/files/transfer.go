package files

import (
	"context"
	"errors"
	"path"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

var ErrDestinationExists = errors.New("destination already exists")

type Destination struct {
	Parent    *model.Folder
	Name      string
	Existing  *service.ResolveResult
	Overwrite bool
}

type TransferResult struct {
	Created  bool
	Revision *model.File
}

func (o *Operations) Move(ctx context.Context, actor Actor, project *model.Project, source *service.ResolveResult, dst Destination) (TransferResult, error) {
	if source.Folder != nil {
		if err := repository.CheckMutableFolder(source.Folder.Path); err != nil {
			return TransferResult{}, err
		}
	}
	if dst.Parent == nil {
		return TransferResult{}, repository.ErrInvalidEntryParent
	}
	if !ValidName(dst.Name) {
		return TransferResult{}, ErrInvalidName
	}
	move := repository.EntryMove{ParentID: dst.Parent.ID, ParentPath: dst.Parent.Path, Name: dst.Name}
	created := dst.Existing.Kind == service.ResourceNotFound

	if source.Kind == service.ResourceFile {
		file := source.File
		move.SourcePath = path.Join(source.Parent.Path, file.Name)
		var changes repository.FileChanges
		if dst.Name != file.Name {
			changes.Name = &dst.Name
		}
		if dst.Parent.ID != file.FolderID {
			changes.FolderID = &dst.Parent.ID
		}
		actions := fileChangeActions(changes)
		if len(actions) == 0 {
			return TransferResult{}, unchangedMove(dst.Overwrite)
		}
		role, err := o.require(ctx, actor, authorization.FileResource(project.ID, file.ID), actions[0], actions[1:]...)
		if err != nil {
			return TransferResult{}, err
		}
		if changes.Name != nil {
			policy := o.UploadPolicy()
			if !policy.Allows(dst.Name) {
				return TransferResult{}, &FileTypeError{Name: dst.Name, Policy: policy}
			}
		}
		if err := o.checkMoveDestination(ctx, actor, project, dst, &move); err != nil {
			return TransferResult{}, err
		}
		if dst.Existing.Kind == service.ResourceFile {
			target := dst.Existing.File
			current, err := o.replaceFromFile(ctx, actor, project, file, dst, move.SourcePath, nil, &contentMove{source: file, destination: target, parentPath: source.Parent.Path, sourceActions: actions})
			return TransferResult{Revision: current}, err
		}
		_, err = o.applyFileChanges(ctx, actor, project, file, "", changes, &move, role, actions)
		return TransferResult{Created: created}, err
	}

	folder := source.Folder
	move.SourcePath = folder.Path
	var changes repository.FolderChanges
	if dst.Name != folder.Name {
		changes.Name = &dst.Name
	}
	if folder.ParentID == nil || dst.Parent.ID != *folder.ParentID {
		changes.ParentID = &dst.Parent.ID
	}
	actions := folderChangeActions(changes)
	if len(actions) == 0 {
		return TransferResult{}, unchangedMove(dst.Overwrite)
	}
	role, err := o.require(ctx, actor, authorization.FolderResource(project.ID, folder.ID), actions[0], actions[1:]...)
	if err != nil {
		return TransferResult{}, err
	}
	if err := o.checkMoveDestination(ctx, actor, project, dst, &move); err != nil {
		return TransferResult{}, err
	}
	_, err = o.applyFolderChanges(ctx, actor, project, folder, "", changes, &move, role, actions)
	return TransferResult{Created: created}, err
}

func unchangedMove(overwrite bool) error {
	if !overwrite {
		return ErrDestinationExists
	}
	return ErrSameEntry
}

func (o *Operations) checkMoveDestination(ctx context.Context, actor Actor, project *model.Project, dst Destination, move *repository.EntryMove) error {
	if dst.Existing.Kind == service.ResourceNotFound {
		return nil
	}
	if !dst.Overwrite {
		return ErrDestinationExists
	}
	replace := &repository.MoveReplacement{DeletedBy: actor.Principal.ID}
	switch dst.Existing.Kind {
	case service.ResourceFile:
		replace.ID = dst.Existing.File.ID
		const permission = authorization.ActionFileDelete
		if _, err := o.require(ctx, actor, authorization.FileResource(project.ID, replace.ID), permission); err != nil {
			return err
		}
		replace.FileCheck = authorization.AllFileMutationChecks(fileCheck(actor, permission), atFile(dst.Existing.File, dst.Parent.Path))
	case service.ResourceFolder:
		replace.ID = dst.Existing.Folder.ID
		if _, err := o.require(ctx, actor, authorization.FolderResource(project.ID, replace.ID), authorization.ActionFolderDelete); err != nil {
			return err
		}
		replace.IsFolder, replace.FolderCheck = true, o.deleteFolderCheck(actor)
	default:
		return repository.ErrModifyRoot
	}
	move.Replacement = replace
	return nil
}

func (o *Operations) Copy(ctx context.Context, actor Actor, project *model.Project, source *model.File, dst Destination, sourcePath string, ttl *int) (TransferResult, error) {
	if dst.Parent == nil {
		return TransferResult{}, repository.ErrInvalidEntryParent
	}
	if _, err := o.require(ctx, actor, authorization.FileResource(project.ID, source.ID), authorization.ActionFileRead); err != nil {
		return TransferResult{}, err
	}
	role, err := o.AuthorizeUpload(ctx, actor, project.ID, dst.Parent.ID)
	if err != nil {
		return TransferResult{}, err
	}
	if err := o.ValidateUploadName(dst.Name); err != nil {
		return TransferResult{}, err
	}

	if err := o.deps.Limits.ValidateProjectTTLDays(project, ttl); err != nil {
		return TransferResult{}, err
	}

	created := dst.Existing.Kind == service.ResourceNotFound
	if !created && !dst.Overwrite {
		return TransferResult{}, ErrDestinationExists
	}
	var replacement *repository.EntryMove
	switch dst.Existing.Kind {
	case service.ResourceFile:
		if source.ID == dst.Existing.File.ID {
			return TransferResult{}, ErrSameEntry
		}
		current, err := o.replaceFromFile(ctx, actor, project, source, dst, sourcePath, ttl, nil)
		return TransferResult{Revision: current}, err
	case service.ResourceFolder:
		replacement = &repository.EntryMove{ParentID: dst.Parent.ID, ParentPath: dst.Parent.Path, Name: dst.Name, SourcePath: sourcePath}
		if err := o.checkMoveDestination(ctx, actor, project, dst, replacement); err != nil {
			return TransferResult{}, err
		}
	}

	file := &model.File{
		ID: repository.NewUUID(), FolderID: dst.Parent.ID, Name: dst.Name, SizeBytes: source.SizeBytes,
		MimeType: source.MimeType, StorageKey: storage.NewObjectKey(project.ID), ChecksumSHA256: source.ChecksumSHA256,
		Metadata: model.JSONB{}, UploadedBy: actor.Principal.ID,
	}
	audit := func(file *repository.FileWithPath) *model.AuditLog {
		metadata := file.AuditMetadata(file.FolderPath)
		metadata["from"], metadata["to"] = sourcePath, metadata["path"]
		return auditLog(actor, project, role, model.AuditFileCopy, authorization.FileResource(project.ID, file.ID), metadata)
	}
	if err := o.writeNew(ctx, project, file, atFolder(dst.Parent.Path, folderCheck(actor, authorization.ActionFileUpload)), nil, nil, source.StorageKey, replacement, model.UploadConflictError, ttl, audit); err != nil {
		return TransferResult{}, err
	}
	return TransferResult{Created: created}, nil
}

func (o *Operations) replaceFromFile(ctx context.Context, actor Actor, project *model.Project, source *model.File, dst Destination, sourcePath string, ttl *int, move *contentMove) (*model.File, error) {
	destination := dst.Existing.File
	method, action := "COPY", model.AuditFileCopy
	if move != nil {
		method, action = "MOVE", model.AuditFileMove
	}
	return o.replace(ctx, actor, project, replacement{
		fileID: destination.ID, expected: destination.RevisionID, ttl: ttl, parentPath: dst.Parent.Path,
		next:      &model.File{FolderID: dst.Parent.ID, Name: dst.Name, SizeBytes: source.SizeBytes, MimeType: source.MimeType, ChecksumSHA256: source.ChecksumSHA256, UploadedBy: actor.Principal.ID},
		sourceKey: source.StorageKey, move: move, action: action,
		metadata: model.JSONB{"source_file_id": source.ID, "method": method, "from": sourcePath},
	})
}
