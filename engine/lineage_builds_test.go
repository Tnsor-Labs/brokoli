package engine

import (
	"reflect"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/dbtmanifest"
)

// A table that dbt built says which run built it, and which model. The step
// that reads it is on the same node of the graph.
func TestATableThatDBTBuiltNamesItsRun(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 29, 8, minute, 0, 0, time.UTC) }
	built := func(run string, minute int, relations ...models.BuiltRelation) models.NodeProvenance {
		return models.NodeProvenance{RunID: run, NodeID: "build", RecordedAt: at(minute), Relations: relations}
	}
	orders := models.BuiltRelation{Name: "shop.orders", Model: "model.shop.orders"}
	cities := models.BuiltRelation{Name: "shop.cities", Model: "seed.shop.cities"}
	theirs := models.BuiltRelation{Name: "shop.orders", Model: "model.other.orders"}

	dbt := func(id string) models.Pipeline {
		return models.Pipeline{ID: id, Name: "Pipeline " + id, Nodes: []models.Node{{ID: "build", Type: models.NodeTypeDBT, Name: "Build"}}}
	}
	reader := models.Pipeline{ID: "r", Name: "Report", Nodes: []models.Node{
		{ID: "src", Type: models.NodeTypeSourceDB, Config: map[string]any{"query": "SELECT * FROM shop.orders"}}}}
	g := BuildLineageGraphWithProfiles([]models.Pipeline{reader, dbt("a"), dbt("b"), dbt("never")}, map[string]LineageProfile{
		// The last run of a stopped before it reached orders.
		ProfileKey("a", "build"): {Recent: []models.NodeProvenance{built("a3", 30, cities), built("a2", 20, orders, cities), built("a1", 10, orders)}},
		ProfileKey("b", "build"): {Recent: []models.NodeProvenance{built("b1", 25, theirs)}},
	})

	builds := map[string][]LineageBuild{}
	for _, n := range g.Nodes {
		if n.Type == "table" {
			builds[n.ID] = n.Builds
		}
	}
	if want := map[string][]LineageBuild{
		"table:shop.orders": {
			{Model: "model.other.orders", PipelineID: "b", Pipeline: "Pipeline b", RunID: "b1", BuiltAt: at(25)},
			{Model: "model.shop.orders", PipelineID: "a", Pipeline: "Pipeline a", RunID: "a2", BuiltAt: at(20)},
		},
		"table:shop.cities": {{Model: "seed.shop.cities", PipelineID: "a", Pipeline: "Pipeline a", RunID: "a3", BuiltAt: at(30)}},
	}; !reflect.DeepEqual(builds, want) {
		t.Errorf("builds %+v\nwant   %+v", builds, want)
	}
	if want := []LineageEdge{
		{From: "proc:a:build", To: "table:shop.cities", PipelineID: "a", Pipeline: "Pipeline a"},
		{From: "proc:a:build", To: "table:shop.orders", PipelineID: "a", Pipeline: "Pipeline a"},
		{From: "proc:b:build", To: "table:shop.orders", PipelineID: "b", Pipeline: "Pipeline b"},
	}; !reflect.DeepEqual(g.Edges, want) {
		t.Errorf("edges %+v\nwant  %+v", g.Edges, want)
	}
}

func TestBuiltRelations(t *testing.T) {
	outcome := func(id string, kind dbtmanifest.ResourceType, status dbtmanifest.OutcomeStatus, relation string) dbtmanifest.Outcome {
		return dbtmanifest.Outcome{Node: dbtmanifest.Node{UniqueID: id, Type: kind}, Status: status, Result: &dbtmanifest.NodeResult{RelationName: relation}}
	}
	older := outcome("model.older", dbtmanifest.ResourceModel, dbtmanifest.OutcomeSucceeded, "")
	older.Node.RelationName = `"db"."s"."older"`
	outcomes := []dbtmanifest.Outcome{
		outcome("model.a", dbtmanifest.ResourceModel, dbtmanifest.OutcomeSucceeded, `"db"."s"."a"`),
		outcome("snapshot.b", dbtmanifest.ResourceSnapshot, dbtmanifest.OutcomeWarned, `"db"."s"."b"`),
		older,
		outcome("model.failed", dbtmanifest.ResourceModel, dbtmanifest.OutcomeFailed, `"db"."s"."failed"`),
		outcome("model.nameless", dbtmanifest.ResourceModel, dbtmanifest.OutcomeSucceeded, ""),
		outcome("test.stored", dbtmanifest.ResourceTest, dbtmanifest.OutcomeSucceeded, `"db"."s"."stored"`),
		{Node: dbtmanifest.Node{UniqueID: "model.other", Type: dbtmanifest.ResourceModel, RelationName: `"db"."s"."other"`}, Status: dbtmanifest.OutcomeNotSelected},
	}
	want := []models.BuiltRelation{{Name: "s.a", Model: "model.a"}, {Name: "s.b", Model: "snapshot.b"}, {Name: "s.older", Model: "model.older"}}
	for command, builds := range map[string]bool{"run": true, "build": true, "seed": true, "snapshot": true, "test": false, "compile": false, "ls": false} {
		got := builtRelations(command, outcomes)
		if builds && !reflect.DeepEqual(got, want) {
			t.Errorf("%s built %+v, want %+v", command, got, want)
		}
		if !builds && got != nil {
			t.Errorf("%s builds nothing, and says %+v", command, got)
		}
	}
}

func TestPlainRelationName(t *testing.T) {
	for relation, want := range map[string]string{
		`"db"."shop"."orders"`:       "shop.orders", // PostgreSQL
		"`shop`.`orders`":            "shop.orders", // MySQL
		"`my-project`.`shop`.orders": "shop.orders", // BigQuery
		"DB.SHOP.ORDERS":             "SHOP.ORDERS", // Snowflake
		`[db].[shop].[or"ders]`:      `shop.or"ders`,
		`"db"."shop"."a.b"`:          "shop.a.b",
		"orders":                     "orders",
	} {
		if got := plainRelationName(relation); got != want {
			t.Errorf("%s: %q, want %q", relation, got, want)
		}
	}
}
