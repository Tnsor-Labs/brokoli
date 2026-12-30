package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// unitPlugin plans two units. Each is read only once the other is being read
// too, and notes the process that started it: the worker.
const unitPlugin = `#!/bin/sh
set -eu
dir='%s'
read -r params
case "$1" in
plan)
    for id in a b; do
        printf '{"type":"work_unit","work_unit":{"unit_id":"%%s","params":{"id":"%%s"}}}\n' $id $id
    done
    ;;
read)
    id=$(printf '%%s' "$params" | sed -n 's/.*"unit":{"id":"\([a-z]\)"}.*/\1/p')
    echo $PPID > "$dir/read-$id"
    n=0
    while [ ! -e "$dir/read-a" ] || [ ! -e "$dir/read-b" ]; do
        n=$((n + 1)); [ $n -gt 600 ] && exit 3; sleep 0.05
    done
    printf '{"type":"record","data":{"unit":"%%s"}}\n' $id
    ;;
esac
`

func writeUnitPlugin(t *testing.T) (pluginDir, readBy string) {
	t.Helper()
	pluginDir, readBy = t.TempDir(), t.TempDir()
	dir := filepath.Join(pluginDir, "units")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"manifest.json": `{"protocol_version":1,"name":"units","version":"0.1.0","binary":"./bin","node_types":[{"type":"source_units","kind":"source","supports_plan":true}]}`,
		"bin":           fmt.Sprintf(unitPlugin, readBy),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return pluginDir, readBy
}

func unitPlugins(t *testing.T, dir string) *plugins.Manager {
	t.Helper()
	mgr, err := plugins.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

func TestAWorkerSaysWhichPluginsItHas(t *testing.T) {
	pluginDir, _ := writeUnitPlugin(t)
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := engine.NewEngine(s)
	defer func() { _ = e.Close(context.Background()) }()
	e.Executors = []extensions.NodeExecutor{unitPlugins(t, pluginDir)}
	if got := workerCapabilities(e, []string{"driver"}); !slices.Equal(got, []string{"driver", models.FeatureTaskTables, models.FeatureTaskPortsV1, "plugin:units@0.1.0"}) {
		t.Errorf("advertises %q", got)
	}
}

// One worker process executes the run, and two others read its units. A
// fourth, without the plugin, takes none.
func TestWorkersReadTheUnitsOfAnothersRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the plugin is a shell script")
	}
	dir := t.TempDir()
	pluginDir, readBy := writeUnitPlugin(t)
	s, err := storetest.NewSQLiteStore(filepath.Join(dir, "brokoli.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	queue, err := openFileQueue(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer queue.Close()

	out := filepath.Join(dir, "out.csv")
	now := time.Now().UTC()
	pipeline := &models.Pipeline{
		ID: "units", Name: "Units", Enabled: true, CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{
			{ID: "src", Type: "source_units", Name: "Source", Config: map[string]any{
				"stream": "orders", "timeout": 60, "execution": map[string]any{"max_concurrency": 2},
			}},
			{ID: "out", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": out}},
		},
		Edges: []models.Edge{{From: "src", To: "out"}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	bare := startWorker(t, dir, freePort(t))
	workers := map[string]bool{}
	for range 3 {
		w := startWorker(t, dir, freePort(t), workerPlugins+"="+pluginDir)
		workers[fmt.Sprint(w.cmd.Process.Pid)] = true
	}
	server := engine.NewEngine(s)
	defer func() { _ = server.Close(context.Background()) }()
	server.JobQueue = queue
	server.Executors = []extensions.NodeExecutor{unitPlugins(t, pluginDir)}
	runID, err := server.RunPipelineAsyncWithCapabilities("units", []string{"plugin:units@0.1.0"})
	if err != nil {
		t.Fatal(err)
	}

	var run *models.Run
	waitFor(t, "the run to end", func() bool {
		run, err = s.GetRun(runID)
		return err == nil && (run.Status == models.RunStatusSuccess || run.Status == models.RunStatusFailed)
	})
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "unit\na\nb\n" {
		t.Errorf("wrote %q, %v", b, err)
	}
	var executor int
	if err := queue.db.QueryRow(`SELECT settled_by + claimed_by * (settled_by = 0) FROM jobs WHERE id = ?`, runID).Scan(&executor); err != nil {
		t.Fatal(err)
	}
	readers := map[string]bool{fmt.Sprint(executor): true}
	for _, id := range []string{"a", "b"} {
		b, err := os.ReadFile(filepath.Join(readBy, "read-"+id))
		pid := strings.TrimSpace(string(b))
		if err != nil || !workers[pid] {
			t.Errorf("unit %s was read by %q (%v), not a worker with the plugin; the one without is %d", id, pid, err, bare.cmd.Process.Pid)
		}
		readers[pid] = true
	}
	if len(readers) != 3 {
		t.Errorf("the run and its two units were done by %v, want three processes", readers)
	}
}
