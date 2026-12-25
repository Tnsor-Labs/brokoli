package store

import (
	"math"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Every place that keeps a count of rows keeps one that has more than 32
// bits, and goes back to a small one. A server of the version before reads
// only the first column: it must find a number there that fits it.
func TestRowCountsAbove32Bits(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, run := st.(attemptStore), prefix+"run-counts"
		seedRunForAttempts(t, s, prefix+"pipe-counts", run)
		node := models.NodeRun{ID: prefix + "nr", RunID: run, NodeID: "n", Status: models.RunStatusSuccess}
		item := models.ExpansionInstance{ID: prefix + "ei", RunID: run, NodeID: "n", Status: models.RunStatusSuccess}
		must(t, s.CreateNodeRun(&node))
		must(t, s.CreateExpansionInstance(&item))

		for _, want := range []int{math.MaxInt32, math.MaxInt32 + 1, 3_000_000_000_000, 7, 0} {
			node.RowCount, item.RowCount = want, want
			must(t, s.UpdateNodeRun(&node))
			must(t, s.UpdateExpansionInstance(&item))
			total := int64(want)
			must(t, s.SaveNodePreview(run, "n", NodePreview{Columns: []string{"a"}, Rows: []common.DataRow{}, TotalRows: &total}))
			must(t, s.(PhysicalInstanceStore).SavePhysicalInstances(run, []models.PhysicalInstance{{InstanceKey: "k", LogicalNodeID: "n", RowCount: want}}))

			nodes, err := s.ListNodeRunsByRun(run)
			must(t, err)
			grid, err := sqlStoreOf(t, st).GridNodeRuns([]string{run})
			must(t, err)
			items, err := s.ListExpansionInstancesByRun(run)
			must(t, err)
			planned, err := s.(PhysicalInstanceStore).ListPhysicalInstances(run)
			must(t, err)
			preview, err := s.GetNodePreview(run, "n")
			must(t, err)
			for place, got := range map[string]int{
				"the node run": nodes[0].RowCount, "the grid": grid[run][0].RowCount, "the item": items[0].RowCount,
				"the planned instance": planned[0].RowCount, "the preview": int(*preview.TotalRows),
			} {
				if got != want {
					t.Errorf("%s has %d rows, want %d", place, got, want)
				}
			}

			for table, column := range map[string]string{"node_runs": "row_count", "expansion_instances": "row_count", "physical_instances": "row_count", "node_previews": "total_rows"} {
				var old int32
				if err := sqlStoreOf(t, st).queryRow(`SELECT `+column+` FROM `+table+` WHERE run_id = ?`, run).Scan(&old); err != nil || int(old) != min(want, math.MaxInt32) {
					t.Errorf("%s: the version before reads %d for %d, %v", table, old, want, err)
				}
			}
		}

		// Both statements that make a record write the count too.
		node.ID, item.ID, node.RowCount, item.RowCount = prefix+"nr2", prefix+"ei2", 3_000_000_000, 3_000_000_000
		item.InstanceIndex = 1
		must(t, s.CreateNodeRun(&node))
		must(t, s.CreateExpansionInstance(&item))
		nodes, err := s.ListNodeRunsByRun(run)
		must(t, err)
		items, err := s.ListExpansionInstancesByRun(run)
		must(t, err)
		if nodes[1].RowCount != 3_000_000_000 || items[1].RowCount != 3_000_000_000 {
			t.Errorf("made with %d and %d rows", nodes[1].RowCount, items[1].RowCount)
		}

		// A server of the version before writes the first column only.
		total := int64(3_000_000_000)
		must(t, s.SaveNodePreview(run, "n", NodePreview{Columns: []string{"a"}, Rows: []common.DataRow{}, TotalRows: &total}))
		for _, statement := range []string{`UPDATE node_runs SET row_count = 5 WHERE run_id = ?`, `UPDATE node_previews SET total_rows = 5 WHERE run_id = ?`} {
			_, err := sqlStoreOf(t, st).exec(statement, run)
			must(t, err)
		}
		if nodes, err := s.ListNodeRunsByRun(run); err != nil || nodes[0].RowCount != 5 || nodes[1].RowCount != 5 {
			t.Errorf("after the version before: %+v, %v", nodes, err)
		}
		if p, err := s.GetNodePreview(run, "n"); err != nil || *p.TotalRows != 5 {
			t.Errorf("the preview after the version before: %+v, %v", p, err)
		}

		// A preview whose total is not known still has none.
		must(t, s.SaveNodePreview(run, "n", NodePreview{Columns: []string{"a"}, Rows: []common.DataRow{}, Truncated: true}))
		if p, err := s.GetNodePreview(run, "n"); err != nil || p.TotalRows != nil {
			t.Errorf("a total of %v, %v", p.TotalRows, err)
		}
	})
}
