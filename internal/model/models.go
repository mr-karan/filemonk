// Package model defines all domain model types for FileMonk.
package model

import (
	"time"

	"github.com/google/uuid"
)

// JSONB represents arbitrary JSON data stored in PostgreSQL.
type JSONB map[string]interface{}

// StorageBackend is the type of object storage backing a project.
type StorageBackend string

const (
	StorageBackendLocal StorageBackend = "local"
	StorageBackendS3    StorageBackend = "s3"
)

func (s StorageBackend) IsValid() bool {
	return s == StorageBackendLocal || s == StorageBackendS3
}

// Role is a level of access over a resource. The same values are used for
// project membership and for share grants, but the two contexts do not accept
// the same set — see IsValidMemberRole and IsValidShareRole.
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

// Rank orders the roles so "which of these two is stronger" has one answer.
// An unknown role ranks 0, below every real tier, so a value this build does
// not recognise can never win a comparison.
//
// This existed twice more before: a switch in the shared handler, and a map in
// project middleware that predated RoleUploader and so ranked it below viewer.
// The SQL form in repository.roleRankSQL cannot call this — it runs inside a
// query — but a test asserts the two agree tier for tier.
func (r Role) Rank() int {
	switch r {
	case RoleViewer:
		return 1
	case RoleUploader:
		return 2
	case RoleEditor:
		return 3
	case RoleAdmin:
		return 4
	default:
		return 0
	}
}

// IsValid reports whether r is a role this build knows about at all. It says
// nothing about where the role may be assigned; callers accepting a role from
// a request want IsValidMemberRole or IsValidShareRole instead.
func (r Role) IsValid() bool {
	return r == RoleViewer || r == RoleUploader || r == RoleEditor || r == RoleAdmin
}

// IsValidMemberRole reports whether r may be assigned as project membership.
//
// 'uploader' is deliberately absent: it is a tier for a grant on one folder,
// where "add but do not remove" is a coherent thing to say. Across a whole
// project it is not a level anyone has asked for, and an allowlist here means
// a role added for grants cannot leak into membership by default.
func (r Role) IsValidMemberRole() bool {
	return r == RoleViewer || r == RoleEditor || r == RoleAdmin
}

// IsValidShareRole reports whether r may be delegated by a share grant.
//
// 'admin' is absent because a grant delegates access to one file or folder,
// and the admin tier is about the project: members, deletion, audit. Nothing
// a grant covers could use it.
func (r Role) IsValidShareRole() bool {
	return r == RoleViewer || r == RoleUploader || r == RoleEditor
}

// Permission is the full set of capabilities derived from a Role.
type Permission struct {
	CanView          bool
	CanDownload      bool
	CanUpload        bool
	CanCreateFolders bool
	CanRename        bool
	CanDelete        bool
	CanEditMetadata  bool
	CanCreateShares  bool
	CanManageMembers bool
	CanDeleteProject bool
	CanViewAuditLogs bool
}

// GetPermissions returns the Permission set for the given Role.
func GetPermissions(role Role) Permission {
	switch role {
	case RoleViewer:
		return Permission{
			CanView:     true,
			CanDownload: true,
		}
	case RoleUploader:
		// Adding is allowed, removing is not: no CanDelete and no CanRename,
		// because either one lets the holder make an existing file disappear
		// from where its owner left it.
		return Permission{
			CanView:          true,
			CanDownload:      true,
			CanUpload:        true,
			CanCreateFolders: true,
		}
	case RoleEditor:
		return Permission{
			CanView:          true,
			CanDownload:      true,
			CanUpload:        true,
			CanCreateFolders: true,
			CanRename:        true,
			CanDelete:        true,
			CanEditMetadata:  true,
			CanCreateShares:  true,
		}
	case RoleAdmin:
		return Permission{
			CanView:          true,
			CanDownload:      true,
			CanUpload:        true,
			CanCreateFolders: true,
			CanRename:        true,
			CanDelete:        true,
			CanEditMetadata:  true,
			CanCreateShares:  true,
			CanManageMembers: true,
			CanDeleteProject: true,
			CanViewAuditLogs: true,
		}
	default:
		return Permission{}
	}
}

