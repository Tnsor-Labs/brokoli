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

// A plugin's cursor says what the next run may skip, so it must not move
// past rows until a run has delivered them.
func TestAPluginsCursorMovesOnlyWhenTheRunSucceeds(t *testing.T) {
	f := newSFTPFixture(t, false, nil)
	f.eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(f.dir, "artifacts"))
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "hello"), os.DirFS("../pkg/plugins/testdata/hello-plugin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "hello", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr, err := plugins.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	mgr.StateStore = f.st
	f.eng.Executors = []extensions.NodeExecutor{mgr}

	// A file where the sink needs a directory fails it until it is removed.
	blocked := f.localFile(t, "out", "in the way")
	pipeline := func(id, name string) *models.Pipeline {
		return chain(id, fileNode("src", "source_hello", map[string]interface{}{"stream": "greetings"}),
			fileNode("out", models.NodeTypeSinkFile, map[string]interface{}{"path": filepath.Join(f.dir, name)}))
	}
	cursor := func(id string) string {
		t.Helper()
		state, _, _, err := f.st.GetConnectorState(id, "src", "greetings")
		if err != nil {
			t.Fatal(err)
		}
		return state
	}

	run, logs := f.run(t, pipeline("delivers", "delivered.csv"))
	if run.Status != models.RunStatusSuccess || cursor("delivers") != `{"last_id":3}` {
		t.Fatalf("run %s left the cursor at %q\n%s", run.Status, cursor("delivers"), logs)
	}
	again, err := f.eng.RunPipeline("delivers")
	if err != nil {
		t.Fatal(err)
	}
	lines, err := f.st.GetLogs(again.ID)
	if err != nil {
		t.Fatal(err)
	}
	var said strings.Builder
	for _, l := range lines {
		said.WriteString(l.Message + "\n")
	}
	if !strings.Contains(said.String(), `resuming from state {"last_id":3}`) {
		t.Errorf("the next run did not get the cursor:\n%s", said.String())
	}

	failed, logs := f.run(t, pipeline("fails", "out/orders.csv"))
	if failed.Status != models.RunStatusFailed {
		t.Fatalf("run %s\n%s", failed.Status, logs)
	}
	if got := cursor("fails"); got != "" {
		t.Fatalf("the sink failed and the cursor moved to %s: the next run skips rows nothing received", got)
	}

	// Resumed, the source is not read again: the cursor is the failed run's.
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	resumed, err := f.eng.ResumeRun(failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != models.RunStatusSuccess || cursor("fails") != `{"last_id":3}` {
		t.Errorf("resumed run %s (%s) left the cursor at %q", resumed.Status, resumed.Error, cursor("fails"))
	}
}
