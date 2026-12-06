package engine

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

type captureResolverAudit struct{ entries []extensions.AuditEntry }

func (c *captureResolverAudit) Log(e extensions.AuditEntry) error {
	c.entries = append(c.entries, e)
	return nil
}
func (c *captureResolverAudit) Query(extensions.AuditFilter) ([]extensions.AuditEntry, error) {
	return nil, nil
}

// TestResolveConnectionScoped_AuditsRunCredentialResolution: resolving a
// connection during a run (scope carries the run id) records who resolved
// which connection, for which run and org, taken from the run record. The
// interactive path (no run id) must not audit here, since that is recorded at
// its API handler instead.
func TestResolveConnectionScoped_AuditsRunCredentialResolution(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "res.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now()
	if err := st.CreatePipeline(&models.Pipeline{ID: "p1", Name: "p1", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	if err := st.CreateRun(&models.Run{
		ID: "run-1", PipelineID: "p1", OrgID: "org-7",
		Status: models.RunStatusRunning, StartedAt: &now,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	// Attribution lives in its own table, written at run creation.
	if err := st.SetRunAttribution("run-1", &models.RunAttribution{Kind: models.RunTriggerKindUser, UserID: "u-9", UserName: "dana"}); err != nil {
		t.Fatalf("SetRunAttribution: %v", err)
	}
	if err := st.CreateConnection(&models.Connection{
		ID: "c1", ConnID: "warehouse", Type: models.ConnTypePostgres,
		Host: "db.invalid", Port: 5432, Schema: "db", Login: "u",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	cr := NewConnectionResolver(st, secrets.NewDefaultChain(testKey(3)))
	cap := &captureResolverAudit{}
	cr.SetAuditLogger(cap)

	// Run path: the scope carries the run id.
	if _, err := cr.ResolveConnectionScoped("warehouse", secrets.Scope{RunID: "run-1", NodeID: "node-x"}); err != nil {
		t.Fatalf("ResolveConnectionScoped: %v", err)
	}
	if len(cap.entries) != 1 {
		t.Fatalf("entries = %d, want exactly 1 run-resolution audit", len(cap.entries))
	}
	e := cap.entries[0]
	if e.Action != "secret.connection_resolved" || e.Resource != "connection" || e.ResourceID != "warehouse" {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if e.UserID != "u-9" || e.Username != "dana" {
		t.Errorf("actor not taken from the run: user=%q name=%q", e.UserID, e.Username)
	}
	if e.Metadata == nil || e.Metadata["org_id"] != "org-7" {
		t.Errorf("org not taken from the run: metadata=%v", e.Metadata)
	}
	if e.After["run_id"] != "run-1" {
		t.Errorf("run_id not recorded in the entry: %v", e.After)
	}

	// Interactive path: no run id, so this resolver must not audit (that path
	// is recorded at its API handler).
	cap.entries = nil
	if err := cr.ResolveCredentials(&models.Connection{ConnID: "warehouse", Type: models.ConnTypePostgres}); err != nil {
		t.Fatalf("ResolveCredentials: %v", err)
	}
	if len(cap.entries) != 0 {
		t.Fatalf("run-less resolution must not audit here; got %d entries", len(cap.entries))
	}
}
