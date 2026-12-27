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

var (
	ErrStorageLocationNotFound   = errors.New("storage location not found")
	ErrStorageCredentialNotFound = errors.New("storage credential not found")
)

type StorageLocation struct {
	ID             uuid.UUID            `json:"id"`
	Name           string               `json:"name"`
	Type           model.StorageBackend `json:"type"`
	Endpoint       string               `json:"endpoint"`
	PublicEndpoint string               `json:"public_endpoint"`
	Bucket         string               `json:"bucket"`
	Root           string               `json:"root"`
	Region         string               `json:"region"`
	Addressing     string               `json:"addressing"`
	CredentialMode string               `json:"credential_mode"`
	State          string               `json:"state"`
	CreatedBy      *uuid.UUID           `json:"created_by,omitempty"`
	CreatedAt      time.Time            `json:"created_at"`
	UpdatedAt      time.Time            `json:"updated_at"`
}

const (
	CredentialModeExternal = "external"
	CredentialModeStored   = "stored"
	StorageStateActive     = "active"
	AddressingPath         = "path"
	AddressingVirtual      = "virtual"
)

type StorageCredentialEnvelope struct {
	LocationID uuid.UUID
	SealedSecret
	UpdatedAt time.Time
}

type SealedSecret struct {
	FormatVersion int
	KeyID         string
	Nonce         []byte
	Ciphertext    []byte
}

type StorageLocationRepository struct{ db *DB }

func NewStorageLocationRepository(db *DB) *StorageLocationRepository {
	return &StorageLocationRepository{db: db}
}

func (r *StorageLocationRepository) List(ctx context.Context) ([]StorageLocation, error) {
	rows, err := r.db.Queries.ListStorageLocations(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list storage locations: %w", err)
	}
	out := make([]StorageLocation, 0, len(rows))
	for _, row := range rows {
		out = append(out, storageLocationFromRow(row))
	}
	return out, nil
}

func (r *StorageLocationRepository) GetByID(ctx context.Context, id uuid.UUID) (*StorageLocation, error) {
	row, err := r.db.Queries.GetStorageLocationByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStorageLocationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get storage location: %w", err)
	}
	loc := storageLocationFromRow(row)
	return &loc, nil
}

func (r *StorageLocationRepository) GetActiveByType(ctx context.Context, backend model.StorageBackend) (*StorageLocation, error) {
	row, err := r.db.Queries.GetActiveStorageLocationByType(ctx, sqlc.StorageBackend(backend))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStorageLocationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get active storage location: %w", err)
	}
	loc := storageLocationFromRow(row)
	return &loc, nil
}

func (r *StorageLocationRepository) Count(ctx context.Context) (int, error) {
	n, err := r.db.Queries.CountStorageLocations(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to count storage locations: %w", err)
	}
	return int(n), nil
}

func (r *StorageLocationRepository) Create(ctx context.Context, loc *StorageLocation, audit AuditEvent[*StorageLocation]) error {
	if loc.ID == uuid.Nil {
		loc.ID = NewUUID()
	}
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*StorageLocation, error) {
		return loc, insertStorageLocation(ctx, queries, loc)
	})
	return err
}

func insertStorageLocation(ctx context.Context, queries *sqlc.Queries, loc *StorageLocation) error {
	row, err := queries.CreateStorageLocation(ctx, storageLocationParams(loc))
	if err != nil {
		return fmt.Errorf("failed to create storage location: %w", err)
	}
	*loc = storageLocationFromRow(row)
	return nil
}

func (r *StorageLocationRepository) Update(ctx context.Context, loc *StorageLocation, audit AuditEvent[*StorageLocation]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*StorageLocation, error) {
		row, err := queries.UpdateStorageLocation(ctx, updateStorageLocationParams(loc))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrStorageLocationNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("failed to update storage location: %w", err)
		}
		*loc = storageLocationFromRow(row)
		return loc, nil
	})
	return err
}

