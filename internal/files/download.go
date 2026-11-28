package files

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const downloadPresignTTL = 2 * time.Minute

type Download struct {
	Content model.FileContent
	Backend storage.Backend

	ops      *Operations
	actor    Actor
	role     string
	resource authorization.Resource
	revision uuid.UUID
	project  *model.Project
}

func (o *Operations) Download(ctx context.Context, actor Actor, project *model.Project, fileID uuid.UUID, content model.FileContent, revision uuid.UUID) (*Download, error) {
	if actor.Access == LinkAccess && revision != uuid.Nil {
		return nil, ErrOutsideLink
	}
	resource := authorization.FileResource(project.ID, fileID)
	role, err := o.require(ctx, actor, resource, authorization.ActionFileDownload)
	if err != nil {
		return nil, err
	}
	return &Download{Content: content, Backend: o.deps.Storage.GetBackendForProject(project), ops: o, actor: actor, role: role, resource: resource, revision: revision, project: project}, nil
}

func (d *Download) Record(ctx context.Context, entry string) error {
	if d.actor.Access == LinkAccess {
		metadata := model.JSONB{"file_name": d.Content.Name}
		if entry != "" {
			metadata["entry_path"] = entry
			metadata["file_id"] = d.resource.ID.String()
		}
		return d.ops.recordLinkDownload(ctx, d.actor, d.project, d.resource, metadata)
	}
	action := model.AuditFileDownload
	metadata := model.JSONB{"name": d.Content.Name}
	if d.revision != uuid.Nil {
		action = model.AuditFileRevisionDownload
		metadata = model.JSONB{"revision_id": d.revision}
	}
	if entry != "" {
		metadata["entry_path"] = entry
	}
	d.ops.record(d.actor, d.project, d.role, action, d.resource, metadata)
	return nil
}

func (d *Download) Redirect(ctx context.Context) string {
	if link := d.actor.Link; link != nil && (link.HasPassword || link.MaxDownloads != nil) {
		return ""
	}
	if !storage.CanExpirePresignedURLs(d.Backend) {
		return ""
	}
	url, err := d.Backend.GetPresignedURL(ctx, d.Content.StorageKey, d.Content.Name, downloadPresignTTL)
	if err != nil {
		return ""
	}
	return url
}

// WebDAV opens ranges lazily, including when validators can answer without
// reading the object. Other clients report an open failure before serving headers.
func (d *Download) Open(ctx context.Context, lazy bool) (io.ReadSeekCloser, error) {
	if lazy {
		return storage.NewRangeSeeker(ctx, d.Backend, d.Content.StorageKey, d.Content.SizeBytes), nil
	}
	return storage.OpenSeekable(ctx, d.Backend, d.Content.StorageKey, d.Content.SizeBytes)
}

func (o *Operations) RecordLinkFolderDownload(ctx context.Context, actor Actor, project *model.Project, folder *model.Folder) error {
	resource := authorization.FolderResource(project.ID, folder.ID)
	if err := o.requireLink(ctx, actor, resource, authorization.ActionFolderRead); err != nil {
		return err
	}
	return o.recordLinkDownload(ctx, actor, project, resource,
		model.JSONB{"folder_id": folder.ID.String(), "folder_name": folder.Name})
}

func (o *Operations) recordLinkDownload(ctx context.Context, actor Actor, project *model.Project, resource authorization.Resource, metadata model.JSONB) error {
	ok, err := o.deps.ShareLinks.TryIncrementDownloadCount(ctx, actor.Link.ID)
	if err != nil {
		return fmt.Errorf("reserving download for share %s: %w", actor.Link.ID, err)
	}
	if !ok {
		return repository.ErrShareLinkNotFound
	}
	o.record(actor, project, "", model.AuditShareAccess, resource, metadata)
	return nil
}
