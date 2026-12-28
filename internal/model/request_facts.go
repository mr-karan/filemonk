package model

import "github.com/google/uuid"

// RequestFacts is the identity and provenance captured at the HTTP boundary.
type RequestFacts struct {
	UserID  *uuid.UUID
	TokenID uuid.UUID
	// ConnectionID is set instead of TokenID when a connected app made the request.
	ConnectionID uuid.UUID
	ActorLabel   string
	IPAddress    string
	UserAgent    string
	ActorName    string
	Via          string
	// Client is the name of an agent app. A connected app has the name that its
	// owner approved. Any other app names itself, and nothing verifies that.
	Client       string
	ProjectID    uuid.UUID
	ProjectLabel string
}
