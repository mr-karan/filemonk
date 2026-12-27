package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

// Settings holds every administrator-editable runtime value.
//
// Values needed before PostgreSQL is reachable belong in the HUML config
// file.
type Settings struct {
	// MaxFileSizeBytes caps a single upload. 0 means unlimited.
	MaxFileSizeBytes int64 `json:"max_file_size_bytes"`
	// ChunkSizeBytes is the PATCH size the browser client prefers. The server
	// stages blocks independently of it and accepts any body size.
	ChunkSizeBytes int64 `json:"chunk_size_bytes"`
	// AllowedFileExtensions restricts new files to these suffixes. An empty
	// list is deliberately unrestricted.
	AllowedFileExtensions []string `json:"allowed_file_extensions"`
	// AllowExtensionlessFiles admits names with no dot while an extension
	// allowlist is active. It has no effect when uploads are unrestricted.
	AllowExtensionlessFiles bool `json:"allow_extensionless_files"`

	// ShareLinksEnabled turns public link sharing off entirely.
	ShareLinksEnabled bool `json:"share_links_enabled"`
	// ShareRequirePassword forces every new link to carry a password.
	ShareRequirePassword bool `json:"share_require_password"`
	// ShareMaxExpiryDays caps how far out a link may be set to expire.
	// 0 means no cap.
	ShareMaxExpiryDays int `json:"share_max_expiry_days"`
	// ShareDefaultExpiryDays preselects an expiry in the share dialog.
	// 0 means "never".
	ShareDefaultExpiryDays int `json:"share_default_expiry_days"`
	// ShareAllowUploadLinks permits file-drop links that accept uploads
	// from anonymous visitors.
	ShareAllowUploadLinks bool `json:"share_allow_upload_links"`

	// AllowedEmailDomains restricts which addresses may hold an account, as
	// bare domains without the @ ("example.com"). Empty allows any, which is
	// what an instance that has not thought about it should get rather than
	// being locked out.
	//
	// Not a secret, so it is safe in this struct — which the admin settings
	// endpoint returns wholesale.
	//
	// It is not authentication. That an address ends in example.com does not
	// prove the person holding the invitation is who the address belongs to;
	// the handover does that. This stops a typo or a stranger's address
	// becoming an account, nothing more.
	AllowedEmailDomains []string `json:"allowed_email_domains"`

	// RegistrationEmailDomains narrows which verified SSO addresses may create
	// their own account. Empty uses AllowedEmailDomains. Administrators can
	// still invite anyone AllowedEmailDomains admits.
	RegistrationEmailDomains []string `json:"registration_email_domains"`
	// RegistrationRequiresApproval keeps a self-registered account out until an
	// administrator approves it.
	RegistrationRequiresApproval bool `json:"registration_requires_approval"`

	// PasswordLoginEnabled allows password sign-in alongside OIDC. Takes
	// effect only while OIDC is active; when OIDC is disabled in config,
	// passwords always work as the break-glass path.
	PasswordLoginEnabled bool `json:"password_login_enabled"`

	// DefaultTTLDays applies to new files with no folder or upload TTL.
	// 0 uses the instance maximum, or keeps files indefinitely without a maximum.
	DefaultTTLDays int `json:"default_ttl_days"`
	// MaxTTLDays bounds file expiry. 0 disables the cap.
	MaxTTLDays int `json:"max_ttl_days"`
	// TrashRetentionDays is how long a deleted file or folder stays
	// restorable before the reaper destroys it and its objects. 0 keeps the
	// trash forever, which also means its bytes are never reclaimed.
	//
	// This is also the second half of a file's lifetime. A file that reaches
	// its TTL is moved to the trash rather than destroyed, so it is kept for
	// DefaultTTLDays and then for this many days more — the retention window is
	// the undo, not part of the lifetime. Setting this to 0 therefore stops
	// expired files being reclaimed at all, which is worth knowing before
	// turning it off on an instance that relies on TTLs to control storage.
	TrashRetentionDays int `json:"trash_retention_days"`
	FileVersionLimit   int `json:"file_version_limit"`

	DefaultProjectQuotaBytes int64 `json:"default_project_quota_bytes"`
	UserQuotaBytes           int64 `json:"user_quota_bytes"`

	PersonalWorkspacesEnabled bool  `json:"personal_workspaces_enabled"`
	PersonalQuotaBytes        int64 `json:"personal_quota_bytes"`
	PersonalDefaultTTLDays    int   `json:"personal_default_ttl_days"`
	PersonalMaxTTLDays        int   `json:"personal_max_ttl_days"`
}

