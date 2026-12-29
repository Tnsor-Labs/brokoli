package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// workerQueue gives every job to worker, which has only what crossed the
// queue, and keeps the jobs as they were sent.
type workerQueue struct {
	extensions.JobQueue
	worker *Engine
	change func(*extensions.InstanceWorkOrder) // to an order on its way, if set

	mu   sync.Mutex
	jobs []extensions.RunJob
	sent strings.Builder
}

func (q *workerQueue) Enqueue(job extensions.RunJob) error {
	if q.worker == nil {
		return errors.New("no worker")
	}
	wire, err := json.Marshal(job)
	if err != nil {
		return err
	}
	var received extensions.RunJob
	if err := json.Unmarshal(wire, &received); err != nil {
		return err
	}
	if q.change != nil {
		q.change(received.WorkOrder)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.jobs = append(q.jobs, received)
	q.sent.Write(wire)
	go func() { _ = q.worker.ExecuteInstanceJob(received) }()
	return nil
}

func (q *workerQueue) taken() []extensions.RunJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.jobs)
}

const remoteSecret = "unit-s3cret-39"

// newRemoteUnits is a units fixture whose units another engine can read. The
// variable "token" is a secret.
func newRemoteUnits(t *testing.T, units ...string) (*unitsFixture, *workerQueue) {
	t.Helper()
	f := newUnitsFixture(t, units...)
	f.write("together", "") // each read waits for another one
	if err := f.st.SetVariable(&models.Variable{WorkspaceID: "ws-a", Key: "token", Value: remoteSecret, Type: models.VarTypeSecret}); err != nil {
		t.Fatal(err)
	}
	worker := drainEngineOnCleanup(t, NewEngine(f.st))
	for _, e := range []*Engine{f.eng, worker} {
		e.VarStore = NewVarStoreAdapter(f.st, nil)
	}
	worker.Executors, worker.ConnResolver, worker.ArtifactStore = f.eng.Executors, f.eng.ConnResolver, f.eng.ArtifactStore
	q := &workerQueue{worker: worker}
	f.eng.UnitJobQueue = q
	return f, q
}

func together(config map[string]any) map[string]any {
	config["execution"] = map[string]any{"max_concurrency": float64(2)}
	return config
}

func TestUnitsReadTogetherAreReadByOtherWorkers(t *testing.T) {
	f, q := newRemoteUnits(t, "a", "b", "c")
	pipe := f.pipeline(together(map[string]any{
		"config": map[string]any{"note": "${var.token} on ${run.date} from ${interval.start} for ${param.who}"},
	}))
	pipe.WorkspaceID = "ws-a"
	pipe.Params = map[string]string{"who": "acme ${var.token}"}
	run, logs := f.run(t, pipe)
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s\n%s", run.Status, run.Error, logs)
	}
	if got := f.delivered(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("delivered %v, want the plan's order", got)
	}
	if got := f.cursor(); got != `{"upto":7}` {
		t.Errorf("cursor %q", got)
	}

	jobs := q.taken()
	if len(jobs) != 3 {
		t.Fatalf("%d jobs were sent, want one per unit", len(jobs))
	}
	for _, job := range jobs {
		if !slices.Equal(job.RequiredCapabilities, []string{"plugin:units@0.1.0"}) {
			t.Errorf("unit %s can be taken by a worker with %q", job.InstanceKey, job.RequiredCapabilities)
		}
	}

	// The worker resolved the references, as the run would have: a parameter
	// that looks like one is text, or whoever may start a run could read any
	// secret.
	want := ": [info] note " + recordedSecretMask + " on " + run.StartedAt.Format("2006-01-02") + " from ${interval.start} for acme ${var.token}"
	if got := strings.Count(logs, want); got != 3 {
		t.Errorf("%d units logged %q:\n%s", got, want, logs)
	}
	for where, text := range map[string]string{"the queue": q.sent.String(), "the log": logs} {
		if strings.Contains(text, remoteSecret) {
			t.Errorf("the secret is in %s", where)
		}
	}

	// Runs for an interval, the second of which reads from the first's cursor.
	from := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	for _, upto := range []int{8, 9} {
		f.calls()
		f.plan(upto, "a", "b")
		next, err := f.eng.RunPipelineOpts("units", RunOptions{DataIntervalStart: &from, DataIntervalEnd: &to})
		if err != nil || next.Status != models.RunStatusSuccess {
			t.Fatalf("run for an interval: %+v, %v", next, err)
		}
		if got := messages(t, f.st, next.ID); strings.Count(got, "from 2026-03-01T00:00:00Z for") != 2 {
			t.Errorf("the interval did not reach the worker:\n%s", got)
		}
	}
	calls := f.calls()
	slices.Sort(calls)
	if !slices.Equal(calls, []string{"plan  from 8", "read a from 8", "read b from 8"}) {
		t.Errorf("calls %q", calls)
	}

	runRedactions.Range(func(key, _ any) bool {
		if strings.HasPrefix(key.(string), "workorder:") {
			t.Errorf("the worker still holds the secrets of %v", key)
		}
		return true
	})
}

func TestARetryReadsOnlyTheRemoteUnitsThatFailed(t *testing.T) {
	f, q := newRemoteUnits(t, "a", "b")
	f.write("fail-b", "")
	run, logs := f.run(t, f.pipeline(together(map[string]any{"max_retries": float64(1), "retry_delay": float64(1)})))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s\n%s", run.Status, run.Error, logs)
	}
	var keys []string
	for _, job := range q.taken() {
		keys = append(keys, job.InstanceKey)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"key:a", "key:b", "key:b"}) {
		t.Errorf("sent %v", keys)
	}
	if got := f.delivered(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("delivered %v", got)
	}
	if !strings.Contains(logs, "the source hung up") {
		t.Errorf("what the plugin said on the worker is not in the run's log:\n%s", logs)
	}
}

