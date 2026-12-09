package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

var (
	ErrFileTooLarge            = errors.New("file too large")
	ErrShareLinkNoLongerUsable = errors.New("share link is no longer usable")
	ErrSameEntry               = errors.New("source and destination are the same entry")
)

type Upload struct {
	FolderID       uuid.UUID
	Name           string
	Size           int64
	MimeType       string
	Body           io.Reader
	ConflictPolicy model.UploadConflictPolicy
	TTLDays        *int
}

const (
	shareUploadCeiling = 2 << 30
	MultipartSlack     = 1 << 20
)

func (o *Operations) ProjectUploadLimit(ctx context.Context, projectID uuid.UUID) int64 {
	return o.deps.Limits.ForProject(ctx, projectID).MaxFileSizeBytes
}

func (o *Operations) SharedUploadLimit(ctx context.Context, projectID uuid.UUID) int64 {
	configured := o.ProjectUploadLimit(ctx, projectID)
	if configured <= 0 {
		return shareUploadCeiling
	}
	return min(configured, shareUploadCeiling)
}

func (o *Operations) ValidateUploadName(name string) error {
	if !ValidName(name) {
		return ErrInvalidName
	}
	return o.validateUploadType(name)
}

func (o *Operations) validateUploadType(name string) error {
	policy := o.UploadPolicy()
	if !policy.Allows(name) {
		return &FileTypeError{Name: name, Policy: policy}
	}
	return nil
}

func (o *Operations) AuthorizeUpload(ctx context.Context, actor Actor, projectID, folderID uuid.UUID) (string, error) {
	return o.require(ctx, actor, authorization.FolderResource(projectID, folderID), authorization.ActionFileUpload)
}

func (o *Operations) ParseUploadTTL(rawDays string, clear bool) (*int, error) {
	var days int
	if !clear {
		if rawDays == "" {
			return nil, nil
		}
		var err error
		days, err = strconv.Atoi(rawDays)
		if err != nil {
			return nil, &UploadSessionError{Issue: UploadInvalid, Message: "invalid ttl_days: must be a number", Cause: err}
		}
	}
	if err := o.deps.Limits.ValidateTTLDays(&days); err != nil {
		return nil, err
	}
	if !clear && days <= 0 {
		return nil, &UploadSessionError{Issue: UploadInvalid, Message: "invalid ttl_days: must be greater than 0", Cause: ErrInvalidTTL}
	}
	return &days, nil
}

func (o *Operations) Upload(ctx context.Context, actor Actor, project *model.Project, input Upload) (*model.File, error) {
	role, err := o.AuthorizeUpload(ctx, actor, project.ID, input.FolderID)
	if err != nil {
		return nil, err
	}
	check := folderCheck(actor, authorization.ActionFileUpload)
	action := model.AuditFileUpload
	uploader := actor.Principal.ID
	metadata := model.JSONB{}
	switch actor.Access {
	case LinkAccess:
		check = UploadLinkStillUsable(actor.Link, o.deps.Settings)
		action = model.AuditShareUpload
		uploader = actor.Link.CreatedBy
		metadata["uploaded_via"] = "share_link"
	case SharedAccess:
		metadata["uploaded_via"] = "share_grant"
	}
	if err := o.ValidateUploadName(input.Name); err != nil {
		return nil, err
	}
	if err := o.deps.Limits.ValidateTTLDays(input.TTLDays); err != nil {
		return nil, err
	}
	if err := o.validateSize(ctx, actor, project.ID, input.Size); err != nil {
		return nil, err
	}
	if actor.Access == LinkAccess {
		if err := o.CheckUploadQuota(ctx, project, input.Size); err != nil {
			return nil, err
		}
	}
	file := &model.File{
		ID: repository.NewUUID(), FolderID: input.FolderID, Name: input.Name, SizeBytes: input.Size,
		MimeType: input.MimeType, StorageKey: storage.NewObjectKey(project.ID), Metadata: metadata, UploadedBy: uploader,
	}
	if input.ConflictPolicy == model.UploadConflictReplace {
		current, err := o.deps.Tree.GetByNameInFolder(ctx, input.FolderID, input.Name)
		if err != nil {
			return nil, err
		}
		if current != nil {
			return o.replace(ctx, actor, project, replacement{
				fileID: current.ID, expected: current.RevisionID, folderID: current.FolderID, ttl: input.TTLDays, next: file, body: input.Body,
				action: action, upload: &input,
			})
		}
	}
	if err := o.writeNew(ctx, project, file, check, input.Body, "", nil, input.ConflictPolicy, input.TTLDays); err != nil {
		if actor.Access == LinkAccess && errors.Is(err, repository.ErrUploadFolderGone) {
			return nil, ErrShareLinkNoLongerUsable
		}
		return nil, err
	}
	o.record(actor, project, role, action, authorization.FileResource(project.ID, file.ID),
		o.uploadAuditMetadata(ctx, file, input.Name, input.ConflictPolicy, nil))
	return file, nil
}

