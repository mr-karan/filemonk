package service

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

// ─── Credentials ─────────────────────────────────────────────────────────────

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

// GoString covers %#v, which deliberately ignores String and prints the struct
// field by field — so without this the one verb a developer reaches for while
// debugging was the one that wrote the secret out in full.
func (c StorageCredentials) GoString() string {
	return "service.StorageCredentials{redacted}"
}

func (c StorageCredentials) LogValue() slog.Value {
	return slog.StringValue("redacted")
}

func (c StorageCredentials) isZero() bool {
	return c.AccessKeyID == "" && c.SecretAccessKey == ""
}

// ─── Encryption ──────────────────────────────────────────────────────────────

// credentialFormatVersion is the envelope layout: AES-256-GCM, 12-byte nonce,
// location identity as additional authenticated data. Stored on every row so a
// future scheme can be told apart from this one instead of being guessed at.
const credentialFormatVersion = 1

// encryptionKeyBytes is the AES-256 key length. Nothing shorter is accepted:
// silently padding or hashing a short key would make a weak deployment look
// identical to a correct one.
const encryptionKeyBytes = 32

// encryptionKey is one usable key plus the id that identifies it in a row.
type encryptionKey struct {
	id   string
	aead cipher.AEAD
}

// EncryptionKeyring holds the key credentials are encrypted under, and
// optionally the key they used to be encrypted under.
//
// Both are accepted for decryption and only the current one is ever used to
// encrypt. That is what makes rotation possible without a flag day, and what
// lets a database backup be restored next to the key that was current when it
// was taken.
type EncryptionKeyring struct {
	current  *encryptionKey
	previous *encryptionKey
}

// NewEncryptionKeyring parses base64 keys from the bootstrap config. Both are
// optional: an instance whose storage credentials all come from the environment
// never needs one, and asking every deployment to invent a key for a feature it
// does not use is how a key ends up committed to a repository.
func NewEncryptionKeyring(current, previous string) (*EncryptionKeyring, error) {
	kr := &EncryptionKeyring{}

	var err error
	if kr.current, err = parseEncryptionKey(current); err != nil {
		return nil, fmt.Errorf("settings.encryption_key: %w", err)
	}
	if kr.previous, err = parseEncryptionKey(previous); err != nil {
		return nil, fmt.Errorf("settings.previous_encryption_key: %w", err)
	}

	return kr, nil
}

// CanEncrypt reports whether a credential can be stored at all.
func (kr *EncryptionKeyring) CanEncrypt() bool { return kr != nil && kr.current != nil }

func parseEncryptionKey(encoded string) (*encryptionKey, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, nil
	}

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		// Padding is the usual thing people lose when a key travels through a
		// shell or a secrets manager.
		raw, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, fmt.Errorf("must be base64: %w", err)
	}
	if len(raw) != encryptionKeyBytes {
		return nil, fmt.Errorf("must decode to %d bytes, got %d", encryptionKeyBytes, len(raw))
	}

	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, fmt.Errorf("unusable key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("unusable key: %w", err)
	}

	return &encryptionKey{id: encryptionKeyID(raw), aead: aead}, nil
}

// encryptionKeyID names a key without revealing it: the first four bytes of its
// SHA-256. Long enough that two keys in one deployment will not collide, short
// enough to read in a row, and one-way so the id in the database says nothing
// about the key outside it.
func encryptionKeyID(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:4])
}

// seal encrypts plaintext under the current key, binding aad.
func (kr *EncryptionKeyring) seal(plaintext, aad []byte) (*repository.SealedSecret, error) {
	if !kr.CanEncrypt() {
		return nil, errors.New("settings.encryption_key is not configured, so credentials cannot be stored; set one or use external credentials")
	}

	nonce := make([]byte, kr.current.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("failed to generate a nonce: %w", err)
	}

	return &repository.SealedSecret{
		FormatVersion: credentialFormatVersion,
		KeyID:         kr.current.id,
		Nonce:         nonce,
		Ciphertext:    kr.current.aead.Seal(nil, nonce, plaintext, aad),
	}, nil
}

