package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
)

// authzCapture is a minimal in-memory audit logger for these tests. It is
// named distinctly so it does not collide with helpers in sibling test files.
type authzCapture struct{ entries []extensions.AuditEntry }

func (c *authzCapture) Log(e extensions.AuditEntry) error {
	c.entries = append(c.entries, e)
	return nil
}
func (c *authzCapture) Query(extensions.AuditFilter) ([]extensions.AuditEntry, error) {
	return nil, nil
}

func installAuthzCapture(t *testing.T) *authzCapture {
	t.Helper()
	c := &authzCapture{}
	old := auditLogger
	auditLogger = c
	t.Cleanup(func() { auditLogger = old })
	return c
}

// withAuthActor stamps authenticated claims (with a subject) onto a request,
// the state every authorization choke point sees once auth middleware has run.
func withAuthActor(r *http.Request, sub, username string) *http.Request {
	claims := &jwt.MapClaims{"sub": sub, "username": username}
	return r.WithContext(context.WithValue(r.Context(), "claims", claims))
}

// TestAuditAuthzDenialRequiresActor is the core of the denial-audit policy:
// an authenticated actor's denial is recorded; an anonymous request's is not
// (that is login noise, and recording it would let an unauthenticated scanner
// flood the append-only audit log).
func TestAuditAuthzDenialRequiresActor(t *testing.T) {
	cap := installAuthzCapture(t)

	anon := httptest.NewRequest("GET", "/api/pipelines/p1", nil)
	AuditAuthzDenial(anon, "authz.permission_denied", "permission", "pipelines.edit", nil)
	if len(cap.entries) != 0 {
		t.Fatalf("anonymous denial was audited (%d entries); it must be skipped", len(cap.entries))
	}

	auth := withAuthActor(httptest.NewRequest("GET", "/api/pipelines/p1", nil), "u1", "bob")
	AuditAuthzDenial(auth, "authz.permission_denied", "permission", "pipelines.edit", map[string]interface{}{"reason": "insufficient_permissions"})
	if len(cap.entries) != 1 {
		t.Fatalf("authenticated denial not audited (%d entries); want 1", len(cap.entries))
	}
	e := cap.entries[0]
	if e.Action != "authz.permission_denied" || e.Resource != "permission" || e.ResourceID != "pipelines.edit" || e.Username != "bob" {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if reason, _ := e.After["reason"].(string); reason != "insufficient_permissions" {
		t.Errorf("reason = %v, want insufficient_permissions", e.After["reason"])
	}
}

// TestDenyOrgAccessAuditsAuthenticatedActor: the central cross-tenant denial
// helper records the reach of a signed-in actor and still returns the
// undifferentiated 404 that hides the target's existence.
func TestDenyOrgAccessAuditsAuthenticatedActor(t *testing.T) {
	cap := installAuthzCapture(t)
	r := withAuthActor(httptest.NewRequest("GET", "/api/pipelines/other-tenant", nil), "u1", "alice")
	r.RemoteAddr = "3.3.3.3:9"
	w := httptest.NewRecorder()

	DenyOrgAccess(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (existence must not leak)", w.Code)
	}
	if len(cap.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(cap.entries))
	}
	if cap.entries[0].Action != "authz.cross_tenant_denied" || cap.entries[0].Username != "alice" {
		t.Fatalf("unexpected entry: %+v", cap.entries[0])
	}
}

// TestDenyOrgAccessSkipsAnonymous: an anonymous cross-tenant 404 is not
// audited, but the client still gets the 404.
func TestDenyOrgAccessSkipsAnonymous(t *testing.T) {
	cap := installAuthzCapture(t)
	r := httptest.NewRequest("GET", "/api/pipelines/x", nil)
	w := httptest.NewRecorder()

	DenyOrgAccess(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if len(cap.entries) != 0 {
		t.Fatalf("anonymous cross-tenant denial was audited (%d); it must be skipped", len(cap.entries))
	}
}

// TestRequirePermissionAuditsDenial drives the RBAC middleware: an
// authenticated actor whose resolved permission set does not include the
// required permission is denied 403 and the denial is audited. An empty,
// non-nil resolved set grants nothing without consulting the store.
func TestRequirePermissionAuditsDenial(t *testing.T) {
	cap := installAuthzCapture(t)
	pc := NewPermissionChecker(nil)
	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true })

	r := withAuthActor(httptest.NewRequest("POST", "/api/pipelines", nil), "u1", "bob")
	r = r.WithContext(context.WithValue(r.Context(), requestPermissionsKey{}, []models.Permission{}))
	r.RemoteAddr = "4.4.4.4:1"
	w := httptest.NewRecorder()

	pc.RequirePermission(models.PermPipelinesEdit)(next).ServeHTTP(w, r)

	if reached {
		t.Fatal("handler was reached; the middleware should have denied the request")
	}
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", w.Code, w.Body.String())
	}
	if len(cap.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(cap.entries))
	}
	e := cap.entries[0]
	if e.Action != "authz.permission_denied" || e.ResourceID != string(models.PermPipelinesEdit) {
		t.Fatalf("unexpected entry: %+v", e)
	}
}

// A read of another organization's pipeline is audited with the pipeline's
// id; a missing one is an ordinary 404, not a denial. The caller is
// answered the same for both.
func TestPipelineDenialIsAuditedOnlyForAnotherTenants(t *testing.T) {
	entries := installAuthzCapture(t)
	s := newOrgCheckStore(t)
	if err := s.CreatePipeline(&models.Pipeline{ID: "foreign", PipelineID: "foreign", Name: "foreign", OrgID: "org-other",
		Nodes: []models.Node{}, Edges: []models.Edge{}}); err != nil {
		t.Fatal(err)
	}
	answers := map[string]string{}
	for _, id := range []string{"does-not-exist", "foreign"} {
		rec := httptest.NewRecorder()
		if _, ok := pipelineToRead(rec, orgRequest(http.MethodGet, "/api/pipelines/"+id, "org-mine"), s, id); ok {
			t.Fatalf("%s was readable", id)
		}
		answers[id] = rec.Result().Status + rec.Body.String()
	}
	if answers["foreign"] != answers["does-not-exist"] {
		t.Errorf("foreign answered %q, missing answered %q", answers["foreign"], answers["does-not-exist"])
	}
	if len(entries.entries) != 1 || entries.entries[0].ResourceID != "foreign" || entries.entries[0].Action != "authz.cross_tenant_denied" {
		t.Errorf("audited %+v, want one denial, for the foreign pipeline", entries.entries)
	}
}
