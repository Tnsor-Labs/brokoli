package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// import and export work on the database they are given, and export takes a
// pipeline_id, which must name one pipeline.
func TestImportAndExportCommands(t *testing.T) {
	dir := t.TempDir()
	db, in, out := filepath.Join(dir, "x.db"), filepath.Join(dir, "in.yaml"), filepath.Join(dir, "out.yaml")
	const doc = `
name: Daily orders
pipeline_id: daily-orders
schedule: 0 2 * * *
schedule_timezone: Africa/Maputo
nodes:
  - {id: a, type: source_file, name: In, config: {path: /tmp/a.csv}}
`
	if err := os.WriteFile(in, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) error {
		rootCmd.SetArgs(append(args, "--db", db))
		defer rootCmd.SetArgs(nil)
		return rootCmd.Execute()
	}
	if err := run("import", in); err != nil {
		t.Fatal(err)
	}
	if err := run("import", in); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a second import: %v", err)
	}
	if err := run("export", "daily-orders", "-o", out); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "schedule_timezone: Africa/Maputo") {
		t.Errorf("exported\n%s", b)
	}
	if err := run("export", "nothing"); err == nil || !strings.Contains(err.Error(), `no pipeline has the id or pipeline_id "nothing"`) {
		t.Errorf("an unknown pipeline: %v", err)
	}

	st, err := store.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := st.GetPipelineByPipelineIDInWorkspace("", models.DefaultWorkspaceID, "daily-orders"); err != nil || p.Source != models.PipelineSourceUI {
		t.Errorf("the imported pipeline is not where the server lists it: %+v, %v", p, err)
	}
	err = st.CreatePipeline(&models.Pipeline{ID: "other", PipelineID: "daily-orders", Name: "Other", WorkspaceID: "ops"})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := run("export", "daily-orders"); err == nil || !strings.Contains(err.Error(), "other (workspace ops)") {
		t.Errorf("an ambiguous pipeline_id: %v", err)
	}
	if err := run("export", "other"); err != nil {
		t.Errorf("by id: %v", err)
	}
}
