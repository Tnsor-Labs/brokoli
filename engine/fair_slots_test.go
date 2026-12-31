package engine

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

func TestTenantOf(t *testing.T) {
	for want, pipe := range map[string]*models.Pipeline{
		"org":       {OrgID: "org", WorkspaceID: "workspace"},
		"workspace": {WorkspaceID: "workspace"},
		"":          {},
	} {
		if got := tenantOf(pipe); got != want {
			t.Errorf("tenant %q, want %q", got, want)
		}
	}
	job := pipelineRunJob(&models.Run{ID: "r"}, &models.Pipeline{WorkspaceID: "w"}, nil)
	if job.Tenant != "w" {
		t.Errorf("the job is for %q", job.Tenant)
	}
}

// With one slot and four runs of one workspace before it, the run of another
// workspace is the second to start.
func TestARunDoesNotWaitForAllOfAnotherTenant(t *testing.T) {
	st := newExpansionTestStore(t, "fair").(*store.SQLiteStore)
	eng := drainEngineOnCleanup(t, NewEngine(st))
	in := writeCSV(t, t.TempDir(), "in.csv", "n\n1\n")
	for _, workspace := range []string{"a", "b"} {
		if err := st.CreatePipeline(&models.Pipeline{
			ID: workspace, Name: workspace, WorkspaceID: workspace, Enabled: true, CreatedAt: time.Now(), UpdatedAt: time.Now(),
			Nodes: []models.Node{{ID: "src", Name: "Src", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": filepath.Clean(in), "format": "csv"}}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	eng.SetMaxConcurrentRuns(1)
	release := eng.slots.Acquire("a")
	for i, id := range []string{"a", "a", "a", "a", "b"} {
		eng.bg.Go(func() {
			if _, err := eng.RunPipeline(id); err != nil {
				t.Error(err)
			}
		})
		waitFor(t, "the run to wait", func() bool { return eng.slots.Waiting() == i+1 })
	}
	if waiting := eng.Metrics().RunsQueueWaiting; waiting != 5 {
		t.Errorf("the metric has %d waiting, want 5", waiting)
	}
	release()
	eng.bg.Wait()

	var started []models.Run
	for _, id := range []string{"a", "b"} {
		runs, err := st.ListRunsByPipeline(id, 10)
		if err != nil {
			t.Fatal(err)
		}
		started = append(started, runs...)
	}
	slices.SortFunc(started, func(x, y models.Run) int { return x.StartedAt.Compare(*y.StartedAt) })
	var order strings.Builder
	for _, run := range started {
		order.WriteString(run.PipelineID)
	}
	if order.String() != "abaaa" {
		t.Errorf("order %s, want b second", order.String())
	}
	if n := eng.slots.InUse(); n != 0 {
		t.Errorf("%d slots are not given back", n)
	}
}

type refusesRuns struct{ *store.SQLiteStore }

func (refusesRuns) CreateRunTx(*sql.Tx, *models.Run) error { return errInjected }

func TestARunThatCannotBeRecordedGivesItsSlotBack(t *testing.T) {
	st := newExpansionTestStore(t, "refused").(*store.SQLiteStore)
	if err := st.CreatePipeline(&models.Pipeline{ID: "p", Name: "p", Enabled: true, CreatedAt: time.Now(), UpdatedAt: time.Now(),
		Nodes: []models.Node{{ID: "sh", Name: "Sh", Type: models.NodeTypeBash, Config: map[string]any{"command": "true"}}}}); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(refusesRuns{st}))
	if _, err := eng.RunPipelineAsync("p"); !errors.Is(err, errInjected) {
		t.Errorf("error %v", err)
	}
	if n := eng.slots.InUse(); n != 0 {
		t.Errorf("%d slots are taken", n)
	}
}
