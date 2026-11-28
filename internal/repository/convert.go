package repository

import (
	"encoding/json"
	"fmt"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

func encodeMetadata(metadata model.JSONB) ([]byte, error) {
	if metadata == nil {
		return nil, nil
	}
	b, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encoding metadata: %w", err)
	}
	return b, nil
}

func decodeMetadata(b []byte) (model.JSONB, error) {
	if b == nil {
		return nil, nil
	}
	var metadata model.JSONB
	if err := json.Unmarshal(b, &metadata); err != nil {
		return nil, fmt.Errorf("decoding metadata: %w", err)
	}
	return metadata, nil
}

// projectToModel converts sqlc.Project to model.Project
func projectToModel(p sqlc.Project) *model.Project {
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

// folderToModel converts sqlc.Folder to model.Folder
func folderToModel(f sqlc.Folder) *model.Folder {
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

// foldersToModels converts []sqlc.Folder to []*model.Folder
func foldersToModels(folders []sqlc.Folder) []*model.Folder {
	result := make([]*model.Folder, len(folders))
	for i, f := range folders {
		result[i] = folderToModel(f)
	}
	return result
}

// fileToModel converts sqlc.File to model.File
func fileToModel(f sqlc.File) (*model.File, error) {
	metadata, err := decodeMetadata(f.Metadata)
	if err != nil {
		return nil, fmt.Errorf("converting file %s: %w", f.ID, err)
	}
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
		Metadata:         metadata,
		ExpiresAt:        TimestamptzToTimePtr(f.ExpiresAt),
		UploadedBy:       f.UploadedBy,
		CreatedAt:        TimestamptzToTime(f.CreatedAt),
		UpdatedAt:        TimestamptzToTime(f.UpdatedAt),
	}, nil
}

func filesToModels(files []sqlc.File) ([]*model.File, error) {
	result := make([]*model.File, len(files))
	for i, row := range files {
		file, err := fileToModel(row)
		if err != nil {
			return nil, err
		}
		result[i] = file
	}
	return result, nil
}

// groupToModel converts sqlc.Group to model.Group
func groupToModel(g sqlc.Group) *model.Group {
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

// shareLinkToModel converts sqlc.ShareLink to model.ShareLink
func shareLinkToModel(s sqlc.ShareLink) *model.ShareLink {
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
		AllowUpload:   s.AllowUpload,
	}
}

// patToModel converts sqlc.PersonalAccessToken to model.PersonalAccessToken
func patToModel(p sqlc.PersonalAccessToken) *model.PersonalAccessToken {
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

// patsToModels converts []sqlc.PersonalAccessToken to []*model.PersonalAccessToken
func patsToModels(pats []sqlc.PersonalAccessToken) []*model.PersonalAccessToken {
	result := make([]*model.PersonalAccessToken, len(pats))
	for i, p := range pats {
		result[i] = patToModel(p)
	}
	return result
}

func modelUser(row sqlc.User) *model.User {
	return &model.User{
		ID:               row.ID,
		Email:            row.Email,
		Name:             row.Name,
		AvatarURL:        row.AvatarUrl,
		PasswordHash:     row.PasswordHash,
		OIDCProvider:     row.OidcProvider,
		OIDCSubject:      row.OidcSubject,
		IsAdmin:          row.IsAdmin,
		IsServiceAccount: row.IsServiceAccount,
		LastSignInAt:     TimestamptzToTimePtr(row.LastSignInAt),
		CreatedAt:        TimestamptzToTime(row.CreatedAt),
		UpdatedAt:        TimestamptzToTime(row.UpdatedAt),
	}
}
