package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestRefuseRedshiftWrite(t *testing.T) {
	if err := refuseRedshiftWrite("redshift://u:p@host:5439/db"); !errors.Is(err, errRedshiftWrite) {
		t.Fatalf("redshift write not refused: %v", err)
	}
	// Postgres (and everything else) is unaffected.
	if err := refuseRedshiftWrite("postgres://u:p@host/db"); err != nil {
		t.Fatalf("postgres write refused: %v", err)
	}
}

func TestRefuseUnearnedWrite_Redshift(t *testing.T) {
	// Every write mode to Redshift is refused, the same as Oracle/Databricks.
	for _, mode := range []string{ModeAppend, ModeOverwrite, ModeUpsert, ""} {
		if err := refuseUnearnedWrite("redshift://u:p@host:5439/db", mode); !errors.Is(err, errRedshiftWrite) {
			t.Fatalf("mode %q: redshift write not refused: %v", mode, err)
		}
	}
	// The scheme matters, not the dialect: redshift's dialect is "postgres",
	// so a real postgres:// write must still be allowed.
	if err := refuseUnearnedWrite("postgres://u:p@host/db", ModeAppend); err != nil {
		t.Fatalf("postgres append refused: %v", err)
	}
}

func redshiftSinkPipeline(sinkURI string) *models.Pipeline {
	return &models.Pipeline{
		Name: "test",
		Nodes: []models.Node{
			{ID: "src", Type: models.NodeTypeSourceFile, Name: "Src", Config: map[string]interface{}{"path": "/in.csv"}},
			{ID: "sink", Type: models.NodeTypeSinkDB, Name: "Sink", Config: map[string]interface{}{"uri": sinkURI, "table": "t"}},
		},
		Edges: []models.Edge{{From: "src", To: "sink"}},
	}
}

func TestValidate_RedshiftSinkAndMigrateRefused(t *testing.T) {
	// sink_db to Redshift is refused at validation.
	ve := ValidatePipeline(redshiftSinkPipeline("redshift://u:p@host:5439/db"))
	if !strings.Contains(strings.Join(ve.Errors, "; "), "Redshift connections are read-only") {
		t.Fatalf("expected a Redshift sink_db refusal, got %v", ve.Errors)
	}
	// A real postgres sink is not refused for being Redshift.
	ve = ValidatePipeline(redshiftSinkPipeline("postgres://u:p@host/db"))
	for _, e := range ve.Errors {
		if strings.Contains(e, "Redshift") {
			t.Fatalf("postgres sink wrongly refused as Redshift: %q", e)
		}
	}
	// migrate to a Redshift dest is refused too.
	m := &models.Pipeline{
		Name: "test",
		Nodes: []models.Node{{ID: "m", Type: models.NodeTypeMigrate, Name: "M", Config: map[string]interface{}{
			"source_uri": "postgres://u:p@h/db", "source_query": "select 1", "dest_uri": "redshift://u:p@host:5439/db", "dest_table": "t",
		}}},
	}
	ve = ValidatePipeline(m)
	if !strings.Contains(strings.Join(ve.Errors, "; "), "Redshift connections are read-only") {
		t.Fatalf("expected a Redshift migrate refusal, got %v", ve.Errors)
	}
}
