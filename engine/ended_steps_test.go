package engine

import (
	"maps"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A run that is over has no step that waits, however it ended.
func TestNothingWaitsInARunThatIsOver(t *testing.T) {
	statuses := func(g *parkedGroup, runID string) map[string]models.RunStatus {
		t.Helper()
		run, err := g.st.GetRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		items, err := g.st.ListExpansionInstancesByRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]models.RunStatus{"": run.Status}
		for _, nr := range run.NodeRuns {
			got[nr.NodeID] = nr.Status
			if nr.Status == models.RunStatusCancelled && nr.Error == "" {
				t.Errorf("step %s does not say why it ended", nr.NodeID)
			}
		}
		for _, it := range items {
			got[it.InstanceKey] = it.Status
		}
		return got
	}

	t.Run("cancelled", func(t *testing.T) {
		g := newParkedGroup(t)
		g.create("p", "id\n1\n2\n", g.group("grp", "items", map[string]any{"max_parallel": float64(2)}, g.waitForFile("gate", "1h")))
		run := g.start("p")
		if err := g.eng.CancelRun(run.ID); err != nil {
			t.Fatal(err)
		}
		want := map[string]models.RunStatus{"": "cancelled", "items": "success", "grp": "cancelled", "key:1": "cancelled", "key:2": "cancelled"}
		if got := statuses(g, run.ID); !maps.Equal(got, want) {
			t.Errorf("the run ended with %v, want %v", got, want)
		}
	})
	t.Run("another step failed", func(t *testing.T) {
		g := newParkedGroup(t)
		g.branches(g.waitForFile("one", "1h"), models.Node{ID: "bad", Type: models.NodeTypeCode, Config: map[string]any{
			"script": "import time; time.sleep(0.3)\nraise ValueError('no such table')"}})
		run, _ := g.eng.RunPipeline("p")
		want := map[string]models.RunStatus{"": "failed", "items": "success", "bad": "failed", "one": "cancelled"}
		if got := statuses(g, run.ID); !maps.Equal(got, want) {
			t.Errorf("the run ended with %v, want %v", got, want)
		}
	})
	t.Run("it still waits", func(t *testing.T) {
		g := newParkedGroup(t)
		g.create("p", "id\n1\n", g.group("grp", "items", map[string]any{}, g.waitForFile("gate", "1h")))
		run := g.start("p")
		want := map[string]models.RunStatus{"": "waiting", "items": "success", "grp": "waiting", "key:1": "waiting"}
		if got := statuses(g, run.ID); !maps.Equal(got, want) {
			t.Errorf("the run has %v, want %v", got, want)
		}
	})
}
