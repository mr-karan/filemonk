package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

// SettingsRepository stores administrator-editable runtime settings as one JSONB row per key.
type SettingsRepository struct{ db *DB }

func NewSettingsRepository(db *DB) *SettingsRepository { return &SettingsRepository{db: db} }

// All returns every stored setting, keyed by name. Missing keys use caller defaults.
func (r *SettingsRepository) All(ctx context.Context) (map[string]json.RawMessage, error) {
	rows, err := r.db.Queries.ListSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query settings: %w", err)
	}
	out := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		out[row.Key] = json.RawMessage(row.Value)
	}
	return out, nil
}

// SetMany upserts every supplied key in one transaction, so a failed save never leaves settings half-applied.
func (r *SettingsRepository) SetMany(ctx context.Context, values map[string]json.RawMessage, updatedBy uuid.UUID) error {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin settings transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for key, value := range values {
		if err := queries.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: key, Value: value, UpdatedBy: database.UUIDToNullable(&updatedBy)}); err != nil {
			return fmt.Errorf("failed to save setting %s: %w", key, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit settings: %w", err)
	}
	return nil
}
