package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/model"
)

// ErrStorageLocationNotFound is returned when a location id names nothing.
var ErrStorageLocationNotFound = errors.New("storage location not found")

// ErrStorageCredentialNotFound is returned when a location has no stored
// credential. Not an error condition on its own: a location in external mode
// is expected to have none.
var ErrStorageCredentialNotFound = errors.New("storage credential not found")

// StorageLocation is one configured place files live.
//
// The identity fields — Type, Endpoint, PublicEndpoint, Bucket, Root,
// Addressing — are immutable once the location holds data. This layer will
// write whatever it is given; the rule is enforced in
// internal/service/storageconfig.go, which is the only place that can ask
// whether data exists.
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

// Credential modes. See the migration for why there are two and not three.
const (
	CredentialModeExternal = "external"
	CredentialModeStored   = "stored"
)

// Location states.
const (
	StorageStateActive   = "active"
	StorageStateDisabled = "disabled"
)

// Addressing styles.
const (
	AddressingPath    = "path"
	AddressingVirtual = "virtual"
)

// StorageCredentialEnvelope is one encrypted credential exactly as stored.
//
// It carries no plaintext and no key: opening it is the service's job, and
// keeping the two apart is what stops a credential leaking through a repository
// that is otherwise free to log its rows.
type StorageCredentialEnvelope struct {
	LocationID uuid.UUID
	SealedSecret
	UpdatedAt time.Time
}

// SealedSecret is one AES-GCM ciphertext and what is needed to open it: which
// key sealed it, the nonce, and the format the fields are in.
//
// Separate from the storage envelope because storage credentials are not the
// only secret worth encrypting — the SMTP password is sealed the same way, by
// the same keyring, with its own binding. The crypto has one implementation;
// what differs per secret is the additional data it is bound to.
type SealedSecret struct {
	FormatVersion int
	KeyID         string
	Nonce         []byte
	Ciphertext    []byte
}

// StorageLocationRepository reads and writes storage locations and the
// encrypted credentials attached to them.
type StorageLocationRepository struct {
	db *DB
}

func NewStorageLocationRepository(db *DB) *StorageLocationRepository {
	return &StorageLocationRepository{db: db}
}

const storageLocationColumns = `
	id, name, type, endpoint, public_endpoint, bucket, root, region,
	addressing, credential_mode, state, created_by, created_at, updated_at`

// List returns every location, oldest first, so the seeded rows lead.
func (r *StorageLocationRepository) List(ctx context.Context) ([]StorageLocation, error) {
	rows, err := r.db.Pool.Query(ctx,
		`SELECT`+storageLocationColumns+` FROM storage_locations ORDER BY created_at, name`)
	if err != nil {
		return nil, fmt.Errorf("failed to list storage locations: %w", err)
	}
	defer rows.Close()

	var out []StorageLocation
	for rows.Next() {
		loc, err := scanStorageLocation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, loc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read storage locations: %w", err)
	}
	return out, nil
}

// GetByID returns one location.
func (r *StorageLocationRepository) GetByID(ctx context.Context, id uuid.UUID) (*StorageLocation, error) {
	row := r.db.Pool.QueryRow(ctx,
		`SELECT`+storageLocationColumns+` FROM storage_locations WHERE id = $1`, id)

	loc, err := scanStorageLocation(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStorageLocationNotFound
	}
	if err != nil {
		return nil, err
	}
	return &loc, nil
}

// GetActiveByType returns the active location for a backend type. A unique
// partial index guarantees there is at most one.
func (r *StorageLocationRepository) GetActiveByType(ctx context.Context, backend model.StorageBackend) (*StorageLocation, error) {
	row := r.db.Pool.QueryRow(ctx,
		`SELECT`+storageLocationColumns+`
		 FROM storage_locations WHERE type = $1 AND state = 'active'`, backend)

	loc, err := scanStorageLocation(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStorageLocationNotFound
	}
	if err != nil {
		return nil, err
	}
	return &loc, nil
}

