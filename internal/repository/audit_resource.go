package repository

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
)

func (r *TreeStore) FileAuditMetadata(ctx context.Context, file *model.File) model.JSONB {
	folder, err := r.GetFolder(ctx, file.FolderID)
	if err != nil {
		slog.WarnContext(ctx, "failed to look up audit file path", "file_id", file.ID, "error", err)
	}
	if folder == nil {
		return file.AuditMetadata("")
	}
	return file.AuditMetadata(folder.Path)
}

func (r *TreeStore) ResourceAuditMetadata(ctx context.Context, projectID uuid.UUID, kind model.ResourceType, id uuid.UUID) (model.JSONB, error) {
	if kind == model.ResourceTypeFile {
		file, err := r.GetProjectFile(ctx, id, projectID)
		if file == nil {
			return nil, err
		}
		return r.FileAuditMetadata(ctx, file), nil
	}
	if kind == model.ResourceTypeFolder {
		folder, err := r.GetProjectFolder(ctx, id, projectID)
		if folder == nil {
			return nil, err
		}
		return folder.AuditMetadata(), nil
	}
	return nil, nil
}
