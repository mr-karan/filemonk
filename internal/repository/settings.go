package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

type SettingsRepository struct{ db *DB }

func NewSettingsRepository(db *DB) *SettingsRepository { return &SettingsRepository{db: db} }

// All leaves missing settings to caller defaults.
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

// SetMany upserts every supplied key in one transaction, so a failed save never
// leaves settings half-applied. The event gets the stored values that it replaced.
func (r *SettingsRepository) SetMany(ctx context.Context, values map[string]json.RawMessage, updatedBy uuid.UUID, audit AuditEvent[map[string]json.RawMessage]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (map[string]json.RawMessage, error) {
		rows, err := queries.LockSettings(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to lock settings: %w", err)
		}
		replaced := make(map[string]json.RawMessage, len(rows))
		for _, row := range rows {
			replaced[row.Key] = row.Value
		}
		for key, value := range values {
			if err := queries.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: key, Value: value, UpdatedBy: UUIDToNullable(&updatedBy)}); err != nil {
				return nil, fmt.Errorf("failed to save setting %s: %w", key, err)
			}
		}
		return replaced, nil
	})
	return err
}
