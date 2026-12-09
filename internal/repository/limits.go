package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// Limits are the policy values that apply to a project. A nil field means no
// tier reached here has an opinion, and the caller falls through to the
// instance setting and then to the built-in default.
type Limits struct {
	StorageQuotaBytes *int64
	MaxFileSizeBytes  *int64
	DefaultTTLDays    *int
	IsPersonal        bool
	QuotaFromTeam     bool
}

// ResolveLimitsFor applies the strictest team limit to each project.
func (r *ProjectRepository) ResolveLimitsFor(ctx context.Context, projectIDs []uuid.UUID) (map[uuid.UUID]Limits, error) {
	out := make(map[uuid.UUID]Limits, len(projectIDs))
	if len(projectIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.Queries.ResolveProjectLimits(ctx, projectIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve project limits: %w", err)
	}
	for _, row := range rows {
		limits := Limits{IsPersonal: row.IsPersonal, QuotaFromTeam: row.QuotaFromTeam}
		if row.HasStorageQuotaBytes {
			value := row.StorageQuotaBytes
			limits.StorageQuotaBytes = &value
		}
		if row.HasMaxFileSizeBytes {
			value := row.MaxFileSizeBytes
			limits.MaxFileSizeBytes = &value
		}
		if row.HasDefaultTtlDays {
			days := int(row.DefaultTtlDays)
			limits.DefaultTTLDays = &days
		}
		out[row.ID] = limits
	}
	return out, nil
}

func (r *ProjectRepository) ResolveLimits(ctx context.Context, projectID uuid.UUID) (Limits, error) {
	byID, err := r.ResolveLimitsFor(ctx, []uuid.UUID{projectID})
	if err != nil {
		return Limits{}, err
	}
	return byID[projectID], nil
}