// DefaultSettings is the starting configuration, and the fallback for any
// key missing from the database.
func DefaultSettings() Settings {
	return Settings{
		MaxFileSizeBytes:        10 << 30, // 10 GiB
		ChunkSizeBytes:          storage.MultipartMinPartSize,
		AllowedFileExtensions:   nil,
		AllowExtensionlessFiles: false,
		ShareLinksEnabled:       true,
		ShareRequirePassword:    false,
		ShareMaxExpiryDays:      0,
		ShareDefaultExpiryDays:  7,
		ShareAllowUploadLinks:   false,
		AllowedEmailDomains:     nil,
		PasswordLoginEnabled:    true,
		DefaultTTLDays:          0,
		TrashRetentionDays:      30,
		FileVersionLimit:        10,
	}
}

func (s *Settings) Validate() error {
	return s.validate(false)
}

func (s *Settings) validate(loadingStoredSettings bool) error {
	if s.FileVersionLimit < 1 || s.FileVersionLimit > 100 {
		return fmt.Errorf("file version limit must be between 1 and 100, including the current version")
	}
	if s.ChunkSizeBytes < storage.MultipartMinPartSize {
		s.ChunkSizeBytes = storage.MultipartMinPartSize
	}
	if s.MaxFileSizeBytes < 0 {
		return fmt.Errorf("max file size cannot be negative")
	}
	if s.MaxFileSizeBytes > 0 && s.MaxFileSizeBytes < s.ChunkSizeBytes {
		return fmt.Errorf("max file size must be at least the chunk size")
	}
	if s.ShareMaxExpiryDays < 0 || s.ShareDefaultExpiryDays < 0 || s.DefaultTTLDays < 0 || s.MaxTTLDays < 0 || s.TrashRetentionDays < 0 {
		return fmt.Errorf("day counts cannot be negative")
	}
	if s.ShareMaxExpiryDays > 0 && s.ShareDefaultExpiryDays > s.ShareMaxExpiryDays {
		return fmt.Errorf("default share expiry cannot exceed the maximum")
	}
	if exceedsFileTTLRange(s.MaxTTLDays) {
		return fmt.Errorf("maximum file lifetime would exceed year 9999")
	}
	if s.MaxTTLDays > 0 && s.DefaultTTLDays > s.MaxTTLDays {
		return fmt.Errorf("default file lifetime cannot exceed the instance maximum of %d days", s.MaxTTLDays)
	}
	if s.DefaultProjectQuotaBytes < 0 || s.UserQuotaBytes < 0 || s.PersonalQuotaBytes < 0 {
		return fmt.Errorf("storage quotas cannot be negative")
	}
	if s.PersonalDefaultTTLDays < 0 || exceedsFileTTLRange(s.PersonalDefaultTTLDays) {
		return fmt.Errorf("personal file lifetime must fit between today and year 9999")
	}
	if s.PersonalMaxTTLDays < 0 || exceedsFileTTLRange(s.PersonalMaxTTLDays) {
		return fmt.Errorf("maximum personal file lifetime must fit between today and year 9999")
	}
	if capDays := s.FileTTLCap(true); capDays > 0 && s.PersonalDefaultTTLDays > capDays {
		// Before personal caps, the instance maximum only restricted the
		// personal default when personal workspaces were enabled.
		exceedsPreviousCap := s.PersonalWorkspacesEnabled && s.MaxTTLDays > 0 && s.PersonalDefaultTTLDays > s.MaxTTLDays
		if !loadingStoredSettings || exceedsPreviousCap {
			return fmt.Errorf("default personal file lifetime cannot exceed the effective maximum of %d days", capDays)
		}
		s.PersonalDefaultTTLDays = capDays
	}
	var err error
	if s.AllowedEmailDomains, err = normaliseDomains(s.AllowedEmailDomains); err != nil {
		return err
	}
	if s.RegistrationEmailDomains, err = normaliseDomains(s.RegistrationEmailDomains); err != nil {
		return err
	}
	if len(s.AllowedEmailDomains) > 0 && !loadingStoredSettings {
		for _, domain := range s.RegistrationEmailDomains {
			if !slices.Contains(s.AllowedEmailDomains, domain) {
				return fmt.Errorf("sign-up domain %s must also be an allowed email domain", domain)
			}
		}
	}
	if err := s.normaliseFileExtensions(); err != nil {
		return err
	}
	return nil
}

