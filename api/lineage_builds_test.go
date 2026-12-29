package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// GET /api/lineage names the run that built a table, also when that run failed
// in the end and so has no profile.
func TestTheLineageGraphNamesTheRunThatBuiltATable(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "lineage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	at := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	for _, p := range []struct{ id, workspace string }{{"mine", models.DefaultWorkspaceID}, {"theirs", "other"}} {
		pipe := &models.Pipeline{ID: p.id, Name: p.id, WorkspaceID: p.workspace, CreatedAt: at, UpdatedAt: at, Nodes: []models.Node{
			{ID: "note", Type: models.NodeTypeNotify, Name: "note"}, {ID: "build", Type: models.NodeTypeDBT, Name: "build"}}}
		if err := s.CreatePipeline(pipe); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateRun(&models.Run{ID: p.id + "-run", PipelineID: p.id, Status: models.RunStatusFailed, StartedAt: &at}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveNodeProvenance(&models.NodeProvenance{RunID: p.id + "-run", NodeID: "build", RecordedAt: at,
			Relations: []models.BuiltRelation{{Name: p.id + ".orders", Model: "model.shop.orders"}}}); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	lineageHandler(s)(rec, httptest.NewRequest(http.MethodGet, "/api/lineage", nil))
	var g engine.LineageGraph
	if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d, error %v: %s", rec.Code, err, rec.Body)
	}
	var tables []engine.LineageNode
	for _, n := range g.Nodes {
		if n.Type == "table" {
			tables = append(tables, n)
		}
	}
	if len(tables) != 1 || tables[0].ID != "table:mine.orders" || len(tables[0].Builds) != 1 {
		t.Fatalf("tables %+v", tables)
	}
	if want := (engine.LineageBuild{Model: "model.shop.orders", PipelineID: "mine", Pipeline: "mine", RunID: "mine-run", BuiltAt: at}); tables[0].Builds[0] != want {
		t.Errorf("build %+v, want %+v", tables[0].Builds[0], want)
	}
}
