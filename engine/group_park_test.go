package engine

import (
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

// parkedGroup is a pipeline whose group notes each item in a file, has a node
// that waits, and then marks the item.
type parkedGroup struct {
	t     *testing.T
	st    *store.SQLiteStore
	eng   *Engine
	dir   string
	noted string
}

func newParkedGroup(t *testing.T) *parkedGroup {
	fastCallPoll(t)
	st, eng, dir := waitTestEngine(t)
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	return &parkedGroup{t: t, st: st, eng: eng, dir: dir, noted: filepath.Join(dir, "noted")}
}

// restart gives the pipeline another engine on the same store.
func (g *parkedGroup) restart() {
	artifacts := g.eng.ArtifactStore
	g.eng = drainEngineOnCleanup(g.t, NewEngine(g.st))
	g.eng.ArtifactStore = artifacts
}

func (g *parkedGroup) group(id, over string, mapping map[string]any, waiting models.Node) models.Node {
	mapping = maps.Clone(mapping)
	mapping["over"], mapping["key"] = over, "id"
	note := fmt.Sprintf(`
with open(%q, "a") as f:
    f.write(str(rows[0]["id"]) + "\n")
output_data = {"columns": columns, "rows": rows}
`, g.noted)
	mark := `output_data = {"columns": columns + ["marked"], "rows": [{**r, "marked": 1} for r in rows]}`
	waiting.ID, waiting.Name = "waits", "Waits"
	return models.Node{
		ID: id, Name: id, Type: models.NodeTypeGroup, Collect: models.CollectUnion,
		Config: map[string]any{"map": mapping},
		Nodes: []models.Node{
			{ID: "note", Name: "Note", Type: models.NodeTypeCode, Config: map[string]any{"script": note}},
			waiting,
			{ID: "mark", Name: "Mark", Type: models.NodeTypeCode, Config: map[string]any{"script": mark}},
		},
		Edges: []models.Edge{{From: "note", To: "waits"}, {From: "waits", To: "mark"}},
	}
}

func (g *parkedGroup) create(id string, items string, group models.Node) {
	g.t.Helper()
	now := time.Now().UTC()
	if err := g.st.CreatePipeline(&models.Pipeline{
		ID: id, Name: id, Enabled: true, IRVersion: models.IRGroupsVersion, CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{
			{ID: "items", Name: "Items", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": writeCSV(g.t, g.dir, id+".csv", items), "format": "csv"}},
			group,
			{ID: "sink", Name: "Out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": filepath.Join(g.dir, id+"-out.csv"), "format": "csv"}},
		},
		Edges: []models.Edge{{From: "items", To: group.ID}, {From: group.ID, To: "sink"}},
	}); err != nil {
		g.t.Fatal(err)
	}
}

// child creates a pipeline that runs script, and returns a call of it.
func (g *parkedGroup) child(id, script string) models.Node {
	g.t.Helper()
	now := time.Now().UTC()
	if err := g.st.CreatePipeline(&models.Pipeline{
		ID: id, Name: id, Enabled: true, CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{{ID: "work", Name: "Work", Type: models.NodeTypeCode, Config: map[string]any{"script": script}}},
	}); err != nil {
		g.t.Fatal(err)
	}
	return models.Node{Type: models.NodeTypeCall, Config: map[string]any{"pipeline_id": id}}
}

// run runs the pipeline until it parks and then to its end.
func (g *parkedGroup) run(id string) *models.Run {
	g.t.Helper()
	run := g.start(id)
	return g.finish(run.ID)
}

func (g *parkedGroup) start(id string) *models.Run {
	g.t.Helper()
	run, err := g.eng.RunPipeline(id)
	if err != nil || run.Status != models.RunStatusWaiting {
		g.t.Fatalf("run is %+v, %v, want it to wait", run, err)
	}
	return run
}

func (g *parkedGroup) finish(runID string) *models.Run {
	g.t.Helper()
	sched := NewScheduler(g.eng, g.st, &fakeLeaderElector{leader: true})
	var run *models.Run
	waitFor(g.t, "the run to end", func() bool {
		sched.pollParkedWaits()
		g.eng.bg.Wait()
		run, _ = g.st.GetRun(runID)
		return run != nil && isTerminalRunStatus(run.Status)
	})
	return run
}

func (g *parkedGroup) out(id string) []string {
	g.t.Helper()
	ds, err := readCSVFile(filepath.Join(g.dir, id+"-out.csv"))
	if err != nil {
		g.t.Fatal(err)
	}
	var rows []string
	for _, row := range ds.Rows {
		var cells []string
		for _, c := range slices.Sorted(slices.Values(ds.Columns)) {
			cells = append(cells, fmt.Sprintf("%s=%v", c, row[c]))
		}
		rows = append(rows, strings.Join(cells, " "))
	}
	return rows
}

func (g *parkedGroup) notes() string {
	g.t.Helper()
	data, err := os.ReadFile(g.noted)
	if err != nil {
		g.t.Fatal(err)
	}
	return strings.Join(slices.Sorted(slices.Values(strings.Fields(string(data)))), " ")
}

// records checks that each item, and the group, has one record in the end.
func (g *parkedGroup) records(run *models.Run, node string, want map[string]models.RunStatus) {
	g.t.Helper()
	items, err := g.st.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		g.t.Fatal(err)
	}
	got := map[string]models.RunStatus{}
	for _, it := range items {
		if it.NodeID != node {
			continue
		}
		if _, twice := got[it.InstanceKey]; twice {
			g.t.Errorf("item %s has two records", it.InstanceKey)
		}
		got[it.InstanceKey] = it.Status
	}
	if !maps.Equal(got, want) {
		g.t.Errorf("items of %s ended %v, want %v", node, got, want)
	}
	count := map[string]int{}
	for _, nr := range run.NodeRuns {
		count[nr.NodeID]++
	}
	for id, n := range count {
		if n != 1 {
			g.t.Errorf("node %s has %d records", id, n)
		}
	}
}

