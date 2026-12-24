package cmd

import (
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// TestKeyProviderFactoryIsUsed proves enableEnvelopeEncryption routes through an
// installed KeyProviderFactory (the seam an external KEK plugs into) and still
// wires a working envelope config.
func TestKeyProviderFactoryIsUsed(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "kp.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	cfg := &crypto.Config{Key: key}

	old := KeyProviderFactory
	t.Cleanup(func() { KeyProviderFactory = old })

	called := false
	KeyProviderFactory = func(c *crypto.Config) (crypto.KeyProvider, []crypto.KeyProvider, error) {
		called = true
		active, err := crypto.NewSoftwareKeyProvider(c.Key)
		if err != nil {
			return nil, nil, err
		}
		// A second provider registered for unwrap-only (the rotation seam).
		extra, err := crypto.NewSoftwareKeyProvider(c.Key)
		if err != nil {
			return nil, nil, err
		}
		return active, []crypto.KeyProvider{extra}, nil
	}

	on, err := enableEnvelopeEncryption(s, cfg)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	if !on {
		t.Fatalf("envelope encryption was not enabled")
	}
	if !called {
		t.Fatalf("KeyProviderFactory was not called")
	}
	// The wired config encrypts and decrypts through the factory's provider.
	enc, err := cfg.Encrypt("secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if !crypto.IsEnvelope(enc) {
		t.Fatalf("expected an envelope blob")
	}
	if got, err := cfg.Decrypt(enc); err != nil || got != "secret" {
		t.Fatalf("round trip: got %q err %v", got, err)
	}
}