func TestARemoteUnitThatFailsFailsTheNode(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*unitsFixture, *workerQueue)
		want   string
	}{
		"the plugin refuses": {func(f *unitsFixture, _ *workerQueue) { f.write("fail-b", ""); f.write("forever", "") }, "read refused"},
		"no such plugin":     {func(_ *unitsFixture, q *workerQueue) { q.worker.Executors = nil }, "this worker has nothing that reads source_units in units"},
	} {
		t.Run(name, func(t *testing.T) {
			f, q := newRemoteUnits(t, "a", "b")
			tc.change(f, q)
			run, _ := f.run(t, f.pipeline(together(map[string]any{})))
			if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, tc.want) {
				t.Errorf("run %s: %s\nwant %q", run.Status, run.Error, tc.want)
			}
			if got := f.cursor(); got != "" {
				t.Errorf("cursor %q", got)
			}
		})
	}
}

// The run and a unit of it can be in one process. What the unit resolved is
// masked in what it leaves behind, and what the run resolved stays known.
func TestAWorkerKeepsTheSecretsOfAUnitApart(t *testing.T) {
	f, q := newRemoteUnits(t, "a", "b")
	if err := os.Remove(filepath.Join(f.src, "together")); err != nil {
		t.Fatal(err)
	}
	run, _ := f.run(t, f.pipeline(map[string]any{}))
	addRunSecret(run.ID, "held-by-the-run")
	t.Cleanup(func() { dropRunSecretState(run.ID) })
	f.write("fail-a", "")

	_, err := q.worker.readUnit(t.Context(), extensions.RunJob{RunID: run.ID, NodeID: "src", WorkOrder: &extensions.InstanceWorkOrder{
		NodeType: "source_units", WorkspaceID: "ws-a",
		Config: map[string]any{"stream": "orders", "config": map[string]any{"note": "${var.token}"}},
		Unit:   &extensions.UnitWorkOrder{Unit: extensions.Unit{ID: "a", Params: map[string]any{"id": "a"}}},
	}})
	if err == nil || !strings.Contains(err.Error(), "read refused "+recordedSecretMask) {
		t.Errorf("error %v", err)
	}
	if got := messages(t, f.st, run.ID); !strings.Contains(got, "the source hung up") {
		t.Errorf("the log was not written before the unit ended:\n%s", got)
	}
	if got := redactRun(run.ID, "held-by-the-run"); got != recordedSecretMask {
		t.Errorf("the run's own secret is no longer masked: %q", got)
	}
	if slices.Contains(runSecrets(run.ID), remoteSecret) {
		t.Error("the unit's secret is kept with the run's, which this process may never see end")
	}
}

func messages(t *testing.T, st store.Store, runID string) string {
	t.Helper()
	logs, err := st.GetLogs(runID)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, l := range logs {
		fmt.Fprintln(&b, l.Message)
	}
	return b.String()
}

// A unit that hangs is stopped on its worker when the node's time is up,
// and does not keep the plugin running there.
func TestARemoteUnitStopsWithItsNodesTime(t *testing.T) {
	f, q := newRemoteUnits(t, "a")
	order := &extensions.InstanceWorkOrder{
		NodeType: "source_units", Config: map[string]any{"stream": "orders"}, TimeoutSeconds: 1,
		Unit: &extensions.UnitWorkOrder{Unit: extensions.Unit{ID: "a", Params: map[string]any{"id": "a"}}},
	}
	start := time.Now()
	_, err := q.worker.readUnit(t.Context(), extensions.RunJob{RunID: "r", NodeID: "src", WorkOrder: order})
	if err == nil || time.Since(start) > 4*time.Second {
		t.Errorf("read for %s: %v", time.Since(start), err)
	}
	if got := f.calls(); !slices.Equal(got, []string{"read a from start"}) {
		t.Errorf("calls %q", got)
	}
}

func TestUnitsThatStayWithTheRun(t *testing.T) {
	inGroup := func(f *unitsFixture) *models.Pipeline {
		items := f.localFile(f.t, "items.csv", "item\none\ntwo\n")
		pipe := chain("units",
			fileNode("items", models.NodeTypeSourceFile, map[string]any{"path": items}),
			models.Node{ID: "each", Name: "each", Type: models.NodeTypeGroup, Collect: models.CollectUnion, Config: map[string]any{"map": map[string]any{"over": "items", "key": "item"}}, Nodes: []models.Node{
				// Its id is one of the pipeline's too.
				fileNode("items", "source_units", together(map[string]any{"stream": "orders"})),
			}},
			fileNode("out", models.NodeTypeSinkFile, map[string]any{"path": filepath.Join(f.dir, "out.csv")}))
		pipe.IRVersion = "2.3"
		return pipe
	}
	for name, tc := range map[string]struct {
		pipe  func(*unitsFixture) *models.Pipeline
		units []string
	}{
		"one at a time": {func(f *unitsFixture) *models.Pipeline { return f.pipeline(map[string]any{}) }, []string{"a", "b"}},
		"in a group":    {inGroup, []string{"a", "b", "a", "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitsFixture(t, "a", "b")
			f.eng.UnitJobQueue = &workerQueue{} // without a worker, it refuses every job
			if name == "in a group" {
				f.write("together", "")
			}
			run, logs := f.run(t, tc.pipe(f))
			if run.Status != models.RunStatusSuccess {
				t.Fatalf("run %s: %s\n%s", run.Status, run.Error, logs)
			}
			if got := f.delivered(); !slices.Equal(got, tc.units) {
				t.Errorf("delivered %v", got)
			}
		})
	}
}
