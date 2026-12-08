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

	ops         *Operations
	actor       Actor
	role        string
	resource    authorization.Resource
	currentName string
	folderPath  string
	revision    uuid.UUID
	project     *model.Project
}

func (o *Operations) Download(ctx context.Context, actor Actor, project *model.Project, file *model.File, folderPath string, additional ...authorization.Action) (*Download, error) {
	return o.download(ctx, actor, project, file.ID, file.Content(), file.Name, folderPath, uuid.Nil, additional...)
}

func (o *Operations) DownloadRevision(ctx context.Context, actor Actor, project *model.Project, revision *model.RevisionObject) (*Download, error) {
	return o.download(ctx, actor, project, revision.FileID, revision.FileContent, revision.CurrentName, revision.FolderPath, revision.RevisionID)
}

func (o *Operations) download(ctx context.Context, actor Actor, project *model.Project, fileID uuid.UUID, content model.FileContent, currentName, folderPath string, revision uuid.UUID, additional ...authorization.Action) (*Download, error) {
	if actor.Access == LinkAccess && revision != uuid.Nil {
		return nil, ErrOutsideLink
	}
	resource := authorization.FileResource(project.ID, fileID)
	role, err := o.require(ctx, actor, resource, authorization.ActionFileDownload, additional...)
	if err != nil {
		return nil, err
	}
	return o.newDownload(actor, project, resource, content, currentName, folderPath, revision, role), nil
}

func (o *Operations) newDownload(actor Actor, project *model.Project, resource authorization.Resource, content model.FileContent, currentName, folderPath string, revision uuid.UUID, role string) *Download {
	return &Download{
		Content: content, Backend: o.deps.Storage.GetBackendForProject(project),
		ops: o, actor: actor, role: role, resource: resource, revision: revision, project: project,
		currentName: currentName, folderPath: folderPath,
	}
}

func (d *Download) Record(ctx context.Context, entry string, archiveEntries int) error {
	file := &model.File{Name: d.currentName, SizeBytes: d.Content.SizeBytes}
	metadata := file.AuditMetadata(d.folderPath)
	if d.currentName != d.Content.Name {
		metadata["revision_name"] = d.Content.Name
	}
	metadata["zip"] = archiveEntries > 0
	metadata["entry_count"] = max(1, archiveEntries)
	if entry != "" {
		metadata["entry_path"] = entry
	}
	if d.actor.Access == LinkAccess {
		return d.ops.recordLinkDownload(ctx, d.actor, d.project, d.resource, metadata)
	}
	action := model.AuditFileDownload
	if d.revision != uuid.Nil {
		action = model.AuditFileRevisionDownload
		metadata["revision_id"] = d.revision
	}
	d.ops.record(d.actor, d.project, d.role, action, d.resource, metadata)
	return nil
}

func (d *Download) Redirect(ctx context.Context) string {
	// A storage redirect would remain usable after the workspace freezes.
	if d.project.PersonalOwnerID != nil {
		return ""
	}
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
