package files

import (
	"context"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	downloadPresignTTL = 2 * time.Minute
	sharePresignTTL    = 2 * time.Minute
)

type Download struct {
	Content model.FileContent
	Backend storage.Backend

	ops      *Operations
	actor    Actor
	role     string
	resource authorization.Resource
	revision uuid.UUID
	link     *model.ShareLink
}

func (o *Operations) Download(ctx context.Context, actor Actor, project *model.Project, fileID uuid.UUID, content model.FileContent, revision uuid.UUID) (*Download, error) {
	resource := authorization.FileResource(project.ID, fileID)
	role, err := o.require(ctx, actor, resource, authorization.ActionFileDownload)
	if err != nil {
		return nil, err
	}
	return &Download{Content: content, Backend: o.deps.Storage.GetBackendForProject(project), ops: o, actor: actor, role: role, resource: resource, revision: revision}, nil
}

// SharedDownload prepares a file whose scope and link password have been
// checked. Record reserves the download before returning any bytes or URL.
func (o *Operations) SharedDownload(actor Actor, project *model.Project, file *model.File, link *model.ShareLink) *Download {
	return &Download{Content: file.Content(), Backend: o.deps.Storage.GetBackendForProject(project), ops: o, actor: actor,
		resource: authorization.FileResource(project.ID, file.ID), link: link}
}

func (d *Download) Record(ctx context.Context, entry string) error {
	action := model.AuditFileDownload
	metadata := model.JSONB{"name": d.Content.Name}
	if d.revision != uuid.Nil {
		action = model.AuditFileRevisionDownload
		metadata = model.JSONB{"revision_id": d.revision}
	}
	if d.link != nil {
		ok, err := d.ops.deps.ShareLinks.TryIncrementDownloadCount(ctx, d.link.ID)
		if err != nil {
			return err
		}
		if !ok {
			return repository.ErrShareLinkNotFound
		}
		action = model.AuditShareAccess
		metadata = model.JSONB{"file_name": d.Content.Name}
		if entry != "" {
			metadata["file_id"] = d.resource.ID.String()
		}
	}
	if entry != "" {
		metadata["entry_path"] = entry
	}
	d.ops.record(d.actor, d.role, action, d.resource, metadata)
	return nil
}

func (d *Download) Redirect(ctx context.Context) string {
	ttl := downloadPresignTTL
	if d.link != nil {
		if d.link.HasPassword || d.link.MaxDownloads != nil {
			return ""
		}
		ttl = sharePresignTTL
	}
	if !storage.CanExpirePresignedURLs(d.Backend) {
		return ""
	}
	url, err := d.Backend.GetPresignedURL(ctx, d.Content.StorageKey, d.Content.Name, ttl)
	if err != nil {
		// An unavailable presigner can still stream directly.
		return ""
	}
	return url
}

func (d *Download) Open(ctx context.Context, ranges bool) (io.ReadCloser, error) {
	if ranges {
		if backend, ok := d.Backend.(storage.RangeReader); ok {
			return storage.NewRangeSeeker(ctx, backend, d.Content.StorageKey, d.Content.SizeBytes), nil
		}
	}
	return d.Backend.Get(ctx, d.Content.StorageKey)
}