func succeededItems(keys ...string) map[string]models.RunStatus {
	want := map[string]models.RunStatus{}
	for _, key := range keys {
		want[key] = models.RunStatusSuccess
	}
	return want
}

// Each item has a called run of its own, no more of them run at once than the
// map allows, and what an item did before the call is not done again.
func TestACallInAGroupRunsOncePerItem(t *testing.T) {
	g := newParkedGroup(t)
	times := filepath.Join(g.dir, "times")
	call := g.child("child", fmt.Sprintf(`
import time
with open(%[1]q, "a") as f: f.write("+")
# The first one waits for a second, however slow the machine is.
for _ in range(600):
    if open(%[1]q).read().count("+") > 1: break
    time.sleep(0.05)
time.sleep(0.2)
with open(%[1]q, "a") as f: f.write("-")
output_data = {"columns": [], "rows": []}
`, times))
	g.create("p", "id\n1\n2\n3\n4\n5\n", g.group("grp", "items", map[string]any{"max_parallel": float64(2)}, call))

	run := g.run("p")
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	rows := g.out("p")
	slices.Sort(rows)
	if len(slices.Compact(rows)) != 5 || !strings.Contains(rows[0], "marked=1 pipeline_id=child status=success") {
		t.Errorf("rows %q", rows)
	}
	if got := g.notes(); got != "1 2 3 4 5" {
		t.Errorf("the node before the call ran for %s", got)
	}
	children, err := g.st.ChildRunIDs(run.ID)
	if err != nil || len(children) != 5 {
		t.Errorf("%d called runs, %v", len(children), err)
	}
	log, _ := os.ReadFile(times)
	at, most := 0, 0
	for _, c := range string(log) {
		if at += 1; c == '-' {
			at -= 2
		}
		most = max(most, at)
	}
	if most != 2 {
		t.Errorf("%d called runs at once, want 2: %s", most, log)
	}
	g.records(run, "grp", succeededItems("key:1", "key:2", "key:3", "key:4", "key:5"))
}

