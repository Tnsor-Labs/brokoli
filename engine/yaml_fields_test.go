package engine

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A pipeline with every field set, by reflection: one added to the model
// later is set as well, so an export that loses it fails here.
func fullPipeline(t *testing.T) *models.Pipeline {
	t.Helper()
	p := &models.Pipeline{}
	fillStruct(t, reflect.ValueOf(p).Elem())
	p.Nodes = []models.Node{
		{ID: "in", Type: models.NodeTypeSourceFile, Name: "Orders", Position: models.Position{X: 40, Y: 80},
			Config:       map[string]any{"path": "/data/orders.csv", "empty": "", "zero": 0.0, "off": false, "none": nil, "list": []any{}},
			Interface:    map[string]any{"outputs": map[string]any{"result": map[string]any{"cardinality": "one"}}},
			Capabilities: []string{models.CapabilitySource}},
		{ID: "each", Type: models.NodeTypeGroup, Name: "Each day", Position: models.Position{X: 320, Y: 0}, Collect: models.CollectNone,
			Config: map[string]any{"map": map[string]any{"over": "in"}},
			Nodes:  []models.Node{{ID: "save", Type: models.NodeTypeSinkFile, Name: "Save", Config: map[string]any{"path": "/data/{day}.csv"}, Position: models.Position{X: 5, Y: 5}}},
			Edges:  []models.Edge{{From: "a", To: "b"}}},
	}
	yes := true
	p.Edges = []models.Edge{{From: "in", To: "each", Condition: &yes, FromPort: "result", ToPort: "input"}}
	return p
}

func fillStruct(t *testing.T, v reflect.Value) {
	t.Helper()
	for i := range v.NumField() {
		f, name := v.Field(i), v.Type().Field(i).Name
		switch f.Interface().(type) {
		case time.Time:
			f.Set(reflect.ValueOf(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)))
			continue
		case map[string]json.RawMessage:
			f.Set(reflect.ValueOf(map[string]json.RawMessage{"x-team": json.RawMessage(`{"owner":"data","since":"2026-01-01"}`)}))
			continue
		case map[string]any:
			f.Set(reflect.ValueOf(map[string]any{"day": map[string]any{"type": "string", "default": "2026-01-01"}}))
			continue
		}
		switch f.Kind() {
		case reflect.String:
			f.SetString(name + ": \"quoted\"\nand yes")
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Int, reflect.Int64:
			f.SetInt(7)
		case reflect.Float64:
			f.SetFloat(1.5)
		case reflect.Struct:
			fillStruct(t, f)
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
			if e := f.Index(0); e.Kind() == reflect.String {
				e.SetString("2026")
			} else if name != "Nodes" && name != "Edges" {
				fillStruct(t, e)
			}
		case reflect.Map:
			f.Set(reflect.MakeMap(f.Type()))
			e := reflect.New(f.Type().Elem()).Elem()
			if e.Kind() == reflect.String {
				e.SetString("on")
			} else {
				fillStruct(t, e)
			}
			f.SetMapIndex(reflect.ValueOf("1"), e)
		default:
			t.Fatalf("the test cannot fill field %s, a %s", name, f.Type())
		}
	}
}

func TestYAMLKeepsEveryField(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		want := fullPipeline(t)
		want.IRVersion, want.Enabled = models.IRGroupsVersion, enabled
		out, err := ExportPipelineYAML(want)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "WebhookToken") {
			t.Fatal("the export has the webhook token")
		}
		got, err := ImportPipelineYAML(out)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got.ID == "" || got.ID == want.ID || got.OrgID != "" || got.WorkspaceID != "" || got.Source != "" || got.WebhookToken != "" {
			t.Errorf("the import kept what belongs to the server it came from: %+v", got)
		}
		got.ID, got.OrgID, got.WorkspaceID, got.Source, got.WebhookToken = want.ID, want.OrgID, want.WorkspaceID, want.Source, want.WebhookToken
		got.CreatedAt, got.UpdatedAt = want.CreatedAt, want.UpdatedAt
		// As JSON, which is how it is stored.
		if a, b := asJSON(t, want), asJSON(t, got); a != b {
			t.Errorf("exported\n%s\nimported\n%s\nas\n%s", a, b, out)
		}
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A file written by hand may leave out quotes, wherever the field says what
// is meant. In a config a value is what it looks like.
func TestYAMLImportUnquotedValues(t *testing.T) {
	p, err := ImportPipelineYAML([]byte(`
version: 1
name: 2026
enabled: yes
tags: [2026, no, 1.10]
params: {limit: 100, day: 2026-01-01}
defaults: &file {path: /data/in.csv}
`))
	if err == nil || !strings.Contains(err.Error(), `unknown field "defaults"`) {
		t.Fatalf("an unknown field: %v, %v", p, err)
	}
	p, err = ImportPipelineYAML([]byte(`
version: 1
name: 2026
enabled: no
tags: [2026, no, 1.10]
params: {limit: 100, day: 2026-01-01}
nodes:
  - {id: 1, type: source_file, name: In, config: &file {path: /data/in.csv, since: 2026-01-01, size: 100, header: true, mode: on, 5: five}}
  - {id: 2, type: sink_file, name: Out, config: {<<: *file, path: /data/out.csv}}
edges:
  - {from: 1, to: 2, condition: yes}
`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "2026" || p.Enabled || !reflect.DeepEqual(p.Tags, []string{"2026", "no", "1.10"}) {
		t.Errorf("name %q, enabled %v, tags %q", p.Name, p.Enabled, p.Tags)
	}
	if want := map[string]string{"limit": "100", "day": "2026-01-01"}; !reflect.DeepEqual(p.Params, want) {
		t.Errorf("params %v", p.Params)
	}
	want := map[string]any{"path": "/data/in.csv", "since": "2026-01-01", "size": 100.0, "header": true, "mode": "on", "5": "five"}
	if !reflect.DeepEqual(p.Nodes[0].Config, want) {
		t.Errorf("config %#v", p.Nodes[0].Config)
	}
	want["path"] = "/data/out.csv"
	if !reflect.DeepEqual(p.Nodes[1].Config, want) {
		t.Errorf("merged config %#v", p.Nodes[1].Config)
	}
	if e := p.Edges[0]; e.From != "1" || e.To != "2" || e.Condition == nil || !*e.Condition {
		t.Errorf("edge %+v", e)
	}

	_, err = ImportPipelineYAML([]byte("name: x\nnodes: none\n"))
	if err == nil || !strings.Contains(err.Error(), `field "nodes" cannot be a string`) {
		t.Errorf("a wrong type: %v", err)
	}
	for _, bad := range []string{"", "- a\n", "just text"} {
		if _, err := ImportPipelineYAML([]byte(bad)); err == nil {
			t.Errorf("%q was imported", bad)
		}
	}
}
