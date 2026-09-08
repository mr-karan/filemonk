package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

func (r *FileRepository) Revisions(ctx context.Context, projectID, fileID uuid.UUID) ([]sqlc.ListFileRevisionsRow, error) {
	rows, err := r.db.Queries.ListFileRevisions(ctx, sqlc.ListFileRevisionsParams{ProjectID: projectID, FileID: fileID})
	if err != nil {
		return nil, fmt.Errorf("listing file versions: %w", err)
	}
	return rows, nil
}

func (r *FileRepository) RevisionObject(ctx context.Context, projectID, fileID, revisionID uuid.UUID) (*model.File, error) {
	row, err := r.db.Queries.GetFileRevisionObject(ctx, sqlc.GetFileRevisionObjectParams{ProjectID: projectID, FileID: fileID, RevisionID: revisionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting file version: %w", err)
	}
	return &model.File{ID: fileID, RevisionID: revisionID, Name: row.Name, SizeBytes: row.SizeBytes, MimeType: row.MimeType, StorageKey: row.StorageKey, ChecksumSHA256: row.ChecksumSha256, UpdatedAt: row.CreatedAt}, nil
}

// PrepareRevisionObject records cleanup before a copy or upload starts. Successful
// publication cancels it transactionally before the reaper can claim the key.
func (r *FileRepository) PrepareRevisionObject(ctx context.Context, key string, backend model.StorageBackend) error {
	if err := r.db.Queries.EnqueueObjectDeletions(ctx, sqlc.EnqueueObjectDeletionsParams{Column1: []string{key}, StorageBackend: string(backend), DeleteAfter: time.Now().Add(ObjectDeletionGrace)}); err != nil {
		return fmt.Errorf("registering revision object cleanup: %w", err)
	}
	return nil
}

func (r *IncompleteUploadRepository) CompletedFileID(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	fileID, err := r.db.Queries.GetCompletedUploadFileID(ctx, id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("reading completed upload file: %w", err)
	}
	return fileID, nil
}
