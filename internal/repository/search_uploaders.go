package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type SearchUploader struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

func (r *FileRepository) SearchUploaders(ctx context.Context, projectID uuid.UUID) ([]SearchUploader, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := r.db.Queries.ListSearchUploaders(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing project uploaders: %w", err)
	}
	uploaders := make([]SearchUploader, 0, len(rows))
	for _, row := range rows {
		uploaders = append(uploaders, SearchUploader{ID: row.ID, Name: row.Name})
	}
	return uploaders, nil
}
