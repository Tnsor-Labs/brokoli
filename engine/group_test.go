package engine

// Tests for a mapped `group` node (ADR-050 phase 2, #968): a real run of a
// group whose subgraph transforms each item, both collect modes, and the
// validator accepting a sound group while refusing each shape PR 1 does not
// run yet -- both directions, as CONTRIBUTING requires.

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// A subgraph entry node: doubles n and passes path through.
const groupDoubleScript = `
output_data = {"columns": ["path", "n"], "rows": [{"path": rows[0]["path"], "n": int(rows[0]["n"]) * 2}]}
`

// A subgraph terminal node: marks the row it received, proving the entry's
// output threaded into it along the inner edge.
const groupMarkScript = `
output_data = {"columns": ["path", "n", "seen"], "rows": [{"path": rows[0]["path"], "n": rows[0]["n"], "seen": 1}]}
`

// groupPipeline builds: a CSV source -> a mapped group (two-node subgraph:
// double then mark) -> an optional CSV sink. ir_version is 2.3.
func groupPipeline(t *testing.T, id, filesCSV, outPath, collect string) *models.Pipeline {
	t.Helper()
	inner := []models.Node{
		{ID: "dbl", Type: models.NodeTypeCode, Name: "Double", Config: map[string]any{"script": groupDoubleScript, "timeout": float64(60)}},
		{ID: "mark", Type: models.NodeTypeCode, Name: "Mark", Config: map[string]any{"script": groupMarkScript, "timeout": float64(60)}},
	}
	innerEdges := []models.Edge{{From: "dbl", To: "mark"}}
	nodes := []models.Node{
		{ID: "files", Type: models.NodeTypeSourceFile, Name: "Files", Config: map[string]any{"path": filesCSV, "format": "csv"}},
		{
			ID: "grp", Type: models.NodeTypeGroup, Name: "Per row",
			Config:  map[string]any{"map": map[string]any{"over": "files", "key": "path"}},
			Collect: collect,
			Nodes:   inner,
			Edges:   innerEdges,
		},
	}
	edges := []models.Edge{{From: "files", To: "grp"}}
	if outPath != "" {
		nodes = append(nodes, models.Node{ID: "sink", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": outPath, "format": "csv"}})
		edges = append(edges, models.Edge{From: "grp", To: "sink"})
	}
	return &models.Pipeline{ID: id, Name: id, IRVersion: models.IRGroupsVersion, Nodes: nodes, Edges: edges, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
}

func TestGroupMapsSubgraphOverItemsAndUnions(t *testing.T) {
	real := newExpansionTestStore(t, "group-union").(*store.SQLiteStore)
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\nc,3\n")
	outPath := filepath.Join(dir, "out.csv")
	p := groupPipeline(t, "group-union", filesCSV, outPath, models.CollectUnion)
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %v, err = %v", run, err)
	}
	ds, err := readCSVFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Rows) != 3 {
		t.Fatalf("collect:union output rows = %d, want 3 (one per item)", len(ds.Rows))
	}
	// Each item ran the whole subgraph: n doubled (Double) and seen set
	// (Mark, fed Double's output), unioned across the three items.
	got := map[string]string{}
	for _, row := range ds.Rows {
		got[toStr(row["path"])] = toStr(row["n"]) + "/" + toStr(row["seen"])
	}
	want := map[string]string{"a": "2/1", "b": "4/1", "c": "6/1"}
	for path, w := range want {
		if got[path] != w {
			t.Errorf("item %q => n/seen %q, want %q (all: %v)", path, got[path], w, got)
		}
	}

	// One durable per-item instance was recorded, keyed by the path column.
	instances, err := real.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 3 {
		t.Fatalf("expansion instances = %d, want 3", len(instances))
	}
}

func TestGroupCollectNoneYieldsEmptyButStillRuns(t *testing.T) {
	real := newExpansionTestStore(t, "group-none").(*store.SQLiteStore)
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\n")
	outPath := filepath.Join(dir, "out.csv")
	p := groupPipeline(t, "group-none", filesCSV, outPath, models.CollectNone)
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %v, err = %v", run, err)
	}
	// collect:none yields an empty dataset, so the sink writes an empty
	// (headerless) file; readCSVFile reports EOF for that, which is zero
	// rows, not a failure.
	if ds, err := readCSVFile(outPath); err == nil && len(ds.Rows) != 0 {
		t.Fatalf("collect:none output rows = %d, want 0", len(ds.Rows))
	}
	// The subgraph still ran for every item: both instances recorded.
	instances, err := real.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 2 {
		t.Fatalf("collect:none instances = %d, want 2 (the subgraph still ran)", len(instances))
	}
}