// open decrypts an envelope, choosing the key by id.
//
// A mismatched aad fails here rather than returning something wrong, which is
// the point of binding it: a ciphertext lifted onto another location does not
// decrypt into that location's credentials, it does not decrypt at all.
func (kr *EncryptionKeyring) open(env *repository.SealedSecret, aad []byte) ([]byte, error) {
	if env.FormatVersion != credentialFormatVersion {
		return nil, fmt.Errorf("stored credential uses format version %d, this build understands %d",
			env.FormatVersion, credentialFormatVersion)
	}

	key := kr.keyByID(env.KeyID)
	if key == nil {
		return nil, fmt.Errorf("stored credential was encrypted under key %q, which is not configured as settings.encryption_key or settings.previous_encryption_key", env.KeyID)
	}

	plaintext, err := key.aead.Open(nil, env.Nonce, env.Ciphertext, aad)
	if err != nil {
		// Deliberately vague about the cause. Whether the key is wrong or the
		// binding is is not something an error message should help an attacker
		// distinguish, and neither is recoverable by the caller.
		return nil, errors.New("stored credential could not be decrypted")
	}
	return plaintext, nil
}

func (kr *EncryptionKeyring) keyByID(id string) *encryptionKey {
	switch {
	case kr.current != nil && kr.current.id == id:
		return kr.current
	case kr.previous != nil && kr.previous.id == id:
		return kr.previous
	default:
		return nil
	}
}

// identity is what makes a storage location the thing it is: change any of
// these and it is a different store, not the same one reconfigured.
//
// One table, three uses. The credential is sealed against these values, the API
// tells the UI these are the fields it may not offer to edit, and Update
// refuses a change to any of them once the location holds data. Each of those
// used to name the fields itself, so adding a sixth meant three edits and
// getting two of three right meant either silently unbinding stored
// credentials or silently permitting a repoint of a location that holds data.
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

// identityFields names the columns that cannot change once the location holds
// data, for the UI.
func identityFields() []string {
	names := make([]string, len(identity))
	for i, f := range identity {
		names[i] = f.Name
	}
	return names
}

// identityChanged reports whether an edit would make this a different store.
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

// writeJSONString appends one JSON string literal, escaped. encoding/json is
// used rather than hand-rolled quoting so a bucket name with a quote or a
// non-ASCII character is encoded exactly as the struct version encoded it.
func writeJSONString(b *bytes.Buffer, s string) {
	encoded, err := json.Marshal(s)
	if err != nil {
		// Marshalling a string cannot fail. If it somehow does, write something
		// that is still a valid binding — just one nothing will match.
		b.WriteString(`"filemonk/unencodable"`)
		return
	}
	b.Write(encoded)
}

// ─── Probing ─────────────────────────────────────────────────────────────────

// StorageProbe checks that a location works before it is saved.
//
// A storage configuration takes effect for everybody the moment it is written,
// so "save and find out" means every upload fails until someone notices. The
// probe is a dependency rather than a method so tests can drive the service
// without a live object store.
type StorageProbe func(ctx context.Context, loc repository.StorageLocation, creds StorageCredentials) error

// probeTimeout bounds one validation. Long enough for a slow bucket on the far
// side of the world, short enough that an admin saving a form gets an answer.
const probeTimeout = 30 * time.Second

