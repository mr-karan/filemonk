package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/model"
)

var ErrUploadSkipped = errors.New("upload skipped because the name exists")
var ErrUploadNameConflict = errors.New("upload filename already exists")

func (r *ProjectRepository) PlanUploadName(ctx context.Context, folderID uuid.UUID, name string, policy model.UploadConflictPolicy) (string, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("beginning upload name check: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return chooseUploadName(ctx, tx, folderID, name, policy)
}

func chooseUploadName(ctx context.Context, tx pgx.Tx, folderID uuid.UUID, name string, policy model.UploadConflictPolicy) (string, error) {
	exists := func(candidate string) (bool, error) {
		var found bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM files WHERE folder_id = $1 AND name = $2 AND deleted_at IS NULL)
			OR EXISTS(SELECT 1 FROM folders WHERE parent_id = $1 AND name = $2 AND deleted_at IS NULL)`, folderID, candidate).Scan(&found)
		if err != nil {
			return false, fmt.Errorf("checking upload name: %w", err)
		}
		return found, nil
	}
	found, err := exists(name)
	if err != nil {
		return "", err
	}
	if !found {
		return name, nil
	}
	if policy == model.UploadConflictSkip {
		return "", ErrUploadSkipped
	}
	if policy != model.UploadConflictKeepBoth {
		return "", ErrUploadNameConflict
	}
	ext := ""
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		ext = name[dot:]
	}
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem = "copy"
	}
	for index := 1; index <= 1000; index++ {
		suffix := fmt.Sprintf(" (%d)%s", index, ext)
		prefix := stem
		for len(prefix)+len(suffix) > 255 && len(prefix) > 0 {
			_, size := utf8.DecodeLastRuneInString(prefix)
			prefix = prefix[:len(prefix)-size]
		}
		if prefix == "" || len(suffix) >= 255 {
			return "", ErrUploadNameConflict
		}
		candidate := prefix + suffix
		found, err := exists(candidate)
		if err != nil {
			return "", err
		}
		if !found {
			return candidate, nil
		}
	}
	return "", ErrUploadNameConflict
}