func TestGroupValidationAcceptsSoundAndRefusesUnsupported(t *testing.T) {
	sound := func() models.Node {
		return models.Node{
			ID: "grp", Type: models.NodeTypeGroup, Name: "G",
			Config:  map[string]any{"map": map[string]any{"over": "src"}},
			Collect: models.CollectUnion,
			Nodes: []models.Node{
				{ID: "a", Type: models.NodeTypeCode, Name: "A", Config: map[string]any{"script": "x"}},
				{ID: "b", Type: models.NodeTypeCode, Name: "B", Config: map[string]any{"script": "x"}},
			},
			Edges: []models.Edge{{From: "a", To: "b"}},
		}
	}

	// Accept: a sound group produces no messages.
	if errs := mappedGroupErrors(sound()); len(errs) != 0 {
		t.Fatalf("sound group rejected: %v", errs)
	}

	// Accept: a group whose subgraph routes on a condition (entry condition,
	// two branches reconverging at one terminal, conditional edges leaving
	// the condition) is sound -- per-item routing is supported now.
	tru, fls := true, false
	conditional := models.Node{
		ID: "grp", Type: models.NodeTypeGroup, Name: "G",
		Config:  map[string]any{"map": map[string]any{"over": "src"}},
		Collect: models.CollectUnion,
		Nodes: []models.Node{
			{ID: "chk", Type: models.NodeTypeCondition, Name: "Chk", Config: map[string]any{"expression": "always_true"}},
			{ID: "hi", Type: models.NodeTypeCode, Name: "Hi", Config: map[string]any{"script": "x"}},
			{ID: "lo", Type: models.NodeTypeCode, Name: "Lo", Config: map[string]any{"script": "x"}},
			{ID: "merge", Type: models.NodeTypeCode, Name: "Merge", Config: map[string]any{"script": "x"}},
		},
		Edges: []models.Edge{
			{From: "chk", To: "hi", Condition: &tru},
			{From: "chk", To: "lo", Condition: &fls},
			{From: "hi", To: "merge"},
			{From: "lo", To: "merge"},
		},
	}
	if errs := mappedGroupErrors(conditional); len(errs) != 0 {
		t.Fatalf("sound conditional group rejected: %v", errs)
	}

	// Accept: a group whose subgraph contains another mapped group (nested
	// mapping). The inner group maps over a sibling inner node's output and
	// is validated by the same rules, recursively.
	nested := models.Node{
		ID: "outer", Type: models.NodeTypeGroup, Name: "Outer",
		Config:  map[string]any{"map": map[string]any{"over": "src"}},
		Collect: models.CollectList,
		Nodes: []models.Node{
			{ID: "entry", Type: models.NodeTypeCode, Name: "Entry", Config: map[string]any{"script": "x"}},
			{
				ID: "inner", Type: models.NodeTypeGroup, Name: "Inner",
				Config:  map[string]any{"map": map[string]any{"over": "entry"}},
				Collect: models.CollectUnion,
				Nodes:   []models.Node{{ID: "w", Type: models.NodeTypeCode, Name: "W", Config: map[string]any{"script": "x"}}},
			},
		},
		Edges: []models.Edge{{From: "entry", To: "inner"}},
	}
	if errs := mappedGroupErrors(nested); len(errs) != 0 {
		t.Fatalf("sound nested group rejected: %v", errs)
	}

	cases := map[string]struct {
		mutate func(n *models.Node)
		want   string
	}{
		"no map block":   {func(n *models.Node) { delete(n.Config, "map") }, "needs a 'map' block"},
		"bad collect":    {func(n *models.Node) { n.Collect = "zip" }, "collect must be"},
		"empty subgraph": {func(n *models.Node) { n.Nodes = nil }, "at least one inner node"},
		"routing label not from condition": {func(n *models.Node) {
			tru := true
			n.Edges = []models.Edge{{From: "a", To: "b", Condition: &tru}}
		}, "does not leave a condition node"},
		// A malformed inner group is refused with its own message carried
		// under the outer group's name, however deep it is.
		"malformed nested group": {func(n *models.Node) { n.Nodes[1].Type = models.NodeTypeGroup }, "Node \"G\" > Node \"B\""},
		"inner leaf maps": {func(n *models.Node) {
			n.Nodes[1].Config = map[string]any{"map": map[string]any{"over": "a"}}
		}, "only an inner group maps"},
		"unknown inner edge": {func(n *models.Node) { n.Edges = []models.Edge{{From: "a", To: "ghost"}} }, "unknown node"},
		"two terminals":      {func(n *models.Node) { n.Edges = nil }, "exactly one terminal"},
	}
	for name, tc := range cases {
		n := sound()
		tc.mutate(&n)
		errs := mappedGroupErrors(n)
		if !containsSubstr(errs, tc.want) {
			t.Errorf("%s: errors = %v, want one containing %q", name, errs, tc.want)
		}
	}
}

