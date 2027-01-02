package cmd

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/store"
)

// setUpEncryption makes the key that connection secrets are sealed with, the
// same way in every mode: what one process writes, the others have to read.
func setUpEncryption(s store.Store) (*crypto.Config, error) {
	cfg, err := loadEncryptionKey(dbPath)
	if err != nil {
		return nil, err
	}
	// Values from before data keys (ADR-051) are still read with the master key.
	envelope, err := enableEnvelopeEncryption(s, cfg)
	if err != nil {
		return nil, err
	}
	if envelope {
		log.Printf("Encryption: envelope (software KEK, data keys)")
	} else {
		log.Printf("Encryption: legacy single-key (store has no data-key support)")
	}
	if CryptoScopeHook != nil {
		if err := CryptoScopeHook(s, cfg); err != nil {
			return nil, fmt.Errorf("install crypto scope binder: %w", err)
		}
		log.Printf("Encryption: per-scope tenant binding installed (%s)", RunMode)
	}
	return cfg, nil
}

// loadEncryptionKey returns the key that encrypts stored credentials, or
// an error that stops the server. There is no stand-in key: one would
// encrypt new credentials under a key anyone can reproduce, and fail to
// read every credential saved under the real one (#754).
func loadEncryptionKey(databasePath string) (*crypto.Config, error) {
	keyPath := encryptionKeyPath(databasePath)
	key, err := crypto.LoadOrCreateKey(keyPath)
	if err != nil {
		return nil, fmt.Errorf("refusing to start without the encryption key for stored credentials: %w", err)
	}
	if os.Getenv("BROKOLI_ENCRYPTION_KEY") != "" {
		log.Printf("Encryption key: BROKOLI_ENCRYPTION_KEY")
	} else {
		log.Printf("Encryption key: %s", keyPath)
	}
	return &crypto.Config{Key: key}, nil
}

func encryptionKeyPath(databasePath string) string {
	if strings.Contains(databasePath, "://") {
		return "./brokoli.db.key"
	}
	return databasePath + ".key"
}

// enableEnvelopeEncryption attaches a software-KEK DEK manager to cfg when the
// store can hold wrapped data keys (ADR-051), so new writes use the envelope
// format. It returns false (without error) for a store that has no data-key
// support, which stays in the legacy single-key format. serve and the
// reencrypt command share it so both wire encryption identically.
func enableEnvelopeEncryption(s store.Store, cfg *crypto.Config) (bool, error) {
	mgr, on, err := buildDEKManager(s, cfg)
	if err != nil || !on {
		return on, err
	}
	cfg.UseDEKManager(mgr)
	return true, nil
}

// buildDEKManager wires a DEK manager over the store's data keys with the
// active KEK provider (and any unwrap-only providers), provisioning the default
// tenant. on is false for a store with no data-key support. serve and the
// reencrypt-kek command share it so both select the KEK the same way.
func buildDEKManager(s store.Store, cfg *crypto.Config) (*crypto.DEKManager, bool, error) {
	dks, ok := s.(crypto.DataKeyStore)
	if !ok {
		return nil, false, nil
	}
	active, unwrapOnly, err := keyProviders(cfg)
	if err != nil {
		return nil, false, err
	}
	mgr := crypto.NewDEKManager(dks, active)
	// Extra providers unwrap DEKs wrapped under a previous KEK (e.g. the
	// software KEK while a rotation to an external one is in flight).
	for _, p := range unwrapOnly {
		mgr.AddUnwrapProvider(p)
	}
	if err := mgr.EnsureDefault(context.Background()); err != nil {
		return nil, false, fmt.Errorf("initialise data keys: %w", err)
	}
	return mgr, true, nil
}

// KeyProviderFactory lets a build supply the KEK provider that wraps new data
// keys, plus any providers kept only to unwrap keys wrapped under a previous
// KEK during a rotation. Nil in core, which uses the software provider under
// the master key.
var KeyProviderFactory func(cfg *crypto.Config) (active crypto.KeyProvider, unwrapOnly []crypto.KeyProvider, err error)

// CryptoScopeHook lets a build install a per-scope tenant binding on the
// crypto config (ADR-051) for EVERY serve mode. It runs once at startup, right
// after the envelope key is set up and before the engine's connection resolver
// uses it, so the same binding regime applies whether this process is
// --mode api, worker, scheduler, or all. Without this hook the binder was
// installed only from RegisterRoutes, i.e. only on the api/all modes, so a
// distributed deployment decrypted the same secret differently on an api pod
// (bound) than on a worker pod (unbound) -- a cross-pod inconsistency that
// broke credential resolution. Nil in core, which is single-tenant.
var CryptoScopeHook func(s store.Store, cfg *crypto.Config) error

func keyProviders(cfg *crypto.Config) (crypto.KeyProvider, []crypto.KeyProvider, error) {
	if KeyProviderFactory != nil {
		return KeyProviderFactory(cfg)
	}
	active, err := crypto.NewSoftwareKeyProvider(cfg.Key)
	return active, nil, err
}
