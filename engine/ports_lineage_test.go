package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func oneRowOf(columns ...string) *common.DataSet {
	row := common.DataRow{}
	for _, c := range columns {
		row[c] = "1"
	}
	return &common.DataSet{Columns: columns, Rows: []common.DataRow{row}}
}

// A step that names its outputs has a column of each in the graph, by a name
// that says which output it is of, and what reads one of them has its columns.
func TestTheColumnsOfANamedOutput(t *testing.T) {
	split := portTask("split", nil, []string{"orders", "refunds", "result"})
	ports := map[string]nodeExecutionResult{
		"orders":  {output: oneRowOf("id", "total")},
		"refunds": {output: oneRowOf("id", "reason")},
		"result":  {output: oneRowOf("id")},
	}
	keep := models.Node{ID: "keep", Type: models.NodeTypeQualityCheck}
	last := models.Node{ID: "last", Type: models.NodeTypeQualityCheck}
	unchanged := func(id, port string) *models.NodeProvenance {
		return &models.NodeProvenance{RunID: "run-1", NodeID: id, Inputs: []models.DatasetFact{{Node: "split", Port: port, Digest: "sha256:a"}}, Output: &models.DatasetFact{Digest: "sha256:a"}}
	}
	g := BuildLineageGraphWithProfiles([]models.Pipeline{{ID: "p", Name: "p", Nodes: []models.Node{split, keep, last,
		{ID: "both", Type: models.NodeTypeJoin, Config: map[string]any{"left_key": "id", "right_key": "id", "join_type": "inner"}}},
		Edges: []models.Edge{
			{From: "split", FromPort: "orders", To: "both"}, {From: "split", FromPort: "refunds", To: "both"},
			{From: "split", FromPort: "orders", To: "keep"}, {From: "split", To: "last"},
		}}}, map[string]LineageProfile{
		profileKey("p", "split"): {Profile: profileOf(nodeExecutionResult{ports: ports})},
		// The first ran as the pipeline is now, the second read another output.
		profileKey("p", "keep"): {Profile: ProfileDataSet(oneRowOf("id", "total")), Provenance: unchanged("keep", "orders")},
		profileKey("p", "last"): {Profile: ProfileDataSet(oneRowOf("id")), Provenance: unchanged("last", "orders")},
	})
	var got []string
	for _, e := range g.ColumnEdges {
		if e.From != "proc:p:split" {
			t.Errorf("a column comes from %q", e.From)
		}
		got = append(got, fmt.Sprintf("%s > %s.%s %s", e.FromColumn, strings.TrimPrefix(e.To, "proc:p:"), e.ToColumn, e.Evidence))
	}
	slices.Sort(got)
	want := []string{
		"orders.id > both.id declared", "orders.id > keep.id attested",
		"orders.total > both.total declared", "orders.total > keep.total attested",
		"refunds.id > both.id declared", "refunds.reason > both.reason declared",
		"result.id > last.id declared",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the columns are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(g.Edges) != 3 {
		t.Errorf("the steps have the edges %+v, want one to each reader", g.Edges)
	}
}