const groupSameRows = `output_data = {"columns": ["path", "n"], "rows": rows}`

// diamond is a group in which "last" gets what each of the branches returns.
func diamond(last models.Node, routed bool, branches ...string) models.Node {
	n := models.Node{
		ID: "grp", Type: models.NodeTypeGroup, Name: "G", Collect: models.CollectUnion,
		Config: map[string]any{"map": map[string]any{"over": "files", "key": "path"}},
		Nodes:  []models.Node{{ID: "first", Type: models.NodeTypeCondition, Name: "First", Config: map[string]any{"expression": `max("n") >= 3`}}},
	}
	for i, id := range branches {
		n.Nodes = append(n.Nodes, models.Node{ID: id, Type: models.NodeTypeCode, Name: id, Config: map[string]any{"script": groupSameRows}})
		in := models.Edge{From: "first", To: id}
		if taken := i == 0; routed {
			in.Condition = &taken
		}
		n.Edges = append(n.Edges, in, models.Edge{From: id, To: last.ID})
	}
	n.Nodes = append(n.Nodes, last)
	return n
}

func lastGate() models.Node {
	return models.Node{ID: "last", Type: models.NodeTypeContractGate, Name: "Last", Config: map[string]any{"contract": map[string]any{
		"ir_version": "1.0",
		"contract":   map[string]any{"id": "files", "version": "1"},
		"input":      map[string]any{"kind": "record-stream"},
		"rules": []any{map[string]any{
			"id": "unique-path", "kind": "stream", "path": "$.path",
			"predicate": map[string]any{"op": "unique"},
			"on_breach": map[string]any{"action": "reject"},
		}},
	}}}
}

