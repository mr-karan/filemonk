package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

var ErrReplacementForbidden = errors.New("replacement requires upload and delete permissions")

func (o *Operations) AuthorizeReplacement(ctx context.Context, actor Actor, projectID uuid.UUID, upload *model.IncompleteUpload) error {
	if upload.ReplaceFileID == nil {
		return nil
	}
	_, err := o.require(ctx, actor, authorization.FileResource(projectID, *upload.ReplaceFileID), authorization.ActionFileUpload, authorization.ActionFileDelete)
	if authorization.IsDenied(err) {
		return ErrReplacementForbidden
	}
	return err
}

func (o *Operations) PublishStaged(ctx context.Context, actor Actor, project *model.Project, upload *model.IncompleteUpload,
	lease uuid.UUID, repo *repository.IncompleteUploadRepository, body io.Reader, checksum string) (*model.File, error) {
	policy := o.UploadPolicy()
	if !policy.Allows(upload.Filename) {
		return nil, &FileTypeError{Name: upload.Filename, Policy: policy}
	}
	if upload.ReplaceFileID == nil {
		if _, err := o.deps.Tree.PlanUploadName(ctx, upload.FolderID, upload.Filename, upload.ConflictPolicy); err != nil {
			return nil, err
		}
		if err := o.CheckUploadQuota(ctx, project, upload.SizeBytes); err != nil {
			return nil, err
		}
	}

	key := storage.NewObjectKey(project.ID)
	if err := repo.RegisterBlock(ctx, upload.ID, lease, repository.UploadBlock{
		StorageKey: key, Offset: upload.SizeBytes, Size: max(1, upload.SizeBytes),
	}, project.StorageBackend); err != nil {
		return nil, err
	}
	backend := o.deps.Storage.GetBackendForProject(project)
	verified := sha256.New()
	if err := backend.Put(ctx, key, io.TeeReader(body, verified), upload.SizeBytes, upload.MimeType); err != nil {
		return nil, fmt.Errorf("assembling staged upload: %w", err)
	}
	if hex.EncodeToString(verified.Sum(nil)) != checksum {
		return nil, errors.New("staged upload checksum mismatch")
	}
	file := &model.File{
		FolderID: upload.FolderID, Name: upload.Filename, SizeBytes: upload.SizeBytes,
		MimeType: upload.MimeType, StorageKey: key, ChecksumSHA256: checksum,
		Metadata: model.JSONB{}, UploadedBy: upload.UploadedBy,
		ExpiresAt: o.deps.Limits.ExpiresAt(ctx, project.ID, upload.FolderID, upload.TTLDays),
	}
	target := fileCheck(actor, authorization.ActionFileUpload, authorization.ActionFileDelete)
	destination := folderCheck(actor, authorization.ActionFileUpload)
	err := o.deps.Tree.PublishUpload(ctx, project.ID, upload.ID, lease, file, o.deps.Settings.Get().FileVersionLimit, target, destination)
	if upload.ReplaceFileID != nil && authorization.IsDenied(err) {
		return nil, ErrReplacementForbidden
	}
	if err != nil {
		return nil, err
	}
	o.record(actor, "", model.AuditFileUpload, authorization.FileResource(project.ID, file.ID),
		model.JSONB{"name": file.Name, "original_name": upload.Filename, "conflict_policy": upload.ConflictPolicy, "size_bytes": upload.SizeBytes, "revision_id": file.RevisionID})
	return file, nil
}
