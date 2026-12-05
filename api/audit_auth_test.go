package api

import (
	"net/http/httptest"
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

// TestAuditAuthEventEmits locks H5's auth-event contract: action, resource,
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
