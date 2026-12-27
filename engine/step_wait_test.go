package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// waitingStep is a plugin whose action starts a job, and waits until the file
// ready-<node> is there. It writes down every call.
type waitingStep struct {
	*sftpFixture
	mgr *plugins.Manager
}

const waitingStepScript = `#!/bin/sh
cd "$DIR" || exit 9
read -r header
rows=$(grep -c '"type":"record"')
echo "$1 $rows $header" >> calls
node=$(echo "$header" | sed 's/.*"node_id":"\([^"]*\)".*/\1/')
[ "$1" = stop ] && exit 0
case "$header" in
*'"waited"'*) [ -e "slow-$node" ] && exec sleep 30 ;;
esac
if [ -e "ready-$node" ]; then
  echo '{"type":"record","data":{"job":"done"}}'
else
  echo '{"type":"wait","seconds":'"$(cat seconds)"',"state":{"job":9007199254740993},"message":"job is running"}'
fi
`

func newWaitingStep(t *testing.T) *waitingStep {
	t.Helper()
	f := newSFTPFixture(t, false, nil)
	root := t.TempDir()
	home := filepath.Join(root, "acme")
	if err := plugins.WriteManifest(home, &plugins.Manifest{
		ProtocolVersion: plugins.ProtocolVersion, Name: "acme", Version: "1.0.0", Binary: "plugin.sh",
		NodeTypes: []plugins.NodeTypeDecl{{Type: "acme_job", Kind: plugins.KindAction}},
	}); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(waitingStepScript, "$DIR", f.dir, 1)
	if err := os.WriteFile(filepath.Join(home, "plugin.sh"), []byte(script), 0o700); err != nil { //nolint:gosec // the host runs it
		t.Fatal(err)
	}
	mgr, err := plugins.NewManager(root)
	if err != nil {
		t.Fatal(err)
	}
	w := &waitingStep{sftpFixture: f, mgr: mgr}
	w.eng.Executors = []extensions.NodeExecutor{mgr}
	w.write(t, "seconds", "0.05")
	return w
}

func (w *waitingStep) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

type stepCallSeen struct {
	command, rows, line string
	plugins.RunParams
}

// calls are the calls of the plugin so far, of one command if it is given.
func (w *waitingStep) calls(t *testing.T, command string) (calls []stepCallSeen) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(b)) {
		c := stepCallSeen{line: line}
		var header string
		c.command, header, _ = strings.Cut(line, " ")
		c.rows, header, _ = strings.Cut(header, " ")
		if err := json.Unmarshal([]byte(header), &c.RunParams); err != nil {
			t.Fatalf("%v in %s", err, line)
		}
		if command == "" || c.command == command {
			calls = append(calls, c)
		}
	}
	return calls
}

func (w *waitingStep) logs(t *testing.T, runID string) string {
	t.Helper()
	logs, err := w.st.GetLogs(runID)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, l := range logs {
		b.WriteString(l.Message + "\n")
	}
	return b.String()
}

// start runs the pipeline until it parks.
func (w *waitingStep) start(t *testing.T, p *models.Pipeline) *models.Run {
	t.Helper()
	run, logs := w.run(t, p)
	if run.Status != models.RunStatusWaiting {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	return run
}

// watch does what the server's watcher does until ok, or for twenty seconds.
func (w *waitingStep) watch(t *testing.T, eng *Engine, what string, ok func() bool) {
	t.Helper()
	sched := NewScheduler(eng, w.st, &fakeLeaderElector{leader: true})
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		sched.pollParkedWaits()
	}
}

func (w *waitingStep) finish(t *testing.T, eng *Engine, runID string) *models.Run {
	t.Helper()
	var run *models.Run
	w.watch(t, eng, "the run ends", func() bool {
		var err error
		if run, err = w.st.GetRun(runID); err != nil {
			t.Fatal(err)
		}
		return isTerminalRunStatus(run.Status)
	})
	eng.bg.Wait()
	return run
}

func jobNode(id string, config map[string]any) models.Node {
	if config == nil {
		config = map[string]any{}
	}
	return models.Node{ID: id, Name: id, Type: "acme_job", Config: config}
}