// FileTTLCap returns the smaller configured maximum for personal workspaces.
func (s Settings) FileTTLCap(personal bool) int {
	if personal && s.PersonalMaxTTLDays > 0 && (s.MaxTTLDays == 0 || s.PersonalMaxTTLDays < s.MaxTTLDays) {
		return s.PersonalMaxTTLDays
	}
	return s.MaxTTLDays
}

// normaliseDomains reduces a domain list to bare, lowercase, unique domains.
//
// Here rather than in the browser, because the comparison this list feeds is a
// plain domain match: an entry of "someone@example.com" matches nothing, so a
// value that reaches the database un-normalised is a restriction that silently
// does not restrict. The API takes this list from anyone who can PUT settings,
// so the browser is not the only writer and cannot be the only place it is
// cleaned up.
//
// What somebody actually types is an address, or a domain with the @ still
// attached. Both mean the same thing and both are kept.
func normaliseDomains(domains []string) ([]string, error) {
	seen := make(map[string]bool, len(domains))
	out := make([]string, 0, len(domains))

	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		if at := strings.LastIndex(d, "@"); at >= 0 {
			d = d[at+1:]
		}
		d = strings.Trim(d, ".")
		if d == "" {
			continue
		}
		// Rejected rather than dropped: an administrator who typed something
		// that is not a domain should be told, not left believing a list they
		// cannot see the effect of.
		if strings.ContainsAny(d, " \t/\\:") || !strings.Contains(d, ".") {
			return nil, fmt.Errorf("%q is not a domain name", raw)
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}

	sort.Strings(out)
	if len(out) == 0 {
		// nil rather than an empty slice, so "no restriction" has one
		// representation instead of two that compare unequal.
		return nil, nil
	}
	return out, nil
}

