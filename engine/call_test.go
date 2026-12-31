package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// A call node (ADR-050 phase 3) starts another pipeline as a child run,
// parks the parent until it finishes, and outputs the child's result; the
// child is linked to the parent and cancelling the parent cancels it.

// fastCallPoll makes a call's park due quickly so the watcher wakes it
// within a test instead of after the 5s production interval.
func fastCallPoll(t *testing.T) {
	t.Helper()
	prev := callPollDefault
	callPollDefault = 20 * time.Millisecond
	t.Cleanup(func() { callPollDefault = prev })
}

// mkChildPipeline: a trivial source -> sink that succeeds on its own.
func mkChildPipeline(t *testing.T, st store.Store, dir, id string) {
	t.Helper()
	csv := filepath.Join(dir, "child-in-"+id+".csv")
	if err := os.WriteFile(csv, []byte("id\n1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &models.Pipeline{
		ID: id, Name: id, Enabled: true,
		Nodes: []models.Node{
			{ID: "src", Type: models.NodeTypeSourceFile, Name: "S", Config: map[string]any{"path": csv, "format": "csv"}},
			{ID: "sink", Type: models.NodeTypeSinkFile, Name: "K", Config: map[string]any{"path": filepath.Join(dir, "child-out-"+id+".csv"), "format": "csv"}},
		},
		Edges:     []models.Edge{{From: "src", To: "sink"}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
}

// mkCallPipeline: a `call` node to childID, then a sink that writes the
// call's result, so a success proves the child's summary flowed downstream.
func mkCallPipeline(t *testing.T, st store.Store, dir, id, childID string) {
	t.Helper()
	p := &models.Pipeline{
		ID: id, Name: id, Enabled: true,
		Nodes: []models.Node{
			{ID: "call", Type: models.NodeTypeCall, Name: "Call child", Config: map[string]any{"pipeline_id": childID}},
			{ID: "sink", Type: models.NodeTypeSinkFile, Name: "K", Config: map[string]any{"path": filepath.Join(dir, "call-out-"+id+".csv"), "format": "csv"}},
		},
		Edges:     []models.Edge{{From: "call", To: "sink"}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
}

// awaitChild waits until the child run of (parentRunID, nodeID) exists and,
// when terminal is true, until it is terminal.
func awaitChild(t *testing.T, st *store.SQLiteStore, parentRunID, nodeID string, terminal bool) *models.Run {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		child, err := st.ChildRun(parentRunID, nodeID)
		if err != nil {
			t.Fatalf("ChildRun: %v", err)
		}
		if child != nil && (!terminal || isTerminalRunStatus(child.Status)) {
			return child
		}
		if time.Now().After(deadline) {
			t.Fatalf("child run of %s/%s not ready in time (child=%+v)", parentRunID, nodeID, child)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// drainUntilTerminal pumps the wait watcher until runID leaves 'waiting'.
func drainUntilTerminal(t *testing.T, eng *Engine, st *store.SQLiteStore, runID string) *models.Run {
	t.Helper()
	sched := NewScheduler(eng, st, &fakeLeaderElector{leader: true})
	deadline := time.Now().Add(30 * time.Second)
	for {
		sched.pollParkedWaits()
		eng.bg.Wait()
		got, err := st.GetRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != models.RunStatusWaiting {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s still waiting after draining the watcher", runID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCallNodeStartsChildParksAndWakesWithItsResult(t *testing.T) {
	fastCallPoll(t)
	st, eng, dir := waitTestEngine(t)
	mkChildPipeline(t, st, dir, "child")
	mkCallPipeline(t, st, dir, "parent", "child")

	run, err := eng.RunPipeline("parent")
	if err != nil {
		t.Fatalf("run parent: %v", err)
	}
	if run.Status != models.RunStatusWaiting {
		t.Fatalf("parent status = %s, want waiting (parked on its child)", run.Status)
	}
	// Parked: holds no slot, one park row.
	awaitNoActiveRuns(t, eng)
	if n, _ := st.CountParkedWaits(); n != 1 {
		t.Fatalf("parked waits = %d, want 1", n)
	}

	// The child was dispatched and linked to the parent.
	child := awaitChild(t, st, run.ID, "call", true)
	if child.Status != models.RunStatusSuccess {
		t.Fatalf("child status = %s, want success", child.Status)
	}
	if child.ParentRunID != run.ID || child.ParentNodeID != "call" {
		t.Fatalf("child linkage = (%s,%s), want (%s,call)", child.ParentRunID, child.ParentNodeID, run.ID)
	}

	got := drainUntilTerminal(t, eng, st, run.ID)
	if got.Status != models.RunStatusSuccess {
		t.Fatalf("woken parent status = %s (err %q), want success", got.Status, got.Error)
	}
	if n, _ := st.CountParkedWaits(); n != 0 {
		t.Fatalf("park row leaked: %d", n)
	}
	out, err := os.ReadFile(filepath.Join(dir, "call-out-parent.csv"))
	if err != nil {
		t.Fatalf("sink did not write the call result: %v", err)
	}
	if !strings.Contains(string(out), child.ID) || !strings.Contains(string(out), "success") {
		t.Fatalf("call result missing the child run id or status:\n%s", out)
	}
}

func TestCallNodeFailsWhenChildFails(t *testing.T) {
	fastCallPoll(t)
	st, eng, dir := waitTestEngine(t)
	bad := &models.Pipeline{
		ID: "badchild", Name: "badchild", Enabled: true,
		Nodes: []models.Node{{ID: "src", Type: models.NodeTypeSourceFile, Name: "S",
			Config: map[string]any{"path": filepath.Join(dir, "does-not-exist.csv"), "format": "csv"}}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := st.CreatePipeline(bad); err != nil {
		t.Fatal(err)
	}
	mkCallPipeline(t, st, dir, "parent2", "badchild")

	run, err := eng.RunPipeline("parent2")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	child := awaitChild(t, st, run.ID, "call", true)
	if child.Status == models.RunStatusSuccess {
		t.Fatalf("expected the child to fail")
	}
	got := drainUntilTerminal(t, eng, st, run.ID)
	if got.Status != models.RunStatusFailed {
		t.Fatalf("parent status = %s, want failed (its child failed)", got.Status)
	}
}

// Each attempt at a call runs the pipeline again, and has the whole time limit
// for it.
func TestARetryOfACallStartsAnotherRun(t *testing.T) {
	for name, tc := range map[string]struct {
		succeeds int // the child run that does
		children int
		want     models.RunStatus
	}{
		"the third run succeeds": {3, 3, models.RunStatusSuccess},
		"none of them does":      {9, 3, models.RunStatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			g := newParkedGroup(t)
			call := g.child("child", failsUntil(filepath.Join(g.dir, "count"), tc.succeeds))
			call.ID, call.Name = "call", "Call"
			call.Config["max_retries"], call.Config["retry_delay"] = float64(2), float64(1)
			now := time.Now().UTC()
			if err := g.st.CreatePipeline(&models.Pipeline{ID: "p", Name: "p", Enabled: true, CreatedAt: now, UpdatedAt: now, Nodes: []models.Node{call}}); err != nil {
				t.Fatal(err)
			}
			run := g.run("p")
			if run.Status != tc.want {
				t.Errorf("the run ended %s: %s", run.Status, run.Error)
			}
			children, err := g.st.ChildRunIDs(run.ID)
			if err != nil || len(children) != tc.children {
				t.Errorf("%d runs were started, %v, want %d", len(children), err, tc.children)
			}
		})
	}
}

func TestARetriedCallHasItsWholeTimeLimit(t *testing.T) {
	g := newParkedGroup(t)
	call := g.child("child", "output_data = {}")
	call.ID, call.Name = "call", "Call"
	r := g.eng.newRunRunner(&models.Pipeline{ID: "p"})
	r.run = &models.Run{ID: "run"}
	r.waitingSince.Store("call", time.Now().Add(-2*callTimeoutDefault)) // the first attempt began long ago
	_, err := r.runCall(t.Context(), call)
	if parked, ok := errors.AsType[*WaitParkError](err); !ok || time.Until(parked.Deadline) < callTimeoutDefault-time.Minute {
		t.Errorf("runCall returned %v, want it to wait for the new run", err)
	}
}

// failsUntil is a script that counts its runs in the file at path, and fails
// before the given one.
func failsUntil(path string, run int) string {
	return fmt.Sprintf(`
with open(%[1]q, "a") as f: f.write("x")
if len(open(%[1]q).read()) < %[2]d: raise SystemExit("not yet")
output_data = {"columns": [], "rows": []}
`, path, run)
}

func TestCancellingParentCancelsChild(t *testing.T) {
	fastCallPoll(t)
	st, eng, dir := waitTestEngine(t)
	// A child that parks on a gate that never opens, so it stays non-terminal
	// while we cancel the parent.
	mkWaitPipeline(t, st, dir, "child3", filepath.Join(dir, "never.flag"), map[string]any{"poll_interval": "50ms"})
	mkCallPipeline(t, st, dir, "parent3", "child3")

	run, err := eng.RunPipeline("parent3")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// Wait for the child to exist and park on its own wait (status waiting),
	// so cancelling it is deterministic (the waiting-run cancel path).
	child := awaitChildWaiting(t, st, run.ID, "call")

	// Cancelling the parent cascades to the child (ADR-050 phase 3): the
	// waiting child is cancelled through the waiting-run path.
	if err := eng.CancelRun(run.ID); err != nil {
		t.Fatalf("cancel parent: %v", err)
	}
	gotChild, err := st.GetRun(child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotChild.Status != models.RunStatusCancelled {
		t.Fatalf("child %s status = %s, want cancelled from the parent cascade", child.ID, gotChild.Status)
	}
}

// awaitChildWaiting waits until the child run exists and has parked (waiting).
func awaitChildWaiting(t *testing.T, st *store.SQLiteStore, parentRunID, nodeID string) *models.Run {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		child, err := st.ChildRun(parentRunID, nodeID)
		if err != nil {
			t.Fatalf("ChildRun: %v", err)
		}
		if child != nil {
			full, gerr := st.GetRun(child.ID)
			if gerr == nil && full.Status == models.RunStatusWaiting {
				return full
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("child run of %s/%s not waiting in time", parentRunID, nodeID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCallConfigValidation(t *testing.T) {
	cases := []struct {
		name   string
		config map[string]any
		errSub string
	}{
		{"missing pipeline_id", map[string]any{}, "pipeline_id"},
		{"empty pipeline_id", map[string]any{"pipeline_id": ""}, "pipeline_id"},
		{"pinned version refused", map[string]any{"pipeline_id": "x", "version": 3}, "pinned"},
		{"current version ok", map[string]any{"pipeline_id": "x", "version": "current"}, ""},
		{"ok", map[string]any{"pipeline_id": "x"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			errs := callNodeErrors(models.Node{Type: models.NodeTypeCall, Name: "n", Config: c.config})
			if c.errSub == "" {
				if len(errs) != 0 {
					t.Fatalf("want no errors, got %v", errs)
				}
				return
			}
			if len(errs) == 0 || !strings.Contains(errs[0], c.errSub) {
				t.Fatalf("want an error containing %q, got %v", c.errSub, errs)
			}
		})
	}
}

// The config comes from JSON, where every number is a float64.
func TestCallParamsAreTheTextThatWasWritten(t *testing.T) {
	var raw any
	config := `{"day": 20261014, "rate": 0.25, "full": true, "region": "emea", "ids": [1, 2], "unset": null}`
	if err := json.Unmarshal([]byte(config), &raw); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"day": "20261014", "rate": "0.25", "full": "true", "region": "emea", "ids": "[1,2]"}
	if got := callParams(raw); !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// callsPipeline has one call for each id, in the order given by edges.
func callsPipeline(ids []string, edges ...models.Edge) *models.Pipeline {
	p := &models.Pipeline{ID: "parent", Name: "parent", Enabled: true, Edges: edges, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	for _, id := range ids {
		p.Nodes = append(p.Nodes, models.Node{
			ID: "call-" + id, Type: models.NodeTypeCall, Name: id,
			Config: map[string]any{"pipeline_id": id},
			// What the SDKs declare for a call.
			Capabilities: []string{models.CapabilitySource, models.CapabilityDatasetOutput},
		})
	}
	return p
}

func TestACallStartsWhenTheCallBeforeItHasSucceeded(t *testing.T) {
	fastCallPoll(t)
	st, eng, dir := waitTestEngine(t)
	mkChildPipeline(t, st, dir, "first")
	mkChildPipeline(t, st, dir, "second")
	p := callsPipeline([]string{"first", "second"}, models.Edge{From: "call-first", To: "call-second"})
	if ve := ValidatePipeline(p); ve.HasErrors() {
		t.Fatalf("a call after a call is refused: %v", ve)
	}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}

	run, err := eng.RunPipeline("parent")
	if err != nil {
		t.Fatal(err)
	}
	first := awaitChild(t, st, run.ID, "call-first", true)
	if early, err := st.ChildRun(run.ID, "call-second"); err != nil || early != nil {
		t.Fatalf("the second call started before the first was seen to succeed (child %v, err %v)", early, err)
	}
	if got := drainUntilTerminal(t, eng, st, run.ID); got.Status != models.RunStatusSuccess {
		t.Fatalf("parent finished %s: %s", got.Status, got.Error)
	}
	second := awaitChild(t, st, run.ID, "call-second", true)
	for _, child := range []**models.Run{&first, &second} { // ChildRun reads the id and the status only
		if *child, err = st.GetRun((*child).ID); err != nil {
			t.Fatal(err)
		}
	}
	if second.StartedAt.Before(*first.FinishedAt) {
		t.Errorf("the second child started at %v, before the first finished at %v", second.StartedAt, first.FinishedAt)
	}
}

// nodeRunsInOrder is a store whose database returns the node runs of a run in
// an order of its own.
type nodeRunsInOrder struct {
	*store.SQLiteStore
	order func(a, b models.NodeRun) int
}

func (s nodeRunsInOrder) GetRun(id string) (*models.Run, error) {
	run, err := s.SQLiteStore.GetRun(id)
	if err == nil {
		slices.SortStableFunc(run.NodeRuns, s.order)
	}
	return run, err
}

// A run that waits twice has several records of the first call by the time it
// is woken again. Read as still waiting, the call was started once more and
// the run failed, on PostgreSQL as soon as node_runs was large.
func TestAWokenRunKeepsWhatHasSucceededInAnyOrderOfItsNodeRuns(t *testing.T) {
	fastCallPoll(t)
	oldestFirst := func(a, b models.NodeRun) int { return strings.Compare(a.ID, b.ID) }
	for name, order := range map[string]func(a, b models.NodeRun) int{
		"oldest first": oldestFirst,
		"newest first": func(a, b models.NodeRun) int { return oldestFirst(b, a) },
	} {
		t.Run(name, func(t *testing.T) {
			st, _, dir := waitTestEngine(t)
			eng := drainEngineOnCleanup(t, NewEngine(nodeRunsInOrder{st, order}))
			mkChildPipeline(t, st, dir, "first")
			mkChildPipeline(t, st, dir, "second")
			if err := st.CreatePipeline(callsPipeline([]string{"first", "second"}, models.Edge{From: "call-first", To: "call-second"})); err != nil {
				t.Fatal(err)
			}
			run, err := eng.RunPipeline("parent")
			if err != nil {
				t.Fatal(err)
			}
			if got := drainUntilTerminal(t, eng, st, run.ID); got.Status != models.RunStatusSuccess {
				t.Errorf("parent finished %s: %s", got.Status, got.Error)
			}
		})
	}
}

func TestCallsNeedNoEdges(t *testing.T) {
	fastCallPoll(t)
	st, eng, dir := waitTestEngine(t)
	mkChildPipeline(t, st, dir, "first")
	mkChildPipeline(t, st, dir, "second")
	p := callsPipeline([]string{"first", "second"})
	if ve := ValidatePipeline(p); ve.HasErrors() {
		t.Fatalf("two calls side by side are refused: %v", ve)
	}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := eng.RunPipeline("parent")
	if err != nil {
		t.Fatal(err)
	}
	if got := drainUntilTerminal(t, eng, st, run.ID); got.Status != models.RunStatusSuccess {
		t.Fatalf("parent finished %s: %s", got.Status, got.Error)
	}
	for _, id := range []string{"call-first", "call-second"} {
		if child := awaitChild(t, st, run.ID, id, true); child.Status != models.RunStatusSuccess {
			t.Errorf("%s: child finished %s", id, child.Status)
		}
	}
}
