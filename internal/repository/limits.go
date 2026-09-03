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
}

// teamLimitsSQL resolves the limits a project's teams impose, as a lateral
// subquery over the project row aliased p.
//
// MIN, not MAX, and the reason is the whole point of the rule: a project can be
// reached through the team that owns it and through any number of teams granted
// access, and where they disagree the *most restrictive* applies. The first
// draft of the design said most permissive, which makes every limit escapable —
// anyone told they are over quota need only be added to a second group. A user
// who genuinely needs more asks for the limit to be raised, which is a
// conversation.
//
// MIN ignores NULLs, which is the other half: a team with nothing set is not
// declaring "unlimited", it is declining to decide, and it must not drag the
// answer up or down.
const teamLimitsSQL = `
	LEFT JOIN LATERAL (
		SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes,
		       MIN(g.max_file_size_bytes) AS max_file_size_bytes,
		       MIN(g.default_ttl_days)    AS default_ttl_days
		FROM groups g
		WHERE g.id = p.owner_group_id
		   OR g.id IN (
		       SELECT tpa.group_id FROM team_project_access tpa
		       WHERE tpa.project_id = p.id
		   )
	) t ON TRUE`

// ResolveLimitsFor answers for many projects in one query.
//
// The admin projects page resolves the limit for every row, and doing that one
// project at a time turned a single page render into a query per project — on
// top of the fan-out already there to collect the projects. The per-project
// version is kept for the callers that genuinely have one project in hand.
func (r *ProjectRepository) ResolveLimitsFor(ctx context.Context, projectIDs []uuid.UUID) (map[uuid.UUID]Limits, error) {
	out := make(map[uuid.UUID]Limits, len(projectIDs))
	if len(projectIDs) == 0 {
		return out, nil
	}

	const q = `
		SELECT p.id,
		       COALESCE(p.storage_quota_bytes, t.storage_quota_bytes),
		       t.max_file_size_bytes,
		       t.default_ttl_days
		FROM projects p` + teamLimitsSQL + `
		WHERE p.id = ANY($1)`

	rows, err := r.db.Pool.Query(ctx, q, projectIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve project limits: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id     uuid.UUID
			limits Limits
			ttl    *int32
		)
		if err := rows.Scan(&id, &limits.StorageQuotaBytes, &limits.MaxFileSizeBytes, &ttl); err != nil {
			return nil, fmt.Errorf("failed to scan project limits: %w", err)
		}
		if ttl != nil {
			days := int(*ttl)
			limits.DefaultTTLDays = &days
		}
		out[id] = limits
	}

	return out, rows.Err()
}

// ResolveLimits returns the limits that apply to one project, before the
// instance and built-in tiers are considered.
//
// It is ResolveLimitsFor with a single id, and deliberately nothing more. It
// had its own copy of the tier SQL and its own scan block, which meant the rule
// for how a project's override layers over its teams was written twice — and
// the comment on teamLimitsSQL explains at length why getting that rule wrong
// makes every limit escapable.
//
// This is the read for showing a number on a page. It must not be what an
// upload trusts: by the time the answer comes back another writer may have
// changed it, which is why CreateFileWithinQuota resolves the quota again under
// its own lock.
func (r *ProjectRepository) ResolveLimits(ctx context.Context, projectID uuid.UUID) (Limits, error) {
	byID, err := r.ResolveLimitsFor(ctx, []uuid.UUID{projectID})
	if err != nil {
		return Limits{}, err
	}

	// A project that no longer exists resolves to "no tier has an opinion",
	// same as one with nothing set anywhere. The caller falls through to the
	// instance settings either way.
	return byID[projectID], nil
}
