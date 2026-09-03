package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// Limits are the limits in force for a project, fully resolved: every field
// holds a concrete value, and 0 means unlimited — the same convention the
// instance settings use, so a call site that switches to these does not also
// have to change what zero means.
type Limits struct {
	StorageQuotaBytes int64
	MaxFileSizeBytes  int64
	DefaultTTLDays    int
}

// LimitsService answers "what limit applies here" for the four tiers:
// project override → owning team (most restrictive where teams disagree) →
// instance setting → built-in default.
//
// It is a read for display and for the ceilings an upload is checked against
// before the bytes are accepted. The storage quota is *also* resolved a second
// time inside CreateFileWithinQuota, under the project's row lock, and that is
// the copy an insert trusts; anything read here is already stale by the time it
// is used.
type LimitsService struct {
	projects *repository.ProjectRepository
	folders  *repository.FolderRepository
	settings *SettingsService
	logger   *slog.Logger
}

// NewLimitsService creates a LimitsService.
func NewLimitsService(projects *repository.ProjectRepository, folders *repository.FolderRepository, settings *SettingsService, logger *slog.Logger) *LimitsService {
	return &LimitsService{projects: projects, folders: folders, settings: settings, logger: logger}
}

// ForProject resolves the limits in force for one project.
//
// A lookup failure falls back to the instance settings rather than to nothing:
// those are what applied before teams existed, so a database hiccup degrades to
// the old behaviour instead of refusing every upload on the instance. It cannot
// be used to slip past a quota — the quota that decides an insert is read again
// under the row lock, never from here.
func (s *LimitsService) ForProject(ctx context.Context, projectID uuid.UUID) Limits {
	instance := s.settings.Get()

	resolved, err := s.projects.ResolveLimits(ctx, projectID)
	if err != nil {
		s.logger.Warn("failed to resolve project limits, using instance settings",
			"project", projectID, "error", err)
		return Limits{
			MaxFileSizeBytes: instance.MaxFileSizeBytes,
			DefaultTTLDays:   instance.DefaultTTLDays,
		}
	}

	limits := Limits{
		MaxFileSizeBytes: instance.MaxFileSizeBytes,
		DefaultTTLDays:   instance.DefaultTTLDays,
	}

	// A project or team that has set a limit overrides the instance, including
	// when that makes it larger: an administrator setting a team's ceiling has
	// said what they meant.
	if resolved.StorageQuotaBytes != nil {
		limits.StorageQuotaBytes = *resolved.StorageQuotaBytes
	}
	if resolved.MaxFileSizeBytes != nil {
		limits.MaxFileSizeBytes = *resolved.MaxFileSizeBytes
	}
	if resolved.DefaultTTLDays != nil {
		limits.DefaultTTLDays = *resolved.DefaultTTLDays
	}

	return limits
}

// ExpiresAt resolves when a newly created file should expire, most specific
// first: the per-upload value, then the nearest folder default, then the
// project's effective default. A nil result means "keep indefinitely", and an
// explicit 0 anywhere in the chain means the same and stops the search.
//
// Every door that creates a file calls this. It was four copies before, one per
// entrance — TUS, WebDAV, share upload, anonymous drop — and they drifted
// exactly as you would expect: three of them learned about team retention and
// the fourth kept reading the instance setting, so a file dropped through a
// public link ignored the policy its team had set. One method is the only shape
// that cannot do that again.
func (s *LimitsService) ExpiresAt(ctx context.Context, projectID, folderID uuid.UUID, uploadTTLDays *int) *time.Time {
	days := uploadTTLDays
	if days != nil && *days == 0 {
		return nil
	}

	if days == nil {
		// A folder lookup failure falls through to the project default rather
		// than to "keep forever": losing the policy is the worse outcome.
		if inherited, err := s.folders.GetInheritedTTL(ctx, folderID); err == nil {
			days = inherited
		} else {
			s.logger.Warn("failed to resolve inherited TTL, using project default",
				"folder", folderID, "error", err)
		}
	}

	if days == nil || *days <= 0 {
		if d := s.ForProject(ctx, projectID).DefaultTTLDays; d > 0 {
			days = &d
		}
	}

	if days == nil || *days <= 0 {
		return nil
	}

	at := time.Now().AddDate(0, 0, *days)
	return &at
}

// ForGroup resolves the limits a team's projects inherit from it: the team's
// own values where it has them, the instance settings where it does not.
//
// This is the "effective limits" an administrator sees on a team's page. A
// project of that team can still end up stricter — its own override, or another
// team it is shared with — so this is what the team contributes, not a promise.
func (s *LimitsService) ForGroup(group *model.Group) Limits {
	instance := s.settings.Get()

	limits := Limits{
		MaxFileSizeBytes: instance.MaxFileSizeBytes,
		DefaultTTLDays:   instance.DefaultTTLDays,
	}

	if group == nil {
		return limits
	}

	if group.StorageQuotaBytes != nil {
		limits.StorageQuotaBytes = *group.StorageQuotaBytes
	}
	if group.MaxFileSizeBytes != nil {
		limits.MaxFileSizeBytes = *group.MaxFileSizeBytes
	}
	if group.DefaultTTLDays != nil {
		limits.DefaultTTLDays = *group.DefaultTTLDays
	}

	return limits
}
