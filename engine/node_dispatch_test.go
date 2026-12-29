package engine

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
)

// The types that a script declares reach the sink after it, also when the
// script runs once for each item.
func TestAMappedScriptHandsOnItsTypes(t *testing.T) {
	st, eng, dir := waitTestEngine(t)
	path := filepath.Join(dir, "out.db")
	config := map[string]any{
		"script": `output_data = {"columns": ["amount"], "rows": [{"amount": "12345678901.2345"}]}`,
		"map":    map[string]any{"over": "items"},
		"output_schema": map[string]any{
			"contract": "brokoli.dataset-schema/v1", "additional_columns": "closed",
			"columns": []any{map[string]any{"name": "amount", "type": map[string]any{"kind": "decimal", "precision": 20, "scale": 4}}},
		},
	}
	p := &models.Pipeline{ID: "p", Name: "p", Enabled: true,
		Nodes: []models.Node{
			{ID: "items", Name: "I", Type: models.NodeTypeCode, Capabilities: []string{models.CapabilitySource, models.CapabilityDatasetOutput},
				Config: map[string]any{"script": `output_data = {"columns": ["n"], "rows": [{"n": 1}, {"n": 2}]}`}},
			{ID: "script", Name: "S", Type: models.NodeTypeCode, Config: config},
			{ID: "out", Name: "O", Type: models.NodeTypeSinkDB,
				Config: map[string]any{"uri": "sqlite://" + path, "table": "amounts", "create_table": true, "mode": "append"}},
		},
		Edges: []models.Edge{{From: "items", To: "script"}, {From: "script", To: "out"}}}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := eng.RunPipeline("p")
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("%+v, %v", run, err)
	}
	logs, err := st.GetLogs(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(logs, func(l models.LogEntry) bool {
		return l.NodeID == "out" && strings.Contains(l.Message, "from 1 of 1 column types carried from upstream")
	}) {
		t.Errorf("the sink was given no types: %+v", logs)
	}
}

type anyNodeExecutor struct{ ran []string }

func (*anyNodeExecutor) Name() string          { return "any" }
func (*anyNodeExecutor) CanHandle(string) bool { return true }
func (e *anyNodeExecutor) Execute(call extensions.ExecutionContext) (*extensions.ExecutionResult, error) {
	e.ran = append(e.ran, call.NodeType)
	return &extensions.ExecutionResult{}, nil
}

// An executor knows nothing of a map, so it must not be given a mapped node to
// run once over the whole input. It may take a script, whose map it is told.
func TestAnExecutorIsNotGivenAMappedNode(t *testing.T) {
	for _, typ := range append(MappableNodeTypes(), string(models.NodeTypeGroup)) {
		if typ == string(models.NodeTypeCode) {
			continue
		}
		exec := &anyNodeExecutor{}
		r := &Runner{pipe: &models.Pipeline{}, run: &models.Run{}, executors: []extensions.NodeExecutor{exec}}
		node := models.Node{ID: "n", Name: "N", Type: models.NodeType(typ), Config: map[string]any{"map": map[string]any{"over": "elsewhere"}}}
		if _, err := r.runNodeLogic(t.Context(), node, &nodeInputs{}, nodeTry{}); err == nil {
			t.Errorf("%s ran over an input that is not there", typ)
		}
		if len(exec.ran) > 0 {
			t.Errorf("an executor was given a mapped %s", typ)
		}
	}
}