// orders is a source with three rows, and save writes what comes to out.csv.
func (w *waitingStep) orders(t *testing.T) models.Node {
	return models.Node{ID: "orders", Name: "Orders", Type: models.NodeTypeSourceFile,
		Config: map[string]any{"path": w.localFile(t, "in.csv", "id\n1\n2\n3\n"), "format": "csv"}}
}

func (w *waitingStep) save() models.Node {
	return models.Node{ID: "save", Name: "Save", Type: models.NodeTypeSinkFile,
		Config: map[string]any{"path": filepath.Join(w.dir, "out.csv"), "format": "csv"}}
}

// A step that waits holds no process and no place, and goes on in another
// server than the one it started in, with what it left and as the same attempt.
func TestAWaitingStepSurvivesARestart(t *testing.T) {
	w := newWaitingStep(t)
	w.write(t, "seconds", "0.4")
	hooks := newHookRecorder(t)
	p := actionPipeline("restart", w.orders(t), jobNode("job", map[string]any{"timeout": 3600.0}), w.save())
	p.Hooks = hooks.hooks()
	run := w.start(t, p)

	w.eng.bg.Wait() // the run is recorded as waiting a moment before it ends here
	if n := w.eng.slots.InUse(); n != 0 {
		t.Errorf("%d places are taken while the step waits", n)
	}
	parked, err := w.st.GetParkedWait(run.ID)
	if err != nil || parked == nil {
		t.Fatalf("parked %v, %v", parked, err)
	}
	waits, err := RunWaits(parked)
	if err != nil || len(waits) != 1 {
		t.Fatalf("waits %v, %v", waits, err)
	}
	if got := waits[0]; got.NodeID != "job" || got.Message != "job is running" || got.Condition != waitsForTime ||
		got.NextLookAt == nil || time.Until(*got.NextLookAt) > time.Second ||
		time.Until(got.GivesUpAt) < 59*time.Minute || time.Until(got.GivesUpAt) > time.Hour {
		t.Errorf("the run says it waits for %+v", got)
	}

	if err := w.eng.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	second := drainEngineOnCleanup(t, NewEngine(w.st))
	second.Executors = []extensions.NodeExecutor{w.mgr}
	if _, err := second.RecoverNonTerminalRuns(); err != nil {
		t.Fatal(err)
	}
	w.watch(t, second, "three looks", func() bool { return len(w.calls(t, "run")) >= 4 })
	w.write(t, "ready-job", "")
	if run = w.finish(t, second, run.ID); run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s\n%s", run.Status, run.Error, w.logs(t, run.ID))
	}
	waitFor(t, "the woken run to give its place back", func() bool { return second.slots.InUse() == 0 })
	if b, err := os.ReadFile(filepath.Join(w.dir, "out.csv")); err != nil || string(b) != "job\ndone\n" {
		t.Errorf("wrote %q, %v", b, err)
	}

	calls := w.calls(t, "")
	first := calls[0]
	if first.rows != "3" || first.Waited != nil || !first.Run.CanWait {
		t.Errorf("the first call was %s", first.line)
	}
	for _, c := range calls[1:] {
		if c.command != "run" || c.rows != "0" || c.Waited == nil || string(c.Waited.State) != `{"job":9007199254740993}` {
			t.Fatalf("a later call was %s", c.line)
		}
		if c.Run != first.Run || !c.Waited.Since.Equal(calls[1].Waited.Since) {
			t.Errorf("a later call was for another attempt: %s", c.line)
		}
	}
	if n := len(run.NodeRuns); n != 3 {
		t.Errorf("%d node runs: %+v", n, run.NodeRuns)
	}
	logs := w.logs(t, run.ID)
	if n := strings.Count(logs, "job is running"); n != 1 {
		t.Errorf("the log says %d times what the step waits for:\n%s", n, logs)
	}
	// Its input is read again only when it is done, for the lineage.
	prov, err := w.st.GetRunProvenance(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(prov, func(p models.NodeProvenance) bool { return p.NodeID == "job" })
	if i < 0 || len(prov[i].Inputs) != 1 || prov[i].Inputs[0].Node != "orders" || prov[i].Inputs[0].RowCount != 3 {
		t.Errorf("the lineage of the step is %+v", prov)
	}
	if strings.Contains(logs, "Resumed node") {
		t.Errorf("the output of the source was read at every look:\n%s", logs)
	}
	if strings.Contains(logs, "Going on with node") || strings.Count(logs, "Dispatching to") != 1 {
		t.Errorf("the log repeats itself at every look:\n%s", logs)
	}
	if got := strings.Join(hooks.events(), ","); got != "on_start,on_success" {
		t.Errorf("hooks called: %s", got)
	}
	if parked, err := w.st.GetParkedWait(run.ID); err != nil || parked != nil {
		t.Errorf("still parked: %v, %v", parked, err)
	}
}

