package engine

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// A secret that a ${...} reference puts into a node is kept out of what the
// run records, whichever kind of reference and wherever the node is.
func TestReferencedSecretsAreNotRecorded(t *testing.T) {
	const fromEnv, fromVar = "the-secret-from-the-environment", "an-encrypted-variable-value"
	t.Setenv("BROKOLI_SECRET_TOKEN", fromEnv)
	withVars := func(e *Engine) { e.VarStore = fakeVarStore{} }
	query := map[string]any{
		"uri":   sqlRecordSourceDB(t, 3),
		"query": "SELECT id FROM t WHERE name IN ('${secret.token}', '${var.secret_one}', '${var.plain_one}')",
	}
	missing := map[string]any{"path": filepath.Join(t.TempDir(), "${secret.token}", "${var.secret_one}.csv")}

	reads := models.Node{ID: "in", Name: "In", Type: models.NodeTypeSourceDB, Config: query}
	fails := models.Node{ID: "in", Name: "In", Type: models.NodeTypeSourceFile, Config: missing}
	for name, tc := range map[string]struct {
		node    models.Node
		inGroup bool
		want    models.RunStatus
	}{
		"a statement":            {node: reads, want: models.RunStatusSuccess},
		"an error":               {node: fails, want: models.RunStatusFailed},
		"a statement in a group": {node: reads, inGroup: true, want: models.RunStatusSuccess},
		"an error in a group":    {node: fails, inGroup: true, want: models.RunStatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			nodes, edges := []models.Node{tc.node}, []models.Edge(nil)
			if tc.inGroup {
				p := groupPipeline(t, "g", writeCSV(t, t.TempDir(), "items.csv", "path,n\na,1\n"), "", models.CollectNone)
				nodes, edges = p.Nodes, p.Edges
				nodes[1].Nodes, nodes[1].Edges = []models.Node{tc.node}, nil
			}
			run, st := runSQLRecordPipeline(t, nodes, edges, withVars)
			if run.Status != tc.want {
				t.Fatalf("run status = %s (%s), want %s", run.Status, run.Error, tc.want)
			}
			recorded := everythingRecorded(t, st, run)
			for _, secret := range []string{fromEnv, fromVar} {
				if i := strings.Index(recorded, secret); i >= 0 {
					t.Errorf("recorded: ...%s", recorded[max(0, i-160):i+len(secret)])
				}
			}
			if !strings.Contains(recorded, recordedSecretMask) {
				t.Errorf("nothing was masked, so the reference may not have been used: %s", recorded)
			}
			if tc.want == models.RunStatusSuccess && !strings.Contains(recorded, "a-plain-variable-value") {
				t.Error("a plain variable was masked")
			}
		})
	}
}

// everythingRecorded is every text of a run that a person who can view it
// can read: its error, its nodes' errors, its log and its events.
func everythingRecorded(t *testing.T, st store.Store, run *models.Run) string {
	t.Helper()
	var b strings.Builder
	fmt.Fprintln(&b, run.Error)
	nodeRuns, err := st.ListNodeRunsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, nr := range nodeRuns {
		fmt.Fprintln(&b, nr.Error)
	}
	logs, err := st.GetLogs(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range logs {
		fmt.Fprintln(&b, l.Message)
	}
	events, err := st.ListEventsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(&b).Encode(events); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestAnUnreadableSecretVariableStopsTheNode(t *testing.T) {
	node := func(path string) []models.Node {
		return []models.Node{{ID: "in", Name: "In", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": path}}}
	}
	withVars := func(e *Engine) { e.VarStore = fakeVarStore{} }
	run, _ := runSQLRecordPipeline(t, node("/data${var.sealed}/in.csv"), nil, withVars)
	if want := `node In: variable "sealed" is a secret that cannot be decrypted: the key that sealed it is gone`; !strings.Contains(run.Error, want) {
		t.Errorf("run error = %q, want %q", run.Error, want)
	}
	// One that does not exist is empty, as documented.
	good := writeCSV(t, t.TempDir(), "in.csv", "n\n1\n")
	if run, _ := runSQLRecordPipeline(t, node(good+"${var.nobody_made_it}"), nil, withVars); run.Status != models.RunStatusSuccess {
		t.Errorf("a missing variable: %s, %s", run.Status, run.Error)
	}
}
