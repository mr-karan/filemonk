package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	FolderID   uuid.UUID
	FolderPath string
	// NewFolders are created below the folder once the content is stored, so
	// that a refused upload leaves none behind. They need FolderPath.
	NewFolders     []string
	Name           string
	Size           int64
	MimeType       string
	Body           io.Reader
	ConflictPolicy model.UploadConflictPolicy
	// ExpectedRevisionID makes a replacement fail unless the file is still at
	// this revision.
	ExpectedRevisionID uuid.UUID
	TTLDays            *int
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

func (o *Operations) ParseUploadTTL(project *model.Project, rawDays string, clear bool) (*int, error) {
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
	if err := o.deps.Limits.ValidateProjectTTLDays(project, &days); err != nil {
		return nil, err
	}
	if !clear && days <= 0 {
		return nil, &UploadSessionError{Issue: UploadInvalid, Message: "invalid ttl_days: must be greater than 0", Cause: ErrInvalidTTL}
	}
	return &days, nil
}

// Upload also reports whether it stored anything: a replacement with the same
// content keeps the current version.
func (o *Operations) Upload(ctx context.Context, actor Actor, project *model.Project, input Upload) (file *model.File, stored bool, err error) {
	role, err := o.AuthorizeUpload(ctx, actor, project.ID, input.FolderID)
	if err != nil {
		return nil, false, err
	}
	check := folderCheck(actor, authorization.ActionFileUpload)
	if len(input.NewFolders) == 0 {
		check = atFolder(input.FolderPath, check)
	}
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
		return nil, false, err
	}
	if err := o.deps.Limits.ValidateProjectTTLDays(project, input.TTLDays); err != nil {
		return nil, false, err
	}
	if err := o.validateSize(ctx, actor, project.ID, input.Size); err != nil {
		return nil, false, err
	}
	if input.MimeType == "" {
		input.MimeType = "application/octet-stream"
	}
	file = &model.File{
		ID: repository.NewUUID(), FolderID: input.FolderID, Name: input.Name, SizeBytes: input.Size,
		MimeType: input.MimeType, StorageKey: storage.NewObjectKey(project.ID), Metadata: metadata, UploadedBy: uploader,
	}
	var makeFolders func(context.Context) error
	if len(input.NewFolders) > 0 {
		if _, err := o.require(ctx, actor, authorization.FolderResource(project.ID, input.FolderID), authorization.ActionFolderCreate); err != nil {
			return nil, false, err
		}
		permission, createdPath := check, ""
		makeFolders = func(ctx context.Context) error {
			folder, err := o.makeFolders(ctx, actor, project, input.FolderID, input.FolderPath, input.NewFolders)
			if err != nil {
				return err
			}
			file.FolderID, createdPath = folder.ID, folder.Path
			return nil
		}
		check = func(ctx context.Context, current authorization.FolderSnapshot, access authorization.TxAccess) error {
			return atFolder(createdPath, permission)(ctx, current, access)
		}
	}
	if input.ConflictPolicy == model.UploadConflictReplace {
		var current *model.File
		if makeFolders == nil {
			if current, err = o.deps.Tree.GetByNameInFolder(ctx, input.FolderID, input.Name); err != nil {
				return nil, false, err
			}
		}
		if current != nil {
			expected := current.RevisionID
			if input.ExpectedRevisionID != uuid.Nil {
				expected = input.ExpectedRevisionID
			}
			if expected == current.RevisionID {
				same, err := o.hasSameContent(ctx, project, current, input)
				if err != nil {
					return nil, false, err
				}
				if same {
					_, err := o.require(ctx, actor, authorization.FileResource(project.ID, current.ID), authorization.ActionFileUpload, authorization.ActionFileDelete)
					if err != nil {
						return nil, false, err
					}
					return current, false, nil
				}
			}
			file, err := o.replace(ctx, actor, project, replacement{
				fileID: current.ID, expected: expected, ttl: input.TTLDays, parentPath: input.FolderPath, next: file, body: input.Body,
				action: action, upload: &input,
			})
			return file, err == nil, err
		}
		if input.ExpectedRevisionID != uuid.Nil {
			return nil, false, repository.ErrRevisionConflict
		}
	}
	audit := func(file *repository.FileWithPath) *model.AuditLog {
		return auditLog(actor, project, role, action, authorization.FileResource(project.ID, file.ID),
			uploadAuditMetadata(file, input.Name, input.ConflictPolicy, nil))
	}
	if err := o.writeNew(ctx, project, file, check, makeFolders, input.Body, "", nil, input.ConflictPolicy, input.TTLDays, audit); err != nil {
		if actor.Access == LinkAccess && errors.Is(err, repository.ErrUploadFolderGone) {
			return nil, false, ErrShareLinkNoLongerUsable
		}
		return nil, false, err
	}
	return file, true, nil
}

