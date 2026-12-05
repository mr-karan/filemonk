package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

const PersonalAccessTokenPrefix = "fm_pat_"

type PersonalAccessTokenRepository struct {
	db *DB
}

func NewPersonalAccessTokenRepository(db *DB) *PersonalAccessTokenRepository {
	return &PersonalAccessTokenRepository{db: db}
}

func (r *PersonalAccessTokenRepository) Create(ctx context.Context, userID uuid.UUID, name string, expiresAt *time.Time, scope model.PATScope) (*model.PersonalAccessToken, string, error) {
	raw, hash, err := generateToken(PersonalAccessTokenPrefix)
	if err != nil {
		return nil, "", err
	}

	result, err := r.db.Queries.CreatePAT(ctx, sqlc.CreatePATParams{
		ID:        NewUUID(),
		UserID:    userID,
		Name:      name,
		TokenHash: hash,
		ExpiresAt: TimePtrToTimestamptz(expiresAt),
		ProjectID: UUIDToNullable(scope.ProjectID),
		ReadOnly:  scope.ReadOnly,
		Admin:     scope.Admin,
	})
	if err != nil {
		return nil, "", fmt.Errorf("failed to create personal access token: %w", err)
	}

	return patToModel(result), raw, nil
}

func (r *PersonalAccessTokenRepository) GetByToken(ctx context.Context, token string) (*model.PersonalAccessToken, error) {
	hash := HashToken(token)

	result, err := r.db.Queries.GetPATByHash(ctx, hash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get personal access token: %w", err)
	}

	return patToModel(result), nil
}

func (r *PersonalAccessTokenRepository) ListByUser(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*model.PersonalAccessToken, int, error) {
	total, err := r.db.Queries.CountPATsByUser(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count personal access tokens: %w", err)
	}

	results, err := r.db.Queries.ListPATsByUser(ctx, sqlc.ListPATsByUserParams{
		UserID: userID,
		Limit:  int32(limit),
		Offset: int32(offset),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list personal access tokens: %w", err)
	}

	tokens := make([]*model.PersonalAccessToken, 0, len(results))
	for _, result := range results {
		token := patToModel(result.PersonalAccessToken)
		token.ProjectSlug = result.ProjectSlug
		tokens = append(tokens, token)
	}
	return tokens, int(total), nil
}

func (r *PersonalAccessTokenRepository) Revoke(ctx context.Context, id uuid.UUID, userID uuid.UUID) error {
	pat, err := r.db.Queries.GetPATByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPersonalAccessTokenNotFound
		}
		return fmt.Errorf("failed to get personal access token: %w", err)
	}

	if pat.UserID != userID {
		return ErrPersonalAccessTokenNotFound
	}

	err = r.db.Queries.RevokePAT(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to revoke personal access token: %w", err)
	}
	return nil
}

func (r *PersonalAccessTokenRepository) TouchLastUsed(ctx context.Context, id uuid.UUID) error {
	err := r.db.Queries.UpdatePATLastUsed(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to update personal access token usage: %w", err)
	}
	return nil
}
