package model

import "github.com/google/uuid"

// RequestFacts is the identity and provenance captured at the HTTP boundary.
type RequestFacts struct {
	UserID     *uuid.UUID
	TokenID    uuid.UUID
	ActorLabel string
	IPAddress  string
	UserAgent  string
	ActorName  string
	Via        string
	// Client is the name an agent app gives itself. Nothing verifies it.
	Client       string
	ProjectID    uuid.UUID
	ProjectLabel string
}
