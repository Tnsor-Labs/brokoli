package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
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

// What a script prints is in the run's log, and in its error if it fails. The
// items of a mapped node may run on a worker, which knows only the secrets
// that their order names.
func TestTheOutputOfAMappedItemIsLoggedAndMasked(t *testing.T) {
	const secret = "the-secret-from-the-environment"
	t.Setenv("BROKOLI_SECRET_TOKEN", secret)
	run := func(t *testing.T, end string, remote bool, change func(*extensions.InstanceWorkOrder)) (*models.Run, string, []string) {
		nodes := []models.Node{
			{ID: "items", Name: "Items", Type: models.NodeTypeSourceFile, Config: map[string]any{
				"path": writeCSV(t, t.TempDir(), "items.csv", "n\n1\n2\n")}},
			{ID: "in", Name: "In", Type: models.NodeTypeCode, Config: map[string]any{
				"language": "python", "expansion": map[string]any{"over": map[string]any{"n": "items"}},
				"script": "import sys\nprint('token ${secret.token}', file=sys.stderr)\nprint('two', file=sys.stderr)\n" + end}},
		}
		run, st := runSQLRecordPipeline(t, nodes, []models.Edge{{From: "items", To: "in"}}, func(e *Engine) {
			if remote {
				e.ArtifactStore = NewLocalDiskArtifactStore(t.TempDir())
				worker := NewEngine(e.store)
				worker.ArtifactStore = e.ArtifactStore
				e.InstanceJobQueue = &workerQueue{worker: worker, change: change}
			}
		})
		logs, err := st.GetLogs(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		var printed []string
		for _, l := range logs {
			if l.NodeID == "in" && strings.HasPrefix(l.Message, "python[") {
				printed = append(printed, l.Message)
			}
		}
		slices.Sort(printed)
		return run, everythingRecorded(t, st, run), printed
	}
	const token = ": token " + recordedSecretMask
	want := []string{"python[instance 0]" + token, "python[instance 0]: two", "python[instance 1]" + token, "python[instance 1]: two"}

	onBoth(t, func(t *testing.T, remote bool) {
		done, recorded, printed := run(t, "output_data = {'columns': ['n'], 'rows': rows}", remote, nil)
		if done.Status != models.RunStatusSuccess || !slices.Equal(printed, want) {
			t.Errorf("run %s (%s), printed %q, want %q", done.Status, done.Error, printed, want)
		}
		if strings.Contains(recorded, secret) {
			t.Errorf("the secret was recorded:\n%s", recorded)
		}

		failed, recorded, printed := run(t, "raise ValueError('no')", remote, nil)
		if failed.Status != models.RunStatusFailed || !strings.Contains(failed.Error, "token "+recordedSecretMask) {
			t.Errorf("run %s, and its error does not have the output: %s", failed.Status, failed.Error)
		}
		// The second item may not have begun when the first one fails.
		if len(printed) < 2 || !slices.Contains(printed, want[1]) && !slices.Contains(printed, want[3]) {
			t.Errorf("items that fail printed %q", printed)
		}
		if strings.Contains(recorded, secret) {
			t.Errorf("the secret was recorded:\n%s", recorded)
		}
	})

	// A server that is older than the worker names no secrets in its orders.
	older := func(wo *extensions.InstanceWorkOrder) { wo.Secrets, wo.LogAs = nil, "" }
	if done, recorded, _ := run(t, "output_data = {'columns': ['n'], 'rows': rows}", true, older); done.Status != models.RunStatusSuccess || strings.Contains(recorded, "token ") {
		t.Errorf("an order of an older server: run %s (%s), recorded:\n%s", done.Status, done.Error, recorded)
	}
}

// A worker is another process than the one that executes the run, so it has
// the secrets from the order alone. All lines are stored when it reports.
func TestAWorkerLogsWithTheSecretsOfTheOrder(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "runs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreatePipeline(&models.Pipeline{ID: "p", Name: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRun(&models.Run{ID: "a-run-of-another-process", PipelineID: "p", Status: models.RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	const secret = "the-secret-of-the-order"
	order := &extensions.InstanceWorkOrder{
		NodeType: "code", TimeoutSeconds: 60, Secrets: []string{secret}, LogAs: "python[instance 3]",
		Script: "import sys\nfor i in range(3000): print('" + secret + "', file=sys.stderr)\noutput_data = {'columns': [], 'rows': []}",
	}
	if _, err := ExecuteInstanceWorkOrderLogging(t.Context(), st, "a-run-of-another-process", "in", order, nil); err != nil {
		t.Fatal(err)
	}
	logs, err := st.GetLogs("a-run-of-another-process")
	if err != nil || len(logs) != 3000 {
		t.Fatalf("%d lines are stored, want 3000: %v", len(logs), err)
	}
	for _, l := range logs {
		if l.NodeID != "in" || l.Message != "python[instance 3]: "+recordedSecretMask {
			t.Fatalf("logged %+v", l)
		}
	}
}

// An order names the secrets that it carries, and must not bring a worker any
// that it does not.
func TestAnOrderNamesOnlyTheSecretsItCarries(t *testing.T) {
	r := &Runner{run: &models.Run{ID: common.NewID()}}
	defer r.holdSecrets()()
	const multiline, inRow, elsewhere = "a \"quoted\" key\nof <two> lines", "secret-in-the-row", "secret-of-another-node"
	order := &extensions.InstanceWorkOrder{
		NodeType: "code", Script: "key = " + multiline,
		ItemColumns: []string{"v"}, ItemRow: common.WireRow{"v": "x " + inRow},
	}
	if got, err := r.secretsIn(order); err != nil || got != nil {
		t.Errorf("a run without secrets: %q, %v", got, err)
	}
	for _, secret := range []string{multiline, inRow, elsewhere} {
		addRunSecret(r.secretsKey(), secret)
	}
	got, err := r.secretsIn(order)
	if err != nil || !slices.Equal(slices.Sorted(slices.Values(got)), []string{multiline, inRow}) {
		t.Errorf("the order names %q, %v", got, err)
	}

	order.Secrets = got
	failed := errors.New("Get https://host/?key=" + url.QueryEscape(multiline) + ": refused")
	if masked := orderSecrets(order).maskError(failed).Error(); masked != "Get https://host/?key="+recordedSecretMask+": refused" {
		t.Errorf("an error with an escaped secret: %s", masked)
	}
	if plain := errors.New("refused"); orderSecrets(order).maskError(plain) != plain {
		t.Error("an error without a secret was changed")
	}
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