// Count reports how many locations exist. Used to decide whether the table
// still needs seeding from the bootstrap config.
func (r *StorageLocationRepository) Count(ctx context.Context) (int, error) {
	var n int
	if err := r.db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM storage_locations`).Scan(&n); err != nil {
		return 0, fmt.Errorf("failed to count storage locations: %w", err)
	}
	return n, nil
}

// Create inserts a location.
func (r *StorageLocationRepository) Create(ctx context.Context, loc *StorageLocation) error {
	if loc.ID == uuid.Nil {
		loc.ID = uuid.New()
	}

	const q = `
		INSERT INTO storage_locations (
			id, name, type, endpoint, public_endpoint, bucket, root, region,
			addressing, credential_mode, state, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING created_at, updated_at`

	err := r.db.Pool.QueryRow(ctx, q,
		loc.ID, loc.Name, loc.Type, loc.Endpoint, loc.PublicEndpoint, loc.Bucket,
		loc.Root, loc.Region, loc.Addressing, loc.CredentialMode, loc.State,
		nullableUUID(loc.CreatedBy),
	).Scan(&loc.CreatedAt, &loc.UpdatedAt)
	if err != nil {
		return fmt.Errorf("failed to create storage location: %w", err)
	}
	return nil
}

// Update writes the whole row back. The service has already decided the change
// is allowed.
func (r *StorageLocationRepository) Update(ctx context.Context, loc *StorageLocation) error {
	const q = `
		UPDATE storage_locations SET
			name = $2, type = $3, endpoint = $4, public_endpoint = $5,
			bucket = $6, root = $7, region = $8, addressing = $9,
			credential_mode = $10, state = $11, updated_at = NOW()
		WHERE id = $1
		RETURNING updated_at`

	err := r.db.Pool.QueryRow(ctx, q,
		loc.ID, loc.Name, loc.Type, loc.Endpoint, loc.PublicEndpoint, loc.Bucket,
		loc.Root, loc.Region, loc.Addressing, loc.CredentialMode, loc.State,
	).Scan(&loc.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStorageLocationNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to update storage location: %w", err)
	}
	return nil
}

// HoldsData reports whether anything already lives on this location.
//
// Storage still resolves by backend type — a project names "s3", not a
// location id — so any file or incomplete upload in a project on this type
// counts. Incomplete uploads matter as much as files: a multipart upload id is
// only meaningful to the bucket that issued it, so a location with one in
// flight cannot be repointed either.
func (r *StorageLocationRepository) HoldsData(ctx context.Context, backend model.StorageBackend) (bool, error) {
	const q = `
		SELECT
			EXISTS (
				SELECT 1 FROM files f
				JOIN folders fo ON fo.id = f.folder_id
				JOIN projects p ON p.id = fo.project_id
				WHERE p.storage_backend = $1
			) OR EXISTS (
				SELECT 1 FROM incomplete_uploads iu
				JOIN projects p ON p.id = iu.project_id
				WHERE p.storage_backend = $1
			)`

	var used bool
	if err := r.db.Pool.QueryRow(ctx, q, backend).Scan(&used); err != nil {
		return false, fmt.Errorf("failed to check whether storage location %q holds data: %w", backend, err)
	}
	return used, nil
}

// GetCredential returns the envelope stored for a location, or
// ErrStorageCredentialNotFound.
func (r *StorageLocationRepository) GetCredential(ctx context.Context, locationID uuid.UUID) (*StorageCredentialEnvelope, error) {
	const q = `
		SELECT location_id, format_version, key_id, nonce, ciphertext, updated_at
		FROM storage_credentials WHERE location_id = $1`

	var env StorageCredentialEnvelope
	err := r.db.Pool.QueryRow(ctx, q, locationID).Scan(
		&env.LocationID, &env.FormatVersion, &env.KeyID, &env.Nonce, &env.Ciphertext, &env.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStorageCredentialNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read storage credential: %w", err)
	}
	return &env, nil
}

// HasCredential reports whether a location has a stored credential, without
// reading the ciphertext.
func (r *StorageLocationRepository) HasCredential(ctx context.Context, locationID uuid.UUID) (bool, error) {
	var exists bool
	if err := r.db.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM storage_credentials WHERE location_id = $1)`,
		locationID).Scan(&exists); err != nil {
		return false, fmt.Errorf("failed to check storage credential: %w", err)
	}
	return exists, nil
}

// CredentialAudit is the record written alongside a credential change.
//
// It is a narrow struct rather than service.AuditEntry because the two travel
// together in one transaction and this package cannot import the service.
type CredentialAudit struct {
	UserID     *uuid.UUID
	ActorLabel string
	Action     string
	IPAddress  string
	UserAgent  string
	Metadata   model.JSONB
}

// SaveCredential writes an envelope, moves the location into stored mode, and
// records the change — all in one transaction.
//
// One transaction on purpose, for two reasons. The audit service is
// asynchronous and drops entries when its buffer stays full (see
// internal/service/audit.go), which is an acceptable trade for a download and
// not for a credential change: "who replaced the key to the object store, and
// when" is the question an incident starts with. And a location that claimed
// "stored" without a stored row — or held a row it did not claim — is exactly
// the dormant-credential shape the design set out to avoid.
func (r *StorageLocationRepository) SaveCredential(ctx context.Context, env *StorageCredentialEnvelope, audit CredentialAudit) error {
	return r.withCredentialTx(ctx, audit, func(tx pgx.Tx) error {
		const q = `
			INSERT INTO storage_credentials (
				location_id, format_version, key_id, nonce, ciphertext, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (location_id) DO UPDATE SET
				format_version = EXCLUDED.format_version,
				key_id         = EXCLUDED.key_id,
				nonce          = EXCLUDED.nonce,
				ciphertext     = EXCLUDED.ciphertext,
				updated_by     = EXCLUDED.updated_by,
				updated_at     = NOW()`

		if _, err := tx.Exec(ctx, q,
			env.LocationID, env.FormatVersion, env.KeyID, env.Nonce, env.Ciphertext,
			nullableUUID(audit.UserID),
		); err != nil {
			return fmt.Errorf("failed to save storage credential: %w", err)
		}

		return setCredentialModeTx(ctx, tx, env.LocationID, CredentialModeStored)
	})
}

