package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// A plugin's transform is an ordinary step between a source and a sink: it
// needs an input, and no pipeline starts with it.
func TestAPluginsTransformRunsInAPipeline(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "acme")
	if err := plugins.WriteManifest(home, &plugins.Manifest{
		ProtocolVersion: plugins.ProtocolVersion, Name: "acme", Version: "1.0.0", Binary: "plugin.sh",
		NodeTypes: []plugins.NodeTypeDecl{{Type: "acme_clean", Kind: plugins.KindTransform}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "plugin.sh"), []byte("#!/bin/sh\nread -r header; exec sed s/eu/EU/\n"), 0o700); err != nil { //nolint:gosec // the host runs it
		t.Fatal(err)
	}
	mgr, err := plugins.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	in, out := filepath.Join(dir, "in.csv"), filepath.Join(dir, "out.csv")
	if err := os.WriteFile(in, []byte("zone,id\neu,1\nus,2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newSFTPFixture(t, false, nil)
	f.eng.Executors = []extensions.NodeExecutor{mgr}
	pipe := &models.Pipeline{
		ID: "clean", PipelineID: "clean", Name: "Clean", Enabled: true,
		Nodes: []models.Node{
			{ID: "read", Name: "Read", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": in, "format": "csv"}},
			{ID: "clean", Name: "Clean", Type: "acme_clean", Config: map[string]any{}},
			{ID: "save", Name: "Save", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": out, "format": "csv"}},
		},
		Edges: []models.Edge{{From: "read", To: "clean"}, {From: "clean", To: "save"}},
	}
	if ve := ValidatePipeline(pipe, mgr); ve.HasErrors() {
		t.Fatal(ve.Errors)
	}
	run, logs := f.run(t, pipe)
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s\n%s", run.Status, run.Error, logs)
	}
	got, err := os.ReadFile(out) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "zone,id\nEU,1\nus,2\n" {
		t.Errorf("wrote %q", got)
	}

	alone := &models.Pipeline{Name: "Alone", Nodes: pipe.Nodes[1:], Edges: pipe.Edges[1:]}
	if ve := ValidatePipeline(alone, mgr); !strings.Contains(strings.Join(ve.Errors, "\n"), "must start with a node that needs no input") {
		t.Errorf("a pipeline that starts with a transform: %v", ve.Errors)
	}
}