// LiveStorageProbe is the production probe: it talks to the store.
//
// HeadBucket alone is not enough — plenty of credentials can see a bucket and
// not write to it — so it also puts, gets and deletes a small object. That is
// exactly what the server does on every upload, which is the only test that
// means anything here.
func LiveStorageProbe(ctx context.Context, loc repository.StorageLocation, creds StorageCredentials) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	var (
		backend storage.Backend
		err     error
	)

	switch loc.Type {
	case model.StorageBackendS3:
		// NewS3Backend performs the HeadBucket itself.
		backend, err = storage.NewS3Backend(ctx, storage.S3Config{
			Endpoint:        loc.Endpoint,
			PublicEndpoint:  loc.PublicEndpoint,
			Region:          loc.Region,
			Bucket:          loc.Bucket,
			AccessKeyID:     creds.AccessKeyID,
			SecretAccessKey: creds.SecretAccessKey,
			ForcePathStyle:  loc.Addressing == repository.AddressingPath,
		})
	case model.StorageBackendLocal:
		backend, err = storage.NewLocalBackend(loc.Root, "")
	default:
		return fmt.Errorf("unknown storage type %q", loc.Type)
	}
	if err != nil {
		return fmt.Errorf("storage is not reachable: %w", err)
	}

	return probeRoundTrip(ctx, backend)
}

// probeRoundTrip writes, reads back and removes one small object.
func probeRoundTrip(ctx context.Context, backend storage.Backend) error {
	key := ".filemonk-probe/" + uuid.NewString()
	payload := []byte("filemonk storage probe")

	if err := backend.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "text/plain"); err != nil {
		return fmt.Errorf("writing a probe object failed: %w", err)
	}
	// Best effort, and always attempted: a probe object left behind is litter
	// in someone's bucket.
	defer func() { _ = backend.Delete(context.WithoutCancel(ctx), key) }()

	body, err := backend.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("reading the probe object back failed: %w", err)
	}
	defer func() { _ = body.Close() }()

	got, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("reading the probe object back failed: %w", err)
	}
	if !bytes.Equal(got, payload) {
		return errors.New("the probe object read back with different contents")
	}

	return nil
}

// ─── Service ─────────────────────────────────────────────────────────────────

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

// StorageLocationInput is an administrator's proposed configuration.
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

// Actor identifies who made a change, for the audit record written alongside
// it. The plain fields keep the repository free of a service dependency.
type Actor struct {
	UserID *uuid.UUID
	Label  string
}

// StorageConfigService owns storage locations: it decides what may change, what
// is frozen, and it is the only thing that ever sees a credential in plaintext.
type StorageConfigService struct {
	repo    *repository.StorageLocationRepository
	keys    *EncryptionKeyring
	probe   StorageProbe
	logger  *slog.Logger
	presign time.Duration

	// external is the credential a location in external mode resolves to when
	// the bootstrap config carries static keys.
	//
	// This is not the file-over-database precedence the design rejected. That
	// was a *shadow*: a database credential overridden by a file one, waiting to
	// wake up when the file's was removed. A mode has no shadow — switching to
	// external deletes the stored row, so there is exactly one live source and
	// the location says which it is. What "external" means is "not in this
	// database": the AWS default chain, or the static keys the deployment
	// already passes in, which are the same box on the same host.
	external StorageCredentials

	// onChange is called after a change that alters how storage is reached, so
	// the process can rebuild its clients. Without it a credential rotation is
	// written, reported as stored, and never used — the page says one thing and
	// every upload keeps signing with the old key.
	mu       sync.RWMutex
	onChange []func()
}

func NewStorageConfigService(
	repo *repository.StorageLocationRepository,
	keys *EncryptionKeyring,
	probe StorageProbe,
	logger *slog.Logger,
) *StorageConfigService {
	return &StorageConfigService{
		repo:   repo,
		keys:   keys,
		probe:  probe,
		logger: logger.With("component", "storage_config"),
	}
}

// Keyring is the shared key material for anything this instance encrypts at
// rest.
//
// The SMTP password uses it too. One keyring rather than two means one place
// that knows about rotation, one previous-key window, and one set of nonce
// mistakes not to make — the threat is identical in both cases: a third-party
// credential in a database dump, protected by a key kept outside the database.
// What differs per secret is only what the ciphertext is bound to.
func (s *StorageConfigService) Keyring() *EncryptionKeyring { return s.keys }

