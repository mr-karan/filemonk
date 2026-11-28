package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/mr-karan/filemonk/internal/repository"
)

// credentialFormatVersion is the envelope layout: AES-256-GCM, 12-byte nonce,
// credential identity as additional authenticated data. Stored on every row so a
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
