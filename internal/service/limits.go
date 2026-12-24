package service

import (
	"context"
	"errors"
	"fmt"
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
	MaxTTLDays        int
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
	folders  *repository.TreeStore
	settings *SettingsService
	logger   *slog.Logger
}

func NewLimitsService(projects *repository.ProjectRepository, folders *repository.TreeStore, settings *SettingsService, logger *slog.Logger) *LimitsService {
	return &LimitsService{projects: projects, folders: folders, settings: settings, logger: logger}
}

// ForProject falls back to instance settings on lookup failure. Quota
// enforcement resolves the quota again under the project row lock.
func (s *LimitsService) ForProject(ctx context.Context, projectID uuid.UUID) Limits {
	resolved, err := s.projects.ResolveLimits(ctx, projectID)
	if err != nil {
		s.logger.Warn("failed to resolve project limits, using instance settings",
			"project", projectID, "error", err)
		resolved = repository.Limits{}
	}
	return s.effectiveLimits(resolved)
}

// Project and team overrides take precedence over instance defaults.
// The instance cap applies to inherited file lifetimes at every tier.
func (s *LimitsService) effectiveLimits(overrides repository.Limits) Limits {
	instance := s.settings.Get()
	limits := Limits{
		MaxFileSizeBytes: instance.MaxFileSizeBytes,
		DefaultTTLDays:   instance.DefaultTTLDays,
		MaxTTLDays:       instance.FileTTLCap(overrides.IsPersonal),
	}
	if overrides.StorageQuotaBytes != nil {
		limits.StorageQuotaBytes = *overrides.StorageQuotaBytes
	} else if !overrides.IsPersonal {
		limits.StorageQuotaBytes = instance.DefaultProjectQuotaBytes
	}
	if overrides.MaxFileSizeBytes != nil {
		limits.MaxFileSizeBytes = *overrides.MaxFileSizeBytes
	}
	if overrides.IsPersonal {
		limits.DefaultTTLDays = instance.PersonalDefaultTTLDays
	} else if overrides.DefaultTTLDays != nil {
		limits.DefaultTTLDays = *overrides.DefaultTTLDays
	}
	limits.DefaultTTLDays = clampInheritedTTLDays(limits.DefaultTTLDays, limits.MaxTTLDays)
	return limits
}

var ErrFileTTLRange = errors.New("file lifetime would exceed year 9999")

func exceedsFileTTLRange(days int) bool {
	lastExpiry := time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC)
	return int64(days) > (lastExpiry.Unix()-time.Now().Unix())/86400
}

func clampInheritedTTLDays(days, capDays int) int {
	if capDays > 0 && (days <= 0 || days > capDays) {
		return capDays
	}
	return days
}

type FileTTLCapError struct {
	Days int
}

func (e *FileTTLCapError) Error() string {
	return fmt.Sprintf("files must expire within %d days", e.Days)
}

func (s *LimitsService) ValidateTTLDays(days *int) error {
	return validateTTLDays(days, s.settings.Get().MaxTTLDays)
}

func validateTTLDays(days *int, capDays int) error {
	if capDays > 0 && days != nil && (*days <= 0 || *days > capDays) {
		return &FileTTLCapError{Days: capDays}
	}
	if days != nil && exceedsFileTTLRange(*days) {
		return ErrFileTTLRange
	}
	return nil
}

func (s *LimitsService) ValidateProjectTTLDays(project *model.Project, days *int) error {
	return validateTTLDays(days, s.settings.Get().FileTTLCap(project.PersonalOwnerID != nil))
}

func (s *LimitsService) ValidateFileExpiry(project *model.Project, expiry *time.Time, clear bool) error {
	capDays := s.settings.Get().FileTTLCap(project.PersonalOwnerID != nil)
	if capDays > 0 && (clear || (expiry != nil && expiry.After(time.Now().UTC().AddDate(0, 0, capDays)))) {
		return &FileTTLCapError{Days: capDays}
	}
	return nil
}

