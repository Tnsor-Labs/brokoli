package crypto

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"crypto/rand"
)

// Envelope blob format (ADR-051).
//
// A field blob is base64 of:
//
//	magic[4]="BRK1" | keyID[4, big-endian] | nonce[12] | ciphertext+tag
//
// magic identifies the format; keyID names the DEK in data_keys that sealed
// it, so the key can be rotated and the blob still read. The header
// (magic|keyID) is authenticated as AAD, so a blob cannot be replayed under a
// different key id, and (from Stage 2) a bindingContext can bind it to its
// tenant. Legacy blobs have no magic and are base64 of nonce|ciphertext, read
// directly under the master key.
var envelopeMagic = [4]byte{'B', 'R', 'K', '1'}

const (
	magicLen    = 4
	keyIDLen    = 4
	headerLen   = magicLen + keyIDLen
	gcmNonceLen = 12 // AES-GCM standard nonce
	gcmTagLen   = 16
)

// isEnvelope reports whether raw (base64-decoded) bytes are the envelope
// format: long enough to hold a header, nonce and tag, and starting with the
// magic. A legacy blob whose random nonce happens to start with the magic
// (p is about 2^-32) is handled by the decrypt fallback, not here.
func isEnvelope(raw []byte) bool {
	return len(raw) >= headerLen+gcmNonceLen+gcmTagLen && bytes.Equal(raw[:magicLen], envelopeMagic[:])
}

// IsEnvelope reports whether a base64 ciphertext is already in the envelope
// format rather than a legacy bare nonce|ciphertext blob. The re-encrypt sweep
// (ADR-051) uses it to leave already-migrated values untouched, which is what
// makes a second run a no-op and the sweep resumable. A string that is not
// valid base64 is not an envelope blob.
func IsEnvelope(encoded string) bool {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	return isEnvelope(raw)
}

// sealEnvelope encrypts plaintext under dek and returns the raw blob bytes
// (not base64). bindingContext is appended to the authenticated header; it is
// nil in Stage 1 and the tenant id from Stage 2.
func sealEnvelope(dek []byte, keyID uint32, plaintext string, bindingContext []byte) ([]byte, error) {
	gcm, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("seal: generate nonce: %w", err)
	}
	header := envelopeHeader(keyID)
	blob := make([]byte, 0, headerLen+len(nonce)+len(plaintext)+gcmTagLen)
	blob = append(blob, header...)
	blob = append(blob, nonce...)
	blob = gcm.Seal(blob, nonce, []byte(plaintext), aad(header, bindingContext))
	return blob, nil
}

// openEnvelope decrypts a raw envelope blob under dek. It returns the key id
// the blob carries so the caller can confirm it matched the DEK it fetched.
func openEnvelope(dek, raw, bindingContext []byte) (string, error) {
	if !isEnvelope(raw) {
		return "", errors.New("open: not an envelope blob")
	}
	gcm, err := newGCM(dek)
	if err != nil {
		return "", err
	}
	header := raw[:headerLen]
	rest := raw[headerLen:]
	if len(rest) < gcm.NonceSize()+gcmTagLen {
		return "", errors.New("open: envelope blob too short")
	}
	nonce := rest[:gcm.NonceSize()]
	ct := rest[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, aad(header, bindingContext))
	if err != nil {
		return "", fmt.Errorf("open: %w", err)
	}
	return string(plain), nil
}

// envelopeKeyID reads the DEK id a raw envelope blob was sealed under.
func envelopeKeyID(raw []byte) uint32 {
	return binary.BigEndian.Uint32(raw[magicLen:headerLen])
}

func envelopeHeader(keyID uint32) []byte {
	h := make([]byte, headerLen)
	copy(h, envelopeMagic[:])
	binary.BigEndian.PutUint32(h[magicLen:], keyID)
	return h
}

// aad binds a blob to its format, key id, and (from Stage 2) its tenant.
func aad(header, bindingContext []byte) []byte {
	if len(bindingContext) == 0 {
		return header
	}
	out := make([]byte, 0, len(header)+len(bindingContext))
	out = append(out, header...)
	out = append(out, bindingContext...)
	return out
}

// encryptEnvelope seals plaintext under the tenant's current DEK.
func (c *Config) encryptEnvelope(ctx context.Context, plaintext string) (string, error) {
	dek, keyID, err := c.dek.CurrentDEK(ctx, DefaultTenant)
	if err != nil {
		return "", err
	}
	blob, err := sealEnvelope(dek, keyID, plaintext, nil)
	if err != nil {
		return "", err
	}
	return encodeBlob(blob), nil
}

// decryptEnvelope reads a raw envelope blob by fetching its DEK by id.
func (c *Config) decryptEnvelope(ctx context.Context, raw []byte) (string, error) {
	dek, err := c.dek.DEKByID(ctx, envelopeKeyID(raw))
	if err != nil {
		return "", err
	}
	return openEnvelope(dek, raw, nil)
}
