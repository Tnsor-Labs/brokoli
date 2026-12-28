package engine

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Two pipelines share a file. The graph shows what was seen of it last, in
// whichever order the pipelines come, also when one of them saw nothing.
func TestAFileOfTwoPipelinesKeepsWhatWasSeenOfIt(t *testing.T) {
	uses := func(id string, node models.NodeType) models.Pipeline {
		return models.Pipeline{ID: id, Name: id, Nodes: []models.Node{{ID: "n", Type: node, Config: map[string]any{"path": "/orders.csv"}}}}
	}
	seen := func(hour, rows int) LineageProfile {
		at := time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC)
		return LineageProfile{Profile: &DataProfile{RowCount: rows}, ObservedAt: &at}
	}
	writer, reader := uses("writer", models.NodeTypeSinkFile), uses("reader", models.NodeTypeSourceFile)
	for name, profiles := range map[string]map[string]LineageProfile{
		"only the writer has run":   {"writer:n": seen(5, 100)},
		"only the reader has run":   {"reader:n": seen(5, 100)},
		"the writer has run last":   {"writer:n": seen(5, 100), "reader:n": seen(1, 7)},
		"the reader has run last":   {"writer:n": seen(1, 7), "reader:n": seen(5, 100)},
		"the writer's has no times": {"writer:n": {Profile: &DataProfile{RowCount: 7}}, "reader:n": seen(5, 100)},
	} {
		for _, order := range [][]models.Pipeline{{writer, reader}, {reader, writer}} {
			graph := BuildLineageGraphWithProfiles(order, profiles)
			if len(graph.Nodes) != 1 || graph.Nodes[0].Metadata == nil || graph.Nodes[0].Metadata.RowCount != 100 {
				t.Errorf("%s, %s first: %+v", name, order[0].ID, graph.Nodes)
			}
		}
	}
}

// The graph of the same pipelines is the same graph every time.
func TestTheLineageGraphHasOneOrder(t *testing.T) {
	var pipelines []models.Pipeline
	profiles := map[string]LineageProfile{}
	for i := range 6 {
		p := models.Pipeline{ID: fmt.Sprint("p", i), Nodes: []models.Node{
			{ID: "in", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": fmt.Sprint("/in", i)}},
			{ID: "out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": "/out"}},
		}, Edges: []models.Edge{{From: "in", To: "out"}}}
		pipelines = append(pipelines, p)
		profiles[p.ID+":in"] = LineageProfile{Profile: &DataProfile{Columns: []ColumnProfile{{Name: "b"}, {Name: "a"}}}}
	}
	want := BuildLineageGraphWithProfiles(pipelines, profiles)
	if len(want.Nodes) != 7 || len(want.Edges) != 6 || len(want.ColumnEdges) != 12 {
		t.Fatalf("the graph has %d nodes, %d edges and %d column edges", len(want.Nodes), len(want.Edges), len(want.ColumnEdges))
	}
	for range 5 {
		if got := BuildLineageGraphWithProfiles(pipelines, profiles); !reflect.DeepEqual(got, want) {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	}
}

// A pipeline may be saved with an address or a query that is not finished.
func TestTheNameOfAnAsset(t *testing.T) {
	for url, want := range map[string]string{
		"https://api.example.com/v1/orders": "https://api.example.com/...",
		"http://api.example.com/v1/orders":  "http://api.example.com/...",
		"http://a/b":                        "http://a/...",
		"https://api.example.com":           "https://api.example.com",
		"http://":                           "http://",
		"http":                              "http",
		"/relative/path":                    "/relative/path",
	} {
		if got := apiAsset(map[string]any{"url": url}); got.Name != want || got.ID != "api:"+url {
			t.Errorf("%s: %+v, want the name %s", url, got, want)
		}
	}
	for query, want := range map[string]string{
		"SELECT * FROM sales.orders;":               "sales.orders",
		"select id\nfrom orders\nwhere id > 5":      "orders",
		"SELECT id FROM\n  Orders WHERE id > 5":     "Orders",
		"SELECT 'ȺȺȺȺȺȺȺȺ' AS city FROM t":          "t",
		"SELECT x FROM (SELECT x FROM orders) AS o": "orders",
		"SELECT valid_from FROM periods":            "periods",
		"SELECT valid_from , id FROM periods":       "periods",
		"SELECT a FROM t, u":                        "t",
		"SELECT 1":                                  unknownTable,
		"":                                          unknownTable,
	} {
		if got := extractTableFromQuery(query); got != want {
			t.Errorf("%s: read %q, want %q", query, got, want)
		}
	}
}

// A sink writes the table that the SQL before it was made for, else its own.
func TestTheTableThatASinkWrites(t *testing.T) {
	sink := func(config map[string]any) models.Node {
		return models.Node{ID: "sink", Type: models.NodeTypeSinkDB, Config: config}
	}
	steps := []models.Node{
		{ID: "far", Type: models.NodeTypeSQLGenerate, Config: map[string]any{"table": "sales.old"}},
		{ID: "near", Type: models.NodeTypeSQLGenerate, Config: map[string]any{"table": "sales.orders"}},
		{ID: "check", Type: models.NodeTypeQualityCheck},
	}
	chain := []models.Edge{{From: "far", To: "near"}, {From: "near", To: "check"}, {From: "check", To: "sink"}}
	for name, c := range map[string]struct {
		nodes []models.Node
		edges []models.Edge
		want  string
	}{
		"the nearest SQL before it": {append(steps, sink(map[string]any{"table": "own"})), chain, "sales.orders"},
		"SQL it does not come from": {append(steps, sink(map[string]any{"table": "own"})), chain[:2], "own"},
		"only a database":           {[]models.Node{sink(map[string]any{"uri": "postgres://db/shop?sslmode=disable"})}, nil, "shop"},
		"nothing":                   {[]models.Node{sink(nil)}, nil, unknownDatabase},
	} {
		_, writes := PipelineAssets(&models.Pipeline{ID: "p", Nodes: c.nodes, Edges: c.edges})
		if len(writes) != 1 || writes[0] != (PipelineAsset{ID: "table:" + c.want, Type: "table", Name: c.want}) {
			t.Errorf("%s: %+v, want %s", name, writes, c.want)
		}
	}
}