func (r *StorageLocationRepository) HoldsData(ctx context.Context, backend model.StorageBackend) (bool, error) {
	used, err := r.db.Queries.StorageLocationHoldsData(ctx, sqlc.StorageBackend(backend))
	if err != nil {
		return false, fmt.Errorf("failed to check whether storage location %q holds data: %w", backend, err)
	}
	return used != nil && *used, nil
}

func (r *StorageLocationRepository) HasProjects(ctx context.Context, backend model.StorageBackend) (bool, error) {
	used, err := r.db.Queries.StorageBackendHasProjects(ctx, sqlc.StorageBackend(backend))
	if err != nil {
		return false, fmt.Errorf("failed to check projects using storage backend %q: %w", backend, err)
	}
	return used, nil
}

func (r *StorageLocationRepository) GetCredential(ctx context.Context, locationID uuid.UUID) (*StorageCredentialEnvelope, error) {
	row, err := r.db.Queries.GetStorageCredential(ctx, locationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStorageCredentialNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read storage credential: %w", err)
	}
	return &StorageCredentialEnvelope{LocationID: row.LocationID, SealedSecret: SealedSecret{FormatVersion: int(row.FormatVersion), KeyID: row.KeyID, Nonce: row.Nonce, Ciphertext: row.Ciphertext}, UpdatedAt: row.UpdatedAt}, nil
}

func (r *StorageLocationRepository) HasCredential(ctx context.Context, locationID uuid.UUID) (bool, error) {
	exists, err := r.db.Queries.HasStorageCredential(ctx, locationID)
	if err != nil {
		return false, fmt.Errorf("failed to check storage credential: %w", err)
	}
	return exists, nil
}

type CredentialAudit struct {
	UserID     *uuid.UUID
	ActorLabel string
	Action     model.AuditAction
	IPAddress  string
	UserAgent  string
	Metadata   model.JSONB
}

// CreateWithCredential inserts the location, its first credential and the audit
// entry for each in one transaction.
func (r *StorageLocationRepository) CreateWithCredential(ctx context.Context, loc *StorageLocation, env *StorageCredentialEnvelope, credentialAudit CredentialAudit, audit AuditEvent[*StorageLocation]) error {
	return r.withCredentialTx(ctx, credentialAudit, func(q *sqlc.Queries) error {
		if err := insertStorageLocation(ctx, q, loc); err != nil {
			return err
		}
		if err := audit.record(ctx, q, loc); err != nil {
			return err
		}
		return upsertCredential(ctx, q, env, credentialAudit.UserID)
	})
}

func (r *StorageLocationRepository) SaveCredential(ctx context.Context, env *StorageCredentialEnvelope, audit CredentialAudit) error {
	return r.withCredentialTx(ctx, audit, func(q *sqlc.Queries) error {
		if err := upsertCredential(ctx, q, env, audit.UserID); err != nil {
			return err
		}
		return setCredentialMode(ctx, q, env.LocationID, CredentialModeStored)
	})
}

func upsertCredential(ctx context.Context, q *sqlc.Queries, env *StorageCredentialEnvelope, actor *uuid.UUID) error {
	err := q.UpsertStorageCredential(ctx, sqlc.UpsertStorageCredentialParams{
		LocationID: env.LocationID, FormatVersion: int16(env.FormatVersion), KeyID: env.KeyID,
		Nonce: env.Nonce, Ciphertext: env.Ciphertext, UpdatedBy: UUIDToNullable(actor),
	})
	if err != nil {
		return fmt.Errorf("failed to save storage credential: %w", err)
	}
	return nil
}

