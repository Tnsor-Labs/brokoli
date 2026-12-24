package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// recordingApplier answers every request with one change.
type recordingApplier struct {
	mu         sync.Mutex
	got        []ApplyPipelinesRequest
	generators []string
	during     func() // called by each apply, when set
}

func (a *recordingApplier) ApplyPipelines(_ context.Context, req ApplyPipelinesRequest) ([]GeneratedChange, error) {
	a.mu.Lock()
	a.got = append(a.got, req)
	a.mu.Unlock()
	if a.during != nil {
		a.during()
	}
	return []GeneratedChange{{Key: "x", Action: GeneratedCreated}}, nil
}

func (a *recordingApplier) Generators(string, string) ([]string, error) {
	return a.generators, nil
}

func rowsOf(rows ...common.DataRow) *common.DataSet {
	return &common.DataSet{Columns: []string{"key", "pipeline"}, Rows: rows}
}

func TestGeneratedPipelinesReadsItsRows(t *testing.T) {
	def := map[string]any{"name": "p"}
	auto := func(config map[string]any) applyPipelinesConfig {
		cfg, err := parseApplyPipelinesConfig(config)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	got, err := generatedPipelines(rowsOf(
		common.DataRow{"key": "a", "pipeline": def},
		common.DataRow{"key": float64(7), "pipeline": `{"name":"p"}`},
		common.DataRow{"key": int64(9007199254740993), "pipeline": def},
	), auto(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Key != "a" || got[1].Key != "7" || got[2].Key != "9007199254740993" {
		t.Fatalf("keys = %q %q %q", got[0].Key, got[1].Key, got[2].Key)
	}
	if string(got[0].Definition) != `{"name":"p"}` || string(got[1].Definition) != `{"name":"p"}` {
		t.Fatalf("definitions = %s, %s", got[0].Definition, got[1].Definition)
	}

	for name, tc := range map[string]struct {
		rows   *common.DataSet
		config map[string]any
		want   string
	}{
		"none":          {rowsOf(), nil, "allow_empty"},
		"too many":      {rowsOf(common.DataRow{"key": "a", "pipeline": def}, common.DataRow{"key": "b", "pipeline": def}), map[string]any{"max_pipelines": 1}, "'max_pipelines' is 1"},
		"same key":      {rowsOf(common.DataRow{"key": "7", "pipeline": def}, common.DataRow{"key": 7, "pipeline": def}), nil, "same key"},
		"no key":        {rowsOf(common.DataRow{"pipeline": def}), nil, "'key' is missing"},
		"blank key":     {rowsOf(common.DataRow{"key": " ", "pipeline": def}), nil, "'key' is empty"},
		"fraction key":  {rowsOf(common.DataRow{"key": 1.5, "pipeline": def}), nil, "whole number"},
		"control key":   {rowsOf(common.DataRow{"key": "a\nb", "pipeline": def}), nil, "control characters"},
		"no definition": {rowsOf(common.DataRow{"key": "a"}), nil, "has no 'pipeline'"},
		"a list":        {rowsOf(common.DataRow{"key": "a", "pipeline": []any{def}}), nil, "must be an object"},
		"broken text":   {rowsOf(common.DataRow{"key": "a", "pipeline": `{"name":`}), nil, "must be an object"},
	} {
		if _, err := generatedPipelines(tc.rows, auto(tc.config)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one saying %q", name, err, tc.want)
		}
	}
	if got, err := generatedPipelines(rowsOf(), auto(map[string]any{"allow_empty": true})); err != nil || len(got) != 0 {
		t.Errorf("allow_empty: %v, %v", got, err)
	}
}

func generatorOf(config map[string]any) *models.Pipeline {
	return &models.Pipeline{
		ID: "gen", Name: "gen", Enabled: true,
		Nodes: []models.Node{
			{ID: "src", Type: models.NodeTypeSourceFile, Name: "Read", Config: map[string]any{"path": "/tmp/x.json", "format": "json"}},
			{ID: "apply", Type: models.NodeTypeApplyPipelines, Name: "Apply", Config: config},
		},
		Edges: []models.Edge{{From: "src", To: "apply"}},
	}
}

func TestValidateGenerator(t *testing.T) {
	if ve := ValidatePipeline(generatorOf(map[string]any{"apply": "auto", "max_pipelines": 1000, "max_nodes": 5, "run_on_input_change": true})); ve != nil && ve.HasErrors() {
		t.Fatalf("a good generator was refused: %v", ve)
	}
	alone := generatorOf(nil)
	alone.Edges = nil
	two := generatorOf(nil)
	two.Nodes = append(two.Nodes, models.Node{ID: "again", Type: models.NodeTypeApplyPipelines, Name: "Again"})
	two.Edges = append(two.Edges, models.Edge{From: "src", To: "again"})
	grouped := generatorOf(nil)
	grouped.Nodes[1] = models.Node{ID: "apply", Type: models.NodeTypeGroup, Name: "G", Nodes: []models.Node{{ID: "in", Type: models.NodeTypeApplyPipelines, Name: "In"}}}
	unnamed := generatorOf(map[string]any{"run_on_input_change": true})
	unnamed.Nodes[0] = models.Node{ID: "src", Type: models.NodeTypeSourceAPI, Name: "Read", Config: map[string]any{"url": "https://example.com/x"}}
	mapped := generatorOf(map[string]any{"map": map[string]any{"over": "x"}})
	for name, tc := range map[string]struct {
		p    *models.Pipeline
		want string
	}{
		"mode":         {generatorOf(map[string]any{"apply": "yes"}), "'apply' is yes"},
		"zero limit":   {generatorOf(map[string]any{"max_pipelines": 0}), "'max_pipelines' is 0"},
		"huge limit":   {generatorOf(map[string]any{"max_nodes": 501}), "'max_nodes' is 501"},
		"text limit":   {generatorOf(map[string]any{"max_nodes": "9"}), "use a number"},
		"allow_empty":  {generatorOf(map[string]any{"allow_empty": "no"}), "'allow_empty' is no"},
		"trigger flag": {generatorOf(map[string]any{"run_on_input_change": 1}), "'run_on_input_change' is 1"},
		"unnamed read": {unnamed, "needs a file or a database table"},
		"no input":     {alone, "exactly 1 input"},
		"two of them":  {two, "one apply_pipelines node"},
		"in a group":   {grouped, "cannot be inside a group"},
		"mapped nodes": {mapped, "map"},
	} {
		ve := ValidatePipeline(tc.p)
		if ve == nil || !strings.Contains(ve.Error(), tc.want) {
			t.Errorf("%s: %v, want it to say %q", name, ve, tc.want)
		}
	}
}

func TestAProcessThatCannotSaveRefusesAGenerator(t *testing.T) {
	r := &Runner{}
	node := models.Node{ID: "apply", Type: models.NodeTypeApplyPipelines}
	if _, err := r.runApplyPipelines(context.Background(), node, rowsOf()); err == nil || !strings.Contains(err.Error(), "cannot save pipelines") {
		t.Fatalf("err = %v", err)
	}
}

// The fingerprint covers what the generating node reads, and is left out
// where that cannot be seen whole.
func TestTheInputFingerprint(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "gen.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	applier := &recordingApplier{}
	e := NewEngine(s)
	e.PipelineApplier = applier

	fingerprint := func(name string, make map[string]any, rows []any, withMiddle bool) string {
		t.Helper()
		p := generatorOf(map[string]any{"apply": "auto"})
		p.ID, p.Name, p.PipelineID = name, name, name
		path := filepath.Join(t.TempDir(), "in.json")
		writeJSONFile(t, path, rows)
		p.Nodes[0].Config["path"] = path
		if withMiddle {
			p.Nodes = append(p.Nodes, models.Node{ID: "make", Type: models.NodeTypeTransform, Name: "Make", Config: make})
			p.Edges = []models.Edge{{From: "src", To: "make"}, {From: "make", To: "apply"}}
		}
		if err := s.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		run, err := e.RunPipeline(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := waitForRun(t, s, run.ID); got.Status != models.RunStatusSuccess {
			t.Fatalf("%s: %s %s", name, got.Status, got.Error)
		}
		return applier.got[len(applier.got)-1].InputFingerprint
	}
	rows := func(name string) []any {
		return []any{map[string]any{"key": "a", "pipeline": map[string]any{"name": name}}}
	}
	keep := map[string]any{"rules": []any{}}
	first := fingerprint("one", keep, rows("p"), true)
	if !strings.HasPrefix(first, "sha256:") {
		t.Fatalf("fingerprint = %q", first)
	}
	if again := fingerprint("two", keep, rows("p"), true); again != first {
		t.Errorf("the same input gave %q and %q", first, again)
	}
	if other := fingerprint("three", keep, rows("q"), true); other == first || other == "" {
		t.Errorf("another input gave %q", other)
	}
	asRun := map[string]any{"rules": []any{}, "note": "${run.id}"}
	if varies := fingerprint("five", asRun, rows("p"), true); varies != "" {
		t.Errorf("settings that refer to the run gave %q", varies)
	}
	if direct := fingerprint("four", nil, rows("p"), false); direct != "" {
		t.Errorf("a source, which reads from outside, gave %q", direct)
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