// The timeout counts from the first call. The plugin is told, and a retry
// starts from nothing, with the input.
func TestAWaitingStepThatTakesTooLongIsStoppedAndRetried(t *testing.T) {
	for name, inPlace := range map[string]bool{"parked": false, "in place": true} {
		t.Run(name, func(t *testing.T) {
			w := newWaitingStep(t)
			w.write(t, "seconds", "0.3")
			w.eng.WaitInPlace = inPlace
			p := actionPipeline("late", w.orders(t), jobNode("job", map[string]any{"timeout": 1.0, "max_retries": 1.0, "retry_delay": 1.0}))
			begun := time.Now()
			run, _ := w.run(t, p)
			run = w.finish(t, w.eng, run.ID)
			if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, "timed out after 1s") {
				t.Fatalf("run %s: %s\n%s", run.Status, run.Error, w.logs(t, run.ID))
			}
			if took := time.Since(begun); took < 2*time.Second {
				t.Errorf("two attempts of a second took %s", took)
			}
			stops := w.calls(t, "stop")
			if len(stops) != 2 {
				t.Fatalf("%d stops:\n%s", len(stops), w.logs(t, run.ID))
			}
			for i, c := range stops {
				if c.Reason != "timeout" || c.Run.Attempt != i || c.Waited == nil || string(c.Waited.State) != `{"job":9007199254740993}` {
					t.Errorf("stop %d was %s", i, c.line)
				}
			}
			fresh := slices.DeleteFunc(w.calls(t, "run"), func(c stepCallSeen) bool { return c.Waited != nil })
			if len(fresh) != 2 || fresh[1].rows != "3" || fresh[1].Run.Attempt != 1 {
				t.Errorf("the job was started by %+v", fresh)
			}
		})
	}
}

func (w *waitingStep) wantStopped(t *testing.T, run *models.Run, reason string, status models.RunStatus) {
	t.Helper()
	if run.Status != status {
		t.Errorf("run %s: %s\n%s", run.Status, run.Error, w.logs(t, run.ID))
	}
	stops := w.calls(t, "stop")
	if len(stops) != 1 || stops[0].Reason != reason || stops[0].Run.NodeID != "job" || stops[0].Waited == nil {
		t.Errorf("stops %+v\n%s", stops, w.logs(t, run.ID))
	}
	for _, nr := range run.NodeRuns {
		if nr.Status == models.RunStatusWaiting || nr.Status == models.RunStatusRunning {
			t.Errorf("node %s is %s in a run that ended", nr.NodeID, nr.Status)
		}
	}
}