// WithBootstrapS3 supplies the storage settings the config file provides: the
// static credentials an external-mode location falls back to, and the presigned
// URL lifetime, which is policy rather than identity and stays in the file.
func (s *StorageConfigService) WithBootstrapS3(cfg config.S3StorageConfig) *StorageConfigService {
	s.external = StorageCredentials{
		AccessKeyID:     cfg.AccessKeyID,
		SecretAccessKey: cfg.SecretAccessKey,
	}
	s.presign = cfg.PresignExpiry
	return s
}

// List returns every location with the two facts the UI needs about it: whether
// it is frozen, and whether a credential is stored.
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

// Create validates a new location against the live store and saves it.
func (s *StorageConfigService) Create(ctx context.Context, in StorageLocationInput, actor Actor) (*StorageLocationView, error) {
	loc := repository.StorageLocation{
		ID:             uuid.New(),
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
		CreatedBy:      actor.UserID,
	}

	creds := StorageCredentials{AccessKeyID: in.AccessKeyID, SecretAccessKey: in.SecretAccessKey}
	if err := s.normalise(&loc); err != nil {
		return nil, err
	}
	if loc.CredentialMode == repository.CredentialModeStored && creds.isZero() {
		return nil, errors.New("stored credentials need an access key id and a secret access key")
	}

	if err := s.probe(ctx, loc, s.credentialsFor(ctx, loc, creds)); err != nil {
		return nil, fmt.Errorf("this storage configuration was not saved because it does not work: %w", err)
	}

	// The row is created in external mode whatever was asked for; storing the
	// credential is what moves it to "stored", and that happens in one
	// transaction with its audit record below. A location can therefore never
	// claim a stored credential it does not have.
	mode := loc.CredentialMode
	loc.CredentialMode = repository.CredentialModeExternal
	if err := s.repo.Create(ctx, &loc); err != nil {
		return nil, err
	}

	if mode == repository.CredentialModeStored {
		if err := s.storeCredential(ctx, loc, creds, actor, "storage.credential.create"); err != nil {
			return nil, err
		}
		loc.CredentialMode = repository.CredentialModeStored
	}

	view, err := s.viewOf(ctx, loc)
	if err != nil {
		return nil, err
	}
	s.logger.Info("storage location created", "location", loc.Name, "type", loc.Type, "mode", loc.CredentialMode)
	s.notifyChanged()
	return &view, nil
}

// Update changes a location, refusing the identity fields once it holds data.
//
// The refusal is here rather than only in the form because a settings write
// reaches every request immediately and only the process that served it: an
// in-flight multipart upload holds an upload id that only the old bucket knows,
// the TTL reaper resolves storage per object mid-run, and presigned URLs
// handed out an hour ago point where they point. None of that is fixable by
// asking "are you sure". Moving data between locations is real machinery and it
// does not exist yet; until it does the honest answer is no.
func (s *StorageConfigService) Update(ctx context.Context, id uuid.UUID, in StorageLocationInput, actor Actor) (*StorageLocationView, error) {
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

		// A stored credential is sealed against the identity it was issued for,
		// so changing the identity would leave a credential for a different
		// store. Re-establishing it deliberately is the only honest option, and
		// it is a rare path: a location with credentials that holds no data was
		// created minutes ago.
		hasCredential, err := s.repo.HasCredential(ctx, existing.ID)
		if err != nil {
			return nil, err
		}
		if hasCredential {
			return nil, errors.New("switch this location to external credentials before changing where it points, then set its credentials again")
		}
	}

	if err := s.probe(ctx, updated, s.credentialsFor(ctx, updated, StorageCredentials{})); err != nil {
		return nil, fmt.Errorf("this storage configuration was not saved because it does not work: %w", err)
	}

	if err := s.repo.Update(ctx, &updated); err != nil {
		return nil, err
	}

	view, err := s.viewOf(ctx, updated)
	if err != nil {
		return nil, err
	}
	s.logger.Info("storage location updated", "location", updated.Name, "type", updated.Type)
	s.notifyChanged()
	return &view, nil
}

