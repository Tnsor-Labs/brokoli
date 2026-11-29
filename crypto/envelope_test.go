package crypto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"sync"
	"testing"
)

// fakeDKStore is an in-memory crypto.DataKeyStore for tests.
type fakeDKStore struct {
	mu     sync.Mutex
	rows   map[uint32]DataKey
	next   uint32
	insert int // count of successful inserts
}

func newFakeDKStore() *fakeDKStore { return &fakeDKStore{rows: map[uint32]DataKey{}} }

func (f *fakeDKStore) ActiveDataKey(_ context.Context, tenant string) (DataKey, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, dk := range f.rows {
		if dk.Tenant == tenant && dk.State == DataKeyActive {
			return dk, true, nil
		}
	}
	return DataKey{}, false, nil
}

func (f *fakeDKStore) DataKeyByID(_ context.Context, id uint32) (DataKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dk, ok := f.rows[id]
	if !ok {
		return DataKey{}, fmt.Errorf("data key %d not found", id)
	}
	return dk, nil
}

func (f *fakeDKStore) InsertDataKey(_ context.Context, dk DataKey) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dk.State == DataKeyActive {
		for _, e := range f.rows {
			if e.Tenant == dk.Tenant && e.State == DataKeyActive {
				return 0, fmt.Errorf("unique active violation for tenant %q", dk.Tenant)
			}
		}
	}
	f.next++
	dk.ID = f.next
	f.rows[f.next] = dk
	f.insert++
	return f.next, nil
}

func (f *fakeDKStore) ListDataKeys(_ context.Context) ([]DataKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]DataKey, 0, len(f.rows))
	for _, dk := range f.rows {
		out = append(out, dk)
	}
	return out, nil
}

func (f *fakeDKStore) UpdateDataKeyWrapping(_ context.Context, id uint32, wrapped []byte, kekID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	dk, ok := f.rows[id]
	if !ok {
		return fmt.Errorf("data key %d not found", id)
	}
	dk.WrappedDEK = wrapped
	dk.KEKID = kekID
	f.rows[id] = dk
	return nil
}

func randKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, k); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	return k
}

// newEnvelopeConfig builds a Config in envelope mode over a fresh fake store.
func newEnvelopeConfig(t *testing.T) (*Config, *fakeDKStore) {
	t.Helper()
	key := randKey(t)
	kek, err := NewSoftwareKeyProvider(key)
	if err != nil {
		t.Fatalf("software provider: %v", err)
	}
	st := newFakeDKStore()
	cfg := &Config{Key: key}
	cfg.UseDEKManager(NewDEKManager(st, kek))
	return cfg, st
}

func TestEnvelopeRoundTrip(t *testing.T) {
	cfg, _ := newEnvelopeConfig(t)
	for _, pt := range []string{"hunter2", "", "a longer secret with spaces and = symbols"} {
		enc, err := cfg.Encrypt(pt)
		if err != nil {
			t.Fatalf("encrypt %q: %v", pt, err)
		}
		got, err := cfg.Decrypt(enc)
		if err != nil {
			t.Fatalf("decrypt %q: %v", pt, err)
		}
		if got != pt {
			t.Fatalf("round trip: got %q want %q", got, pt)
		}
	}
}

func TestEnvelopeFormatMarkerAndKeyID(t *testing.T) {
	cfg, st := newEnvelopeConfig(t)
	enc, err := cfg.Encrypt("secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !bytes.Equal(raw[:4], []byte("BRK1")) {
		t.Fatalf("blob does not start with magic: %x", raw[:4])
	}
	if !isEnvelope(raw) {
		t.Fatalf("isEnvelope false for a freshly sealed blob")
	}
	// The key id in the blob must name the active key the store provisioned.
	if _, ok, _ := st.ActiveDataKey(context.Background(), DefaultTenant); !ok {
		t.Fatalf("no active key provisioned")
	}
	if got := envelopeKeyID(raw); got != 1 {
		t.Fatalf("key id in blob = %d, want 1", got)
	}
}

func TestLegacyBlobStillDecryptsUnderEnvelopeConfig(t *testing.T) {
	key := randKey(t)
	// A legacy config (no manager) writes the old format.
	legacy := &Config{Key: key}
	blob, err := legacy.Encrypt("old-secret")
	if err != nil {
		t.Fatalf("legacy encrypt: %v", err)
	}
	if raw, _ := base64.StdEncoding.DecodeString(blob); isEnvelope(raw) {
		t.Fatalf("legacy blob must not be envelope format")
	}
	// An envelope-mode config with the same master key must still read it.
	kek, _ := NewSoftwareKeyProvider(key)
	env := &Config{Key: key}
	env.UseDEKManager(NewDEKManager(newFakeDKStore(), kek))
	got, err := env.Decrypt(blob)
	if err != nil {
		t.Fatalf("envelope config decrypting legacy blob: %v", err)
	}
	if got != "old-secret" {
		t.Fatalf("legacy decrypt: got %q want %q", got, "old-secret")
	}
}

