package model

import (
	"time"

	"github.com/google/uuid"
)

// JSONB represents arbitrary JSON data stored in PostgreSQL.
type JSONB map[string]interface{}

type StorageBackend string

const (
	StorageBackendLocal StorageBackend = "local"
	StorageBackendS3    StorageBackend = "s3"
)

func (s StorageBackend) IsValid() bool {
	return s == StorageBackendLocal || s == StorageBackendS3
}

// Role is the compatibility representation of a normalized role slug. New
// authorization decisions use role_id and persisted permission assignments.
type Role string

const (
	RoleViewer Role = "viewer"
	// RoleUploader can add to a folder but cannot take anything out of it.
	// It exists so a team can hand another team a drop-box folder without
	// handing them the ability to delete what is already in it.
	RoleUploader Role = "uploader"
	RoleEditor   Role = "editor"
	RoleAdmin    Role = "admin"
)

// User is a registered account (human or service account).
type User struct {
	EmailNotifications bool       `json:"-"`
	ID                 uuid.UUID  `json:"id"`
	Email              string     `json:"email"`
	Name               string     `json:"name"`
	AvatarURL          *string    `json:"avatar_url,omitempty"`
	PasswordHash       string     `json:"-"`
	PasswordVersion    int64      `json:"-"`
	OIDCProvider       *string    `json:"-"`
	OIDCIssuer         *string    `json:"-"`
	OIDCSubject        *string    `json:"-"`
	IsAdmin            bool       `json:"is_admin"`
	IsServiceAccount   bool       `json:"is_service_account"`
	StorageQuotaBytes  *int64     `json:"-"`
	PersonalQuotaBytes *int64     `json:"-"`
	DeactivatedAt      *time.Time `json:"deactivated_at,omitempty"`
	// ApprovalRequestedAt is set while a sign-up waits for an administrator.
	// DeactivatedAt is set with it, so nothing else has to check this field to
	// keep the account out.
	ApprovalRequestedAt *time.Time `json:"approval_requested_at,omitempty"`
	LastSignInAt        *time.Time `json:"last_sign_in_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// AccountStatus is where an account stands. The user_account_status view
// computes the same values for filtering.
type AccountStatus string

const (
	AccountPending     AccountStatus = "pending"
	AccountDeactivated AccountStatus = "deactivated"
	AccountActive      AccountStatus = "active"
	AccountInvited     AccountStatus = "invited"
)

func (s AccountStatus) Valid() bool {
	switch s {
	case AccountPending, AccountDeactivated, AccountActive, AccountInvited:
		return true
	default:
		return false
	}
}

type AccountKind string

const (
	AccountAdmin   AccountKind = "admin"
	AccountMember  AccountKind = "member"
	AccountService AccountKind = "service"
)

func (k AccountKind) Valid() bool {
	switch k {
	case AccountAdmin, AccountMember, AccountService:
		return true
	default:
		return false
	}
}

func (u User) PendingApproval() bool { return u.ApprovalRequestedAt != nil }

func (u User) Status() AccountStatus {
	switch {
	case u.PendingApproval():
		return AccountPending
	case u.DeactivatedAt != nil:
		return AccountDeactivated
	case u.IsServiceAccount || u.HasJoined():
		return AccountActive
	default:
		return AccountInvited
	}
}

func (u User) HasJoined() bool {
	return u.PasswordHash != "" || u.OIDCProvider != nil || u.LastSignInAt != nil
}

// Project is a named, isolated storage space.
type Project struct {
	ID             uuid.UUID      `json:"id"`
	Name           string         `json:"name"`
	Slug           string         `json:"slug"`
	Description    string         `json:"description,omitempty"`
	OwnerID        uuid.UUID      `json:"owner_id"`
	StorageBackend StorageBackend `json:"storage_backend"`
	// StorageQuotaBytes is this project's own override. Nil means the limit
	// comes from its team, or from the instance; see Limits.
	StorageQuotaBytes *int64 `json:"storage_quota_bytes,omitempty"`
	DefaultTTLDays    *int   `json:"default_ttl_days,omitempty"`
	// OwnerGroupID is the team accountable for the project: it supplies the
	// limits and it cannot be deleted while it still owns anything. Nil for a
	// project nobody has assigned to a team yet.
	OwnerGroupID *uuid.UUID `json:"owner_group_id,omitempty"`
	// CreatedByUserID preserves historical attribution by identifying the
	// deleted account row.
	CreatedByUserID *uuid.UUID `json:"created_by_user_id,omitempty"`
	PersonalOwnerID *uuid.UUID `json:"personal_owner_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// Folder has a Path of "/" and no ParentID when it is a project root.
type Folder struct {
	ID             uuid.UUID  `json:"id"`
	ProjectID      uuid.UUID  `json:"project_id"`
	ParentID       *uuid.UUID `json:"parent_id,omitempty"`
	Name           string     `json:"name"`
	Path           string     `json:"path"`
	DefaultTTLDays *int       `json:"default_ttl_days,omitempty"`
	CreatedBy      uuid.UUID  `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

type File struct {
	RevisionID       uuid.UUID  `json:"revision_id"`
	RevisionNumber   int64      `json:"revision_number"`
	ContentCreatedAt time.Time  `json:"content_created_at"`
	ID               uuid.UUID  `json:"id"`
	FolderID         uuid.UUID  `json:"folder_id"`
	Name             string     `json:"name"`
	SizeBytes        int64      `json:"size_bytes"`
	MimeType         string     `json:"mime_type"`
	StorageKey       string     `json:"-"`
	ChecksumSHA256   string     `json:"checksum_sha256,omitempty"`
	Metadata         JSONB      `json:"metadata,omitempty"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	UploadedBy       uuid.UUID  `json:"uploaded_by"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// FileContent identifies the object to serve for a file or a retained revision.
type FileContent struct {
	Name           string
	SizeBytes      int64
	MimeType       string
	StorageKey     string
	ChecksumSHA256 string
	UpdatedAt      time.Time
}

func (f *File) Content() FileContent {
	return FileContent{
		Name: f.Name, SizeBytes: f.SizeBytes, MimeType: f.MimeType,
		StorageKey: f.StorageKey, ChecksumSHA256: f.ChecksumSHA256, UpdatedAt: f.UpdatedAt,
	}
}

// RevisionObject identifies the bytes of a particular file revision.
type RevisionObject struct {
	FolderID    uuid.UUID
	FileID      uuid.UUID
	RevisionID  uuid.UUID
	CurrentName string
	FolderPath  string
	FileContent
}

// FileRevision describes a file version in its history, including the current one.
type FileRevision struct {
	ID             uuid.UUID `json:"id"`
	FileID         uuid.UUID `json:"file_id"`
	RevisionNumber int64     `json:"revision_number"`
	Name           string    `json:"name"`
	SizeBytes      int64     `json:"size_bytes"`
	MimeType       string    `json:"mime_type"`
	ChecksumSha256 string    `json:"checksum_sha256"`
	UploadedBy     uuid.UUID `json:"uploaded_by"`
	UploaderName   string    `json:"uploader_name"`
	CreatedAt      time.Time `json:"created_at"`
	IsCurrent      bool      `json:"is_current"`
}

// PersonalAccessToken is a long-lived credential for API and WebDAV access.
type PATScope struct {
	ProjectID *uuid.UUID `json:"project_id,omitempty"`
	ReadOnly  bool       `json:"read_only"`
	Admin     bool       `json:"admin"`
}

type PersonalAccessToken struct {
	PATScope
	ProjectSlug *string    `json:"project_slug,omitempty"`
	ID          uuid.UUID  `json:"id"`
	UserID      uuid.UUID  `json:"user_id"`
	Name        string     `json:"name"`
	TokenHash   string     `json:"-"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
}

type TokenStatus string

const (
	TokenActive  TokenStatus = "active"
	TokenExpired TokenStatus = "expired"
	TokenRevoked TokenStatus = "revoked"
)

func (p PersonalAccessToken) Status() TokenStatus {
	switch {
	case p.RevokedAt != nil:
		return TokenRevoked
	case p.ExpiresAt != nil && !p.ExpiresAt.After(time.Now()):
		return TokenExpired
	default:
		return TokenActive
	}
}

type ProjectMember struct {
	ProjectID uuid.UUID `json:"project_id"`
	UserID    uuid.UUID `json:"user_id"`
	RoleID    uuid.UUID `json:"role_id"`
	Role      Role      `json:"role"`
	RoleName  string    `json:"role_name,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type ProjectMemberWithUser struct {
	ProjectMember
	User *User `json:"user"`
}

// Group is a team: a set of people who can be shared with as a unit, who can
// own and reach projects, and whose limits those projects inherit.
type Group struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	CreatedBy   uuid.UUID `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`

	// The team's limits. Nil means the team says nothing about that limit and
	// the next tier decides — not that it is unlimited.
	StorageQuotaBytes *int64 `json:"storage_quota_bytes,omitempty"`
	MaxFileSizeBytes  *int64 `json:"max_file_size_bytes,omitempty"`
	DefaultTTLDays    *int   `json:"default_ttl_days,omitempty"`
}

// TeamProjectAccess is a team that can reach a project without owning it.
type TeamProjectAccess struct {
	GroupID   uuid.UUID `json:"group_id"`
	ProjectID uuid.UUID `json:"project_id"`
	RoleID    uuid.UUID `json:"role_id"`
	Role      Role      `json:"role"`
	RoleName  string    `json:"role_name,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type ResourceType string

const (
	ResourceTypeFile   ResourceType = "file"
	ResourceTypeFolder ResourceType = "folder"
)

func (r ResourceType) IsValid() bool {
	return r == ResourceTypeFile || r == ResourceTypeFolder
}

type ShareSubjectType string

const (
	ShareSubjectUser  ShareSubjectType = "user"
	ShareSubjectGroup ShareSubjectType = "group"
)

func (s ShareSubjectType) IsValid() bool {
	return s == ShareSubjectUser || s == ShareSubjectGroup
}

// ShareLink is a public, token-gated URL for a file or folder.
type ShareLink struct {
	ID        uuid.UUID `json:"id"`
	ProjectID uuid.UUID `json:"-"`
	// Token is known only on a new link and on a link found by its token.
	// The database holds a hash of it.
	Token string `json:"token,omitempty"`
	// URL is the page to send to people. Only the reply to a new link has it.
	URL           string       `json:"url,omitempty"`
	ResourceType  ResourceType `json:"resource_type"`
	ResourceID    uuid.UUID    `json:"resource_id"`
	PasswordHash  *string      `json:"-"`
	HasPassword   bool         `json:"has_password"`
	ExpiresAt     *time.Time   `json:"expires_at,omitempty"`
	MaxDownloads  *int         `json:"max_downloads,omitempty"`
	DownloadCount int          `json:"download_count"`
	// AllowUpload turns a folder link into a file drop: anyone holding it
	// may upload into the folder without an account.
	AllowUpload bool      `json:"allow_upload"`
	CreatedBy   uuid.UUID `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
	IsActive    bool      `json:"is_active"`
}

type ShareGrant struct {
	ID           uuid.UUID        `json:"id"`
	ProjectID    uuid.UUID        `json:"project_id"`
	ResourceType ResourceType     `json:"resource_type"`
	ResourceID   uuid.UUID        `json:"resource_id"`
	SubjectType  ShareSubjectType `json:"subject_type"`
	SubjectID    uuid.UUID        `json:"subject_id"`
	RoleID       uuid.UUID        `json:"role_id"`
	Role         Role             `json:"role"`
	RoleName     string           `json:"role_name,omitempty"`
	CreatedBy    uuid.UUID        `json:"created_by"`
	CreatedAt    time.Time        `json:"created_at"`
}

// IncompleteUpload tracks an in-progress TUS upload.
type IncompleteUpload struct {
	ReplaceFileID      *uuid.UUID           `json:"replace_file_id,omitempty"`
	ExpectedRevisionID *uuid.UUID           `json:"expected_revision_id,omitempty"`
	ConflictPolicy     UploadConflictPolicy `json:"conflict_policy"`
	ID                 uuid.UUID            `json:"id"`
	ProjectID          uuid.UUID            `json:"project_id"`
	FolderID           uuid.UUID            `json:"folder_id"`
	Filename           string               `json:"filename"`
	SizeBytes          int64                `json:"size_bytes"`
	OffsetBytes        int64                `json:"offset_bytes"`
	MimeType           string               `json:"mime_type"`
	StorageKey         string               `json:"-"`
	ChecksumState      []byte               `json:"-"`
	TTLDays            *int                 `json:"ttl_days,omitempty"`
	UploadedBy         uuid.UUID            `json:"uploaded_by"`
	CreatedAt          time.Time            `json:"created_at"`
	UpdatedAt          time.Time            `json:"updated_at"`
}

type UploadConflictPolicy string

const UploadConflictReplace UploadConflictPolicy = "replace"

const (
	UploadConflictError    UploadConflictPolicy = "error"
	UploadConflictSkip     UploadConflictPolicy = "skip"
	UploadConflictKeepBoth UploadConflictPolicy = "keep_both"
)

// AuditLog keeps an event readable after its project, user, or resource is deleted.
type AuditLog struct {
	ID uuid.UUID `json:"id"`
	// ProjectID is nil for instance-scoped events and can outlive the project.
	ProjectID *uuid.UUID `json:"project_id,omitempty"`
	// ProjectLabel names the project as it was when the event happened.
	ProjectLabel string `json:"project_label,omitempty"`
	// UserID is nil for anonymous actions, such as a public link download.
	UserID *uuid.UUID `json:"user_id,omitempty"`
	// ActorLabel names who acted, and survives the account being deleted.
	ActorLabel   string     `json:"actor_label,omitempty"`
	Action       string     `json:"action"`
	ResourceType string     `json:"resource_type,omitempty"`
	ResourceID   *uuid.UUID `json:"resource_id,omitempty"`
	IPAddress    string     `json:"ip_address,omitempty"`
	UserAgent    string     `json:"user_agent,omitempty"`
	Metadata     JSONB      `json:"metadata,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`

	Current AuditReferences `json:"-"`
}

// AuditReferences describes live records resolved with the audit page.
type AuditReferences struct {
	ActorName        string
	ActorEmail       string
	ProjectSlug      string
	ResourceName     string
	ResourcePath     string
	LocationID       string
	PersonalRedacted bool
}