// normaliseFileExtensions makes the stored upload allowlist deterministic and
// refuses entries that cannot be an exact filename suffix. The policy is
// extension-based only: MIME types, globs, and paths have no meaning here.
func (s *Settings) normaliseFileExtensions() error {
	if len(s.AllowedFileExtensions) == 0 {
		s.AllowedFileExtensions = nil
		return nil
	}

	seen := make(map[string]bool, len(s.AllowedFileExtensions))
	out := make([]string, 0, len(s.AllowedFileExtensions))
	for _, raw := range s.AllowedFileExtensions {
		ext := strings.ToLower(strings.TrimSpace(raw))
		if ext == "" || strings.Trim(ext, ".") == "" {
			return fmt.Errorf("%q is not a file extension", raw)
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		if len(ext) > 32 {
			return fmt.Errorf("%q is longer than 32 bytes", raw)
		}
		if strings.ContainsAny(ext, `/\\*?[]{}`) || strings.IndexFunc(ext, unicode.IsSpace) >= 0 {
			return fmt.Errorf("%q is not a file extension", raw)
		}
		if seen[ext] {
			continue
		}
		seen[ext] = true
		out = append(out, ext)
	}
	if len(out) > 100 {
		return fmt.Errorf("allowed file extensions cannot contain more than 100 entries")
	}

	sort.Strings(out)
	s.AllowedFileExtensions = out
	return nil
}

// SettingsService reads and writes runtime settings, caching the current
// value so callers on the request path don't hit the database.
type SettingsService struct {
	repo   *repository.SettingsRepository
	logger *slog.Logger

	reloadMu            sync.Mutex
	warnedPersonalClamp bool
	mu                  sync.RWMutex
	current             Settings
}

func NewSettingsService(ctx context.Context, repo *repository.SettingsRepository, logger *slog.Logger) (*SettingsService, error) {
	s := &SettingsService{repo: repo, logger: logger, current: DefaultSettings()}

	if err := s.Reload(ctx); err != nil {
		return nil, err
	}

	return s, nil
}

// Get returns a copy of the current settings.
func (s *SettingsService) Get() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

func (s *SettingsService) TrashRetentionDays() int {
	return s.Get().TrashRetentionDays
}

// Reload re-reads settings from the database, overlaying stored keys onto
// the defaults so a key added in a later release still has a sane value.
func (s *SettingsService) Reload(ctx context.Context) error {
	// A poll started before a local write must publish before the write's reload.
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	stored, err := s.repo.All(ctx)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	settings, err := overlayStored(stored)
	if err != nil {
		return err
	}

	storedPersonalDefault := settings.PersonalDefaultTTLDays
	if err := settings.validate(true); err != nil {
		return fmt.Errorf("stored settings are invalid: %w", err)
	}
	if settings.PersonalDefaultTTLDays != storedPersonalDefault && !s.warnedPersonalClamp {
		s.logger.WarnContext(ctx, "clamped stored default personal file lifetime",
			"stored_days", storedPersonalDefault, "effective_days", settings.PersonalDefaultTTLDays)
		s.warnedPersonalClamp = true
	}

	s.mu.Lock()
	s.current = settings
	s.mu.Unlock()

	return nil
}

func overlayStored(stored map[string]json.RawMessage) (Settings, error) {
	settings := DefaultSettings()
	if len(stored) == 0 {
		return settings, nil
	}
	merged := map[string]json.RawMessage{}
	base, err := json.Marshal(settings)
	if err != nil {
		return Settings{}, fmt.Errorf("failed to encode default settings: %w", err)
	}
	if err := json.Unmarshal(base, &merged); err != nil {
		return Settings{}, fmt.Errorf("failed to decode default settings: %w", err)
	}

	for k, v := range stored {
		merged[k] = v
	}

	out, err := json.Marshal(merged)
	if err != nil {
		return Settings{}, fmt.Errorf("failed to encode merged settings: %w", err)
	}
	if err := json.Unmarshal(out, &settings); err != nil {
		return Settings{}, fmt.Errorf("failed to decode merged settings: %w", err)
	}
	return settings, nil
}

func storedSettings(stored map[string]json.RawMessage) (Settings, error) {
	settings, err := overlayStored(stored)
	if err != nil {
		return Settings{}, err
	}
	if err := settings.validate(true); err != nil {
		return Settings{}, err
	}
	return settings, nil
}

// changedSettings names the settings that a save gives another value. It never
// returns the values.
func changedSettings(stored, saved map[string]json.RawMessage) ([]string, error) {
	before, err := storedSettings(stored)
	if err != nil {
		return nil, err
	}
	previous, err := before.Fields()
	if err != nil {
		return nil, err
	}
	changed := make([]string, 0)
	for key, value := range saved {
		if !bytes.Equal(value, previous[key]) {
			changed = append(changed, key)
		}
	}
	slices.Sort(changed)
	return changed, nil
}

// Save replaces every setting. See Update.
func (s *SettingsService) Save(ctx context.Context, in Settings, updatedBy uuid.UUID, audit repository.AuditEvent[[]string]) error {
	return s.Update(ctx, func(Settings) (Settings, error) { return in, nil }, updatedBy, audit)
}

// Update lets change edit the settings that are stored, which another process
// may have saved since this one loaded them. change runs inside the
// transaction, so it must not query the database.
//
// The event gets the names of the settings that changed, or nil if the stored
// settings could not be compared.
func (s *SettingsService) Update(ctx context.Context, change func(stored Settings) (Settings, error), updatedBy uuid.UUID, audit repository.AuditEvent[[]string]) error {
	var fields map[string]json.RawMessage
	save := func(stored map[string]json.RawMessage) (map[string]json.RawMessage, error) {
		current, err := storedSettings(stored)
		if err != nil {
			// A save must be able to repair settings that cannot be read.
			s.logger.WarnContext(ctx, "failed to read stored settings, saving over the loaded ones", "error", err)
			current = s.Get()
		}
		in, err := change(current)
		if err != nil {
			return nil, err
		}
		if err := in.Validate(); err != nil {
			return nil, err
		}
		fields, err = in.Fields()
		return fields, err
	}

	var event repository.AuditEvent[map[string]json.RawMessage]
	if audit != nil {
		event = func(replaced map[string]json.RawMessage) *model.AuditLog {
			changed, err := changedSettings(replaced, fields)
			if err != nil {
				s.logger.WarnContext(ctx, "failed to compare audit settings", "error", err)
			}
			return audit(changed)
		}
	}
	if err := s.repo.SetMany(ctx, save, updatedBy, event); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}

	return s.Reload(ctx)
}

