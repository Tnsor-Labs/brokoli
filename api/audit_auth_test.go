package api

import (
	"database/sql"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

type captureAuditLogger struct{ entries []extensions.AuditEntry }

func (c *captureAuditLogger) Log(e extensions.AuditEntry) error {
	c.entries = append(c.entries, e)
	return nil
}
func (c *captureAuditLogger) Query(extensions.AuditFilter) ([]extensions.AuditEntry, error) {
	return nil, nil
}

func installCaptureLogger(t *testing.T) *captureAuditLogger {
	t.Helper()
	cap := &captureAuditLogger{}
	old := auditLogger
	auditLogger = cap
	t.Cleanup(func() { auditLogger = old })
	return cap
}

// TestAuditAuthEventEmits locks the auth-event contract: action, resource,
// the attempted username, IP, and the success flag are all recorded.
func TestAuditAuthEventEmits(t *testing.T) {
	cap := installCaptureLogger(t)
	AuditAuthEvent("alice", "1.2.3.4", "auth.login", false, nil)
	if len(cap.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(cap.entries))
	}
	e := cap.entries[0]
	if e.Action != "auth.login" || e.Resource != "auth" || e.Username != "alice" || e.ResourceID != "alice" || e.IP != "1.2.3.4" {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if s, _ := e.After["success"].(bool); s {
		t.Errorf("success = true, want false for a failed login")
	}
}

// TestAuditAuthEventNoLoggerIsNoop: with no logger installed the call is a
// no-op and must not panic (audit logging is optional in core).
func TestAuditAuthEventNoLoggerIsNoop(t *testing.T) {
	old := auditLogger
	auditLogger = nil
	t.Cleanup(func() { auditLogger = old })
	AuditAuthEvent("x", "y", "auth.login", true, nil) // must not panic
}

// TestAuditAuthEventMergesExtra: the optional extra map (e.g. the
// account_locked reason recorded on the lockout branch) is carried through
// into the entry alongside the success flag.
func TestAuditAuthEventMergesExtra(t *testing.T) {
	cap := installCaptureLogger(t)
	AuditAuthEvent("mallory", "8.8.8.8", "auth.login", false, map[string]interface{}{"reason": "account_locked"})
	if len(cap.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(cap.entries))
	}
	after := cap.entries[0].After
	if r, _ := after["reason"].(string); r != "account_locked" {
		t.Errorf("reason = %v, want account_locked", after["reason"])
	}
	if s, _ := after["success"].(bool); s {
		t.Error("success = true, want false alongside the reason")
	}
}

// TestRecordLoginAttemptAuditsBothOutcomes drives the real choke point and
// confirms both a failed and a successful login are audited, and that the
// audit does not depend on a lockout backend being wired (no
// UseLoginAttemptStore call here).
func TestRecordLoginAttemptAuditsBothOutcomes(t *testing.T) {
	cap := installCaptureLogger(t)
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	us, err := NewUserStore(db)
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}

	us.RecordLoginAttempt("bob", "5.6.7.8", false)
	us.RecordLoginAttempt("bob", "5.6.7.8", true)

	if len(cap.entries) != 2 {
		t.Fatalf("entries = %d, want 2 (one audit per attempt, lockout backend or not)", len(cap.entries))
	}
	for i, e := range cap.entries {
		if e.Action != "auth.login" || e.Resource != "auth" || e.Username != "bob" || e.IP != "5.6.7.8" {
			t.Errorf("entry %d unexpected: %+v", i, e)
		}
	}
	if s, _ := cap.entries[0].After["success"].(bool); s {
		t.Error("first attempt should audit success=false")
	}
	if s, _ := cap.entries[1].After["success"].(bool); !s {
		t.Error("second attempt should audit success=true")
	}
}

// TestAuditLogLogoutCapturesIP: the logout path records the event with the
// client IP even when there are no authenticated claims on the request.
func TestAuditLogLogoutCapturesIP(t *testing.T) {
	cap := installCaptureLogger(t)
	r := httptest.NewRequest("POST", "/api/auth/logout", nil)
	r.RemoteAddr = "9.9.9.9:1234"
	AuditLog(r, "auth.logout", "auth", "", nil, nil)
	if len(cap.entries) != 1 || cap.entries[0].Action != "auth.logout" {
		t.Fatalf("got %+v", cap.entries)
	}
	if cap.entries[0].IP == "" {
		t.Error("logout audit entry has no IP")
	}
}
