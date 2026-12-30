package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Two edges into a step that reads one input: the rows of the second step are
// not used, and the log of the step says so.
func TestAStepSaysWhichRowsItDoesNotGet(t *testing.T) {
	skipIfNoPython3(t)
	dir := t.TempDir()
	file := func(id, content string) models.Node {
		path := filepath.Join(dir, id+".csv")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return models.Node{ID: id, Name: id, Type: models.NodeTypeSourceFile, Config: map[string]any{"path": path}}
	}
	two, one, none := file("two", "id\n1\n2\n"), file("one", "id\n3\n"), file("none", "id\n")
	node := func(id string, kind models.NodeType, config map[string]any) models.Node {
		return models.Node{ID: id, Name: id, Type: kind, Config: config}
	}
	code := node("last", models.NodeTypeCode, map[string]any{"script": "output_data = {'columns': ['n'], 'rows': [{'n': len(rows)}]}"})
	first := node("first", models.NodeTypeBash, map[string]any{"command": "true"})
	edge := func(from, to string) models.Edge { return models.Edge{From: from, To: to} }
	const warning = `reads one input, the rows of "two". It does not get the 1 rows of "one"`
	for name, tc := range map[string]struct {
		nodes []models.Node
		edges []models.Edge
		want  string
	}{
		"code":      {[]models.Node{two, one, code}, []models.Edge{edge("two", "last"), edge("one", "last")}, warning},
		"a sink":    {[]models.Node{two, one, node("last", models.NodeTypeSinkFile, map[string]any{"path": filepath.Join(dir, "out.csv"), "format": "csv"})}, []models.Edge{edge("two", "last"), edge("one", "last")}, warning},
		"one input": {[]models.Node{two, code}, []models.Edge{edge("two", "last")}, ""},
		"a union":   {[]models.Node{two, one, node("last", models.NodeTypeUnion, map[string]any{})}, []models.Edge{edge("two", "last"), edge("one", "last")}, ""},
		"no rows":   {[]models.Node{two, none, code}, []models.Edge{edge("two", "last"), edge("none", "last")}, ""},
		"a step that only has to run first": {[]models.Node{two, one, first, code},
			[]models.Edge{edge("two", "last"), edge("one", "first"), edge("first", "last")}, ""},
		"the branches of a condition": {[]models.Node{two, node("if", models.NodeTypeCondition, map[string]any{"expression": "row_count > 1"}),
			node("yes", models.NodeTypeTransform, map[string]any{"rules": []any{}}), node("no", models.NodeTypeTransform, map[string]any{"rules": []any{}}), code},
			[]models.Edge{edge("two", "if"), {From: "if", To: "yes", Condition: new(true)}, {From: "if", To: "no", Condition: new(false)}, edge("yes", "last"), edge("no", "last")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEngine(t)
			p := &models.Pipeline{ID: "p", Name: "p", Enabled: true, IRVersion: models.ConditionalEdgesIRVersion, Nodes: tc.nodes, Edges: tc.edges}
			if err := e.s.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			run, err := e.eng.RunPipeline(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if final := waitForRun(t, e.s, run.ID); final.Status != models.RunStatusSuccess {
				t.Fatalf("%s: %s", final.Status, final.Error)
			}
			logs, err := e.s.GetLogs(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, l := range logs {
				if l.NodeID == "last" && l.Level == models.LogLevelWarning {
					got += l.Message
				}
			}
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("the log warns %q, want %q", got, tc.want)
			}
		})
	}
}
