package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestConnectionTestAuditsCredentialAccess: testing a stored connection
// decrypts and uses its credential, so the access must be audited. The audit
// is recorded before the connection attempt, so it fires even when the test
// itself fails to connect (here, a dead host).
func TestConnectionTestAuditsCredentialAccess(t *testing.T) {
	h, _ := connRoundTripEnv(t)
	r := routeConn(h)
	r.Post("/api/connections/{connId}/test", h.Test)

	// A stored connection with an inline password that will be encrypted at
	// rest, then decrypted by the test. The host is unreachable so the test
	// fails fast; the credential access is audited regardless.
	create := map[string]interface{}{
		"conn_id": "acct-pg", "type": "postgres",
		"host": "127.0.0.1", "port": 1, "schema": "postgres",
		"login": "svc", "password": "s3cr3t-stored-pw",
	}
	if w := doJSON(t, r, "POST", "/api/connections", create); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("create connection: %d %s", w.Code, w.Body.String())
	}

	// Install the capture logger only now, so the create's own audit entry is
	// not counted — we assert on the test's access entry alone.
	cap := installCaptureLogger(t)

	w := doJSON(t, r, "POST", "/api/connections/acct-pg/test", nil)
	// The test is expected to fail to connect; what matters is the audit.
	var out map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)

	var accessed *struct{ action, resourceID string }
	for _, e := range cap.entries {
		if e.Action == "secret.connection_accessed" {
			accessed = &struct{ action, resourceID string }{e.Action, e.ResourceID}
		}
		// The stored secret value must never appear in an audit entry.
		if blob, _ := json.Marshal(e); containsSub(string(blob), "s3cr3t-stored-pw") {
			t.Fatalf("audit entry leaked the stored password: %s", string(blob))
		}
	}
	if accessed == nil {
		t.Fatalf("testing a stored connection did not audit secret.connection_accessed; entries=%+v", cap.entries)
	}
	if accessed.resourceID != "acct-pg" {
		t.Errorf("audited resourceID = %q, want the connection id acct-pg", accessed.resourceID)
	}
}

func containsSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
