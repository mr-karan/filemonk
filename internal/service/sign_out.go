package service

import (
	"context"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// SignOut ends the session that a refresh token belongs to. The event goes
// through the queue, so an audit log that cannot be written never keeps
// someone signed in. A token that has already ended records nothing.
func SignOut(ctx context.Context, tokens *repository.TokenRepository, audit *AuditService, facts model.RequestFacts, refreshToken string) error {
	ended, err := tokens.Revoke(ctx, refreshToken)
	if err != nil || ended == nil {
		return err
	}
	facts.UserID, facts.ActorLabel, facts.ActorName = &ended.UserID, ended.Email, ended.Name
	audit.Log(facts, AuditEntry{Action: model.AuditUserLogout, ResourceType: "user", ResourceID: ended.UserID})
	return nil
}
