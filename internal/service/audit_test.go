package service

import (
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
)

func TestAuditLogKeepsTheTokenOfTheRequestApart(t *testing.T) {
	used, issued := uuid.New(), uuid.New()
	for _, test := range []struct {
		name     string
		facts    model.RequestFacts
		metadata model.JSONB
		want     model.JSONB
	}{
		{"an event about a file", model.RequestFacts{TokenID: used}, nil, model.JSONB{"token_id": used}},
		{"an event about a token", model.RequestFacts{}, model.JSONB{"token_id": issued}, model.JSONB{"token_id": issued}},
		{"an event about a token, made with a token", model.RequestFacts{TokenID: used}, model.JSONB{"token_id": issued}, model.JSONB{"token_id": issued, "actor_token_id": used}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := NewAuditLog(test.facts, AuditEntry{Action: model.AuditTokenIssue, Metadata: test.metadata}).Metadata
			if len(got) != len(test.want) || got["token_id"] != test.want["token_id"] || got["actor_token_id"] != test.want["actor_token_id"] {
				t.Errorf("metadata = %v, want %v", got, test.want)
			}
		})
	}
}