func TestTheNodesOfAGroupHaveTheInputsTheyRead(t *testing.T) {
	join := models.Node{ID: "last", Type: models.NodeTypeJoin, Name: "Last", Config: map[string]any{"left_key": "path", "right_key": "path"}}
	gate := lastGate()
	alone := func(n models.Node) models.Node {
		g := diamond(n, false)
		g.Nodes = g.Nodes[1:]
		return g
	}
	for name, tc := range map[string]struct {
		group models.Node
		want  string
	}{
		"a join of two":                     {diamond(join, false, "a", "b"), ""},
		"a join of three":                   {diamond(join, false, "a", "b", "c"), `Node "G" > Node "Last" (join) must have exactly 2 inputs, got 3`},
		"a join of three, with branches":    {diamond(join, true, "a", "b", "c"), `Node "G" > Node "Last" (join) must have exactly 2 inputs, got 3`},
		"a join that only gets the item":    {alone(join), `Node "G" > Node "Last" (join) must have exactly 2 inputs, got 1`},
		"a gate that gets the item":         {alone(gate), ""},
		"a gate of one":                     {diamond(gate, false, "a"), ""},
		"a gate of two":                     {diamond(gate, false, "a", "b"), `Node "G" > Node "Last" (contract_gate) must have exactly 1 input, got 2`},
		"a gate in which two branches meet": {diamond(gate, true, "a", "b"), ""},
	} {
		var got []string
		for _, e := range mappedGroupErrors(tc.group) {
			if strings.Contains(e, "must have exactly") && strings.Contains(e, "input") && strings.Contains(e, "Last") {
				got = append(got, e)
			}
		}
		if strings.Join(got, "|") != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Two branches may meet in a node that reads one input. If an item has two
// inputs for it after all, the run says so and loses no rows.
func TestAGroupsNodeThatReadsOneInputGetsOnePerItem(t *testing.T) {
	gate := lastGate()
	for name, extra := range map[string][]models.Edge{"one": nil, "two": {{From: "always", To: "last"}}} {
		t.Run(name, func(t *testing.T) {
			real := newExpansionTestStore(t, "group-inputs-"+name).(*store.SQLiteStore)
			dir := t.TempDir()
			out := filepath.Join(dir, "out.csv")
			g := diamond(gate, true, "a", "b")
			if extra != nil {
				g.Nodes = append([]models.Node{{ID: "always", Type: models.NodeTypeCode, Name: "Always", Config: map[string]any{"script": groupSameRows}}}, g.Nodes...)
				g.Edges = append(g.Edges, models.Edge{From: "always", To: "first"})
				g.Edges = append(g.Edges, extra...)
			}
			p := condGroupPipeline(t, "group-inputs-"+name, writeCSV(t, dir, "files.csv", "path,n\nx,1\ny,9\n"), out, g.Nodes, g.Edges)
			if err := real.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			run, err := drainEngineOnCleanup(t, NewEngine(real)).RunPipeline(p.ID)
			if extra != nil {
				if run == nil || run.Status != models.RunStatusFailed {
					t.Fatalf("run = %+v, err = %v; it cannot have succeeded with the rows of both inputs", run, err)
				}
				if msg := run.Error; !strings.Contains(msg, `Node "Last" (contract_gate) must have exactly 1 input, got 2`) {
					t.Errorf("the run says %s", msg)
				}
				return
			}
			if err != nil || run.Status != models.RunStatusSuccess {
				t.Fatalf("run = %+v, err = %v", run, err)
			}
			if ds, err := readCSVFile(out); err != nil || len(ds.Rows) != 2 {
				t.Errorf("%v, %v", ds, err)
			}
		})
	}
}

// A subgraph that tags each item's row with the branch it was routed down.
const groupBranchHi = `
output_data = {"columns": ["path", "n", "branch"], "rows": [{"path": rows[0]["path"], "n": rows[0]["n"], "branch": "hi"}]}
`
const groupBranchLo = `
output_data = {"columns": ["path", "n", "branch"], "rows": [{"path": rows[0]["path"], "n": rows[0]["n"], "branch": "lo"}]}
`
const groupPassThrough = `
output_data = {"columns": ["path", "n", "branch"], "rows": rows}
`

// condGroupPipeline builds a CSV source -> mapped group -> CSV sink, where
// the group's subgraph is the given inner nodes/edges.
func condGroupPipeline(t *testing.T, id, filesCSV, outPath string, inner []models.Node, innerEdges []models.Edge) *models.Pipeline {
	t.Helper()
	nodes := []models.Node{
		{ID: "files", Type: models.NodeTypeSourceFile, Name: "Files", Config: map[string]any{"path": filesCSV, "format": "csv"}},
		{
			ID: "grp", Type: models.NodeTypeGroup, Name: "Route per row",
			Config:  map[string]any{"map": map[string]any{"over": "files", "key": "path"}},
			Collect: models.CollectUnion,
			Nodes:   inner,
			Edges:   innerEdges,
		},
		{ID: "sink", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": outPath, "format": "csv"}},
	}
	edges := []models.Edge{{From: "files", To: "grp"}, {From: "grp", To: "sink"}}
	return &models.Pipeline{ID: id, Name: id, IRVersion: models.IRGroupsVersion, Nodes: nodes, Edges: edges, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
}

// A condition inside a group routes each item down one of two branches that
// reconverge at the terminal: the taken branch runs, the other is skipped,
// and the terminal sees exactly the active branch's output. Each item is
// routed on its own value, proving the routing is per item, not per run.
func TestGroupConditionRoutesEachItemAndReconverges(t *testing.T) {
	real := newExpansionTestStore(t, "group-diamond").(*store.SQLiteStore)
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\nc,3\nd,5\n")
	outPath := filepath.Join(dir, "out.csv")
	tru, fls := true, false
	inner := []models.Node{
		{ID: "chk", Type: models.NodeTypeCondition, Name: "n>=3?", Config: map[string]any{"expression": `max("n") >= 3`}},
		{ID: "hi", Type: models.NodeTypeCode, Name: "Hi", Config: map[string]any{"script": groupBranchHi, "timeout": float64(60)}},
		{ID: "lo", Type: models.NodeTypeCode, Name: "Lo", Config: map[string]any{"script": groupBranchLo, "timeout": float64(60)}},
		{ID: "merge", Type: models.NodeTypeCode, Name: "Merge", Config: map[string]any{"script": groupPassThrough, "timeout": float64(60)}},
	}
	innerEdges := []models.Edge{
		{From: "chk", To: "hi", Condition: &tru},
		{From: "chk", To: "lo", Condition: &fls},
		{From: "hi", To: "merge"},
		{From: "lo", To: "merge"},
	}
	p := condGroupPipeline(t, "group-diamond", filesCSV, outPath, inner, innerEdges)
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %v, err = %v", run, err)
	}
	ds, err := readCSVFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Rows) != 4 {
		t.Fatalf("union output rows = %d, want 4 (every item reconverges at the terminal)", len(ds.Rows))
	}
	got := map[string]string{}
	for _, row := range ds.Rows {
		got[toStr(row["path"])] = toStr(row["branch"])
	}
	// n<3 -> lo, n>=3 -> hi, decided per item.
	want := map[string]string{"a": "lo", "b": "lo", "c": "hi", "d": "hi"}
	for path, w := range want {
		if got[path] != w {
			t.Errorf("item %q routed to %q, want %q (all: %v)", path, got[path], w, got)
		}
	}
}

// A condition with a single branch to the terminal filters items: when it
// routes away, the terminal is skipped and the item contributes nothing to
// the union. So the group is a per-item filter.
func TestGroupConditionFiltersItemsWhenTerminalIsSkipped(t *testing.T) {
	real := newExpansionTestStore(t, "group-filter").(*store.SQLiteStore)
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\nc,3\nd,9\n")
	outPath := filepath.Join(dir, "out.csv")
	tru := true
	inner := []models.Node{
		{ID: "gate", Type: models.NodeTypeCondition, Name: "keep n>=3?", Config: map[string]any{"expression": `max("n") >= 3`}},
		{ID: "keep", Type: models.NodeTypeCode, Name: "Keep", Config: map[string]any{"script": groupBranchHi, "timeout": float64(60)}},
	}
	innerEdges := []models.Edge{{From: "gate", To: "keep", Condition: &tru}}
	p := condGroupPipeline(t, "group-filter", filesCSV, outPath, inner, innerEdges)
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %v, err = %v", run, err)
	}
	ds, err := readCSVFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	// Only c (3) and d (9) pass the gate; a (1) and b (2) are filtered out.
	if len(ds.Rows) != 2 {
		t.Fatalf("filtered union rows = %d, want 2 (only items with n>=3 survive)", len(ds.Rows))
	}
	kept := map[string]bool{}
	for _, row := range ds.Rows {
		kept[toStr(row["path"])] = true
	}
	if !kept["c"] || !kept["d"] || kept["a"] || kept["b"] {
		t.Errorf("kept = %v, want exactly c and d", kept)
	}
	// Every item still ran its gate: four durable instances recorded, even
	// the two that produced nothing.
	instances, err := real.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 4 {
		t.Fatalf("instances = %d, want 4 (the gate ran for every item)", len(instances))
	}
}

// Inner-subgraph scripts for nested mapping: the outer item (a region) is
// expanded into two partitions, then each partition is tagged.
const groupPartitionsScript = `
output_data = {"columns": ["r", "p"], "rows": [{"r": rows[0]["r"], "p": rows[0]["r"] + "1"}, {"r": rows[0]["r"], "p": rows[0]["r"] + "2"}]}
`
const groupTagScript = `
output_data = {"columns": ["r", "p", "tag"], "rows": [{"r": rows[0]["r"], "p": rows[0]["p"], "tag": 1}]}
`

// A group inside a group nests the mapping: the outer group maps per region,
// and its subgraph derives each region's partitions and maps an inner group
// over them. The union of both levels is the cross product, proving the
// inner group ran once per (region, partition).
func TestGroupNestedMappingMapsInnerPerOuterItem(t *testing.T) {
	real := newExpansionTestStore(t, "group-nested").(*store.SQLiteStore)
	dir := t.TempDir()
	regionsCSV := writeCSV(t, dir, "regions.csv", "r\na\nb\n")
	outPath := filepath.Join(dir, "out.csv")

	innerGroup := models.Node{
		ID: "perpart", Type: models.NodeTypeGroup, Name: "Per partition",
		Config:  map[string]any{"map": map[string]any{"over": "parts", "key": "p"}},
		Collect: models.CollectUnion,
		Nodes:   []models.Node{{ID: "tag", Type: models.NodeTypeCode, Name: "Tag", Config: map[string]any{"script": groupTagScript, "timeout": float64(60)}}},
	}
	outerInner := []models.Node{
		{ID: "parts", Type: models.NodeTypeCode, Name: "Partitions", Config: map[string]any{"script": groupPartitionsScript, "timeout": float64(60)}},
		innerGroup,
	}
	outerInnerEdges := []models.Edge{{From: "parts", To: "perpart"}}

	nodes := []models.Node{
		{ID: "regions", Type: models.NodeTypeSourceFile, Name: "Regions", Config: map[string]any{"path": regionsCSV, "format": "csv"}},
		{
			ID: "perregion", Type: models.NodeTypeGroup, Name: "Per region",
			Config:  map[string]any{"map": map[string]any{"over": "regions", "key": "r"}},
			Collect: models.CollectUnion,
			Nodes:   outerInner,
			Edges:   outerInnerEdges,
		},
		{ID: "sink", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": outPath, "format": "csv"}},
	}
	edges := []models.Edge{{From: "regions", To: "perregion"}, {From: "perregion", To: "sink"}}
	p := &models.Pipeline{ID: "group-nested", Name: "group-nested", IRVersion: models.IRGroupsVersion, Nodes: nodes, Edges: edges, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %v, err = %v", run, err)
	}
	ds, err := readCSVFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	// 2 regions x 2 partitions each = 4 tagged rows.
	if len(ds.Rows) != 4 {
		t.Fatalf("nested union rows = %d, want 4 (2 regions x 2 partitions)", len(ds.Rows))
	}
	got := map[string]bool{}
	for _, row := range ds.Rows {
		got[toStr(row["p"])] = true
	}
	for _, p := range []string{"a1", "a2", "b1", "b2"} {
		if !got[p] {
			t.Errorf("missing partition %q in nested output (all: %v)", p, got)
		}
	}
}

// collect:"list" wraps each item's output as one row {key, rows, columns},
// so a later group maps over the collection and recovers each item's output
// from the nested "rows". Proves list is a re-mappable collection.
const groupDoubleNScript = `
output_data = {"columns": ["path", "n"], "rows": [{"path": rows[0]["path"], "n": int(rows[0]["n"]) * 2}]}
`
const groupPullNestedScript = `
output_data = {"columns": ["path", "n"], "rows": rows[0]["rows"]}
`

func TestGroupCollectListIsReMappableByALaterGroup(t *testing.T) {
	real := newExpansionTestStore(t, "group-list").(*store.SQLiteStore)
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\nc,3\n")
	outPath := filepath.Join(dir, "out.csv")

	groupA := models.Node{
		ID: "doubled", Type: models.NodeTypeGroup, Name: "Double each",
		Config:  map[string]any{"map": map[string]any{"over": "files", "key": "path"}},
		Collect: models.CollectList,
		Nodes:   []models.Node{{ID: "dbl", Type: models.NodeTypeCode, Name: "Double", Config: map[string]any{"script": groupDoubleNScript, "timeout": float64(60)}}},
	}
	groupB := models.Node{
		ID: "remap", Type: models.NodeTypeGroup, Name: "Re-map list",
		Config:  map[string]any{"map": map[string]any{"over": "doubled", "key": "key"}},
		Collect: models.CollectUnion,
		Nodes:   []models.Node{{ID: "pull", Type: models.NodeTypeCode, Name: "Pull", Config: map[string]any{"script": groupPullNestedScript, "timeout": float64(60)}}},
	}
	nodes := []models.Node{
		{ID: "files", Type: models.NodeTypeSourceFile, Name: "Files", Config: map[string]any{"path": filesCSV, "format": "csv"}},
		groupA,
		groupB,
		{ID: "sink", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": outPath, "format": "csv"}},
	}
	edges := []models.Edge{{From: "files", To: "doubled"}, {From: "doubled", To: "remap"}, {From: "remap", To: "sink"}}
	p := &models.Pipeline{ID: "group-list", Name: "group-list", IRVersion: models.IRGroupsVersion, Nodes: nodes, Edges: edges, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %v, err = %v", run, err)
	}
	ds, err := readCSVFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Rows) != 3 {
		t.Fatalf("re-mapped list rows = %d, want 3 (one per item of the list)", len(ds.Rows))
	}
	got := map[string]string{}
	for _, row := range ds.Rows {
		got[toStr(row["path"])] = toStr(row["n"])
	}
	want := map[string]string{"a": "2", "b": "4", "c": "6"}
	for path, w := range want {
		if got[path] != w {
			t.Errorf("item %q => n %q, want %q (all: %v)", path, got[path], w, got)
		}
	}
}

// The run-wide instance budget fails the run loudly when the mapped
// instances discovered exceed it, naming the count, rather than truncating.
func TestGroupRunInstanceBudgetFailsLoudly(t *testing.T) {
	real := newExpansionTestStore(t, "group-budget").(*store.SQLiteStore)
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\nc,3\nd,4\ne,5\n")
	p := groupPipeline(t, "group-budget", filesCSV, filepath.Join(dir, "out.csv"), models.CollectUnion)
	p.MaxInstances = 3 // 5 items exceed the budget
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	run, err := eng.RunPipeline(p.ID)
	if err == nil && run != nil && run.Status == models.RunStatusSuccess {
		t.Fatalf("run succeeded, want failure from the instance budget")
	}
	if run == nil || run.Status == models.RunStatusSuccess {
		t.Fatalf("run = %v, want a non-success status", run)
	}
	if !strings.Contains(run.Error, "instance budget") {
		t.Fatalf("run error = %q, want it to name the instance budget", run.Error)
	}
}

func TestPipelineMaxInstancesBounds(t *testing.T) {
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\n")
	base := func() *models.Pipeline {
		return groupPipeline(t, "mi", filesCSV, filepath.Join(dir, "out.csv"), models.CollectUnion)
	}
	// A positive, in-range budget validates.
	p := base()
	p.MaxInstances = 100
	if ve := ValidatePipeline(p, nil); ve.HasErrors() {
		t.Fatalf("max_instances=100 rejected: %v", ve)
	}
	// Negative is refused.
	p = base()
	p.MaxInstances = -5
	if ve := ValidatePipeline(p, nil); !ve.HasErrors() || !strings.Contains(ve.Error(), "max_instances") {
		t.Fatalf("negative max_instances should be refused naming it; got %v", ve)
	}
	// Above the server ceiling is refused.
	p = base()
	p.MaxInstances = defaultRunInstanceCeiling + 1
	if ve := ValidatePipeline(p, nil); !ve.HasErrors() || !strings.Contains(ve.Error(), "ceiling") {
		t.Fatalf("over-ceiling max_instances should be refused naming the ceiling; got %v", ve)
	}
}

func TestGroupRefusedBelowIR23(t *testing.T) {
	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path,n\na,1\n")
	p := groupPipeline(t, "group-oldir", filesCSV, "", models.CollectUnion)
	p.IRVersion = models.TaskInterfaceIRVersion // 2.2: too old for a group
	ve := ValidatePipeline(p, nil)
	if ve == nil || !strings.Contains(ve.Error(), "requires pipeline IR "+models.IRGroupsVersion) {
		t.Fatalf("a group in a 2.2 pipeline should be refused naming the version; got %v", ve)
	}
}

func toStr(v any) string { return fmt.Sprintf("%v", v) }

func containsSubstr(errs []string, want string) bool {
	for _, e := range errs {
		if strings.Contains(e, want) {
			return true
		}
	}
	return false
}

// Inner instance keys repeat from one outer item to the next when the inner
// group declares no key, or when its key holds the same values in each. Each
// outer item must still get its own rows, whether the outer items run one
// after another or together, and so must two groups that name their inner
// group alike.
func TestNestedGroupsKeepEachOuterItemsResults(t *testing.T) {
	inner := func(over map[string]any) []models.Node {
		return []models.Node{
			{ID: "parts", Type: models.NodeTypeCode, Name: "Partitions", Config: map[string]any{"script": `
output_data = {"columns": ["r", "n"], "rows": [{"r": rows[0]["r"], "n": 1}, {"r": rows[0]["r"], "n": 2}]}
`, "timeout": float64(60)}},
			{
				ID: "perpart", Type: models.NodeTypeGroup, Name: "Per partition", Collect: models.CollectUnion,
				Config: map[string]any{"map": over},
				Nodes: []models.Node{{ID: "tag", Type: models.NodeTypeCode, Name: "Tag", Config: map[string]any{"script": `
output_data = {"columns": ["p"], "rows": [{"p": f"{rows[0]['r']}{rows[0]['n']}"}]}
`, "timeout": float64(60)}}},
			},
		}
	}
	for name, tc := range map[string]struct {
		outerParallel float64
		inner         map[string]any
	}{
		"index keys, one outer item at a time": {1, map[string]any{"over": "parts"}},
		"index keys, outer items together":     {4, map[string]any{"over": "parts"}},
		"key column repeating per outer item":  {1, map[string]any{"over": "parts", "key": "n"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newExpansionTestStore(t, "nested-keys").(*store.SQLiteStore)
			dir := t.TempDir()
			p := &models.Pipeline{ID: "nested-keys", Name: "nested-keys", IRVersion: models.IRGroupsVersion, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
			want := map[string][]string{"first": {"a1", "a2", "b1", "b2"}, "second": {"c1", "c2", "d1", "d2"}}
			for group, regions := range map[string]string{"first": "r\na\nb\n", "second": "r\nc\nd\n"} {
				p.Nodes = append(p.Nodes,
					models.Node{ID: group + "-src", Type: models.NodeTypeSourceFile, Name: "Regions", Config: map[string]any{"path": writeCSV(t, dir, group+"-in.csv", regions), "format": "csv"}},
					models.Node{
						ID: group, Type: models.NodeTypeGroup, Name: group, Collect: models.CollectUnion,
						Config: map[string]any{"map": map[string]any{"over": group + "-src", "max_parallel": tc.outerParallel}},
						Nodes:  inner(tc.inner), Edges: []models.Edge{{From: "parts", To: "perpart"}},
					},
					models.Node{ID: group + "-out", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": filepath.Join(dir, group+".csv"), "format": "csv"}},
				)
				p.Edges = append(p.Edges, models.Edge{From: group + "-src", To: group}, models.Edge{From: group, To: group + "-out"})
			}
			if err := s.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			run, err := drainEngineOnCleanup(t, NewEngine(s)).RunPipeline(p.ID)
			if err != nil || run.Status != models.RunStatusSuccess {
				t.Fatalf("run = %+v, err = %v", run, err)
			}
			for group, want := range want {
				ds, err := readCSVFile(filepath.Join(dir, group+".csv"))
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, row := range ds.Rows {
					got = append(got, toStr(row["p"]))
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("group %s delivered %v, want %v", group, got, want)
				}
			}
		})
	}
}

// A list group's rows carry the item's own key, not the path to it.
func TestNestedListGroupKeepsItsItemsOwnKeys(t *testing.T) {
	s := newExpansionTestStore(t, "nested-list").(*store.SQLiteStore)
	dir := t.TempDir()
	out := filepath.Join(dir, "out.csv")
	script := func(body string) map[string]any {
		return map[string]any{"script": body, "timeout": float64(60)}
	}
	p := &models.Pipeline{ID: "nested-list", Name: "nested-list", IRVersion: models.IRGroupsVersion, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		Nodes: []models.Node{
			{ID: "src", Type: models.NodeTypeSourceFile, Name: "Regions", Config: map[string]any{"path": writeCSV(t, dir, "in.csv", "r\na\n"), "format": "csv"}},
			{
				ID: "outer", Type: models.NodeTypeGroup, Name: "Outer", Collect: models.CollectUnion,
				Config: map[string]any{"map": map[string]any{"over": "src", "key": "r"}},
				Edges:  []models.Edge{{From: "parts", To: "inner"}, {From: "inner", To: "keys"}},
				Nodes: []models.Node{
					{ID: "parts", Type: models.NodeTypeCode, Name: "Partitions", Config: script(`
output_data = {"columns": ["n"], "rows": [{"n": "x"}, {"n": "y"}]}
`)},
					{ID: "inner", Type: models.NodeTypeGroup, Name: "Inner", Collect: models.CollectList,
						Config: map[string]any{"map": map[string]any{"over": "parts", "key": "n"}},
						Nodes: []models.Node{{ID: "pass", Type: models.NodeTypeCode, Name: "Pass", Config: script(`
output_data = {"columns": ["n"], "rows": rows}
`)}}},
					{ID: "keys", Type: models.NodeTypeCode, Name: "Keys", Config: script(`
output_data = {"columns": ["keys"], "rows": [{"keys": " ".join(r["key"] for r in rows)}]}
`)},
				},
			},
			{ID: "out", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": out, "format": "csv"}},
		},
		Edges: []models.Edge{{From: "src", To: "outer"}, {From: "outer", To: "out"}},
	}
	if err := s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := drainEngineOnCleanup(t, NewEngine(s)).RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %+v, err = %v", run, err)
	}
	ds, err := readCSVFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Rows) != 1 || toStr(ds.Rows[0]["keys"]) != "key:x key:y" {
		t.Errorf("list rows carry the keys %v, want key:x key:y", ds.Rows)
	}
}

func TestItemScopeKeepsKeysApart(t *testing.T) {
	scope := func(pairs ...string) string {
		ctx := t.Context()
		for i := 0; i < len(pairs); i += 2 {
			ctx = withItemScope(ctx, pairs[i], itemScope(ctx)+pairs[i+1])
		}
		return itemScope(ctx)
	}
	if got := scope("g", "key:a", "h", "idx:0"); got != "g/key:a/h/idx:0/" {
		t.Errorf("scope = %q", got)
	}
	if a, b := scope("g", "key:a/h/idx:0"), scope("g", "key:a", "h", "idx:0"); a == b {
		t.Errorf("a key holding a slash reads as two levels: %q", a)
	}
	if a, b := scope("g", "key:a~1b"), scope("g", "key:a/b"); a == b {
		t.Errorf("two keys share the scope %q", a)
	}
}
