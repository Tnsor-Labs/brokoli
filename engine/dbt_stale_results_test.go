package engine

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// dbt leaves target/run_results.json in the project, and not every command
// writes a new one: ls never does, nor does one that fails before it reaches a
// model. The results of an earlier command must not pass for those of this one.
func TestDBTResultsOfAnEarlierCommandAreNotReported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake dbt is a shell script")
	}
	dir := t.TempDir()
	manifest, err := filepath.Abs("../pkg/dbtmanifest/testdata/manifest-v12-dbt-1.10.11.json")
	if err != nil {
		t.Fatal(err)
	}
	// dbt run and dbt build write results, dbt ls does not, and dbt test finds
	// the project broken. After dbt seed the manifest is missing.
	script := `#!/bin/sh
mkdir -p target
cp ` + manifest + ` target/manifest.json
results() {
	echo x >> count
	echo "{\"metadata\": {\"dbt_schema_version\": \"https://schemas.getdbt.com/dbt/run-results/v6.json\", \"invocation_id\": \"$(wc -l < count)\"}, \"results\": [{\"unique_id\": \"model.shop.orders\", \"status\": \"$1\", \"message\": \"$1\"}]}" > target/run_results.json
}
case "$1" in
run) results success ;;
build) results error; exit 1 ;;
seed) results success; rm target/manifest.json ;;
ls) echo model.shop.listed ;;
test) echo "Compilation Error"; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "dbt"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := dbtRunner(t)
	// Log lines are stored for a run that is there.
	if err := r.store.CreatePipeline(&models.Pipeline{ID: "p", Name: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.CreateRun(&models.Run{ID: r.run.ID, PipelineID: "p", Status: models.RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	run := func(command string) (string, error) {
		t.Helper()
		res, err := r.runDBT(t.Context(), dbtNode(map[string]any{"command": command, "project_dir": dir}), 0)
		if err != nil {
			return "", err
		}
		if model, ok := res.output.Rows[0]["model"]; ok {
			return "the results of " + model.(string), nil
		}
		return res.output.Rows[0]["output"].(string), nil
	}

	for _, c := range [][2]string{
		{"ls", "model.shop.listed"}, // no file at all
		{"run", "the results of model.shop.orders"},
		{"ls", "model.shop.listed"},
		{"seed", "the results of model.shop.orders"}, // nothing for each model, but still these
		{"run", "the results of model.shop.orders"},
	} {
		if got, err := run(c[0]); err != nil || got != c[1] {
			t.Errorf("dbt %s returned %q, %v, want %q", c[0], got, err, c[1])
		}
	}
	if _, err := run("build"); err == nil || !strings.Contains(err.Error(), "a model failed (orders)") {
		t.Errorf("dbt build: %v", err)
	}
	if _, err := run("test"); err == nil || !strings.Contains(err.Error(), "the project did not compile") {
		t.Errorf("dbt test: %v", err)
	}

	r.flushLogs()
	logs, err := r.store.GetLogs(r.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	counted := map[bool]int{}
	for _, l := range logs {
		if _, summary, ok := strings.Cut(l.Message, " succeeded, "); ok && strings.HasPrefix(summary, "0 failed") {
			counted[true]++
		} else if strings.Contains(l.Message, "per-model history unavailable (the command wrote no run results)") {
			counted[false]++
		}
	}
	if counted[true] != 3 || counted[false] != 3 {
		t.Errorf("%d commands with a result for each model and %d without, want 3 and 3", counted[true], counted[false])
	}
}
