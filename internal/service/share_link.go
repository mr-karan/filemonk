package service

import (
	"context"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// PublicShareMode distinguishes link metadata and password verification from
// reading a resource or submitting a file.
type PublicShareMode int

const (
	ShareLinkInfo PublicShareMode = iota
	ShareLinkRead
	ShareLinkUpload
)

// ResolvePublicShareLink returns nil when the token is unavailable for mode.
// Callers verify the visitor's password before revealing resource details.
func ResolvePublicShareLink(ctx context.Context, links *repository.ShareRepository, settings Settings, token string, mode PublicShareMode) (*model.ShareLink, error) {
	if !settings.ShareLinksEnabled {
		return nil, nil
	}

	link, err := links.GetByToken(ctx, token)
	if err != nil {
		return nil, err
	}
	if link == nil || !link.IsActive ||
		(settings.ShareRequirePassword && !link.HasPassword) ||
		(link.ExpiresAt != nil && !time.Now().Before(*link.ExpiresAt)) ||
		(link.MaxDownloads != nil && link.DownloadCount >= *link.MaxDownloads) {
		return nil, nil
	}

	if link.AllowUpload && (!settings.ShareAllowUploadLinks || link.ResourceType != model.ResourceTypeFolder) {
		return nil, nil
	}
	switch {
	case mode == ShareLinkInfo:
		return link, nil
	case mode == ShareLinkRead && !link.AllowUpload:
		return link, nil
	case mode == ShareLinkUpload && link.AllowUpload:
		return link, nil
	default:
		return nil, nil
	}
}
