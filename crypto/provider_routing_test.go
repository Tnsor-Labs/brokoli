package crypto

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"testing"
)

// altKEK is a second KeyProvider with its own scheme ("alt"), to exercise
// unwrap routing by kekID across providers.
type altKEK struct{ key []byte }

func (altKEK) Name() string { return "alt" }

func (a altKEK) WrapDEK(_ context.Context, dek []byte) ([]byte, string, error) {
	gcm, err := newGCM(a.key)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, "", err
	}
	return gcm.Seal(nonce, nonce, dek, []byte("alt-aad")), "alt:v1", nil
}

func (a altKEK) UnwrapDEK(_ context.Context, wrapped []byte, _ string) ([]byte, error) {
	gcm, err := newGCM(a.key)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	return gcm.Open(nil, wrapped[:ns], wrapped[ns:], []byte("alt-aad"))
}

func TestDEKManagerRoutesUnwrapByKEKID(t *testing.T) {
	ctx := context.Background()
	st := newFakeDKStore()
	sw, err := NewSoftwareKeyProvider(randKey(t))
	if err != nil {
		t.Fatalf("software provider: %v", err)
	}
	alt := altKEK{key: randKey(t)}

	// Active provider is software; alt is registered only for unwrap.
	mgr := NewDEKManager(st, sw)
	mgr.AddUnwrapProvider(alt)

	// Insert a data key wrapped by alt (as if a previous KEK had sealed it).
	dek := randKey(t)
	wrapped, kekID, err := alt.WrapDEK(ctx, dek)
	if err != nil {
		t.Fatalf("alt wrap: %v", err)
	}
	id, err := st.InsertDataKey(ctx, DataKey{Tenant: "t", WrappedDEK: wrapped, KEKID: kekID, State: DataKeyActive})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	// DEKByID must route to the alt provider and recover the DEK.
	got, err := mgr.DEKByID(ctx, id)
	if err != nil {
		t.Fatalf("DEKByID: %v", err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatalf("routed unwrap returned a different DEK")
	}

	// A new DEK is wrapped under the active (software) provider.
	_, newID, err := mgr.CurrentDEK(ctx, "other")
	if err != nil {
		t.Fatalf("current: %v", err)
	}
	row, _ := st.DataKeyByID(ctx, newID)
	if row.KEKID != kekIDSoftwareV1 {
		t.Fatalf("new DEK kekID = %q, want %q", row.KEKID, kekIDSoftwareV1)
	}

	// A row naming an unregistered scheme fails to unwrap, loudly.
	badID, err := st.InsertDataKey(ctx, DataKey{Tenant: "z", WrappedDEK: []byte("x"), KEKID: "vault:v9", State: DataKeyActive})
	if err != nil {
		t.Fatalf("insert bad: %v", err)
	}
	if _, err := mgr.DEKByID(ctx, badID); err == nil {
		t.Fatalf("expected an error unwrapping a key with no registered provider")
	}
}