func (s *LimitsService) FileExpiryLimit(project *model.Project) *time.Time {
	capDays := s.settings.Get().FileTTLCap(project.PersonalOwnerID != nil)
	if capDays == 0 {
		return nil
	}
	at := time.Now().UTC().AddDate(0, 0, capDays)
	return &at
}

// ExpiresAt resolves the upload TTL, nearest folder default, then the
// project's effective default. Inherited values fall within the instance cap.
func (s *LimitsService) ExpiresAt(ctx context.Context, project *model.Project, folderID uuid.UUID, uploadTTLDays *int) (*time.Time, error) {
	capDays := s.settings.Get().FileTTLCap(project.PersonalOwnerID != nil)
	return s.expiresAt(ctx, project.ID, folderID, uploadTTLDays, capDays)
}

// RevisionExpiresAt supplies a deadline that can only shorten a file's
// existing expiry. Without a cap, versions keep the file's original expiry.
func (s *LimitsService) RevisionExpiresAt(project *model.Project, uploadTTLDays *int) (*time.Time, error) {
	if uploadTTLDays == nil {
		return s.FileExpiryLimit(project), nil
	}
	capDays := s.settings.Get().FileTTLCap(project.PersonalOwnerID != nil)
	if err := validateTTLDays(uploadTTLDays, capDays); err != nil || capDays == 0 {
		return nil, err
	}
	at := time.Now().UTC().AddDate(0, 0, *uploadTTLDays)
	return &at, nil
}

func (s *LimitsService) expiresAt(ctx context.Context, projectID, folderID uuid.UUID, uploadTTLDays *int, capDays int) (*time.Time, error) {
	if err := validateTTLDays(uploadTTLDays, capDays); err != nil {
		return nil, err
	}
	days := uploadTTLDays
	if days != nil && *days == 0 {
		return nil, nil
	}

	if days == nil || (capDays == 0 && *days <= 0) {
		d := s.inheritedTTLDays(ctx, projectID, folderID, capDays)
		days = &d
	}
	if *days <= 0 {
		return nil, nil
	}

	now := time.Now()
	if capDays > 0 {
		now = now.UTC()
	}
	at := now.AddDate(0, 0, *days)
	return &at, nil
}

// InheritedTTLDays is the lifetime an upload to the folder gets when it sets
// none of its own. Zero means that files do not expire.
func (s *LimitsService) InheritedTTLDays(ctx context.Context, project *model.Project, folderID uuid.UUID) int {
	return s.inheritedTTLDays(ctx, project.ID, folderID, s.settings.Get().FileTTLCap(project.PersonalOwnerID != nil))
}

func (s *LimitsService) inheritedTTLDays(ctx context.Context, projectID, folderID uuid.UUID, capDays int) int {
	inherited, err := s.folders.GetInheritedTTL(ctx, folderID)
	if err != nil {
		// A folder lookup failure falls through to the project default rather
		// than to "keep forever": losing the policy is the worse outcome.
		s.logger.Warn("failed to resolve inherited TTL, using project default",
			"folder", folderID, "error", err)
	} else if inherited != nil {
		if days := clampInheritedTTLDays(*inherited, capDays); days > 0 {
			return days
		}
	}
	return max(0, clampInheritedTTLDays(s.ForProject(ctx, projectID).DefaultTTLDays, capDays))
}

// ForGroup resolves the limits a team's projects inherit from it: the team's
// own values where it has them, the instance settings where it does not.
//
// This is the "effective limits" an administrator sees on a team's page. A
// project of that team can have tighter limits through another team or a
// project override. The instance maximum still applies to file lifetime.
func (s *LimitsService) ForGroup(group *model.Group) Limits {
	overrides := repository.Limits{}
	if group != nil {
		overrides = repository.Limits{
			StorageQuotaBytes: group.StorageQuotaBytes,
			MaxFileSizeBytes:  group.MaxFileSizeBytes,
			DefaultTTLDays:    group.DefaultTTLDays,
		}
	}
	return s.effectiveLimits(overrides)
}
