package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

// StorageCredentials is a plaintext credential pair. It exists only between the
// request that supplies it and the encryption that stores it, and between
// decryption and the S3 client that uses it.
//
// String and LogValue are overridden so that the obvious mistakes — %v in an
// error, passing the struct to a logger — cannot leak it. There is deliberately
// no JSON encoding of it towards a client: the API answers "configured" and
// nothing else.
type StorageCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
}

// Both of these exist to stop the secret reaching a log or an error string.
// They are only ever called through fmt.Stringer and slog.LogValuer, so no
// static analysis can see a caller — dead-code tools report them as unreachable
// and they are the opposite of dead. The assertions below make deleting either
// one a compile error rather than a silent credential leak, and
// TestStorageCredentialsNeverPrintTheSecret proves they actually take effect.
var (
	_ fmt.Stringer   = StorageCredentials{}
	_ fmt.GoStringer = StorageCredentials{}
	_ slog.LogValuer = StorageCredentials{}
)

func (c StorageCredentials) String() string {
	return "StorageCredentials{redacted}"
}

// GoString redacts credentials under %#v, which bypasses String.
func (c StorageCredentials) GoString() string {
	return "service.StorageCredentials{redacted}"
}

func (c StorageCredentials) LogValue() slog.Value {
	return slog.StringValue("redacted")
}

// identity is what makes a storage location the thing it is: change any of
// these and it is a different store, not the same one reconfigured.
//
// The credential binding, the UI's editable fields and the update check must
// agree on what identifies a storage location.
//
// Order is load-bearing: credentialAAD serialises in this order, and the bytes
// are the additional data that already-sealed credentials were bound with.
// Reordering this slice makes every stored credential fail to decrypt. See
// TestCredentialAADIsStable, which pins the exact bytes.
//
// Region and public endpoint are deliberately absent. Both are mutable — a
// bucket does not stop being the same bucket because it is reached by a
// different browser-facing hostname — and binding to them would mean a routine
// edit invalidated the credential.
var identity = []struct {
	Name string
	Of   func(repository.StorageLocation) string
}{
	{"type", func(l repository.StorageLocation) string { return string(l.Type) }},
	{"endpoint", func(l repository.StorageLocation) string { return l.Endpoint }},
	{"bucket", func(l repository.StorageLocation) string { return l.Bucket }},
	{"root", func(l repository.StorageLocation) string { return l.Root }},
	{"addressing", func(l repository.StorageLocation) string { return l.Addressing }},
}

func identityFields() []string {
	names := make([]string, len(identity))
	for i, f := range identity {
		names[i] = f.Name
	}
	return names
}

func identityChanged(before, after repository.StorageLocation) bool {
	for _, f := range identity {
		if f.Of(before) != f.Of(after) {
			return true
		}
	}
	return false
}

// credentialAAD is the location identity a credential is bound to.
//
// A credential belongs to *this bucket at this endpoint*, so a row copied to
// another location, or an identity edited behind the service's back with SQL,
// produces a decryption failure rather than a credential quietly being used
// against a store it was never issued for.
//
// The JSON is assembled rather than marshalled from a struct so the field order
// follows the identity table and cannot drift from it. A map would not do: Go
// sorts map keys, which would silently change the bytes and orphan every
// credential already sealed.
func credentialAAD(loc repository.StorageLocation) []byte {
	var b bytes.Buffer

	b.WriteString(`{"v":`)
	b.WriteString(strconv.Itoa(credentialFormatVersion))
	b.WriteString(`,"id":`)
	writeJSONString(&b, loc.ID.String())

	for _, f := range identity {
		b.WriteString(`,`)
		writeJSONString(&b, f.Name)
		b.WriteString(`:`)
		writeJSONString(&b, f.Of(loc))
	}

	b.WriteString(`}`)
	return b.Bytes()
}

func writeJSONString(b *bytes.Buffer, s string) {
	encoded, _ := json.Marshal(s)
	b.Write(encoded)
}

