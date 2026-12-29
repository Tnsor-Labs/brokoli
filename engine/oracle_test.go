package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// What a write to Oracle cannot do is refused before anything connects: the
// host here does not exist, so any other error would be about that.
func TestOracleRefusals(t *testing.T) {
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	mustExec(t, openFor(t, source), "CREATE TABLE src (id INTEGER)")
	const oracle = "oracle://etl:pw@oracle.invalid:1521/ORCL"
	for name, c := range map[string]struct {
		kind, query string
		config      map[string]any
		want        string
	}{
		"soft delete":  {"migrate", "SELECT * FROM src", map[string]any{"delete_policy": "soft_delete", "key_columns": []any{"id"}}, "not supported into Oracle"},
		"cdc":          {"migrate", "SELECT * FROM src", map[string]any{"cdc": true, "key_columns": []any{"id"}}, "not supported into Oracle"},
		"no key":       {"migrate", "SELECT 1 AS id", map[string]any{"mode": "upsert"}, "key_columns"},
		"sql_generate": {"sink_db", "SELECT 'DROP TABLE t' AS sql_output", nil, "does not run the SQL"},
		"mode":         {"sink_db", "SELECT 1 AS id", map[string]any{"mode": "merge"}, "not supported"},
	} {
		run := runCreate(t, c.kind, source, c.query, oracle, "dst", c.config)
		if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, c.want) {
			t.Errorf("%s: the run is %s: %s", name, run.Status, run.Error)
		}
	}
}

// Statements are no way to write to Oracle, so the switch that turns the bulk
// writers off does not apply, nor does a dialect that the node names.
func TestOracleIsOnlyWrittenInBulk(t *testing.T) {
	t.Setenv("BROKOLI_SINK_COPY", "false")
	for _, mode := range []string{"", ModeAppend, ModeOverwrite, ModeUpsert} {
		if _, ok := bulkWriterFor(SQLGenConfig{Dialect: "oracle", Mode: mode, KeyColumns: []string{"id"}}); !ok {
			t.Errorf("mode %q has no bulk writer", mode)
		}
	}
	sink := models.Node{Config: map[string]any{"uri": "oracle://u:p@h/s", "table": "t"}}
	if !sinkCanStream(sink) {
		t.Error("a sink to Oracle does not stream")
	}
	m, err := (&Runner{}).newMigration(models.Node{Config: map[string]any{
		"source_uri": "a.db", "source_query": "SELECT 1", "dest_uri": "oracle://u:p@h/s", "dest_table": "t", "dialect": "postgres",
	}})
	if err != nil || m.write.Dialect != "oracle" {
		t.Errorf("the migration writes %q, %v", m.write.Dialect, err)
	}
}

func TestOracleCreateTable(t *testing.T) {
	d := getDialect("oracle")
	got := d.createTableFrom(d.createTableHead("sales.orders"), []columnDef{
		{name: "id", sqlType: d.typeMap["TEXT"], notNull: true},
		{name: "n", sqlType: "NUMBER(10)", notNull: true},
		{name: "name", sqlType: "VARCHAR2(5 CHAR)", notNull: true},
		{name: "unit price", sqlType: "NUMBER"},
	}, []string{"id"})
	want := `CREATE TABLE "SALES"."ORDERS" (
  "ID" VARCHAR2(255 CHAR),
  "N" NUMBER(10) NOT NULL,
  "NAME" VARCHAR2(5 CHAR),
  "unit price" NUMBER,
  PRIMARY KEY ("ID")
);`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