func (o *Operations) uploadAuditMetadata(ctx context.Context, file *model.File, requested string, policy model.UploadConflictPolicy, previous *uuid.UUID) model.JSONB {
	metadata := o.deps.Tree.FileAuditMetadata(ctx, file)
	if policy == "" {
		policy = model.UploadConflictError
	}
	outcome := "created"
	switch {
	case previous != nil:
		outcome = "replaced"
		metadata["previous_revision_id"] = *previous
	case file.Name != requested:
		outcome = "renamed"
	}
	metadata["original_name"] = requested
	metadata["conflict_policy"] = policy
	metadata["conflict_outcome"] = outcome
	metadata["replaced"] = previous != nil
	metadata["revision_id"] = file.RevisionID
	metadata["revision_number"] = file.RevisionNumber
	if file.ExpiresAt != nil {
		metadata["expires_at"] = file.ExpiresAt.UTC()
	}
	return metadata
}

func (o *Operations) validateSize(ctx context.Context, actor Actor, projectID uuid.UUID, size int64) error {
	var limit int64
	if actor.Access == LinkAccess || actor.Access == SharedAccess {
		limit = o.SharedUploadLimit(ctx, projectID)
	} else {
		limit = o.ProjectUploadLimit(ctx, projectID)
	}
	if limit > 0 && size > limit {
		return ErrFileTooLarge
	}
	return nil
}

func (o *Operations) writeNew(ctx context.Context, project *model.Project, file *model.File, check authorization.FolderMutationCheck, body io.Reader, sourceKey string, replacement *repository.EntryMove, policy model.UploadConflictPolicy, ttl *int) error {
	backend := o.deps.Storage.GetBackendForProject(project)
	publish := func(ctx context.Context) error {
		expiresAt, err := o.deps.Limits.ExpiresAt(ctx, project.ID, file.FolderID, ttl)
		if err != nil {
			return err
		}
		file.ExpiresAt = expiresAt
		if replacement != nil {
			return o.deps.Tree.CreateFileReplacing(ctx, project.ID, file, check, *replacement)
		}
		return o.deps.Tree.CreateFileWithConflictPolicy(ctx, project.ID, file, check, policy)
	}
	if body != nil {
		return putAndPublishObject(ctx, o.deps.Deletions, backend, project.StorageBackend, file, body, publish)
	}
	return copyAndPublishObject(ctx, o.deps.Deletions, backend, project.StorageBackend, sourceKey, file.StorageKey, publish)
}

func UploadLinkStillUsable(authorized *model.ShareLink, settings *service.SettingsService) authorization.FolderMutationCheck {
	return func(ctx context.Context, folder authorization.FolderSnapshot, access authorization.TxAccess) error {
		link, err := service.ResolvePublicShareLink(ctx, access.ShareLinkByToken, settings.Get(), authorized.Token, service.ShareLinkUpload)
		if err != nil {
			return fmt.Errorf("re-reading upload link: %w", err)
		}
		if link == nil || link.ID != authorized.ID || link.ResourceID != folder.ID {
			return ErrShareLinkNoLongerUsable
		}
		return nil
	}
}

type replacement struct {
	fileID    uuid.UUID
	expected  uuid.UUID
	folderID  uuid.UUID
	ttl       *int
	next      *model.File
	body      io.Reader
	sourceKey string
	move      *contentMove
	action    model.AuditAction
	metadata  model.JSONB
	upload    *Upload
}

type contentMove struct {
	source, destination *model.File
	sourceActions       []authorization.Action
}

func (o *Operations) ReplaceUpload(ctx context.Context, actor Actor, project *model.Project, file *model.File, input Upload) (*model.File, error) {
	if _, err := o.AuthorizeUpload(ctx, actor, project.ID, input.FolderID); err != nil {
		return nil, err
	}
	if err := o.ValidateUploadName(input.Name); err != nil {
		return nil, err
	}
	if err := o.deps.Limits.ValidateTTLDays(input.TTLDays); err != nil {
		return nil, err
	}
	if err := o.validateSize(ctx, actor, project.ID, input.Size); err != nil {
		return nil, err
	}
	return o.replace(ctx, actor, project, replacement{
		fileID: file.ID, expected: file.RevisionID, folderID: file.FolderID, ttl: input.TTLDays,
		next: &model.File{SizeBytes: input.Size, MimeType: input.MimeType, UploadedBy: actor.Principal.ID},
		body: input.Body, action: model.AuditFileUpload,
		upload: &Upload{Name: input.Name, ConflictPolicy: model.UploadConflictReplace},
	})
}