func (r *StorageLocationRepository) ReplaceCredentialEnvelope(ctx context.Context, locationID uuid.UUID, env *StorageCredentialEnvelope) error {
	_, err := r.db.Queries.UpdateStorageCredentialEnvelope(ctx, sqlc.UpdateStorageCredentialEnvelopeParams{LocationID: locationID, FormatVersion: int16(env.FormatVersion), KeyID: env.KeyID, Nonce: env.Nonce, Ciphertext: env.Ciphertext})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStorageCredentialNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to re-seal credential: %w", err)
	}
	return nil
}

func (r *StorageLocationRepository) DeleteCredential(ctx context.Context, locationID uuid.UUID, audit CredentialAudit) error {
	return r.withCredentialTx(ctx, audit, func(q *sqlc.Queries) error {
		if _, err := q.DeleteStorageCredential(ctx, locationID); errors.Is(err, pgx.ErrNoRows) {
			return ErrStorageCredentialNotFound
		} else if err != nil {
			return fmt.Errorf("failed to delete storage credential: %w", err)
		}
		return setCredentialMode(ctx, q, locationID, CredentialModeExternal)
	})
}

func setCredentialMode(ctx context.Context, q *sqlc.Queries, locationID uuid.UUID, mode string) error {
	_, err := q.SetStorageLocationCredentialMode(ctx, sqlc.SetStorageLocationCredentialModeParams{ID: locationID, CredentialMode: sqlc.StorageCredentialMode(mode)})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStorageLocationNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to set credential mode: %w", err)
	}
	return nil
}

func (r *StorageLocationRepository) withCredentialTx(ctx context.Context, audit CredentialAudit, fn func(*sqlc.Queries) error) error {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin credential transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(queries); err != nil {
		return err
	}
	if err := insertCredentialAudit(ctx, queries, audit); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit credential change: %w", err)
	}
	return nil
}

func insertCredentialAudit(ctx context.Context, q *sqlc.Queries, audit CredentialAudit) error {
	entry := &model.AuditLog{
		UserID: audit.UserID, ActorLabel: audit.ActorLabel, Action: string(audit.Action),
		ResourceType: "storage_location", IPAddress: audit.IPAddress, UserAgent: audit.UserAgent,
		Metadata: audit.Metadata,
	}
	return createAuditBatch(ctx, q, []*model.AuditLog{entry})
}

func storageLocationFromRow(row sqlc.StorageLocation) StorageLocation {
	return StorageLocation{ID: row.ID, Name: row.Name, Type: model.StorageBackend(row.Type), Endpoint: row.Endpoint, PublicEndpoint: row.PublicEndpoint, Bucket: row.Bucket, Root: row.Root, Region: row.Region, Addressing: row.Addressing, CredentialMode: string(row.CredentialMode), State: string(row.State), CreatedBy: NullableToUUIDPtr(row.CreatedBy), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
}

func storageLocationParams(loc *StorageLocation) sqlc.CreateStorageLocationParams {
	return sqlc.CreateStorageLocationParams{ID: loc.ID, Name: loc.Name, Type: sqlc.StorageBackend(loc.Type), Endpoint: loc.Endpoint, PublicEndpoint: loc.PublicEndpoint, Bucket: loc.Bucket, Root: loc.Root, Region: loc.Region, Addressing: loc.Addressing, CredentialMode: sqlc.StorageCredentialMode(loc.CredentialMode), State: sqlc.StorageLocationState(loc.State), CreatedBy: UUIDToNullable(loc.CreatedBy)}
}

func updateStorageLocationParams(loc *StorageLocation) sqlc.UpdateStorageLocationParams {
	return sqlc.UpdateStorageLocationParams{ID: loc.ID, Name: loc.Name, Type: sqlc.StorageBackend(loc.Type), Endpoint: loc.Endpoint, PublicEndpoint: loc.PublicEndpoint, Bucket: loc.Bucket, Root: loc.Root, Region: loc.Region, Addressing: loc.Addressing, CredentialMode: sqlc.StorageCredentialMode(loc.CredentialMode), State: sqlc.StorageLocationState(loc.State)}
}
