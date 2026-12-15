package store

import (
	"path/filepath"
	"testing"
)

func TestSQLiteConnectorState_RoundTrip(t *testing.T) {
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "cs.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer s.Close()

	// Nothing stored yet.
	if _, _, ok, err := s.GetConnectorState("p1", "n1", "greetings"); err != nil || ok {
		t.Fatalf("expected no state, got ok=%v err=%v", ok, err)
	}

	// Store, then read back state and config hash.
	if err := s.SetConnectorState("p1", "n1", "greetings", `{"last_id":3}`, "hashA"); err != nil {
		t.Fatalf("SetConnectorState: %v", err)
	}
	state, hash, ok, err := s.GetConnectorState("p1", "n1", "greetings")
	if err != nil || !ok {
		t.Fatalf("expected state, got ok=%v err=%v", ok, err)
	}
	if state != `{"last_id":3}` || hash != "hashA" {
		t.Errorf("round-trip mismatch: state=%q hash=%q", state, hash)
	}

	// Upsert replaces both value and hash.
	if err := s.SetConnectorState("p1", "n1", "greetings", `{"last_id":9}`, "hashB"); err != nil {
		t.Fatalf("SetConnectorState (update): %v", err)
	}
	state, hash, _, _ = s.GetConnectorState("p1", "n1", "greetings")
	if state != `{"last_id":9}` || hash != "hashB" {
		t.Errorf("upsert mismatch: state=%q hash=%q", state, hash)
	}

	// Keyed by stream: a different stream is a different row.
	if _, _, ok, _ := s.GetConnectorState("p1", "n1", "other"); ok {
		t.Errorf("state for a different stream should not exist")
	}

	// Delete forgets it; deleting again is not an error.
	if err := s.DeleteConnectorState("p1", "n1", "greetings"); err != nil {
		t.Fatalf("DeleteConnectorState: %v", err)
	}
	if _, _, ok, _ := s.GetConnectorState("p1", "n1", "greetings"); ok {
		t.Errorf("state should be gone after delete")
	}
	if err := s.DeleteConnectorState("p1", "n1", "greetings"); err != nil {
		t.Errorf("deleting a missing cursor should be a no-op, got %v", err)
	}
}
