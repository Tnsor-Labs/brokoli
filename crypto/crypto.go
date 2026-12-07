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
	Key    []byte       // 32 bytes for AES-256
	dek    *DEKManager  // nil = legacy single-key mode
	binder TenantBinder // nil = single-tenant (default tenant, no binding)
}

// TenantBinder maps a scope key (a workspace id, say) to the data-key tenant a
// value should be sealed under and the binding context authenticated into the
// blob (ADR-051). It is the hook an enterprise build fills to get per-tenant
// keys and per-tenant binding; a core build leaves it nil, so every value uses
// the default tenant with no binding -- the single-key behaviour unchanged. The
// scope key is opaque here: crypto does not know what a workspace or an org is.
type TenantBinder func(ctx context.Context, scopeKey string) (tenant string, binding []byte, err error)

// UseDEKManager switches this config to envelope encryption: new writes are
// sealed under the manager's current data key, and reads route by format.
func (c *Config) UseDEKManager(m *DEKManager) { c.dek = m }

// UseTenantBinder installs the scope-to-tenant mapping (per ADR-051). With it
// set, EncryptInScope/DecryptInScope seal and open per tenant with binding;
// without it they fall back to the default tenant and no binding.
func (c *Config) UseTenantBinder(b TenantBinder) { c.binder = b }

// Encrypt encrypts plaintext and returns a base64-encoded blob. With a
// DEKManager attached the blob is the envelope format; otherwise it is the
// legacy nonce+ciphertext under Key. An empty plaintext encrypts to "".
func (c *Config) Encrypt(plaintext string) (string, error) {
	return c.EncryptScoped(context.Background(), DefaultTenant, nil, plaintext)
}

// Decrypt decrypts a base64-encoded blob of either format. An empty input
// decrypts to "".
func (c *Config) Decrypt(encoded string) (string, error) {
	return c.DecryptScoped(context.Background(), nil, encoded)
}

// EncryptScoped seals plaintext under the given tenant's active DEK and binds
// the blob to bindingContext (authenticated as AAD, ADR-051). Without a
// DEKManager it falls back to the legacy single-key format, ignoring tenant and
// binding, so a core-only deployment is unchanged. An empty plaintext encrypts
// to "".
func (c *Config) EncryptScoped(ctx context.Context, tenant string, binding []byte, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if c.dek == nil {
		return c.encryptLegacy(plaintext)
	}
	dek, keyID, err := c.dek.CurrentDEK(ctx, tenant)
	if err != nil {
		return "", err
	}
	blob, err := sealEnvelope(dek, keyID, plaintext, binding)
	if err != nil {
		return "", err
	}
	return encodeBlob(blob), nil
}

// DecryptScoped decrypts a blob, supplying bindingContext as the AAD an
// envelope blob was sealed with. A binding that does not match the one the blob
// was sealed under fails authentication and the decrypt fails closed -- this is
// what stops a ciphertext being read outside the tenant it was bound to. A
// legacy blob ignores binding. An empty input decrypts to "".
func (c *Config) DecryptScoped(ctx context.Context, binding []byte, encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	raw, err := decodeBlob(encoded)
	if err != nil {
		return "", fmt.Errorf("decode base64: %w", err)
	}
	if c.dek != nil && isEnvelope(raw) {
		dek, err := c.dek.DEKByID(ctx, envelopeKeyID(raw))
		if err != nil {
			return "", err
		}
		if plain, err := openEnvelope(dek, raw, binding); err == nil {
			return plain, nil
		}
		// Fall through: either a tampered or wrong-binding envelope blob (the
		// legacy path below also fails, authentically, so the decrypt fails
		// closed), or the ~2^-32 legacy blob whose nonce happens to start with
		// the magic (the legacy path reads it).
	}
	return c.decryptLegacy(raw)
}

// EncryptInScope seals plaintext for the given scope key, using the installed
// TenantBinder to choose the tenant and binding. With no binder it is Encrypt
// under the default tenant. An empty plaintext encrypts to "".
func (c *Config) EncryptInScope(ctx context.Context, scopeKey, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	tenant, binding, err := c.resolveScope(ctx, scopeKey)
	if err != nil {
		return "", err
	}
	return c.EncryptScoped(ctx, tenant, binding, plaintext)
}

// DecryptInScope decrypts a blob for the given scope key, using the installed
// TenantBinder to recover the binding the blob must authenticate against. With
// no binder it is Decrypt with no binding. An empty input decrypts to "".
func (c *Config) DecryptInScope(ctx context.Context, scopeKey, encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	_, binding, err := c.resolveScope(ctx, scopeKey)
	if err != nil {
		return "", err
	}
	plain, err := c.DecryptScoped(ctx, binding, encoded)
	if err != nil && binding != nil {
		// Backward compatibility across the introduction of tenant binding:
		// a value sealed before this scope had a binding was sealed under the
		// default tenant with no binding, and a now-bound reader must still be
		// able to read it. Retry once under the default tenant (no binding).
		// This only widens what an upgraded reader ACCEPTS; EncryptInScope
		// still seals new values bound, so nothing is written less protected,
		// and a re-encrypt sweep migrates the old blobs to the bound tenant.
		// The DEK is identified from the blob itself, so this does not reach
		// across tenants any further than a default-tenant blob already did.
		if plain2, err2 := c.DecryptScoped(ctx, nil, encoded); err2 == nil {
			return plain2, nil
		}
	}
	return plain, err
}

func (c *Config) resolveScope(ctx context.Context, scopeKey string) (tenant string, binding []byte, err error) {
	if c.binder == nil {
		return DefaultTenant, nil, nil
	}
	return c.binder(ctx, scopeKey)
}

// TenantForScope reports the tenant and binding a value for scopeKey would be
// sealed under now (per the installed TenantBinder, or the default tenant with
// no binding when none is installed). A re-encrypt sweep uses it to decide a
// row's target tenant.
func (c *Config) TenantForScope(ctx context.Context, scopeKey string) (tenant string, binding []byte, err error) {
	return c.resolveScope(ctx, scopeKey)
}

// BlobTenant reports the tenant a stored blob is currently sealed under. For a
// legacy (non-envelope) blob it returns ("", false, nil): legacy blobs predate
// tenants. For an envelope blob it reads the key id and returns the tenant of
// that data key. It does not decrypt. Without a DEK manager an envelope blob's
// tenant cannot be resolved, so it reports not-envelope.
func (c *Config) BlobTenant(ctx context.Context, encoded string) (tenant string, envelope bool, err error) {
	if encoded == "" {
		return "", false, nil
	}
	raw, err := decodeBlob(encoded)
	if err != nil {
		return "", false, nil // not a blob this server wrote
	}
	if c.dek == nil || !isEnvelope(raw) {
		return "", false, nil
	}
	t, err := c.dek.TenantByID(ctx, envelopeKeyID(raw))
	if err != nil {
		return "", true, err
	}
	return t, true, nil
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
