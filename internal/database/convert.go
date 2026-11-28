// Package database provides database utilities including type conversions between sqlc and model types.
package database

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// TimestamptzToTime converts pgtype.Timestamptz to time.Time
func TimestamptzToTime(ts pgtype.Timestamptz) time.Time {
	if ts.Valid {
		return ts.Time
	}
	return time.Time{}
}

// TimestamptzToTimePtr converts pgtype.Timestamptz to *time.Time
func TimestamptzToTimePtr(ts pgtype.Timestamptz) *time.Time {
	if ts.Valid {
		return &ts.Time
	}
	return nil
}

// TimeToTimestamptz converts time.Time to pgtype.Timestamptz
func TimeToTimestamptz(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{Valid: false}
	}
	return pgtype.Timestamptz{Time: t, Valid: true}
}

// TimePtrToTimestamptz converts *time.Time to pgtype.Timestamptz
func TimePtrToTimestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{Valid: false}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// UUIDToNullable converts uuid.UUID to pgtype.UUID
func UUIDToNullable(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{Valid: false}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

// NullableToUUIDPtr converts pgtype.UUID to *uuid.UUID
func NullableToUUIDPtr(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	u := uuid.UUID(id.Bytes)
	return &u
}

// Int32PtrToInt converts *int32 to *int
func Int32PtrToInt(v *int32) *int {
	if v == nil {
		return nil
	}
	i := int(*v)
	return &i
}

// IntPtrToInt32 converts *int to *int32
func IntPtrToInt32(v *int) *int32 {
	if v == nil {
		return nil
	}
	i := int32(*v)
	return &i
}

// JSONBToBytes converts model.JSONB to []byte
func JSONBToBytes(j model.JSONB) []byte {
	if j == nil {
		return nil
	}
	b, _ := json.Marshal(j)
	return b
}

// BytesToJSONB converts []byte to model.JSONB
func BytesToJSONB(b []byte) model.JSONB {
	if b == nil {
		return nil
	}
	var j model.JSONB
	_ = json.Unmarshal(b, &j)
	return j
}

// ProjectToModel converts sqlc.Project to model.Project
func ProjectToModel(p sqlc.Project) *model.Project {
	return &model.Project{
		ID:                p.ID,
		Name:              p.Name,
		Slug:              p.Slug,
		Description:       p.Description,
		OwnerID:           p.OwnerID,
		StorageBackend:    model.StorageBackend(p.StorageBackend),
		StorageQuotaBytes: p.StorageQuotaBytes,
		OwnerGroupID:      NullableToUUIDPtr(p.OwnerGroupID),
		CreatedByUserID:   NullableToUUIDPtr(p.CreatedByUserID),
		CreatedAt:         TimestamptzToTime(p.CreatedAt),
		UpdatedAt:         TimestamptzToTime(p.UpdatedAt),
	}
}

// FolderToModel converts sqlc.Folder to model.Folder
func FolderToModel(f sqlc.Folder) *model.Folder {
	return &model.Folder{
		ID:             f.ID,
		ProjectID:      f.ProjectID,
		ParentID:       NullableToUUIDPtr(f.ParentID),
		Name:           f.Name,
		Path:           f.Path,
		DefaultTTLDays: Int32PtrToInt(f.DefaultTtlDays),
		CreatedBy:      f.CreatedBy,
		CreatedAt:      TimestamptzToTime(f.CreatedAt),
		UpdatedAt:      TimestamptzToTime(f.UpdatedAt),
	}
}

// FoldersToModels converts []sqlc.Folder to []*model.Folder
func FoldersToModels(folders []sqlc.Folder) []*model.Folder {
	result := make([]*model.Folder, len(folders))
	for i, f := range folders {
		result[i] = FolderToModel(f)
	}
	return result
}

// FileToModel converts sqlc.File to model.File
func FileToModel(f sqlc.File) *model.File {
	return &model.File{
		RevisionID:       f.RevisionID,
		RevisionNumber:   f.RevisionNumber,
		ContentCreatedAt: f.ContentCreatedAt,
		ID:               f.ID,
		FolderID:         f.FolderID,
		Name:             f.Name,
		SizeBytes:        f.SizeBytes,
		MimeType:         f.MimeType,
		StorageKey:       f.StorageKey,
		ChecksumSHA256:   f.ChecksumSha256,
		Metadata:         BytesToJSONB(f.Metadata),
		ExpiresAt:        TimestamptzToTimePtr(f.ExpiresAt),
		UploadedBy:       f.UploadedBy,
		CreatedAt:        TimestamptzToTime(f.CreatedAt),
		UpdatedAt:        TimestamptzToTime(f.UpdatedAt),
	}
}

// FilesToModels converts []sqlc.File to []*model.File
func FilesToModels(files []sqlc.File) []*model.File {
	result := make([]*model.File, len(files))
	for i, f := range files {
		result[i] = FileToModel(f)
	}
	return result
}

// GroupToModel converts sqlc.Group to model.Group
func GroupToModel(g sqlc.Group) *model.Group {
	var desc string
	if g.Description != nil {
		desc = *g.Description
	}
	return &model.Group{
		ID:                g.ID,
		Name:              g.Name,
		Description:       desc,
		CreatedBy:         g.CreatedBy,
		CreatedAt:         TimestamptzToTime(g.CreatedAt),
		UpdatedAt:         TimestamptzToTime(g.UpdatedAt),
		StorageQuotaBytes: g.StorageQuotaBytes,
		MaxFileSizeBytes:  g.MaxFileSizeBytes,
		DefaultTTLDays:    Int32PtrToInt(g.DefaultTtlDays),
	}
}

// ShareLinkToModel converts sqlc.ShareLink to model.ShareLink
func ShareLinkToModel(s sqlc.ShareLink) *model.ShareLink {
	var maxDownloads *int
	if s.MaxDownloads != nil {
		md := int(*s.MaxDownloads)
		maxDownloads = &md
	}
	return &model.ShareLink{
		ID:            s.ID,
		ProjectID:     s.ProjectID,
		Token:         s.Token,
		ResourceType:  model.ResourceType(s.ResourceType),
		ResourceID:    s.ResourceID,
		PasswordHash:  s.PasswordHash,
		HasPassword:   s.PasswordHash != nil,
		ExpiresAt:     TimestamptzToTimePtr(s.ExpiresAt),
		MaxDownloads:  maxDownloads,
		DownloadCount: int(s.DownloadCount),
		CreatedBy:     s.CreatedBy,
		CreatedAt:     TimestamptzToTime(s.CreatedAt),
		IsActive:      s.IsActive,
	}
}

// PATToModel converts sqlc.PersonalAccessToken to model.PersonalAccessToken
func PATToModel(p sqlc.PersonalAccessToken) *model.PersonalAccessToken {
	return &model.PersonalAccessToken{
		ID:         p.ID,
		UserID:     p.UserID,
		Name:       p.Name,
		TokenHash:  p.TokenHash,
		CreatedAt:  TimestamptzToTime(p.CreatedAt),
		ExpiresAt:  TimestamptzToTimePtr(p.ExpiresAt),
		LastUsedAt: TimestamptzToTimePtr(p.LastUsedAt),
		RevokedAt:  TimestamptzToTimePtr(p.RevokedAt),
	}
}

// PATsToModels converts []sqlc.PersonalAccessToken to []*model.PersonalAccessToken
func PATsToModels(pats []sqlc.PersonalAccessToken) []*model.PersonalAccessToken {
	result := make([]*model.PersonalAccessToken, len(pats))
	for i, p := range pats {
		result[i] = PATToModel(p)
	}
	return result
}
