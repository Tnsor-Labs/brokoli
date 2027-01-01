package engine

import (
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
)

// Task outputs keep integers exact, so the nanos of a duration arrive as an
// int64. Only a float64 was taken, and every task that returned one failed.
func TestTasksPassDurationsOn(t *testing.T) {
	skipIfNoPython3(t)
	e := newTaskEngine(t)
	port := map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{
		"kind": "record", "fields": []any{map[string]any{"name": "took", "required": true, "type": map[string]any{"kind": "duration"}}},
	}}}
	node := func(id, script string, inputs map[string]any) models.Node {
		return models.Node{ID: id, Type: models.NodeTypeTask, Name: id, Config: map[string]any{
			"task_bundle": map[string]any{"digest": e.bundle(t, script), "format": taskbundlev2.Format},
		}, Interface: map[string]any{
			"contract": "brokoli.task-interface/v1", "inputs": inputs, "outputs": map[string]any{"result": port},
		}}
	}
	p := &models.Pipeline{
		ID: "p-durations", Name: "durations", Enabled: true, OrgID: taskOrg,
		Nodes: []models.Node{
			node("make", "def run():\n    return [{'took': {'$bptd': 'duration', 'seconds': s, 'nanos': n}} for s, n in [('90', 500000000), ('0', 0), ('-1', -5)]]\n", map[string]any{}),
			node("keep", "def run(input):\n    assert [(r['took']['seconds'], r['took']['nanos']) for r in input] == [('90', 500000000), ('0', 0), ('-1', -5)], input\n    return list(input)\n", map[string]any{"input": port}),
		},
		Edges: []models.Edge{{From: "make", To: "keep"}},
	}
	if err := e.s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := e.eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run %+v (%v), want a success", run, err)
	}
}
