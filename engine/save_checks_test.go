package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func editorRefuses(nodes []models.Node) bool {
	return slices.ContainsFunc(ValidateNodes(nodes), func(r NodeValidationResult) bool { return len(r.Errors) > 0 })
}

// These can be the first step of a pipeline. Code is also what the SDK makes of
// a plain task or a sensor.
func TestAPipelineCanStartWithoutASource(t *testing.T) {
	skipIfNoPython3(t)
	code := models.Node{ID: "a", Name: "A", Type: models.NodeTypeCode, Capabilities: []string{"compute"},
		Config: map[string]any{"language": "python", "script": "output_data = {'columns': ['n'], 'rows': [{'n': 1}]}"}}
	bash := models.Node{ID: "a", Name: "A", Type: models.NodeTypeBash, Config: map[string]any{"command": "echo hello"}}
	wait := models.Node{ID: "a", Name: "A", Type: models.NodeTypeWait, Config: map[string]any{
		"condition": "file_exists", "path": writeCSV(t, t.TempDir(), "ready.csv", "a\n1\n")}}
	for name, first := range map[string]models.Node{"code": code, "bash": bash, "wait": wait} {
		t.Run(name, func(t *testing.T) {
			second := code
			second.ID, second.Name = "b", "B"
			nodes, edges := []models.Node{first, second}, []models.Edge{{From: "a", To: "b"}}
			for _, p := range []*models.Pipeline{{Name: "one", Nodes: nodes[:1]}, {Name: "two", Nodes: nodes, Edges: edges}} {
				if ve := ValidatePipeline(p); ve.HasErrors() {
					t.Fatalf("%s: %v", p.Name, ve.Errors)
				}
			}
			if run, _ := runSQLRecordPipeline(t, nodes, edges); run.Status != models.RunStatusSuccess {
				t.Fatalf("run = %s: %s", run.Status, run.Error)
			}
		})
	}
}

// The SDKs declare every task as compute, so its interface tells whether it can
// be the first step.
func TestAPipelineCanStartWithATaskThatTakesNoInput(t *testing.T) {
	dataset := map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{"kind": "unknown"}}}
	for _, tc := range []struct {
		name      string
		iface     map[string]any
		fed, want bool
	}{
		{"no interface", nil, false, true},
		{"no input port", map[string]any{"inputs": map[string]any{}, "outputs": map[string]any{"result": dataset}}, false, true},
		{"an input port and no edge", map[string]any{"inputs": map[string]any{"input": dataset}}, false, false},
		{"an input port and an edge", map[string]any{"inputs": map[string]any{"input": dataset}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &models.Pipeline{Name: "p", Nodes: []models.Node{{ID: "t", Name: "T", Type: models.NodeTypeTask,
				Capabilities: []string{models.CapabilityCompute}, Interface: tc.iface,
				Config: map[string]any{"task_bundle": map[string]any{"digest": "sha256:" + strings.Repeat("0", 64), "format": "brokoli.task-bundle/v2"}}}}}
			if tc.fed {
				p.Nodes = append(p.Nodes, models.Node{ID: "c", Name: "C", Type: models.NodeTypeBash, Config: map[string]any{"command": "echo 1"}})
				p.Edges = []models.Edge{{From: "c", To: "t"}}
			}
			if ve := ValidatePipeline(p); ve.HasErrors() == tc.want {
				t.Fatalf("errors = %v", ve.Errors)
			}
		})
	}
}

// A save refuses an option that no run could use. When the option holds a
// reference, only the run knows it.
func TestAnOptionWithAReferenceIsCheckedWhenItRuns(t *testing.T) {
	dir := t.TempDir()
	in := writeCSV(t, dir, "in.csv", "id\n1\n")
	for _, tc := range []struct {
		option, value, resolved string
		wantRun                 models.RunStatus
		wantError               string
	}{
		{"format", "${secret.test_option}", "csv", models.RunStatusSuccess, ""},
		{"format", "${secret.test_option}", "parquet", models.RunStatusFailed, `cannot write the format "parquet"`},
		{"compress", "${secret.test_option}", "zstd", models.RunStatusFailed, "cannot compress with zstd"},
	} {
		t.Run(tc.option+" "+tc.resolved, func(t *testing.T) {
			t.Setenv("BROKOLI_SECRET_TEST_OPTION", tc.resolved)
			out := filepath.Join(dir, tc.option+tc.resolved)
			nodes := []models.Node{
				{ID: "in", Name: "In", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": in}},
				{ID: "out", Name: "Out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": out, tc.option: tc.value}},
			}
			edges := []models.Edge{{From: "in", To: "out"}}
			if ve := ValidatePipeline(&models.Pipeline{Name: "p", Nodes: nodes, Edges: edges}); ve.HasErrors() {
				t.Fatalf("a save refuses it: %v", ve.Errors)
			}
			if editorRefuses(nodes) {
				t.Fatal("the editor refuses it")
			}
			run, _ := runSQLRecordPipeline(t, nodes, edges)
			if run.Status != tc.wantRun || !strings.Contains(run.Error, tc.wantError) {
				t.Fatalf("run = %s: %s", run.Status, run.Error)
			}
			if _, err := os.Stat(out); (err == nil) != (tc.wantRun == models.RunStatusSuccess) {
				t.Errorf("the file: %v", err)
			}
		})
	}
}

func TestDBTCommandIsCheckedOnSave(t *testing.T) {
	for command, ok := range map[string]bool{"": true, "run": true, "ls": true, "${param.command}": true, "debug": false, "clean": false} {
		n := models.Node{ID: "d", Name: "D", Type: models.NodeTypeDBT, Config: map[string]any{"command": command}}
		saved := !ValidatePipeline(&models.Pipeline{Name: "p", Nodes: []models.Node{n}}).HasErrors()
		inEditor := !editorRefuses([]models.Node{n})
		if saved != ok || inEditor != ok {
			t.Errorf("dbt %q: saving accepts it %v, the editor %v, want %v", command, saved, inEditor, ok)
		}
	}
}
