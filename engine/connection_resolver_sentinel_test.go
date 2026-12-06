package engine

import (
	"errors"
	"fmt"
	"testing"
)

// credentialError must carry ErrCredentialResolution for errors.Is (so a
// caller can tell "found but could not decrypt" from "not found"), while
// leaving its readable message unchanged.
func TestCredentialErrorCarriesSentinel(t *testing.T) {
	underlying := fmt.Errorf("decrypt failed: cipher: message authentication failed")
	err := credentialError("sync-dest", "password", "encrypted://abc", underlying)

	if !errors.Is(err, ErrCredentialResolution) {
		t.Fatalf("credentialError does not match ErrCredentialResolution: %v", err)
	}
	if !errors.Is(err, underlying) {
		t.Errorf("credentialError dropped its wrapped cause")
	}
	if got, want := err.Error(), `connection "sync-dest": password: could not resolve its stored encrypted value: decrypt failed: cipher: message authentication failed`; got != want {
		t.Errorf("message changed:\n got %q\nwant %q", got, want)
	}

	// A plain not-found must NOT look like a credential-resolution failure.
	notFound := fmt.Errorf("conn_id %q not found in this pipeline's workspace", "sync-dest")
	if errors.Is(notFound, ErrCredentialResolution) {
		t.Errorf("a not-found error wrongly matched ErrCredentialResolution")
	}
}
