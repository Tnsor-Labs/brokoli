package engine

import (
	"os/exec"
	"slices"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

var ordersPort = map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{
	"kind": "record", "additional_fields": false,
	"fields": []any{
		map[string]any{"name": "id", "type": map[string]any{"kind": "int64"}, "required": true},
		map[string]any{"name": "amount", "type": map[string]any{"kind": "float64"}, "required": false},
	},
}}}

func outputPort(port map[string]any) map[string]any {
	return map[string]any{"outputs": map[string]any{defaultOutputPort: port}}
}

func TestAnEmptyResultHasTheColumnsOfItsType(t *testing.T) {
	unknown := map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{"kind": "unknown"}}}
	input := inputInMemory(&common.DataSet{Columns: []string{"a", "b"}, Rows: []common.DataRow{{"a": 1, "b": 2}}})
	for name, tc := range map[string]struct {
		port    map[string]any
		inputs  map[string]*taskInput
		written string
		want    []string
	}{
		"declared":                 {ordersPort, onInput(input), "", []string{"id", "amount"}},
		"not declared, one input":  {unknown, onInput(input), "", []string{"a", "b"}},
		"not declared, two inputs": {unknown, map[string]*taskInput{"x": input, "y": input}, "", nil},
		"not declared, no input":   {unknown, onInput(nil), "", nil},
		"it has rows":              {ordersPort, onInput(input), `{"id":1}` + "\n", []string{"id"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, size, sum := stageBytes(t, "rows.ndjson", []byte(tc.written))
			a := &taskAttempt{nodeInterface: outputPort(tc.port), inputs: tc.inputs}
			got, err := a.results(t.Context(), map[string]taskOutputPort{defaultOutputPort: {
				Kind: "dataset", Path: "rows.ndjson", Codec: CodecNDJSON, SizeBytes: size, Checksum: sum,
			}}, dir)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.output.Columns, tc.want) {
				t.Errorf("columns %q, want %q", got.output.Columns, tc.want)
			}
		})
	}
}

func TestAnOutputThatIsLeftOutHasTheColumnsOfItsType(t *testing.T) {
	optional := map[string]any{"value": ordersPort["value"], "cardinality": "optional"}
	a := &taskAttempt{nodeInterface: map[string]any{"outputs": map[string]any{"orders": optional}}}
	got, err := a.results(t.Context(), nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if columns := got.ports["orders"].output.Columns; !slices.Equal(columns, []string{"id", "amount"}) {
		t.Errorf("columns %q", columns)
	}
}

// Both ways that a script runs in: one that streams, and one that holds its rows.
func TestAnEmptyResultOfAScriptHasTheColumnsOfItsType(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	node := models.Node{ID: "code", Type: models.NodeTypeCode, Interface: outputPort(ordersPort),
		Config: map[string]any{"language": "python", "script": `output_data = {"columns": [], "rows": []}`}}
	r := &Runner{}
	streamed, err := r.runCodeStreamed(t.Context(), node, nil, streamOutputs(t))
	if err != nil {
		t.Fatal(err)
	}
	held, err := r.runCodeNode(t.Context(), node, &nodeInputs{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	for how, res := range map[string]nodeExecutionResult{"streamed": streamed, "held": held} {
		if !slices.Equal(res.output.Columns, []string{"id", "amount"}) {
			t.Errorf("%s: columns %q", how, res.output.Columns)
		}
	}
}
