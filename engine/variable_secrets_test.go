package engine

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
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
			written := captureServerOutput(t)
			run, st := runSQLRecordPipeline(t, nodes, edges, withVars)
			if run.Status != tc.want {
				t.Fatalf("run status = %s (%s), want %s", run.Status, run.Error, tc.want)
			}
			recorded := everythingRecorded(t, st, run) + written()
			for _, secret := range []string{fromEnv, fromVar} {
				for line := range strings.Lines(recorded) {
					if i := strings.Index(line, secret); i >= 0 {
						t.Errorf("recorded: %.60s ... %s", line, line[max(0, i-60):i+len(secret)])
					}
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

// serverLog keeps what a logger writes, also while others read it.
type serverLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *serverLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// captureServerOutput returns what gives the lines of the server's own log and
// the spans for the trace collector that were written since.
func captureServerOutput(t *testing.T) func() string {
	t.Helper()
	lines := &serverLog{}
	oldLogger := common.SLog()
	common.SetStructuredLogger(slog.New(slog.NewTextHandler(lines, nil)))
	t.Cleanup(func() { common.SetStructuredLogger(oldLogger) })
	spans := tracetest.NewSpanRecorder()
	oldTracer := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	t.Cleanup(func() { otel.SetTracerProvider(oldTracer) })
	return func() string {
		written := lines.String()
		if len(spans.Ended()) == 0 || written == "" {
			t.Error("the run wrote no spans or no lines, so nothing is checked")
		}
		for _, span := range spans.Ended() {
			written += fmt.Sprintln(span.Status().Description, span.Attributes(), span.Events())
		}
		return written
	}
}

// everythingRecorded is every text of a run in the store: its error, those of
// its nodes, items and attempts, its log and its events.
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
	items, err := st.(store.ExpansionInstanceStore).ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		fmt.Fprintln(&b, item.Error)
	}
	attempts, err := st.(store.ExecutionAttemptStore).ListExecutionAttemptsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range attempts {
		fmt.Fprintln(&b, attempt.Error)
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