// SetCredentials stores a new credential for a location, or switches it to
// external. Either way the store is probed with the credential that will
// actually be used before anything is written.
func (s *StorageConfigService) SetCredentials(ctx context.Context, id uuid.UUID, in StorageLocationInput, actor Actor) (*StorageLocationView, error) {
	loc, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	switch in.CredentialMode {
	case repository.CredentialModeExternal:
		if err := s.probe(ctx, *loc, s.external); err != nil {
			return nil, fmt.Errorf("external credentials do not work for this location, so nothing was changed: %w", err)
		}
		if err := s.repo.DeleteCredential(ctx, loc.ID, s.auditFor(ctx, actor, "storage.credential.external", *loc)); err != nil {
			return nil, err
		}
		loc.CredentialMode = repository.CredentialModeExternal

	case repository.CredentialModeStored:
		if loc.Type != model.StorageBackendS3 {
			return nil, fmt.Errorf("a %s location has no credentials to store", loc.Type)
		}
		creds := StorageCredentials{AccessKeyID: in.AccessKeyID, SecretAccessKey: in.SecretAccessKey}
		if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
			return nil, errors.New("an access key id and a secret access key are both required")
		}
		if err := s.probe(ctx, *loc, creds); err != nil {
			return nil, fmt.Errorf("these credentials do not work, so nothing was changed: %w", err)
		}
		if err := s.storeCredential(ctx, *loc, creds, actor, "storage.credential.update"); err != nil {
			return nil, err
		}
		loc.CredentialMode = repository.CredentialModeStored

	default:
		return nil, fmt.Errorf("credential mode must be %q or %q",
			repository.CredentialModeExternal, repository.CredentialModeStored)
	}

	view, err := s.viewOf(ctx, *loc)
	if err != nil {
		return nil, err
	}
	// The mode, never the value.
	s.logger.Info("storage credentials changed", "location", loc.Name, "mode", loc.CredentialMode)
	s.notifyChanged()
	return &view, nil
}

// storeCredential seals a credential and writes it with its audit record.
func (s *StorageConfigService) storeCredential(ctx context.Context, loc repository.StorageLocation, creds StorageCredentials, actor Actor, action string) error {
	plaintext, err := json.Marshal(struct {
		AccessKeyID     string `json:"access_key_id"`
		SecretAccessKey string `json:"secret_access_key"`
	}{creds.AccessKeyID, creds.SecretAccessKey})
	if err != nil {
		return fmt.Errorf("failed to encode credentials: %w", err)
	}

	sealed, err := s.keys.seal(plaintext, credentialAAD(loc))
	if err != nil {
		return err
	}

	return s.repo.SaveCredential(ctx, &repository.StorageCredentialEnvelope{
		LocationID:   loc.ID,
		SealedSecret: *sealed,
	}, s.auditFor(ctx, actor, action, loc))
}

// auditFor builds the record written in the same transaction as a credential
// change. The metadata names the location and the key the envelope is sealed
// under — never anything derived from the secret.
func (s *StorageConfigService) auditFor(ctx context.Context, actor Actor, action string, loc repository.StorageLocation) repository.CredentialAudit {
	return repository.CredentialAudit{
		UserID:     actor.UserID,
		ActorLabel: actor.Label,
		Action:     action,
		IPAddress:  middleware.ClientIPFromContext(ctx),
		UserAgent:  middleware.UserAgentFromContext(ctx),
		Metadata: model.JSONB{
			"location_id":   loc.ID.String(),
			"location_name": loc.Name,
			"type":          string(loc.Type),
		},
	}
}

