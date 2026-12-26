package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestRefuseUnearnedWriteNamesTheDatabase(t *testing.T) {
	cases := []struct {
		uri, mode, database string
	}{
		{"snowflake://account/shop", ModeAppend, "snowflake"},
		{"databricks://host/shop", ModeAppend, "databricks"},
		{"redshift://db/shop", ModeAppend, "redshift"},
		{"clickhouse://db/shop", " Upsert ", "clickhouse"},
		{"clickhouse://db/shop", ModeAppend, ""},
		{"clickhouse://db/shop", ModeOverwrite, ""},
		{"bigquery://project/shop", " Upsert ", "bigquery"},
		{"bigquery://project/shop", "", ""},
		{"bigquery://project/shop", "Replace", ""},
		{"postgres://db/shop", ModeUpsert, ""},
		{"oracle://db/shop", " Upsert ", ""},
		{"oracle://db/shop", "", ""},
		{"oracle://db/shop", "replace", ""},
	}
	for _, c := range cases {
		err := RefuseUnearnedWrite(c.uri, c.mode)
		if c.database == "" {
			if err != nil {
				t.Errorf("%s %q: refused: %v", c.uri, c.mode, err)
			}
			continue
		}
		var refusal *WriteRefusal
		if !errors.As(err, &refusal) || refusal.Database != c.database {
			t.Errorf("%s %q: err = %#v, want a refusal by %s", c.uri, c.mode, err, c.database)
		}
	}
}

func TestAnUnknownModeIsNotAWriteRefusal(t *testing.T) {
	for _, uri := range []string{"clickhouse://db/shop", "bigquery://project/shop", "oracle://db/shop"} {
		err := RefuseUnearnedWrite(uri, "merge")
		var refusal *WriteRefusal
		if err == nil || errors.As(err, &refusal) {
			t.Fatalf("%s: err = %#v, want an ordinary error", uri, err)
		}
	}
}

// What validation says early must be what the run says, and the refusals a
// migrate leaves to the run must stay there.
func TestValidationSurfacesTheRunsOwnRefusal(t *testing.T) {
	cases := []struct {
		uri, mode     string
		sink, migrate bool
	}{
		{"snowflake://account/shop", ModeAppend, true, true},
		{"redshift://db/shop", ModeAppend, true, true},
		{"oracle://db/shop", ModeUpsert, false, false},
		{"databricks://host/shop", ModeAppend, true, false},
		{"clickhouse://db/shop", ModeUpsert, true, false},
		{"clickhouse://db/shop", ModeAppend, false, false},
		{"clickhouse://db/shop", "merge", false, false},
		{"bigquery://project/shop", ModeUpsert, true, false},
		{"bigquery://project/shop", ModeAppend, false, false},
		{"postgres://db/shop", ModeAppend, false, false},
	}
	for _, c := range cases {
		source := models.Node{ID: "src", Name: "Read", Type: models.NodeTypeSourceFile,
			Config: map[string]any{"path": "/in.csv"}}
		sink := models.Node{ID: "out", Name: "Load", Type: models.NodeTypeSinkDB,
			Config: map[string]any{"uri": c.uri, "table": "t", "mode": c.mode, "key_columns": []any{"id"}}}
		migrate := models.Node{ID: "out", Name: "Load", Type: models.NodeTypeMigrate,
			Config: map[string]any{"source_uri": "postgres://db/a", "source_query": "SELECT 1",
				"dest_uri": c.uri, "dest_table": "t", "mode": c.mode, "key_columns": []any{"id"}}}

		for _, check := range []struct {
			pipeline models.Pipeline
			want     bool
		}{
			{models.Pipeline{Name: "p", Nodes: []models.Node{source, sink}, Edges: []models.Edge{{From: "src", To: "out"}}}, c.sink},
			{models.Pipeline{Name: "p", Nodes: []models.Node{migrate}}, c.migrate},
		} {
			got := strings.Join(ValidatePipeline(&check.pipeline).Errors, "; ")
			want := ""
			if check.want {
				want = `Node "Load": ` + RefuseUnearnedWrite(c.uri, c.mode).Error()
			}
			if got != want {
				t.Errorf("%s %q, %d nodes: errors = %q, want %q", c.uri, c.mode, len(check.pipeline.Nodes), got, want)
			}
		}
	}
}