// User is a registered account (human or service account).
type User struct {
	ID               uuid.UUID  `json:"id"`
	Email            string     `json:"email"`
	Name             string     `json:"name"`
	AvatarURL        *string    `json:"avatar_url,omitempty"`
	PasswordHash     string     `json:"-"`
	OIDCProvider     *string    `json:"-"`
	OIDCSubject      *string    `json:"-"`
	IsAdmin          bool       `json:"is_admin"`
	IsServiceAccount bool       `json:"is_service_account"`
	LastSignInAt     *time.Time `json:"last_sign_in_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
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
	// OwnerGroupID is the team accountable for the project: it supplies the
	// limits and it cannot be deleted while it still owns anything. Nil for a
	// project nobody has assigned to a team yet.
	OwnerGroupID *uuid.UUID `json:"owner_group_id,omitempty"`
	// CreatedByUserID preserves historical attribution by identifying the
	// deleted account row.
	CreatedByUserID *uuid.UUID `json:"created_by_user_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// Folder is a node in a project's directory tree.
// Root folders have no ParentID and a Path of "/".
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

// File is a stored object with metadata.
type File struct {
	ID             uuid.UUID  `json:"id"`
	FolderID       uuid.UUID  `json:"folder_id"`
	Name           string     `json:"name"`
	SizeBytes      int64      `json:"size_bytes"`
	MimeType       string     `json:"mime_type"`
	StorageKey     string     `json:"-"`
	ChecksumSHA256 string     `json:"checksum_sha256,omitempty"`
	Metadata       JSONB      `json:"metadata,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	UploadedBy     uuid.UUID  `json:"uploaded_by"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// PersonalAccessToken is a long-lived credential for API and WebDAV access.
type PersonalAccessToken struct {
	ID         uuid.UUID  `json:"id"`
	UserID     uuid.UUID  `json:"user_id"`
	Name       string     `json:"name"`
	TokenHash  string     `json:"-"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// ProjectMember links a User to a Project with a Role.
type ProjectMember struct {
	ProjectID uuid.UUID `json:"project_id"`
	UserID    uuid.UUID `json:"user_id"`
	Role      Role      `json:"role"`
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
	Role      Role      `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

// ResourceType distinguishes shareable resource kinds.
type ResourceType string

const (
	ResourceTypeFile   ResourceType = "file"
	ResourceTypeFolder ResourceType = "folder"
)

func (r ResourceType) IsValid() bool {
	return r == ResourceTypeFile || r == ResourceTypeFolder
}

// ShareSubjectType is who receives a ShareGrant.
type ShareSubjectType string

const (
	ShareSubjectTypeUser  ShareSubjectType = "user"
	ShareSubjectTypeGroup ShareSubjectType = "group"
)

func (s ShareSubjectType) IsValid() bool {
	return s == ShareSubjectTypeUser || s == ShareSubjectTypeGroup
}

const (
	ShareSubjectUser  = ShareSubjectTypeUser
	ShareSubjectGroup = ShareSubjectTypeGroup
)

// ShareLink is a public, token-gated URL for a file or folder.
type ShareLink struct {
	ID            uuid.UUID    `json:"id"`
	Token         string       `json:"token"`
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

// ShareGrant gives a specific User or Group access to a resource.
type ShareGrant struct {
	ID           uuid.UUID        `json:"id"`
	ProjectID    uuid.UUID        `json:"project_id"`
	ResourceType ResourceType     `json:"resource_type"`
	ResourceID   uuid.UUID        `json:"resource_id"`
	SubjectType  ShareSubjectType `json:"subject_type"`
	SubjectID    uuid.UUID        `json:"subject_id"`
	Role         Role             `json:"role"`
	CreatedBy    uuid.UUID        `json:"created_by"`
	CreatedAt    time.Time        `json:"created_at"`
}

// IncompleteUpload tracks an in-progress TUS upload.
type IncompleteUpload struct {
	ID                uuid.UUID `json:"id"`
	ProjectID         uuid.UUID `json:"project_id"`
	FolderID          uuid.UUID `json:"folder_id"`
	Filename          string    `json:"filename"`
	SizeBytes         int64     `json:"size_bytes"`
	OffsetBytes       int64     `json:"offset_bytes"`
	MimeType          string    `json:"mime_type"`
	StorageKey        string    `json:"storage_key"`
	MultipartUploadID *string   `json:"multipart_upload_id,omitempty"`
	PartSize          *int64    `json:"part_size,omitempty"`
	ChecksumState     []byte    `json:"-"`
	TTLDays           *int      `json:"ttl_days,omitempty"`
	UploadedBy        uuid.UUID `json:"uploaded_by"`
	// Status is 'uploading' while chunks are still expected and 'finalizing'
	// once every byte is in storage but the object and file row are not yet
	// written. See IncompleteUploadRepository.BeginFinalizing.
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// UploadPart records a single completed part within a multipart upload.
type UploadPart struct {
	UploadID   uuid.UUID `json:"upload_id"`
	PartNumber int       `json:"part_number"`
	SizeBytes  int64     `json:"size_bytes"`
	ETag       string    `json:"etag"`
}

// AuditLog records a mutating action performed by a user.
// AuditLog is one recorded action. It is written to be durable: a record
// must stay readable after the project, user or resource it refers to is
// gone, so the identifying labels are captured at write time rather than
// resolved by join at read time.
type AuditLog struct {
	ID uuid.UUID `json:"id"`
	// ProjectID is nil for instance-scoped events (settings, user admin),
	// and is cleared if the project is later deleted.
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
}