func uploadAuditMetadata(file *repository.FileWithPath, requested string, policy model.UploadConflictPolicy, previous *uuid.UUID) model.JSONB {
	metadata := file.AuditMetadata(file.FolderPath)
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

func (o *Operations) writeNew(ctx context.Context, project *model.Project, file *model.File, check authorization.FolderMutationCheck, makeFolders func(context.Context) error, body io.Reader, sourceKey string, replacement *repository.EntryMove, policy model.UploadConflictPolicy, ttl *int, audit repository.AuditEvent[*repository.FileWithPath]) error {
	publish := func(ctx context.Context) error {
		if makeFolders != nil {
			if err := makeFolders(ctx); err != nil {
				return err
			}
		}
		expiresAt, err := o.deps.Limits.ExpiresAt(ctx, project, file.FolderID, ttl)
		if err != nil {
			return err
		}
		file.ExpiresAt = expiresAt
		if replacement != nil {
			return o.deps.Tree.CreateFileReplacing(ctx, project.ID, file, check, *replacement, audit)
		}
		return o.deps.Tree.CreateFileWithConflictPolicy(ctx, project.ID, file, check, policy, audit)
	}
	reservation := repository.WriteQuotaReservation{}
	if replacement != nil {
		reservation.RemoveEntry = &replacement.Replacement.ID
	}
	return o.writeObject(ctx, project, file, body, sourceKey, reservation, publish)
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
	parentPath string
	fileID     uuid.UUID
	expected   uuid.UUID
	ttl        *int
	next       *model.File
	body       io.Reader
	sourceKey  string
	move       *contentMove
	action     model.AuditAction
	metadata   model.JSONB
	upload     *Upload
}

type contentMove struct {
	source, destination *model.File
	parentPath          string
	sourceActions       []authorization.Action
}

func (o *Operations) ReplaceUpload(ctx context.Context, actor Actor, project *model.Project, file *model.File, input Upload) (*model.File, error) {
	if _, err := o.AuthorizeUpload(ctx, actor, project.ID, input.FolderID); err != nil {
		return nil, err
	}
	if err := o.ValidateUploadName(input.Name); err != nil {
		return nil, err
	}
	if err := o.deps.Limits.ValidateProjectTTLDays(project, input.TTLDays); err != nil {
		return nil, err
	}
	if err := o.validateSize(ctx, actor, project.ID, input.Size); err != nil {
		return nil, err
	}
	return o.replace(ctx, actor, project, replacement{
		fileID: file.ID, expected: file.RevisionID, ttl: input.TTLDays, parentPath: input.FolderPath,
		next: &model.File{FolderID: input.FolderID, Name: input.Name, SizeBytes: input.Size, MimeType: input.MimeType, UploadedBy: actor.Principal.ID},
		body: input.Body, action: model.AuditFileUpload,
		upload: &Upload{Name: input.Name, ConflictPolicy: model.UploadConflictReplace},
	})
}

func (o *Operations) RestoreRevision(ctx context.Context, actor Actor, project *model.Project, revision *model.RevisionObject, expected uuid.UUID) (*model.File, error) {
	return o.replace(ctx, actor, project, replacement{
		fileID: revision.FileID, expected: expected,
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
	if request.parentPath != "" {
		target = authorization.AllFileMutationChecks(target, atFile(request.next, request.parentPath))
	}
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
	audit := func(current *repository.FileWithPath) *model.AuditLog {
		var metadata model.JSONB
		if request.upload != nil {
			metadata = uploadAuditMetadata(current, request.upload.Name, request.upload.ConflictPolicy, &request.expected)
		} else {
			metadata = current.AuditMetadata(current.FolderPath)
		}
		metadata["revision_id"] = current.RevisionID
		metadata["revision_number"] = current.RevisionNumber
		metadata["previous_revision_id"] = request.expected
		metadata["replaced"] = true
		maps.Copy(metadata, request.metadata)
		if request.action == model.AuditFileMove || request.action == model.AuditFileCopy {
			metadata["to"] = metadata["path"]
		}
		return auditLog(actor, project, role, request.action, resource, metadata)
	}
	publish := func(ctx context.Context) error {
		expiresAt, err := o.deps.Limits.RevisionExpiresAt(project, request.ttl)
		if err != nil {
			return err
		}
		request.next.ExpiresAt = expiresAt
		versionLimit := o.deps.Settings.Get().FileVersionLimit
		if move := request.move; move != nil {
			return o.deps.Tree.ReplaceFileByMove(ctx, project.ID, move.destination, move.source, request.next, versionLimit, target,
				authorization.AllFileMutationChecks(fileCheck(actor, authorization.ActionFileDelete, move.sourceActions...), atFile(move.source, move.parentPath)), actor.auditFacts(), audit)
		}
		return o.deps.Tree.ReplaceFileContentWithinQuota(ctx, project.ID, request.fileID, request.next, request.expected, versionLimit, target, actor.auditFacts(), audit)
	}
	revision := &repository.RevisionReservation{
		FileID: request.fileID, ExpectedRevisionID: request.expected, VersionLimit: o.deps.Settings.Get().FileVersionLimit,
	}
	reservation := repository.WriteQuotaReservation{Revision: revision}
	if request.move != nil {
		reservation.RemoveEntry = &request.move.source.ID
	}
	err = o.writeObject(ctx, project, request.next, request.body, request.sourceKey, reservation, publish)
	if err != nil {
		return nil, err
	}
	return request.next, nil
}

// hasSameContent reports whether replacing current with the upload would change
// nothing. It reads the stored object too, because sending the same file again
// is also how a person repairs a missing or damaged one.
func (o *Operations) hasSameContent(ctx context.Context, project *model.Project, current *model.File, input Upload) (bool, error) {
	body, ok := input.Body.(io.ReadSeeker)
	if !ok || current.SizeBytes != input.Size || current.MimeType != input.MimeType {
		return false, nil
	}
	limit, err := o.deps.Limits.RevisionExpiresAt(project, input.TTLDays)
	if err != nil {
		return false, err
	}
	if limit != nil && (current.ExpiresAt == nil || current.ExpiresAt.After(*limit)) {
		return false, nil
	}
	sent, err := checksum(body)
	if err != nil {
		return false, fmt.Errorf("reading upload: %w", err)
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return false, fmt.Errorf("rewinding upload: %w", err)
	}
	if sent != current.ChecksumSHA256 {
		return false, nil
	}
	object, err := o.deps.Storage.GetBackendForProject(project).Get(ctx, current.StorageKey)
	if err != nil {
		return false, nil
	}
	defer func() { _ = object.Close() }()
	stored, err := checksum(object)
	return err == nil && stored == sent, nil
}

func checksum(r io.Reader) (string, error) {
	hasher := sha256.New()
	if _, err := io.Copy(hasher, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