// OpenStorageBackend builds the client used by both startup and settings edits.
type OpenStorageBackend func(context.Context, repository.StorageLocation, StorageCredentials) (storage.Backend, error)

// ErrStorageNotSaved means that a configuration works, but the database did not
// store it.
var ErrStorageNotSaved = errors.New("the storage configuration was not saved")

const storageProbeTimeout = 30 * time.Second

func OpenLiveStorageBackend(ctx context.Context, loc repository.StorageLocation, creds StorageCredentials) (storage.Backend, error) {
	switch loc.Type {
	case model.StorageBackendS3:
		if loc.Region == "" {
			loc.Region = config.DefaultS3Region
		}
		return storage.NewS3Backend(ctx, storage.S3Config{
			Endpoint:        loc.Endpoint,
			PublicEndpoint:  loc.PublicEndpoint,
			Region:          loc.Region,
			Bucket:          loc.Bucket,
			AccessKeyID:     creds.AccessKeyID,
			SecretAccessKey: creds.SecretAccessKey,
			ForcePathStyle:  loc.Addressing == repository.AddressingPath,
		})
	case model.StorageBackendLocal:
		return storage.NewLocalBackend(loc.Root)
	default:
		return nil, fmt.Errorf("unknown storage type %q", loc.Type)
	}
}

func (s *StorageConfigService) openBackend(ctx context.Context, loc repository.StorageLocation, creds StorageCredentials, probe bool) (storage.Backend, error) {
	ctx, cancel := context.WithTimeout(ctx, storageProbeTimeout)
	defer cancel()

	backend, err := s.open(ctx, loc, creds)
	if err != nil {
		return nil, fmt.Errorf("storage is not reachable: %w", err)
	}
	if probe {
		if err := probeRoundTrip(ctx, backend); err != nil {
			return nil, err
		}
	}
	return backend, nil
}

func probeRoundTrip(ctx context.Context, backend storage.Backend) error {
	key := ".filemonk-probe/" + uuid.NewString()
	payload := []byte("filemonk storage probe")

	if err := backend.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "text/plain"); err != nil {
		return fmt.Errorf("writing a probe object failed: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), storageProbeTimeout)
		defer cancel()
		_ = backend.Delete(cleanup, key)
	}()

	body, err := backend.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("reading the probe object back failed: %w", err)
	}
	defer func() { _ = body.Close() }()

	got, err := io.ReadAll(io.LimitReader(body, int64(len(payload))+1))
	if err != nil {
		return fmt.Errorf("reading the probe object back failed: %w", err)
	}
	if !bytes.Equal(got, payload) {
		return errors.New("the probe object read back with different contents")
	}

	return nil
}

// StorageLocationView is a location as the API returns it. There is no field
// for a credential and there never will be: the plaintext does not leave this
// package.
type StorageLocationView struct {
	repository.StorageLocation
	// HoldsData is true once a file or an incomplete upload lives here, which
	// is what freezes the identity fields.
	HoldsData bool `json:"holds_data"`
	// ImmutableFields tells the UI what it may not offer to edit. The service
	// refuses these regardless; this is so the form matches the rule.
	ImmutableFields []string `json:"immutable_fields,omitempty"`
}

