package model

import (
	"net/url"
	"time"

	"github.com/google/uuid"
)

// ConnectedApp is an app that a person let into their files through OAuth.
type ConnectedApp struct {
	ID     uuid.UUID `json:"id"`
	UserID uuid.UUID `json:"-"`
	// ClientID is the web address of the document that describes the app.
	ClientID    string     `json:"client_id"`
	Name        string     `json:"name"`
	ProjectID   *uuid.UUID `json:"project_id,omitempty"`
	ProjectSlug *string    `json:"project_slug,omitempty"`
	ReadOnly    bool       `json:"read_only"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
}

// Host is the part of ClientID that tells people who runs the app.
func (a ConnectedApp) Host() string {
	u, err := url.Parse(a.ClientID)
	if err != nil {
		return ""
	}
	return u.Host
}

func (a ConnectedApp) AuditMetadata(accountName string) JSONB {
	return JSONB{
		"account_id": a.UserID, "account_name": accountName, "connection_id": a.ID, "name": a.Name,
		"client_id": a.ClientID, "project_id": a.ProjectID, "read_only": a.ReadOnly,
	}
}