func (s Settings) Fields() (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("failed to encode settings: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("failed to decode settings: %w", err)
	}
	return fields, nil
}

// ShareExpiry resolves the expiry a new share link should get, honouring the
// administrator's cap. A nil result means "never expires".
func (s *SettingsService) ShareExpiry(requested *time.Time) *time.Time {
	cfg := s.Get()

	if cfg.ShareMaxExpiryDays <= 0 {
		return requested
	}

	limit := time.Now().AddDate(0, 0, cfg.ShareMaxExpiryDays)
	if requested == nil || requested.After(limit) {
		return &limit
	}

	return requested
}

// EmailDomainAllowed reports whether email's domain is admitted by the
// configured allowlist and whether a restriction is active.
func (s *SettingsService) EmailDomainAllowed(email string) (allowed, restricted bool) {
	list := s.Get().AllowedEmailDomains
	if len(list) == 0 {
		return true, false
	}
	return EmailDomainIn(email, list), true
}

// RegistrationDomainAllowed reports whether email's domain may create its own
// account, and whether any domain list restricts that. Self-registration needs
// a list, so an unrestricted instance registers nobody.
func (s *SettingsService) RegistrationDomainAllowed(email string) (allowed, restricted bool) {
	list := s.Get().RegistrationEmailDomains
	if len(list) == 0 {
		return s.EmailDomainAllowed(email)
	}
	return EmailDomainIn(email, list), true
}

// EmailDomainIn reports whether email's domain is in list. It is a plain
// comparison: lists are normalised on the way in by normaliseDomains,
// so anything stored is already a bare lowercase domain. A hand-edited row
// that is not simply fails to match, which refuses an account rather than
// admitting one.
func EmailDomainIn(email string, list []string) bool {
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return false
	}
	domain := strings.ToLower(email[at+1:])
	for _, d := range list {
		if strings.ToLower(strings.TrimSpace(d)) == domain {
			return true
		}
	}
	return false
}

// EmailPolicy returns the rule for which addresses may hold an account, read
// fresh on each call so an administrator's change applies without a restart.
//
// Installed on the user repository, which every account-creating path goes
// through the policy supplied to NewUserRepository.
func (s *SettingsService) EmailPolicy() repository.EmailPolicy {
	return func(email string, isServiceAccount bool) error {
		at := strings.LastIndex(email, "@")
		if at < 0 || at == len(email)-1 {
			return fmt.Errorf("%w: %q is not an email address", repository.ErrEmailNotAllowed, email)
		}
		domain := strings.ToLower(email[at+1:])

		// Service accounts are constrained rather than exempted. Exempting
		// them would let an administrator give one a colleague's address.
		if isServiceAccount {
			if domain != repository.ServiceAccountDomain {
				return fmt.Errorf("%w: service accounts must be on %s",
					repository.ErrEmailNotAllowed, repository.ServiceAccountDomain)
			}
			return nil
		}

		allowed, restricted := s.EmailDomainAllowed(email)
		if !restricted || allowed {
			return nil
		}

		return fmt.Errorf("%w: %s is not in the allowed domains", repository.ErrEmailNotAllowed, domain)
	}
}