func TestEnvelopeTamperFailsClosed(t *testing.T) {
	cfg, _ := newEnvelopeConfig(t)
	enc, err := cfg.Encrypt("secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	raw, _ := base64.StdEncoding.DecodeString(enc)

	// Flip a ciphertext byte: authentication must reject it.
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := cfg.Decrypt(base64.StdEncoding.EncodeToString(tampered)); err == nil {
		t.Fatalf("decrypt of tampered ciphertext succeeded")
	}

	// Point the key id at a different (nonexistent) key: must fail, not
	// silently decrypt under another key.
	wrongKey := append([]byte(nil), raw...)
	wrongKey[7] ^= 0xFF // last byte of the key-id field
	if _, err := cfg.Decrypt(base64.StdEncoding.EncodeToString(wrongKey)); err == nil {
		t.Fatalf("decrypt with altered key id succeeded")
	}
}

func TestEnvelopeCrossKeyRejected(t *testing.T) {
	cfg, st := newEnvelopeConfig(t)
	enc, err := cfg.Encrypt("secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	// Provision a second active key for another tenant so id 2 exists with a
	// different DEK, then rewrite the blob's key id to 2. The header is AAD
	// and the DEK differs, so the open must fail.
	if _, _, err := cfg.dek.CurrentDEK(context.Background(), "other"); err != nil {
		t.Fatalf("provision second key: %v", err)
	}
	if _, err := st.DataKeyByID(context.Background(), 2); err != nil {
		t.Fatalf("expected key id 2 to exist: %v", err)
	}
	raw, _ := base64.StdEncoding.DecodeString(enc)
	raw[7] = 0x02 // key id 1 -> 2
	if _, err := cfg.Decrypt(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatalf("blob re-pointed to another tenant's key decrypted")
	}
}

func TestSoftwareKEKWrapUnwrap(t *testing.T) {
	kek, err := NewSoftwareKeyProvider(randKey(t))
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	dek := randKey(t)
	wrapped, kekID, err := kek.WrapDEK(context.Background(), dek)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	if kekID != kekIDSoftwareV1 {
		t.Fatalf("kekID = %q, want %q", kekID, kekIDSoftwareV1)
	}
	if bytes.Contains(wrapped, dek) {
		t.Fatalf("wrapped bytes contain the plaintext DEK")
	}
	got, err := kek.UnwrapDEK(context.Background(), wrapped, kekID)
	if err != nil {
		t.Fatalf("unwrap: %v", err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatalf("unwrap mismatch")
	}
	// Tampered wrap must fail.
	wrapped[len(wrapped)-1] ^= 0x01
	if _, err := kek.UnwrapDEK(context.Background(), wrapped, kekID); err == nil {
		t.Fatalf("unwrap of tampered wrap succeeded")
	}
}

func TestDEKManagerProvisionsOnceAndCaches(t *testing.T) {
	cfg, st := newEnvelopeConfig(t)
	ctx := context.Background()

	dek1, id1, err := cfg.dek.CurrentDEK(ctx, DefaultTenant)
	if err != nil {
		t.Fatalf("current: %v", err)
	}
	dek2, id2, err := cfg.dek.CurrentDEK(ctx, DefaultTenant)
	if err != nil {
		t.Fatalf("current again: %v", err)
	}
	if id1 != id2 || !bytes.Equal(dek1, dek2) {
		t.Fatalf("second CurrentDEK returned a different key")
	}
	if st.insert != 1 {
		t.Fatalf("provisioned %d times, want 1", st.insert)
	}
	byID, err := cfg.dek.DEKByID(ctx, id1)
	if err != nil {
		t.Fatalf("by id: %v", err)
	}
	if !bytes.Equal(byID, dek1) {
		t.Fatalf("DEKByID returned a different key")
	}
}

func TestEnsureDefaultIsIdempotent(t *testing.T) {
	cfg, st := newEnvelopeConfig(t)
	for i := 0; i < 3; i++ {
		if err := cfg.dek.EnsureDefault(context.Background()); err != nil {
			t.Fatalf("ensure %d: %v", i, err)
		}
	}
	if st.insert != 1 {
		t.Fatalf("EnsureDefault provisioned %d keys, want 1", st.insert)
	}
}