func (o *Operations) RestoreRevision(ctx context.Context, actor Actor, project *model.Project, revision *model.RevisionObject, expected uuid.UUID) (*model.File, error) {
	return o.replace(ctx, actor, project, replacement{
		fileID: revision.FileID, expected: expected, folderID: revision.FolderID,
		next:      &model.File{SizeBytes: revision.SizeBytes, MimeType: revision.MimeType, ChecksumSHA256: revision.ChecksumSHA256, UploadedBy: actor.Principal.ID},
		sourceKey: revision.StorageKey, action: model.AuditFileRevisionRestore,
		metadata: model.JSONB{"source_revision_id": revision.RevisionID},
	})
}

func (o *Operations) replace(ctx context.Context, actor Actor, project *model.Project, request replacement) (*model.File, error) {
	resource := authorization.FileResource(project.ID, request.fileID)
	role, err := o.require(ctx, actor, resource, authorization.ActionFileUpload, authorization.ActionFileDelete)
	if err != nil {
		return nil, err
	}
	target := fileCheck(actor, authorization.ActionFileUpload, authorization.ActionFileDelete)
	request.next.StorageKey = storage.NewObjectKey(project.ID)
	if request.body == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
	}
	if move := request.move; move != nil {
		source := authorization.FileResource(project.ID, move.source.ID)
		if _, err := o.require(ctx, actor, source, authorization.ActionFileDelete, move.sourceActions...); err != nil {
			return nil, err
		}
	}
	publish := func(ctx context.Context) error {
		expiresAt, err := o.deps.Limits.RevisionExpiresAt(ctx, project.ID, request.folderID, request.ttl)
		if err != nil {
			return err
		}
		request.next.ExpiresAt = expiresAt
		versionLimit := o.deps.Settings.Get().FileVersionLimit
		if move := request.move; move != nil {
			return o.deps.Tree.ReplaceFileByMove(ctx, project.ID, move.destination, move.source, request.next.StorageKey, actor.Principal.ID, request.next.ExpiresAt, versionLimit, target,
				fileCheck(actor, authorization.ActionFileDelete, move.sourceActions...), actor.auditFacts())
		}
		return o.deps.Tree.ReplaceFileContentWithinQuota(ctx, project.ID, request.fileID, request.next, request.expected, versionLimit, target, actor.auditFacts())
	}
	backend := o.deps.Storage.GetBackendForProject(project)
	if request.body != nil {
		err = putAndPublishObject(ctx, o.deps.Deletions, backend, project.StorageBackend, request.next, request.body, publish)
	} else {
		err = copyAndPublishObject(ctx, o.deps.Deletions, backend, project.StorageBackend, request.sourceKey, request.next.StorageKey, publish)
	}
	if err != nil {
		return nil, err
	}
	current, err := o.deps.Tree.GetProjectFile(ctx, request.fileID, project.ID)
	if err != nil {
		return nil, fmt.Errorf("reload replacement: %w", err)
	}
	if current == nil {
		return nil, repository.ErrEntryNotFound
	}
	var metadata model.JSONB
	if request.upload != nil {
		metadata = o.uploadAuditMetadata(ctx, current, request.upload.Name, request.upload.ConflictPolicy, &request.expected)
	} else {
		metadata = o.deps.Tree.FileAuditMetadata(ctx, current)
	}
	metadata["revision_id"] = current.RevisionID
	metadata["revision_number"] = current.RevisionNumber
	metadata["previous_revision_id"] = request.expected
	metadata["replaced"] = true
	maps.Copy(metadata, request.metadata)
	if request.action == model.AuditFileMove || request.action == model.AuditFileCopy {
		metadata["to"] = metadata["path"]
	}
	o.record(actor, project, role, request.action, resource, metadata)
	return current, nil
}

// CheckUploadQuota is advisory. Publication checks quota under the project lock.
func (o *Operations) CheckUploadQuota(ctx context.Context, project *model.Project, size int64) error {
	limits, err := o.deps.Projects.ResolveLimits(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("resolving storage quota: %w", err)
	}
	if limits.StorageQuotaBytes == nil {
		return nil
	}
	used, err := o.deps.Projects.GetStorageUsed(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("checking storage quota: %w", err)
	}
	if size > *limits.StorageQuotaBytes-used {
		return repository.ErrQuotaExceeded
	}
	return nil
}