type StorageLocationInput struct {
	Name           string               `json:"name"`
	Type           model.StorageBackend `json:"type"`
	Endpoint       string               `json:"endpoint"`
	PublicEndpoint string               `json:"public_endpoint"`
	Bucket         string               `json:"bucket"`
	Root           string               `json:"root"`
	Region         string               `json:"region"`
	Addressing     string               `json:"addressing"`
	// AccessKeyID and SecretAccessKey are write-only. They arrive on create and
	// on an explicit credential change, are never echoed, and are dropped from
	// memory as soon as they are sealed.
	AccessKeyID     string `json:"access_key_id,omitempty"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
	// CredentialMode is "external" or "stored".
	CredentialMode string `json:"credential_mode"`
}

// StorageConfigService owns the one active location and registered client per backend type.
type StorageConfigService struct {
	repo     *repository.StorageLocationRepository
	keys     *EncryptionKeyring
	open     OpenStorageBackend
	logger   *slog.Logger
	backends *storage.Manager

	// External mode uses the deployment's static keys or the AWS default chain.
	external StorageCredentials

	// Serialize refresh and writes so a slower refresh cannot undo a local edit.
	mu     sync.Mutex
	loaded map[model.StorageBackend]storageLocationVersion
}

type storageLocationVersion struct {
	id        uuid.UUID
	updatedAt time.Time
}

func NewStorageConfigService(
	ctx context.Context,
	repo *repository.StorageLocationRepository,
	keys *EncryptionKeyring,
	cfg config.StorageConfig,
	open OpenStorageBackend,
	logger *slog.Logger,
) (*StorageConfigService, error) {
	s := &StorageConfigService{
		repo:     repo,
		keys:     keys,
		open:     open,
		logger:   logger.With("component", "storage_config"),
		backends: storage.NewManager(model.StorageBackend(cfg.DefaultBackend)),
		external: StorageCredentials{AccessKeyID: cfg.S3.AccessKeyID, SecretAccessKey: cfg.S3.SecretAccessKey},
		loaded:   make(map[model.StorageBackend]storageLocationVersion),
	}
	root, err := filepath.Abs(cfg.Local.RootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve configured local storage root: %w", err)
	}
	cfg.Local.RootDir = root
	if err := s.seedFromConfig(ctx, cfg); err != nil {
		return nil, fmt.Errorf("failed to seed storage locations: %w", err)
	}

	for _, kind := range []model.StorageBackend{model.StorageBackendLocal, model.StorageBackendS3} {
		loc, err := repo.GetActiveByType(ctx, kind)
		if errors.Is(err, repository.ErrStorageLocationNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to resolve the %s storage location: %w", kind, err)
		}
		creds, err := s.readCredentials(ctx, *loc, true)
		if err != nil {
			return nil, err
		}

		if kind == model.StorageBackendLocal && loc.Root != cfg.Local.RootDir {
			logger.Warn("the local storage root in the database differs from the config file; the database wins",
				"configured", cfg.Local.RootDir, "in_use", loc.Root)
		}
		backend, err := s.openBackend(ctx, *loc, creds, false)
		if err != nil {
			if kind == model.StorageBackendLocal {
				// A seeded local location may be unused on S3-only deployments.
				// Startup separately checks that every project's backend is registered.
				logger.Error("local storage is unavailable and will not be offered",
					"root", loc.Root, "error", err)
				continue
			}
			return nil, fmt.Errorf("failed to init %s storage: %w", kind, err)
		}
		s.backends.RegisterBackend(kind, backend)
		s.loaded[kind] = storageLocationVersion{loc.ID, loc.UpdatedAt}
		logger.Info("storage backend registered", "type", kind, "location", loc.Name, "credentials", loc.CredentialMode)
	}
	return s, nil
}

func (s *StorageConfigService) Backends() *storage.Manager { return s.backends }

func (s *StorageConfigService) reload(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	locations, err := s.repo.List(ctx)
	if err != nil {
		return err
	}
	active := make(map[model.StorageBackend]repository.StorageLocation, len(s.loaded))
	for _, loc := range locations {
		if loc.State == repository.StorageStateActive {
			active[loc.Type] = loc
		}
	}
	for kind := range s.loaded {
		if _, ok := active[kind]; !ok {
			s.backends.UnregisterBackend(kind)
			delete(s.loaded, kind)
		}
	}

	var refreshErr error
	for kind, loc := range active {
		version := storageLocationVersion{loc.ID, loc.UpdatedAt}
		if s.loaded[kind] == version {
			continue
		}
		creds, err := s.Credentials(ctx, loc)
		if err == nil {
			var backend storage.Backend
			backend, err = s.openBackend(ctx, loc, creds, false)
			if err == nil {
				s.backends.RegisterBackend(kind, backend)
				s.loaded[kind] = version
				continue
			}
		}
		// PostgreSQL confirms the old configuration has changed. Retry the
		// new configuration on the next poll, without keeping the old client live.
		s.backends.UnregisterBackend(kind)
		delete(s.loaded, kind)
		refreshErr = errors.Join(refreshErr, fmt.Errorf("reload %s storage backend: %w", kind, err))
	}
	return refreshErr
}

func (s *StorageConfigService) apply(ctx context.Context, previous model.StorageBackend, loc *repository.StorageLocation, creds StorageCredentials, save func() error) (*StorageLocationView, error) {
	backend, err := s.openBackend(ctx, *loc, creds, true)
	if err != nil {
		return nil, fmt.Errorf("this storage configuration was not saved because it does not work: %w", err)
	}
	if err := save(); err != nil {
		if repository.IsUniqueViolation(err) || errors.Is(err, repository.ErrStorageLocationNotFound) || errors.Is(err, repository.ErrStorageCredentialNotFound) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrStorageNotSaved, err)
	}
	if loc.State == repository.StorageStateActive {
		s.backends.ReplaceActiveBackend(previous, loc.Type, backend)
		delete(s.loaded, previous)
		// Credential updates advance the row timestamp in the database.
		// Retain the slot until the next poll reads the committed version.
		s.loaded[loc.Type] = storageLocationVersion{loc.ID, loc.UpdatedAt}
	}
	s.logger.Info("storage location changed", "location", loc.Name, "type", loc.Type, "mode", loc.CredentialMode)

	view, err := s.viewOf(ctx, *loc)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

func (s *StorageConfigService) List(ctx context.Context) ([]StorageLocationView, error) {
	locations, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]StorageLocationView, 0, len(locations))
	for _, loc := range locations {
		view, err := s.viewOf(ctx, loc)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *StorageConfigService) viewOf(ctx context.Context, loc repository.StorageLocation) (StorageLocationView, error) {
	holds, err := s.repo.HoldsData(ctx, loc.Type)
	if err != nil {
		return StorageLocationView{}, err
	}
	view := StorageLocationView{StorageLocation: loc, HoldsData: holds}
	if holds {
		view.ImmutableFields = identityFields()
	}
	return view, nil
}

func (s *StorageConfigService) Create(ctx context.Context, in StorageLocationInput, facts model.RequestFacts) (*StorageLocationView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	loc := repository.StorageLocation{
		ID:             repository.NewUUID(),
		Name:           strings.TrimSpace(in.Name),
		Type:           in.Type,
		Endpoint:       strings.TrimSpace(in.Endpoint),
		PublicEndpoint: strings.TrimSpace(in.PublicEndpoint),
		Bucket:         strings.TrimSpace(in.Bucket),
		Root:           strings.TrimSpace(in.Root),
		Region:         strings.TrimSpace(in.Region),
		Addressing:     in.Addressing,
		CredentialMode: in.CredentialMode,
		State:          repository.StorageStateActive,
		CreatedBy:      facts.UserID,
	}

	if err := s.normalise(&loc); err != nil {
		return nil, err
	}

	creds := s.external
	var envelope *repository.StorageCredentialEnvelope
	if loc.CredentialMode == repository.CredentialModeStored {
		creds = StorageCredentials{AccessKeyID: in.AccessKeyID, SecretAccessKey: in.SecretAccessKey}
		var err error
		envelope, err = s.sealCredential(loc, creds)
		if err != nil {
			return nil, err
		}
	}

	return s.apply(ctx, loc.Type, &loc, creds, func() error {
		if envelope == nil {
			return s.repo.Create(ctx, &loc, locationEvent(facts, model.AuditStorageLocationCreate))
		}
		return s.repo.CreateWithCredential(ctx, &loc, envelope,
			s.auditFor(facts, model.AuditStorageCredentialCreate, loc), locationEvent(facts, model.AuditStorageLocationCreate))
	})
}

// Update freezes storage identity once it holds data. In-flight multipart
// uploads and issued presigned URLs still point at the old bucket, and
// changing the configuration does not move objects.
func (s *StorageConfigService) Update(ctx context.Context, id uuid.UUID, in StorageLocationInput, facts model.RequestFacts) (*StorageLocationView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	updated := *existing
	updated.Name = strings.TrimSpace(in.Name)
	updated.Type = in.Type
	updated.Endpoint = strings.TrimSpace(in.Endpoint)
	updated.PublicEndpoint = strings.TrimSpace(in.PublicEndpoint)
	updated.Bucket = strings.TrimSpace(in.Bucket)
	updated.Root = strings.TrimSpace(in.Root)
	updated.Region = strings.TrimSpace(in.Region)
	updated.Addressing = in.Addressing

	if err := s.normalise(&updated); err != nil {
		return nil, err
	}

	if identityChanged(*existing, updated) {
		holds, err := s.repo.HoldsData(ctx, existing.Type)
		if err != nil {
			return nil, err
		}
		if holds {
			return nil, fmt.Errorf(
				"%s already holds data, so its %s cannot be changed; create a new location instead",
				existing.Name, strings.Join(identityFields(), ", "))
		}

		if existing.State == repository.StorageStateActive && existing.Type != updated.Type {
			used, err := s.repo.HasProjects(ctx, existing.Type)
			if err != nil {
				return nil, err
			}
			if used {
				return nil, fmt.Errorf("%s is used by a project, so its backend type cannot change", existing.Name)
			}
		}

		// Changing the storage identity invalidates its sealed credential.
		hasCredential, err := s.repo.HasCredential(ctx, existing.ID)
		if err != nil {
			return nil, err
		}
		if hasCredential {
			return nil, errors.New("switch this location to external credentials before changing where it points, then set its credentials again")
		}
	}

	creds, err := s.Credentials(ctx, updated)
	if err != nil {
		return nil, err
	}
	return s.apply(ctx, existing.Type, &updated, creds, func() error {
		return s.repo.Update(ctx, &updated, locationEvent(facts, model.AuditStorageLocationUpdate))
	})
}

// SetCredentials stores a new credential for a location, or switches it to
// external. Either way the store is probed with the credential that will
// actually be used before anything is written.
func (s *StorageConfigService) SetCredentials(ctx context.Context, id uuid.UUID, in StorageLocationInput, facts model.RequestFacts) (*StorageLocationView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	loc, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	creds := s.external
	var envelope *repository.StorageCredentialEnvelope
	switch in.CredentialMode {
	case repository.CredentialModeExternal:
	case repository.CredentialModeStored:
		if loc.Type != model.StorageBackendS3 {
			return nil, fmt.Errorf("a %s location has no credentials to store", loc.Type)
		}
		creds = StorageCredentials{AccessKeyID: in.AccessKeyID, SecretAccessKey: in.SecretAccessKey}
		envelope, err = s.sealCredential(*loc, creds)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("credential mode must be %q or %q",
			repository.CredentialModeExternal, repository.CredentialModeStored)
	}

	loc.CredentialMode = in.CredentialMode
	return s.apply(ctx, loc.Type, loc, creds, func() error {
		if envelope == nil {
			return s.repo.DeleteCredential(ctx, loc.ID, s.auditFor(facts, model.AuditStorageCredentialExternal, *loc))
		}
		return s.repo.SaveCredential(ctx, envelope, s.auditFor(facts, model.AuditStorageCredentialUpdate, *loc))
	})
}

func (s *StorageConfigService) sealCredential(loc repository.StorageLocation, creds StorageCredentials) (*repository.StorageCredentialEnvelope, error) {
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return nil, errors.New("an access key id and a secret access key are both required")
	}
	plaintext, err := json.Marshal(struct {
		AccessKeyID     string `json:"access_key_id"`
		SecretAccessKey string `json:"secret_access_key"`
	}{creds.AccessKeyID, creds.SecretAccessKey})
	if err != nil {
		return nil, fmt.Errorf("failed to encode credentials: %w", err)
	}

	sealed, err := s.keys.seal(plaintext, credentialAAD(loc))
	if err != nil {
		return nil, err
	}
	return &repository.StorageCredentialEnvelope{
		LocationID:   loc.ID,
		SealedSecret: *sealed,
	}, nil
}

// auditFor builds the record written in the same transaction as a credential
// change. The metadata identifies the storage location.
func (s *StorageConfigService) auditFor(facts model.RequestFacts, action model.AuditAction, loc repository.StorageLocation) repository.CredentialAudit {
	return repository.CredentialAudit{
		UserID:     facts.UserID,
		ActorLabel: facts.ActorLabel,
		Action:     action,
		IPAddress:  facts.IPAddress,
		UserAgent:  facts.UserAgent,
		Metadata: model.JSONB{
			"location_id": loc.ID.String(),
			"name":        loc.Name,
			"via":         facts.Via,
			"actor_name":  facts.ActorName,
			"type":        string(loc.Type),
		},
	}
}

func locationEvent(facts model.RequestFacts, action model.AuditAction) repository.AuditEvent[*repository.StorageLocation] {
	return func(loc *repository.StorageLocation) *model.AuditLog {
		return NewAuditLog(facts, AuditEntry{
			Action:       action,
			ResourceType: "storage_location",
			ResourceID:   loc.ID,
			Metadata:     model.JSONB{"name": loc.Name, "type": loc.Type},
		})
	}
}

// Credentials returns the credential a location resolves to right now.
//
// Credentials never sends the secret to a client or writes the credential row.
func (s *StorageConfigService) Credentials(ctx context.Context, loc repository.StorageLocation) (StorageCredentials, error) {
	return s.readCredentials(ctx, loc, false)
}

func (s *StorageConfigService) readCredentials(ctx context.Context, loc repository.StorageLocation, rotateOnStartup bool) (StorageCredentials, error) {
	if loc.CredentialMode != repository.CredentialModeStored {
		return s.external, nil
	}

	env, err := s.repo.GetCredential(ctx, loc.ID)
	if errors.Is(err, repository.ErrStorageCredentialNotFound) {
		return StorageCredentials{}, fmt.Errorf("storage location %q is set to stored credentials but has none", loc.Name)
	}
	if err != nil {
		return StorageCredentials{}, err
	}

	plaintext, err := s.keys.open(&env.SealedSecret, credentialAAD(loc))
	if err != nil {
		return StorageCredentials{}, fmt.Errorf("storage location %q: %w", loc.Name, err)
	}

	// Startup completes the documented previous-key rotation. The current
	// client can still use the credential if the envelope write fails.

	if rotateOnStartup && s.keys.current != nil && env.KeyID != s.keys.current.id {
		if resealed, sealErr := s.keys.seal(plaintext, credentialAAD(loc)); sealErr == nil {
			if err := s.repo.ReplaceCredentialEnvelope(ctx, loc.ID, &repository.StorageCredentialEnvelope{
				LocationID: loc.ID, SealedSecret: *resealed,
			}); err != nil {
				s.logger.Warn("could not re-seal a credential under the current key",
					"location", loc.Name, "error", err)
			} else {
				s.logger.Info("re-sealed a stored credential under the current key",
					"location", loc.Name)
			}
		}
	}

	var decoded struct {
		AccessKeyID     string `json:"access_key_id"`
		SecretAccessKey string `json:"secret_access_key"`
	}
	if err := json.Unmarshal(plaintext, &decoded); err != nil {
		return StorageCredentials{}, fmt.Errorf("storage location %q: stored credential is malformed", loc.Name)
	}

	return StorageCredentials{
		AccessKeyID:     decoded.AccessKeyID,
		SecretAccessKey: decoded.SecretAccessKey,
	}, nil
}

// seedFromConfig writes the file configuration into the table the first time,
// so an upgrade changes nothing: the server keeps using the bucket and the
// directory it used yesterday, now described somewhere an administrator can
// see. It does nothing once any location exists — the database is the source
// of truth from then on, which is the whole point.
func (s *StorageConfigService) seedFromConfig(ctx context.Context, cfg config.StorageConfig) error {
	count, err := s.repo.Count(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	local := repository.StorageLocation{
		Name:           "Local disk",
		Type:           model.StorageBackendLocal,
		Root:           cfg.Local.RootDir,
		Addressing:     repository.AddressingVirtual,
		CredentialMode: repository.CredentialModeExternal,
		State:          repository.StorageStateActive,
	}
	if err := s.repo.Create(ctx, &local, nil); err != nil {
		return fmt.Errorf("failed to seed the local storage location: %w", err)
	}

	if cfg.S3.Bucket == "" {
		return nil
	}

	// The seeded row is external even when the file carries static keys: those
	// keys are still where they were, and turning them into a stored credential
	// behind an administrator's back would need an encryption key the
	// deployment has not been asked for yet.
	s3 := repository.StorageLocation{
		Name:           "Object storage",
		Type:           model.StorageBackendS3,
		Endpoint:       storage.NormalizeEndpoint(cfg.S3.Endpoint, cfg.S3.DisableSSL),
		PublicEndpoint: storage.NormalizeEndpoint(cfg.S3.PublicEndpoint, cfg.S3.DisableSSL),
		Bucket:         cfg.S3.Bucket,
		Region:         cfg.S3.Region,
		Addressing:     addressingFor(cfg.S3.ForcePathStyle),
		CredentialMode: repository.CredentialModeExternal,
		State:          repository.StorageStateActive,
	}
	if err := s.repo.Create(ctx, &s3, nil); err != nil {
		return fmt.Errorf("failed to seed the S3 storage location: %w", err)
	}

	s.logger.Info("seeded storage locations from the config file",
		"local_root", local.Root, "s3_bucket", s3.Bucket)
	return nil
}

func addressingFor(forcePathStyle bool) string {
	if forcePathStyle {
		return repository.AddressingPath
	}
	return repository.AddressingVirtual
}

// normalise fills in defaults and rejects a location that cannot work.
//
// It says nothing about credentials: an edit carries none, and demanding them
// here would make renaming a location require its secret.
func (s *StorageConfigService) normalise(loc *repository.StorageLocation) error {
	if loc.Name == "" {
		return errors.New("a name is required")
	}
	if !loc.Type.IsValid() {
		return fmt.Errorf("storage type must be one of local, s3")
	}
	if loc.Addressing == "" {
		loc.Addressing = repository.AddressingVirtual
	}
	if loc.Addressing != repository.AddressingPath && loc.Addressing != repository.AddressingVirtual {
		return fmt.Errorf("addressing must be %q or %q", repository.AddressingPath, repository.AddressingVirtual)
	}
	if loc.CredentialMode == "" {
		loc.CredentialMode = repository.CredentialModeExternal
	}
	if loc.State == "" {
		loc.State = repository.StorageStateActive
	}

	switch loc.Type {
	case model.StorageBackendS3:
		if loc.Bucket == "" {
			return errors.New("a bucket is required")
		}
		if loc.Region == "" {
			loc.Region = config.DefaultS3Region
		}
		loc.Root = ""
	case model.StorageBackendLocal:
		if loc.Root == "" {
			return errors.New("a root directory is required")
		}
		if loc.CredentialMode == repository.CredentialModeStored {
			return errors.New("a local location has no credentials to store")
		}
		loc.Bucket, loc.Endpoint, loc.PublicEndpoint, loc.Region = "", "", "", ""
	}

	return nil
}
