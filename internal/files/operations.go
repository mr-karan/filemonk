// Package files owns authorization, validation, and audit for file and folder operations.
package files

import (
	"context"
	"errors"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

type Access uint8

const (
	ProjectAccess Access = iota
	SharedAccess
	ResourceAccess
	LinkAccess
)

type Actor struct {
	Principal authorization.Principal
	Facts     model.RequestFacts
	Access    Access
	Via       string
	Link      *model.ShareLink
}

type Dependencies struct {
	Tree       *repository.TreeStore
	Projects   *repository.ProjectRepository
	Authorizer *authorization.Evaluator
	Audit      *service.AuditService
	Settings   *service.SettingsService
	Limits     *service.LimitsService
	Storage    *storage.Manager
	Deletions  *repository.ObjectDeletionRepository
	ShareLinks *repository.ShareRepository
}

type Operations struct {
	deps Dependencies
}

func New(deps Dependencies) *Operations {
	return &Operations{deps: deps}
}

func (o *Operations) require(ctx context.Context, actor Actor, resource authorization.Resource, action authorization.Action, additional ...authorization.Action) (string, error) {
	switch actor.Access {
	case SharedAccess:
		return o.deps.Authorizer.RequireShared(ctx, actor.Principal, resource, action, additional...)
	case LinkAccess:
		return "", o.requireLink(ctx, actor, resource, action)
	default:
		return "", o.deps.Authorizer.Require(ctx, actor.Principal, action, actor.authorizationResource(resource), additional...)
	}
}

func (a Actor) authorizationResource(resource authorization.Resource) authorization.Resource {
	if a.Access == ProjectAccess {
		return authorization.ProjectResource(resource.ProjectID)
	}
	return resource
}

func mutationCheck(ctx context.Context, actor Actor, resource authorization.Resource, access authorization.TxAccess, action authorization.Action, additional ...authorization.Action) error {
	return authorization.RequireMutation(ctx, actor.Principal, actor.authorizationResource(resource), access, actor.Access == SharedAccess, action, additional...)
}

func fileCheck(actor Actor, action authorization.Action, additional ...authorization.Action) authorization.FileMutationCheck {
	return func(ctx context.Context, file authorization.FileSnapshot, access authorization.TxAccess) error {
		return mutationCheck(ctx, actor, authorization.FileResource(file.ProjectID, file.ID), access, action, additional...)
	}
}

func folderCheck(actor Actor, action authorization.Action, additional ...authorization.Action) authorization.FolderMutationCheck {
	return func(ctx context.Context, folder authorization.FolderSnapshot, access authorization.TxAccess) error {
		return mutationCheck(ctx, actor, authorization.FolderResource(folder.ProjectID, folder.ID), access, action, additional...)
	}
}

// record queues an event for an action that changed nothing. A change passes
// auditLog to the repository, which writes it in the change's transaction.
func (o *Operations) record(actor Actor, project *model.Project, role string, action model.AuditAction, resource authorization.Resource, metadata model.JSONB) {
	o.deps.Audit.Log(actor.auditFacts(), auditEntry(actor, project, role, action, resource, metadata))
}

func auditLog(actor Actor, project *model.Project, role string, action model.AuditAction, resource authorization.Resource, metadata model.JSONB) *model.AuditLog {
	return service.NewAuditLog(actor.auditFacts(), auditEntry(actor, project, role, action, resource, metadata))
}

func auditEntry(actor Actor, project *model.Project, role string, action model.AuditAction, resource authorization.Resource, metadata model.JSONB) service.AuditEntry {
	if actor.Access == SharedAccess {
		metadata["shared"] = true
		metadata["role"] = role
	}
	entry := service.AuditEntry{
		UserID: actor.Facts.UserID, ActorLabel: actor.Facts.ActorLabel,
		Action: action, ResourceType: string(resource.Kind), ResourceID: resource.ID,
		ProjectID: project.ID, ProjectLabel: project.Name, Metadata: metadata,
	}
	if actor.Access == LinkAccess {
		for key, value := range actor.Link.AuditMetadata() {
			if key == "expires_at" {
				key = "link_expires_at"
			}
			metadata[key] = value
		}
		entry.UserID = nil
		entry.ActorLabel = "anonymous via share link"
	}
	return entry
}

func (actor Actor) auditFacts() model.RequestFacts {
	facts := actor.Facts
	if actor.Via != "" {
		facts.Via = actor.Via
	}
	if actor.Access == LinkAccess {
		facts.Via = "share_link"
	}
	return facts
}

var (
	ErrNoChanges             = errors.New("no changes requested")
	ErrInvalidName           = errors.New("invalid name")
	ErrMissingName           = errors.New("name is required")
	ErrInvalidTTL            = errors.New("default_ttl_days must be greater than 0")
	ErrInvalidFileTTL        = errors.New("ttl_days must be greater than 0")
	ErrConflictingFileExpiry = errors.New("ttl_days cannot be combined with expires_at or clear_ttl")
)

type FileTypeError struct {
	Name   string
	Policy service.UploadPolicy
}

func (e *FileTypeError) Error() string { return "file type not allowed" }
func (e *FileTypeError) Unwrap() error { return repository.ErrFileNameNotAllowed }

func (o *Operations) UploadPolicy() service.UploadPolicy {
	return o.deps.Settings.UploadPolicy()
}

func ValidName(name string) bool {
	if len(name) == 0 || len(name) > 255 || name == "." || name == ".." || !utf8.ValidString(name) {
		return false
	}
	// DAV display names must be representable in XML 1.0.
	for _, c := range name {
		if c == '/' || c == '\\' || (c < 0x20 && c != '\t' && c != '\n' && c != '\r') || c == 0xfffe || c == 0xffff {
			return false
		}
	}
	return true
}

// Path-based writes must still refer to the entry resolved before the request
// waited for storage or for the project lock.
func atFile(file *model.File, parentPath string) authorization.FileMutationCheck {
	return func(_ context.Context, current authorization.FileSnapshot, _ authorization.TxAccess) error {
		if current.FolderID != file.FolderID || current.Name != file.Name || current.FolderPath != parentPath || (file.RevisionID != uuid.Nil && current.RevisionID != file.RevisionID) {
			return repository.ErrRevisionConflict
		}
		return nil
	}
}

func atFolder(path string, check authorization.FolderMutationCheck) authorization.FolderMutationCheck {
	if path == "" {
		return check
	}
	return func(ctx context.Context, current authorization.FolderSnapshot, access authorization.TxAccess) error {
		if err := check(ctx, current, access); err != nil {
			return err
		}
		if current.Path != path {
			return repository.ErrRevisionConflict
		}
		return nil
	}
}
