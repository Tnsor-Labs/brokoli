package engine

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// Which pipeline a call or a wait finds, by id and by pipeline_id: a call in
// its own workspace, a wait in its organization, and nothing beyond.
func TestCallAndWaitFindPipelines(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC()
	nodes := []models.Node{{ID: "in", Name: "In", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": writeCSV(t, t.TempDir(), "in.csv", "n\n1\n")}}}
	add := func(id, name, org, ws string) *models.Pipeline {
		p := &models.Pipeline{ID: id, PipelineID: name, Name: id, OrgID: org, WorkspaceID: ws, Enabled: true, Nodes: nodes, CreatedAt: now, UpdatedAt: now}
		if err := st.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	caller := add("caller", "caller", "acme", "sales")
	add("own", "daily", "acme", "sales")
	add("next-door", "daily", "acme", "ops") // the same pipeline_id in another workspace
	add("only-ops", "stock", "acme", "ops")
	add("a1", "twice", "acme", "ops")
	add("a2", "twice", "acme", "hr")
	add("foreign", "daily", "other", "sales")
	add("foreign-only", "secret", "other", "sales")
	add("old", "", "", "") // of the default organization

	eng := drainEngineOnCleanup(t, NewEngine(st))
	refused := map[string]bool{"pipeline not found": true, "use its id": true}
	const missing = "pipeline not found"
	for _, c := range []struct{ ref, call, wait string }{
		{"own", "own", "own"},
		{"daily", "own", "own"},
		{"next-door", missing, "next-door"},
		{"stock", missing, "only-ops"},
		{"twice", "use its id", "use its id"},
		{"foreign", missing, missing},
		{"secret", missing, missing},
		{"nobody", missing, missing},
		{"old", missing, missing},
	} {
		check := func(node, found string, err error, want string) {
			t.Helper()
			ok := err == nil && found == want
			if refused[want] {
				ok = err != nil && strings.Contains(err.Error(), want)
			}
			if !ok {
				t.Errorf("%s %s: found %q, %v; want %s", node, c.ref, found, err, want)
			}
		}
		id := ""
		waited, err := waitedPipeline(st, &models.Run{PipelineID: caller.ID, OrgID: "acme"}, c.ref)
		if err == nil {
			id = waited.ID
		}
		check("wait", id, err, c.wait)

		id = ""
		runID, err := eng.StartChildRun(ChildRunRequest{PipelineID: c.ref, Caller: caller})
		if err == nil {
			run, err := st.GetRun(runID)
			if err != nil {
				t.Fatal(err)
			}
			id = run.PipelineID
		}
		check("call", id, err, c.call)
	}

	// Without organizations, one is "" and the other "default".
	single := add("single", "single", "default", "default")
	if _, err := waitedPipeline(st, &models.Run{PipelineID: "old"}, single.ID); err != nil {
		t.Errorf("a wait in a single-tenant install: %v", err)
	}
}