// A cancelled run asks the step to stop what it started, wherever the step is.
func TestACancelledRunStopsWhatItsStepWaitsFor(t *testing.T) {
	t.Run("parked", func(t *testing.T) {
		w := newWaitingStep(t)
		w.write(t, "seconds", "3600")
		run := w.start(t, actionPipeline("cancel", jobNode("job", map[string]any{"timeout": 7200.0})))
		if err := w.eng.CancelRun(run.ID); err != nil {
			t.Fatal(err)
		}
		w.wantStopped(t, w.finish(t, w.eng, run.ID), "cancelled", models.RunStatusCancelled)
	})
	t.Run("while it looks", func(t *testing.T) {
		w := newWaitingStep(t)
		w.write(t, "slow-job", "")
		run := w.start(t, actionPipeline("cancel", jobNode("job", nil)))
		w.watch(t, w.eng, "a look", func() bool { return len(w.calls(t, "run")) == 2 })
		if err := w.eng.CancelRun(run.ID); err != nil {
			t.Fatal(err)
		}
		w.eng.bg.Wait()
		w.wantStopped(t, w.finish(t, w.eng, run.ID), "cancelled", models.RunStatusCancelled)
	})
	t.Run("in place", func(t *testing.T) {
		w := newWaitingStep(t)
		w.write(t, "seconds", "3600")
		w.eng.WaitInPlace = true
		p := actionPipeline("cancel", jobNode("job", nil))
		if err := w.st.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		runID, err := w.eng.RunPipelineAsync(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		w.watch(t, w.eng, "the job", func() bool { return strings.Contains(w.logs(t, runID), "job is running") })
		if err := w.eng.CancelRun(runID); err != nil {
			t.Fatal(err)
		}
		w.watch(t, w.eng, "the stop", func() bool { return len(w.calls(t, "stop")) > 0 })
		w.eng.bg.Wait()
		w.wantStopped(t, w.finish(t, w.eng, runID), "cancelled", models.RunStatusCancelled)
	})
}

// A run that fails elsewhere does not leave the job of a waiting step behind.
func TestAFailedRunStopsWhatItsStepWaitsFor(t *testing.T) {
	w := newWaitingStep(t)
	w.write(t, "seconds", "0.2")
	missing := models.Node{ID: "missing", Name: "Missing", Type: models.NodeTypeSourceFile,
		Config: map[string]any{"path": filepath.Join(w.dir, "nowhere.csv"), "format": "csv"}}
	p := actionPipeline("fails", jobNode("job", nil))
	p.Nodes = append(p.Nodes, missing, models.Node{ID: "both", Name: "Both", Type: models.NodeTypeUnion})
	p.Edges = []models.Edge{{From: "job", To: "both"}, {From: "missing", To: "both"}}
	run, _ := w.run(t, p)
	w.wantStopped(t, w.finish(t, w.eng, run.ID), "failed", models.RunStatusFailed)
}

// Each of two steps is called when it asked to be, not whenever the other is.
func TestAWaitingStepIsNotCalledForAnother(t *testing.T) {
	w := newWaitingStep(t)
	p := actionPipeline("two", jobNode("job", nil))
	p.Nodes = append(p.Nodes, models.Node{ID: "gate", Name: "Gate", Type: models.NodeTypeWait,
		Config: map[string]any{"condition": "file_exists", "path": filepath.Join(w.dir, "gate"), "poll_interval": "10ms"}},
		models.Node{ID: "both", Name: "Both", Type: models.NodeTypeUnion})
	p.Edges = []models.Edge{{From: "job", To: "both"}, {From: "gate", To: "both"}}
	w.write(t, "seconds", "3600")
	p.Nodes[0].Config["timeout"] = 7200.0
	run := w.start(t, p)
	parked, err := w.st.GetParkedWait(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	waits, err := RunWaits(parked)
	if err != nil || len(waits) != 2 {
		t.Fatalf("waits %+v, %v", waits, err)
	}
	for _, got := range waits {
		if (got.NodeID == "job") != (got.NextLookAt != nil) || (got.NodeID == "gate") != (got.Condition == "file_exists") {
			t.Errorf("wait %+v", got)
		}
	}
	w.write(t, "gate", "")
	gone := func() bool {
		got, err := w.st.GetParkedWait(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			return false
		}
		waits, err := RunWaits(got)
		return err == nil && len(waits) == 1 && waits[0].NodeID == "job"
	}
	w.watch(t, w.eng, "only the job waits", gone)
	if calls := w.calls(t, ""); len(calls) != 1 {
		t.Errorf("the plugin was called for the gate: %+v", calls)
	}
}

// The items of a group wait one by one, and each goes on with its own.
func TestAStepWaitsInTheItemsOfAGroup(t *testing.T) {
	group := func(w *waitingStep) *models.Pipeline {
		w.write(t, "items.csv", "id\na\nb\n")
		p := actionPipeline("items",
			models.Node{ID: "items", Name: "Items", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": filepath.Join(w.dir, "items.csv"), "format": "csv"}},
			models.Node{ID: "each/one", Name: "Each", Type: models.NodeTypeGroup, Collect: models.CollectUnion,
				Config: map[string]any{"timeout": 3600.0, "map": map[string]any{"over": "items", "key": "id", "max_parallel": 2.0}},
				Nodes:  []models.Node{jobNode("job", map[string]any{"timeout": 3600.0})}},
			w.save(),
		)
		p.IRVersion = models.IRGroupsVersion
		return p
	}
	t.Run("goes on", func(t *testing.T) {
		w := newWaitingStep(t)
		run := w.start(t, group(w))
		parked, _ := w.st.GetParkedWait(run.ID)
		waits, err := RunWaits(parked)
		if err != nil || len(waits) != 1 || waits[0].NodeID != "each/one" || waits[0].Items != 2 || waits[0].NextLookAt == nil || waits[0].Message != "job is running" {
			t.Errorf("waits %+v, %v", waits, err)
		}
		w.watch(t, w.eng, "looks", func() bool { return len(w.calls(t, "run")) >= 6 })
		w.write(t, "ready-job", "")
		if run = w.finish(t, w.eng, run.ID); run.Status != models.RunStatusSuccess {
			t.Fatalf("run %s: %s\n%s", run.Status, run.Error, w.logs(t, run.ID))
		}
		fresh := map[string]int{}
		for _, c := range w.calls(t, "run") {
			if c.Waited == nil {
				fresh[c.Run.IdempotencyKey]++
			} else if fresh[c.Run.IdempotencyKey] != 1 {
				t.Errorf("a call of an item that did not start: %s", c.line)
			}
		}
		if len(fresh) != 2 {
			t.Errorf("jobs were started for %v", fresh)
		}
		if b, _ := os.ReadFile(filepath.Join(w.dir, "out.csv")); string(b) != "job\ndone\ndone\n" {
			t.Errorf("wrote %q", b)
		}
		// However often it looks, an item is one record and starts once.
		if n := strings.Count(w.logs(t, run.ID), ": starting"); n != 2 {
			t.Errorf("%d items started in the log, want 2", n)
		}
		if records, err := w.st.ListExpansionInstancesByRun(run.ID); err != nil || len(records) != 2 {
			t.Errorf("%d records of 2 items, %v", len(records), err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		w := newWaitingStep(t)
		w.write(t, "seconds", "1800")
		run := w.start(t, group(w))
		if err := w.eng.CancelRun(run.ID); err != nil {
			t.Fatal(err)
		}
		run = w.finish(t, w.eng, run.ID)
		stops := w.calls(t, "stop")
		if run.Status != models.RunStatusCancelled || len(stops) != 2 || stops[0].Run.IdempotencyKey == stops[1].Run.IdempotencyKey {
			t.Errorf("run %s, stops %+v\n%s", run.Status, stops, w.logs(t, run.ID))
		}
	})
}

func TestNodeInScopeFindsTheNodeOfItsOwnGroup(t *testing.T) {
	inner := models.Node{ID: "in~1/ner", Nodes: []models.Node{{ID: "x", Name: "deep"}}}
	nodes := []models.Node{{ID: "x", Name: "top"}, {ID: "o/uter", Nodes: []models.Node{inner, {ID: "x", Name: "middle"}}}}
	outer := itemScope(withItemScope(t.Context(), "o/uter", "key:a/b"))
	deep := itemScope(withItemScope(withItemScope(t.Context(), "o/uter", "key:a/b"), "in~1/ner", outer+"idx:0"))
	for scope, want := range map[string]string{"": "top", outer: "middle", deep: "deep"} {
		if n := nodeInScope(nodes, scope, "x"); n == nil || n.Name != want {
			t.Errorf("in %q: %+v", scope, n)
		}
	}
	if n := nodeInScope(nodes, "gone/key:a/", "x"); n != nil {
		t.Errorf("found %+v in a group that is gone", n)
	}
}