// The items wait in the store: another process takes them over.
func TestAWaitInAGroupGoesOnAfterARestart(t *testing.T) {
	g := newParkedGroup(t)
	gate := filepath.Join(g.dir, "gate")
	g.create("p", "id\n1\n2\n3\n", g.group("grp", "items", map[string]any{},
		models.Node{Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": gate, "poll_interval": "20ms"}}))
	run := g.start("p")
	g.restart()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if run = g.finish(run.ID); run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	// The wait hands on the row it was given, from before the restart.
	if got := g.out("p"); !slices.Equal(got, []string{"id=1 marked=1", "id=2 marked=1", "id=3 marked=1"}) {
		t.Errorf("rows %q", got)
	}
	if got := g.notes(); got != "1 2 3" {
		t.Errorf("the node before the wait ran for %s", got)
	}
	g.records(run, "grp", succeededItems("key:1", "key:2", "key:3"))
}

// A condition decides once, and only the items it sends there wait.
func TestOnlyTheItemsOfOneBranchWait(t *testing.T) {
	g := newParkedGroup(t)
	gate := filepath.Join(g.dir, "gate")
	group := g.group("grp", "items", map[string]any{"max_parallel": float64(1)},
		models.Node{Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": gate, "poll_interval": "20ms"}})
	group.Nodes = append(group.Nodes, models.Node{ID: "odd", Name: "Odd", Type: models.NodeTypeCondition, Config: map[string]any{"expression": `max("id") > 1`}})
	group.Edges = []models.Edge{
		{From: "note", To: "odd"}, {From: "odd", To: "waits", Condition: new(true)},
		{From: "odd", To: "mark", Condition: new(false)}, {From: "waits", To: "mark"},
	}
	g.create("p", "id\n1\n2\n", group)
	run := g.start("p")
	items, err := g.st.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]models.RunStatus{}
	for _, it := range items {
		got[it.InstanceKey] = it.Status
	}
	if want := (map[string]models.RunStatus{"key:1": models.RunStatusSuccess, "key:2": models.RunStatusWaiting}); !maps.Equal(got, want) {
		t.Errorf("while it waits: %v, want %v", got, want)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if run = g.finish(run.ID); run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	if got := g.out("p"); !slices.Equal(got, []string{"id=1 marked=1", "id=2 marked=1"}) {
		t.Errorf("rows %q", got)
	}
}

// An item whose called run failed, or that waited too long, has failed, and
// the map says what that means for the others.
func TestAnItemThatFailsAfterItsWait(t *testing.T) {
	for name, tc := range map[string]struct {
		waiting func(g *parkedGroup) models.Node
		reason  string
	}{
		"the called run fails": {func(g *parkedGroup) models.Node {
			// The second child to start is the one that fails.
			return g.child("child", fmt.Sprintf(`
import os
try:
    os.close(os.open(%[1]q, os.O_CREAT | os.O_EXCL))
except FileExistsError:
    try:
        os.close(os.open(%[1]q + "2", os.O_CREAT | os.O_EXCL))
        raise SystemExit("no such day")
    except FileExistsError:
        pass
output_data = {"columns": [], "rows": []}
`, filepath.Join(g.dir, "first")))
		}, "finished failed"},
	} {
		for policy, want := range map[string]models.RunStatus{"skip": models.RunStatusSuccess, "continue": models.RunStatusFailed, "fail": models.RunStatusFailed} {
			t.Run(name+"/"+policy, func(t *testing.T) {
				g := newParkedGroup(t)
				g.create("p", "id\n1\n2\n3\n", g.group("grp", "items", map[string]any{"on_item_failure": policy, "max_parallel": float64(1)}, tc.waiting(g)))
				run := g.run("p")
				if run.Status != want {
					t.Fatalf("run %s: %s", run.Status, run.Error)
				}
				if want == models.RunStatusFailed && !strings.Contains(run.Error, tc.reason) {
					t.Errorf("error %q", run.Error)
				}
				if policy == "fail" {
					return
				}
				if want == models.RunStatusSuccess {
					if got := g.out("p"); len(got) != 2 {
						t.Errorf("rows %q", got)
					}
				}
				g.records(run, "grp", map[string]models.RunStatus{"key:1": models.RunStatusSuccess, "key:2": models.RunStatusFailed, "key:3": models.RunStatusSuccess})
			})
		}
	}
}

func TestAnItemThatWaitsTooLongFailsAlone(t *testing.T) {
	g := newParkedGroup(t)
	g.create("p", "id\n1\n2\n", g.group("grp", "items", map[string]any{"on_item_failure": "skip"},
		models.Node{Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": filepath.Join(g.dir, "never"), "poll_interval": "20ms", "timeout": "400ms"}}))
	run := g.start("p")
	g.restart() // the time counts from when the items started to wait
	begin := time.Now()
	run = g.finish(run.ID)
	if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, "wait node waits timed out: condition file_exists not met by") {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("it took %s", took)
	}
	g.records(run, "grp", map[string]models.RunStatus{"key:1": models.RunStatusFailed, "key:2": models.RunStatusFailed})
}

func TestACallInAGroupInAGroup(t *testing.T) {
	g := newParkedGroup(t)
	inner := g.group("inner", "note", map[string]any{}, g.child("child", `output_data = {"columns": [], "rows": []}`))
	outer := g.group("outer", "items", map[string]any{}, inner)
	outer.Nodes[1].ID = "inner"
	outer.Nodes[0].Config["script"] = `output_data = {"columns": ["id"], "rows": [{"id": str(rows[0]["id"]) + s} for s in "xy"]}`
	outer.Edges = []models.Edge{{From: "note", To: "inner"}, {From: "inner", To: "mark"}}
	g.create("p", "id\n1\n2\n", outer)
	run := g.run("p")
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	rows := g.out("p")
	slices.Sort(rows)
	if len(slices.Compact(rows)) != 4 {
		t.Errorf("rows %q", rows)
	}
	if got := g.notes(); got != "1x 1y 2x 2y" {
		t.Errorf("the node before the call ran for %s", got)
	}
	g.records(run, "inner", succeededItems("outer/key:1/key:1x", "outer/key:1/key:1y", "outer/key:2/key:2x", "outer/key:2/key:2y"))
	g.records(run, "outer", succeededItems("key:1", "key:2"))
}

// The group fails once while an item waits and once after the wait. What has
// ended is not done again, and the item that waits is left alone.
func TestAGroupIsTriedAgainAroundItsWait(t *testing.T) {
	g := newParkedGroup(t)
	gate := filepath.Join(g.dir, "gate")
	group := g.group("grp", "items", map[string]any{"max_parallel": float64(3)},
		models.Node{Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": gate, "poll_interval": "20ms"}})
	group.Config["max_retries"], group.Config["retry_delay"] = float64(2), float64(10)
	failOnce := func(node int, before string) {
		script := group.Nodes[node].Config["script"].(string)
		group.Nodes[node].Config["script"] = script + fmt.Sprintf(`
import os, time
if rows[0]["id"] in (2, "2") and not os.path.exists(%[1]q):
    open(%[1]q, "w").close()
    %[2]s
    raise SystemExit("not this time")
`, filepath.Join(g.dir, fmt.Sprint("failed", node)), before)
	}
	failOnce(0, "time.sleep(0.4)") // until item 3 waits
	failOnce(2, "pass")
	group.Nodes = append(group.Nodes, models.Node{ID: "gated", Name: "Gated", Type: models.NodeTypeCondition, Config: map[string]any{"expression": `max("id") > 1`}})
	group.Edges = []models.Edge{
		{From: "note", To: "gated"}, {From: "gated", To: "waits", Condition: new(true)},
		{From: "gated", To: "mark", Condition: new(false)}, {From: "waits", To: "mark"},
	}
	g.create("p", "id\n1\n2\n3\n", group)

	run := g.start("p")
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if run = g.finish(run.ID); run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	if got := g.out("p"); !slices.Equal(got, []string{"id=1 marked=1", "id=2 marked=1", "id=3 marked=1"}) {
		t.Errorf("rows %q", got)
	}
	if got := g.notes(); got != "1 2 2 3" {
		t.Errorf("the node before the wait ran for %s", got)
	}
	items, err := g.st.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var records []string
	for _, it := range items {
		records = append(records, fmt.Sprintf("%s %d %s", it.InstanceKey, it.NodeAttempt, it.Status))
	}
	want := []string{
		"key:1 0 success", "key:1 1 success", "key:1 2 success",
		"key:2 0 failed", "key:2 1 failed", "key:2 2 success",
		"key:3 1 success", "key:3 2 success",
	}
	if slices.Sort(records); !slices.Equal(records, want) {
		t.Errorf("records %q, want %q", records, want)
	}
	// Item 3 started twice: at first, and when its wait was over.
	if n := strings.Count(messages(t, g.st, run.ID), "(key=key:3): starting"); n != 2 {
		t.Errorf("item 3 started %d times", n)
	}
}

// The item whose called run failed calls again when the group is tried again,
// in whichever process that is, and the other items keep what they have.
func TestARetryOfAGroupCallsAgainForTheItemThatFailed(t *testing.T) {
	for _, policy := range []string{"continue", "fail"} {
		t.Run(policy, func(t *testing.T) {
			g := newParkedGroup(t)
			// One at a time, so the second run that starts is that of item 2.
			call := g.child("child", fmt.Sprintf(`
with open(%[1]q, "a") as f: f.write("x")
if len(open(%[1]q).read()) == 2: raise SystemExit("not this time")
output_data = {"columns": [], "rows": []}
`, filepath.Join(g.dir, "count")))
			group := g.group("grp", "items", map[string]any{"on_item_failure": policy, "max_parallel": float64(1)}, call)
			group.Config["max_retries"], group.Config["retry_delay"] = float64(1), float64(1)
			g.create("p", "id\n1\n2\n3\n", group)
			run := g.run("p")
			if run.Status != models.RunStatusSuccess {
				t.Fatalf("run %s: %s", run.Status, run.Error)
			}
			if rows := g.out("p"); len(rows) != 3 {
				t.Errorf("rows %q", rows)
			}
			if ids, err := g.st.ChildRunIDs(run.ID); err != nil || len(ids) != 4 {
				t.Errorf("%d runs were started, %v, want 4", len(ids), err)
			}
		})
	}
}

// What fails is the node after the call, so the called run is not repeated.
func TestARetryOfAGroupKeepsACalledRunThatSucceeded(t *testing.T) {
	g := newParkedGroup(t)
	call := g.child("child", `output_data = {"columns": [], "rows": []}`)
	group := g.group("grp", "items", map[string]any{"on_item_failure": "continue", "max_parallel": float64(1)}, call)
	group.Config["max_retries"], group.Config["retry_delay"] = float64(1), float64(1)
	group.Nodes[2].Config["script"] = fmt.Sprintf(`
with open(%[1]q, "a") as f: f.write("x")
if len(open(%[1]q).read()) == 1: raise SystemExit("not this time")
output_data = {"columns": ["id"], "rows": [{"id": 1}]}
`, filepath.Join(g.dir, "count"))
	g.create("p", "id\n1\n2\n", group)
	run := g.run("p")
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	if ids, err := g.st.ChildRunIDs(run.ID); err != nil || len(ids) != 2 {
		t.Errorf("%d runs were started, %v, want 2", len(ids), err)
	}
}

// The wait of an item is over by the time its group is tried again.
func TestAnItemGoesOnInTheRetryOfItsGroup(t *testing.T) {
	g := newParkedGroup(t)
	gate := filepath.Join(g.dir, "gate")
	group := g.group("grp", "items", map[string]any{"max_parallel": float64(2)}, g.waitForFile("gate", "1h"))
	group.Config["max_retries"], group.Config["retry_delay"] = float64(1), float64(10)
	group.Nodes[0].Config["script"] = group.Nodes[0].Config["script"].(string) + fmt.Sprintf(`
import os, time
if rows[0]["id"] in (2, "2") and not os.path.exists(%[1]q):
    time.sleep(0.4)
    open(%[1]q, "w").close()
    raise ValueError("not this time")
`, gate)
	g.create("p", "id\n1\n2\n", group)
	run, err := g.eng.RunPipeline("p")
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run is %+v, %v", run, err)
	}
	if got := g.notes(); got != "1 2 2" {
		t.Errorf("the node before the wait ran for %s", got)
	}
	items, err := g.st.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var records []string
	for _, it := range items {
		records = append(records, fmt.Sprintf("%s %d %s", it.InstanceKey, it.NodeAttempt, it.Status))
	}
	if slices.Sort(records); !slices.Equal(records, []string{"key:1 1 success", "key:2 0 failed", "key:2 1 success"}) {
		t.Errorf("records %q", records)
	}
}

func TestSeveralWaitsAreAskedAsOftenAsTheMostUrgent(t *testing.T) {
	now := time.Now()
	got := parkOnAny("grp", []*WaitParkError{
		{NodeID: "a", Poll: time.Minute, Deadline: now.Add(time.Hour)},
		{NodeID: "b", Poll: time.Second, Deadline: now.Add(2 * time.Hour)},
		{NodeID: "c", Poll: time.Hour, Deadline: now.Add(time.Minute)},
	})
	if got.NodeID != "grp" || got.Poll != time.Second || !got.Deadline.Equal(now.Add(time.Minute)) || len(got.Condition.Any) != 3 {
		t.Errorf("parked on %+v", got)
	}
}

// What an item had done at its first wait is not stored again at its second.
func TestAnItemThatWaitsTwice(t *testing.T) {
	g := newParkedGroup(t)
	writes := &artifactWrites{LocalDiskArtifactStore: NewLocalDiskArtifactStore(filepath.Join(g.dir, "artifacts")), count: map[string]int{}}
	g.eng.ArtifactStore = writes
	waitNode := func(gate string) models.Node {
		return models.Node{Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": filepath.Join(g.dir, gate), "poll_interval": "20ms"}}
	}
	group := g.group("grp", "items", map[string]any{}, waitNode("one"))
	second := waitNode("two")
	second.ID, second.Name = "again", "Again"
	group.Nodes = append(group.Nodes, second)
	group.Edges = []models.Edge{{From: "note", To: "waits"}, {From: "waits", To: "again"}, {From: "again", To: "mark"}}
	g.create("p", "id\n1\n", group)
	run := g.start("p")
	if err := os.WriteFile(filepath.Join(g.dir, "one"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sched := NewScheduler(g.eng, g.st, &fakeLeaderElector{leader: true})
	waitFor(t, "the second wait", func() bool {
		sched.pollParkedWaits()
		g.eng.bg.Wait()
		return writes.count["waits"] == 1
	})
	if err := os.WriteFile(filepath.Join(g.dir, "two"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if run = g.finish(run.ID); run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	if got := g.out("p"); !slices.Equal(got, []string{"id=1 marked=1"}) {
		t.Errorf("rows %q", got)
	}
	if writes.count["note"] != 1 {
		t.Errorf("the output of the first node was stored %d times", writes.count["note"])
	}
}

// branches is a pipeline whose source has the given nodes after it, each with
// a sink of its own.
func (g *parkedGroup) branches(nodes ...models.Node) {
	g.t.Helper()
	now := time.Now().UTC()
	p := &models.Pipeline{ID: "p", Name: "p", Enabled: true, CreatedAt: now, UpdatedAt: now, Nodes: []models.Node{
		{ID: "items", Name: "Items", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": writeCSV(g.t, g.dir, "in.csv", "id\n1\n"), "format": "csv"}},
	}}
	for _, n := range nodes {
		n.Name = n.ID
		p.Nodes = append(p.Nodes, n, models.Node{ID: n.ID + "-sink", Name: n.ID + " sink", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": filepath.Join(g.dir, n.ID+"-out.csv"), "format": "csv"}})
		p.Edges = append(p.Edges, models.Edge{From: "items", To: n.ID}, models.Edge{From: n.ID, To: n.ID + "-sink"})
	}
	if err := g.st.CreatePipeline(p); err != nil {
		g.t.Fatal(err)
	}
}

func (g *parkedGroup) waitForFile(id, timeout string) models.Node {
	return models.Node{ID: id, Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": filepath.Join(g.dir, id), "poll_interval": "20ms", "timeout": timeout}}
}

func (g *parkedGroup) open(id string) {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(g.dir, id), nil, 0o600); err != nil {
		g.t.Fatal(err)
	}
}

// A node that waits holds back what comes after it and nothing else: another
// branch runs to its end, in whatever order the waits are over.
func TestAWaitHoldsBackOnlyItsOwnBranch(t *testing.T) {
	t.Run("one first", func(t *testing.T) { testBranchesThatWait(t, "one", "two") })
	t.Run("two first", func(t *testing.T) { testBranchesThatWait(t, "two", "one") })
}

func testBranchesThatWait(t *testing.T, first, second string) {
	g := newParkedGroup(t)
	slow := models.Node{ID: "slow", Type: models.NodeTypeCode, Config: map[string]any{"script": "import time; time.sleep(0.4)\noutput_data = {\"columns\": columns, \"rows\": rows}"}}
	g.branches(g.waitForFile("one", "1h"), g.waitForFile("two", "1h"), slow)
	run := g.start("p")
	if _, err := os.Stat(filepath.Join(g.dir, "slow-out.csv")); err != nil {
		t.Error("the branch that does not wait has not ended")
	}
	time.Sleep(300 * time.Millisecond)
	sched := NewScheduler(g.eng, g.st, &fakeLeaderElector{leader: true})
	g.open(first)
	waitFor(t, "the branch of "+first, func() bool {
		sched.pollParkedWaits()
		g.eng.bg.Wait()
		_, err := os.Stat(filepath.Join(g.dir, first+"-out.csv"))
		return err == nil
	})
	parked, err := g.st.ListDueParkedWaits(time.Now().Add(time.Hour), 10)
	if err != nil || len(parked) != 1 || parked[0].NodeID != second {
		t.Fatalf("parked at %+v, %v, want %s", parked, err, second)
	}
	// Woken for the first, the second keeps the deadline it had.
	if run, err = g.st.GetRun(run.ID); err != nil {
		t.Fatal(err)
	}
	started := run.NodeRuns[slices.IndexFunc(run.NodeRuns, func(nr models.NodeRun) bool { return nr.NodeID == second })].StartedAt
	if got, want := parked[0].ExpiresAt, started.Add(time.Hour); got.Sub(want).Abs() > 100*time.Millisecond {
		t.Errorf("the wait ends at %s, want %s", got, want)
	}
	g.open(second)
	if run = g.finish(run.ID); run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	g.records(run, "", map[string]models.RunStatus{})
}

func TestOneOfTwoWaitsIsOverTime(t *testing.T) {
	g := newParkedGroup(t)
	g.branches(g.waitForFile("one", "1h"), g.waitForFile("two", "300ms"))
	run := g.finish(g.start("p").ID)
	if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, "wait node two timed out: condition file_exists not met by") {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
}

// A run in which a node has failed does not wait first to say so.
func TestARunFailsWhileANodeOfItWaits(t *testing.T) {
	g := newParkedGroup(t)
	g.branches(g.waitForFile("one", "1h"), models.Node{ID: "bad", Type: models.NodeTypeCode, Config: map[string]any{"script": "import time; time.sleep(0.3)\nraise ValueError('no such table')"}})
	run, _ := g.eng.RunPipeline("p")
	if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, "no such table") {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
}

// A wait that parked in its second attempt goes on in that one.
func TestAWokenNodeGoesOnWithTheAttemptThatWaited(t *testing.T) {
	st, eng, dir := waitTestEngine(t)
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	mkWaitPipeline(t, st, dir, "p", "", map[string]any{"condition": "pipeline", "pipeline_id": "late", "poll_interval": "20ms", "max_retries": float64(1), "retry_delay": float64(500)})
	id, err := eng.RunPipelineAsync("p")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first attempt to fail", func() bool {
		run, err := st.GetRun(id)
		return err == nil && slices.ContainsFunc(run.NodeRuns, func(nr models.NodeRun) bool { return nr.Status == models.RunStatusFailed })
	})
	mkChildPipeline(t, st, dir, "late")
	waitFor(t, "the second attempt to park", func() bool {
		run, err := st.GetRun(id)
		return err == nil && run.Status == models.RunStatusWaiting
	})
	if _, err := eng.RunPipeline("late"); err != nil {
		t.Fatal(err)
	}
	run := drainUntilTerminal(t, eng, st, id)
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	var got []string
	for _, nr := range run.NodeRuns {
		if nr.NodeID == "gate" {
			got = append(got, fmt.Sprintf("%d %s", nr.Attempt, nr.Status))
		}
	}
	if slices.Sort(got); !slices.Equal(got, []string{"0 failed", "1 success"}) {
		t.Errorf("attempts %q", got)
	}
}