// ReplaceCredentialEnvelope rewrites a stored credential under a new key.
//
// Deliberately without an audit entry: nothing about the credential changed,
// only which key it is sealed with. Recording it as a credential change would
// put maintenance noise in a log an auditor reads for administrative acts.
func (r *StorageLocationRepository) ReplaceCredentialEnvelope(ctx context.Context, locationID uuid.UUID, env *StorageCredentialEnvelope) error {
	const q = `
		UPDATE storage_credentials
		SET format_version = $2, key_id = $3, nonce = $4, ciphertext = $5, updated_at = NOW()
		WHERE location_id = $1`

	tag, err := r.db.Pool.Exec(ctx, q, locationID, env.FormatVersion, env.KeyID, env.Nonce, env.Ciphertext)
	if err != nil {
		return fmt.Errorf("failed to re-seal credential: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStorageCredentialNotFound
	}
	return nil
}

// DeleteCredential removes a stored credential, returns the location to
// external mode and records that it happened — same transaction, same reasons
// as SaveCredential. Nothing is left behind to wake up later.
func (r *StorageLocationRepository) DeleteCredential(ctx context.Context, locationID uuid.UUID, audit CredentialAudit) error {
	return r.withCredentialTx(ctx, audit, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM storage_credentials WHERE location_id = $1`, locationID); err != nil {
			return fmt.Errorf("failed to delete storage credential: %w", err)
		}

		return setCredentialModeTx(ctx, tx, locationID, CredentialModeExternal)
	})
}

func setCredentialModeTx(ctx context.Context, tx pgx.Tx, locationID uuid.UUID, mode string) error {
	tag, err := tx.Exec(ctx,
		`UPDATE storage_locations SET credential_mode = $2, updated_at = NOW() WHERE id = $1`,
		locationID, mode)
	if err != nil {
		return fmt.Errorf("failed to set credential mode: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStorageLocationNotFound
	}
	return nil
}

// withCredentialTx runs fn and the audit insert in one transaction.
func (r *StorageLocationRepository) withCredentialTx(ctx context.Context, audit CredentialAudit, fn func(pgx.Tx) error) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin credential transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := fn(tx); err != nil {
		return err
	}

	if err := insertAuditTx(ctx, tx, audit); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit credential change: %w", err)
	}
	return nil
}

// insertAuditTx writes the audit row. Instance-scoped, so no project.
func insertAuditTx(ctx context.Context, tx pgx.Tx, audit CredentialAudit) error {
	const q = `
		INSERT INTO audit_logs (
			id, user_id, actor_label, action, resource_type, ip_address, user_agent, metadata)
		VALUES ($1, $2, $3, $4, 'storage_location', $5, $6, $7)`

	if _, err := tx.Exec(ctx, q,
		uuid.New(),
		nullableUUID(audit.UserID),
		nullableString(audit.ActorLabel),
		audit.Action,
		nullableString(audit.IPAddress),
		nullableString(audit.UserAgent),
		database.JSONBToBytes(audit.Metadata),
	); err != nil {
		return fmt.Errorf("failed to record credential audit entry: %w", err)
	}
	return nil
}

// rowScanner covers both pgx.Row and pgx.Rows, so one scan serves the single
// and the multi-row reads.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanStorageLocation(row rowScanner) (StorageLocation, error) {
	var (
		loc       StorageLocation
		createdBy pgtype.UUID
	)
	err := row.Scan(
		&loc.ID, &loc.Name, &loc.Type, &loc.Endpoint, &loc.PublicEndpoint,
		&loc.Bucket, &loc.Root, &loc.Region, &loc.Addressing,
		&loc.CredentialMode, &loc.State, &createdBy, &loc.CreatedAt, &loc.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return loc, err
		}
		return loc, fmt.Errorf("failed to scan storage location: %w", err)
	}
	if createdBy.Valid {
		id := uuid.UUID(createdBy.Bytes)
		loc.CreatedBy = &id
	}
	return loc, nil
}

func nullableUUID(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}
