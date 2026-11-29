package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/crypto"
)

func openDataKeyStore(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "dk.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDataKeyStoreRoundTrip(t *testing.T) {
	s := openDataKeyStore(t)
	ctx := context.Background()

	if _, ok, err := s.ActiveDataKey(ctx, crypto.DefaultTenant); err != nil || ok {
		t.Fatalf("ActiveDataKey on empty store: ok=%v err=%v, want ok=false", ok, err)
	}

	in := crypto.DataKey{
		Tenant:     crypto.DefaultTenant,
		WrappedDEK: []byte{0x01, 0x02, 0x03, 0x04},
		KEKID:      "software:v1",
		State:      crypto.DataKeyActive,
	}
	id, err := s.InsertDataKey(ctx, in)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if id != 1 {
		t.Fatalf("first id = %d, want 1", id)
	}

	dk, ok, err := s.ActiveDataKey(ctx, crypto.DefaultTenant)
	if err != nil || !ok {
		t.Fatalf("ActiveDataKey: ok=%v err=%v", ok, err)
	}
	if dk.ID != id || dk.KEKID != in.KEKID || dk.State != crypto.DataKeyActive || string(dk.WrappedDEK) != string(in.WrappedDEK) {
		t.Fatalf("active key mismatch: %+v", dk)
	}

	byID, err := s.DataKeyByID(ctx, id)
	if err != nil {
		t.Fatalf("by id: %v", err)
	}
	if byID.ID != id {
		t.Fatalf("by id returned %d", byID.ID)
	}

	if _, err := s.DataKeyByID(ctx, 999); err == nil {
		t.Fatalf("DataKeyByID for a missing id should error")
	}
}

func TestDataKeyStoreOneActivePerTenant(t *testing.T) {
	s := openDataKeyStore(t)
	ctx := context.Background()

	mk := func(state string) crypto.DataKey {
		return crypto.DataKey{Tenant: crypto.DefaultTenant, WrappedDEK: []byte{9}, KEKID: "software:v1", State: state}
	}
	if _, err := s.InsertDataKey(ctx, mk(crypto.DataKeyActive)); err != nil {
		t.Fatalf("first active insert: %v", err)
	}
	// A second active key for the same tenant must violate the partial index.
	if _, err := s.InsertDataKey(ctx, mk(crypto.DataKeyActive)); err == nil {
		t.Fatalf("second active key for the tenant was allowed")
	}
	// A retiring key for the same tenant is fine (not active).
	if _, err := s.InsertDataKey(ctx, mk(crypto.DataKeyRetiring)); err != nil {
		t.Fatalf("retiring insert rejected: %v", err)
	}
}

// TestEnvelopeEndToEndWithSQLiteStore drives the whole Stage 1 path against a
// real SQLite store: the migration created data_keys, the store satisfies
// crypto.DataKeyStore, and a Config in envelope mode round-trips a value.
func TestEnvelopeEndToEndWithSQLiteStore(t *testing.T) {
	s := openDataKeyStore(t)
	ctx := context.Background()

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	kek, err := crypto.NewSoftwareKeyProvider(key)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	mgr := crypto.NewDEKManager(s, kek)
	if err := mgr.EnsureDefault(ctx); err != nil {
		t.Fatalf("ensure default: %v", err)
	}
	cfg := &crypto.Config{Key: key}
	cfg.UseDEKManager(mgr)

	enc, err := cfg.Encrypt("top-secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	got, err := cfg.Decrypt(enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if got != "top-secret" {
		t.Fatalf("round trip: got %q", got)
	}
	if _, ok, _ := s.ActiveDataKey(ctx, crypto.DefaultTenant); !ok {
		t.Fatalf("no active data key persisted")
	}
}

func TestDataKeyListAndRewrap(t *testing.T) {
	s := openDataKeyStore(t)
	ctx := context.Background()

	for _, tn := range []string{"t1", "t2"} {
		if _, err := s.InsertDataKey(ctx, crypto.DataKey{
			Tenant: tn, WrappedDEK: []byte("old-wrap-" + tn), KEKID: "software:v1", State: crypto.DataKeyActive,
		}); err != nil {
			t.Fatalf("insert %s: %v", tn, err)
		}
	}

	keys, err := s.ListDataKeys(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("ListDataKeys returned %d, want 2", len(keys))
	}

	// Re-wrap one row and confirm only its wrapped bytes and kek id change.
	target := keys[0]
	if err := s.UpdateDataKeyWrapping(ctx, target.ID, []byte("new-wrap"), "infisical:key-9"); err != nil {
		t.Fatalf("update wrapping: %v", err)
	}
	got, err := s.DataKeyByID(ctx, target.ID)
	if err != nil {
		t.Fatalf("by id: %v", err)
	}
	if string(got.WrappedDEK) != "new-wrap" || got.KEKID != "infisical:key-9" {
		t.Fatalf("rewrap not applied: %+v", got)
	}
	if got.Tenant != target.Tenant || got.State != target.State {
		t.Fatalf("rewrap changed tenant/state: %+v", got)
	}
	// The other row is untouched.
	other, _ := s.DataKeyByID(ctx, keys[1].ID)
	if other.KEKID != "software:v1" {
		t.Fatalf("other row changed: %+v", other)
	}
}
