package crypto

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Config holds the key material for secret storage.
//
// Key is the master key. On its own (dek nil) it encrypts fields directly, the
// legacy format. With a DEKManager attached (UseDEKManager), it becomes the
// key-encryption key behind the software provider: new writes use the envelope
// format (per-key-id, rotatable), and legacy blobs still read under Key. See
// ADR-051.
type Config struct {
	Key []byte      // 32 bytes for AES-256
	dek *DEKManager // nil = legacy single-key mode
}

// UseDEKManager switches this config to envelope encryption: new writes are
// sealed under the manager's current data key, and reads route by format.
func (c *Config) UseDEKManager(m *DEKManager) { c.dek = m }

// Encrypt encrypts plaintext and returns a base64-encoded blob. With a
// DEKManager attached the blob is the envelope format; otherwise it is the
// legacy nonce+ciphertext under Key. An empty plaintext encrypts to "".
func (c *Config) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if c.dek != nil {
		return c.encryptEnvelope(context.Background(), plaintext)
	}
	return c.encryptLegacy(plaintext)
}

// Decrypt decrypts a base64-encoded blob of either format. An empty input
// decrypts to "".
func (c *Config) Decrypt(encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	raw, err := decodeBlob(encoded)
	if err != nil {
		return "", fmt.Errorf("decode base64: %w", err)
	}
	if c.dek != nil && isEnvelope(raw) {
		if plain, err := c.decryptEnvelope(context.Background(), raw); err == nil {
			return plain, nil
		}
		// Fall through: either a tampered envelope blob (the legacy path
		// below also fails, authentically), or the ~2^-32 legacy blob whose
		// nonce happens to start with the magic (the legacy path reads it).
	}
	return c.decryptLegacy(raw)
}

// encryptLegacy is the pre-envelope format: base64(nonce + AES-256-GCM(Key)).
func (c *Config) encryptLegacy(plaintext string) (string, error) {
	if len(c.Key) != 32 {
		return "", errors.New("encryption key must be 32 bytes")
	}
	gcm, err := newGCM(c.Key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	return encodeBlob(gcm.Seal(nonce, nonce, []byte(plaintext), nil)), nil
}

// decryptLegacy reads a legacy nonce+ciphertext blob under Key.
func (c *Config) decryptLegacy(data []byte) (string, error) {
	if len(c.Key) != 32 {
		return "", errors.New("encryption key must be 32 bytes")
	}
	gcm, err := newGCM(c.Key)
	if err != nil {
		return "", err
	}
	nonceSize := gcm.NonceSize()
	if len(data) < nonceSize {
		return "", errors.New("ciphertext too short")
	}
	nonce, ciphertext := data[:nonceSize], data[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt: %w", err)
	}
	return string(plaintext), nil
}

// encodeBlob and decodeBlob are the base64 encoding shared by both formats.
func encodeBlob(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

func decodeBlob(encoded string) ([]byte, error) { return base64.StdEncoding.DecodeString(encoded) }

// LoadOrCreateKey returns the key that encrypts stored credentials.
//
// In order: BROKOLI_ENCRYPTION_KEY (base64, 32 bytes), the key file at
// keyPath, or a new key written to keyPath when that file does not exist.
//
// Every failure is an error, never a substitute key. A key that is
// configured but unusable, or a key file that exists but cannot be read
// or is too short, must stop the server: continuing under any other key
// makes every credential saved under the real one unreadable, and every
// credential saved from then on unreadable once the real key is back. An
// existing key file is never overwritten, for the same reason.
func LoadOrCreateKey(keyPath string) ([]byte, error) {
	if envKey := os.Getenv("BROKOLI_ENCRYPTION_KEY"); envKey != "" {
		decoded, err := base64.StdEncoding.DecodeString(envKey)
		if err != nil {
			return nil, fmt.Errorf("BROKOLI_ENCRYPTION_KEY must be base64-encoded: %w", err)
		}
		if len(decoded) != 32 {
			return nil, fmt.Errorf("BROKOLI_ENCRYPTION_KEY must be exactly 32 bytes (got %d)", len(decoded))
		}
		return decoded, nil
	}

	key, err := readKeyFile(keyPath)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}

	key = make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate encryption key: %w", err)
	}
	if dir := filepath.Dir(keyPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create directory for encryption key file %s: %w", keyPath, err)
		}
	}
	// O_EXCL: if another process created the file since it was read above
	// (two replicas starting on one volume), use its key rather than
	// replacing it.
	// #nosec G304 -- keyPath is the operator's database path plus ".key", never request input
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return readKeyFile(keyPath)
	}
	if err != nil {
		return nil, fmt.Errorf("create encryption key file %s: %w; set BROKOLI_ENCRYPTION_KEY or make the directory writable", keyPath, err)
	}
	// On a failed write the partial file is removed, so the next start
	// creates a whole key instead of refusing a short one. The write's
	// error is the one worth reporting; a failed cleanup leaves a file the
	// next start refuses by name.
	if _, err := f.Write(key); err != nil {
		_ = f.Close()
		_ = os.Remove(keyPath)
		return nil, fmt.Errorf("write encryption key file %s: %w", keyPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(keyPath)
		return nil, fmt.Errorf("write encryption key file %s: %w", keyPath, err)
	}
	return key, nil
}

// readKeyFile reads an existing key file. The error wraps fs.ErrNotExist
// only when there is no file at all.
func readKeyFile(keyPath string) ([]byte, error) {
	key, err := os.ReadFile(keyPath) // #nosec G304 -- the operator's database path plus ".key", never request input
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("read encryption key file %s: %w", keyPath, err)
	}
	if len(key) < 32 {
		return nil, fmt.Errorf("encryption key file %s holds %d bytes, want 32; it is left as it is, because replacing it would make every credential saved under the key it held unreadable", keyPath, len(key))
	}
	return key[:32], nil
}
