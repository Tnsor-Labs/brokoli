package crypto

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
)

// KeyProvider custodies a key-encryption key (KEK) and uses it to wrap and
// unwrap data-encryption keys (DEKs). The KEK never leaves the provider; only
// wrapped DEKs cross this boundary. This is the seam an external key manager
// plugs into (ADR-051): the software provider below ships in core, and a
// deployment can register another whose KEK lives off-host.
type KeyProvider interface {
	// Name identifies the provider, e.g. "software".
	Name() string
	// WrapDEK encrypts a 32-byte DEK under the KEK. It returns the wrapped
	// bytes to store and the id of the KEK (and version) that wrapped them,
	// so a later unwrap can select the right KEK across a KEK rotation.
	WrapDEK(ctx context.Context, dek []byte) (wrapped []byte, kekID string, err error)
	// UnwrapDEK recovers the plaintext DEK from its wrapped form. kekID is
	// the value WrapDEK returned.
	UnwrapDEK(ctx context.Context, wrapped []byte, kekID string) (dek []byte, err error)
}

// kekIDSoftwareV1 marks a DEK wrapped by the software provider's first key.
// A future KEK rotation uses a new id and re-wraps the stored DEK rows.
const kekIDSoftwareV1 = "software:v1"

// dekWrapAAD domain-separates DEK-wrapping from field encryption, so a wrapped
// DEK can never be mistaken for, or swapped with, a field ciphertext.
const dekWrapAAD = "brokoli-dek-wrap"

// softwareKEK wraps DEKs with AES-256-GCM under the server's master key (the
// one LoadOrCreateKey returns). The master key stops encrypting field data
// directly and only wraps DEKs, which is what lets core rotate DEKs and tag
// every field blob with a key id without any new infrastructure.
type softwareKEK struct {
	key []byte // 32 bytes, the KEK
}

// NewSoftwareKeyProvider returns a KeyProvider that wraps DEKs under masterKey.
func NewSoftwareKeyProvider(masterKey []byte) (KeyProvider, error) {
	if len(masterKey) != 32 {
		return nil, errors.New("software key provider: KEK must be 32 bytes")
	}
	return &softwareKEK{key: masterKey}, nil
}

func (s *softwareKEK) Name() string { return "software" }

func (s *softwareKEK) WrapDEK(_ context.Context, dek []byte) ([]byte, string, error) {
	if len(dek) != 32 {
		return nil, "", errors.New("software key provider: DEK must be 32 bytes")
	}
	gcm, err := newGCM(s.key)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, "", fmt.Errorf("wrap DEK: generate nonce: %w", err)
	}
	// nonce is prepended to the ciphertext, as elsewhere in this package.
	return gcm.Seal(nonce, nonce, dek, []byte(dekWrapAAD)), kekIDSoftwareV1, nil
}

func (s *softwareKEK) UnwrapDEK(_ context.Context, wrapped []byte, _ string) ([]byte, error) {
	// The software provider has one KEK, so kekID selects nothing today; it
	// is honoured once a KEK rotation introduces a second.
	gcm, err := newGCM(s.key)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(wrapped) < ns {
		return nil, errors.New("unwrap DEK: wrapped key too short")
	}
	nonce, ct := wrapped[:ns], wrapped[ns:]
	dek, err := gcm.Open(nil, nonce, ct, []byte(dekWrapAAD))
	if err != nil {
		return nil, fmt.Errorf("unwrap DEK: %w", err)
	}
	return dek, nil
}

// newGCM builds an AES-256-GCM AEAD from a 32-byte key.
func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create GCM: %w", err)
	}
	return gcm, nil
}