// Credentials returns the credential a location resolves to right now.
//
// The only callers are the probe and the startup wiring that builds a backend.
// Nothing on a request path calls it, and nothing returns its result to a
// client.
func (s *StorageConfigService) Credentials(ctx context.Context, loc repository.StorageLocation) (StorageCredentials, error) {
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

	// Re-seal anything still under the previous key.
	//
	// The documented rotation is to move the old key to
	// settings.previous_encryption_key and let existing credentials be
	// re-sealed — but nothing re-sealed them, so an operator who followed the
	// instructions and later dropped the previous key found those locations
	// permanently unopenable. Doing it here means rotation completes by itself
	// the first time each credential is read, which is at startup.
	//
	// Best-effort: a failure to re-seal must not stop the credential being
	// used, since the value in hand is correct either way.
	if s.keys.current != nil && env.KeyID != s.keys.current.id {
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

// credentialsFor picks what a probe should use: what was supplied, or what the
// location currently resolves to.
func (s *StorageConfigService) credentialsFor(ctx context.Context, loc repository.StorageLocation, supplied StorageCredentials) StorageCredentials {
	if !supplied.isZero() {
		return supplied
	}
	if loc.CredentialMode == repository.CredentialModeStored && loc.ID != uuid.Nil {
		if creds, err := s.Credentials(ctx, loc); err == nil {
			return creds
		}
	}
	return s.external
}

// ResolvedLocation is everything needed to build a backend, credentials
// included. It exists for the startup wiring and stays inside the process.
type ResolvedLocation struct {
	Location      repository.StorageLocation
	Credentials   StorageCredentials
	PresignExpiry time.Duration
}

// Resolve returns the active location for a backend type, with its credentials
// resolved. ErrStorageLocationNotFound means nothing is configured for it.
func (s *StorageConfigService) Resolve(ctx context.Context, backend model.StorageBackend) (*ResolvedLocation, error) {
	loc, err := s.repo.GetActiveByType(ctx, backend)
	if err != nil {
		return nil, err
	}

	creds, err := s.Credentials(ctx, *loc)
	if err != nil {
		return nil, err
	}

	return &ResolvedLocation{Location: *loc, Credentials: creds, PresignExpiry: s.presign}, nil
}

// SeedFromConfig writes the file configuration into the table the first time,
// so an upgrade changes nothing: the server keeps using the bucket and the
// directory it used yesterday, now described somewhere an administrator can
// see. It does nothing once any location exists — the database is the source
// of truth from then on, which is the whole point.
func (s *StorageConfigService) SeedFromConfig(ctx context.Context, cfg config.StorageConfig) error {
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
	if err := s.repo.Create(ctx, &local); err != nil {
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
		Endpoint:       normaliseEndpoint(cfg.S3.Endpoint, cfg.S3.DisableSSL),
		PublicEndpoint: normaliseEndpoint(cfg.S3.PublicEndpoint, cfg.S3.DisableSSL),
		Bucket:         cfg.S3.Bucket,
		Region:         cfg.S3.Region,
		Addressing:     addressingFor(cfg.S3.ForcePathStyle),
		CredentialMode: repository.CredentialModeExternal,
		State:          repository.StorageStateActive,
	}
	if err := s.repo.Create(ctx, &s3); err != nil {
		return fmt.Errorf("failed to seed the S3 storage location: %w", err)
	}

	s.logger.Info("seeded storage locations from the config file",
		"local_root", local.Root, "s3_bucket", s3.Bucket)
	return nil
}

// normaliseEndpoint gives a bare host the scheme disable_ssl implies, so the
// stored endpoint is unambiguous and the flag does not have to be carried into
// the database with it.
func normaliseEndpoint(endpoint string, disableSSL bool) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" || strings.Contains(endpoint, "://") {
		return endpoint
	}
	if disableSSL {
		return "http://" + endpoint
	}
	return "https://" + endpoint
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
			loc.Region = "us-east-1"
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

// identityChanged reports whether a proposed edit touches a field that is
// frozen once the location holds data.
// OnChange registers a callback for configuration that affects how storage is
// reached. Callbacks run synchronously after the write has committed.
func (s *StorageConfigService) OnChange(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onChange = append(s.onChange, fn)
}

// notifyChanged runs the registered callbacks.
func (s *StorageConfigService) notifyChanged() {
	s.mu.RLock()
	fns := make([]func(), len(s.onChange))
	copy(fns, s.onChange)
	s.mu.RUnlock()

	for _, fn := range fns {
		fn()
	}
}
