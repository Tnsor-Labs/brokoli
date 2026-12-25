package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
)

// runEmptyWrite saves and runs source_db -> sink_db with a query that returns
// no rows, and returns the messages of the run's log.
func runEmptyWrite(t *testing.T, uri, query string, sink map[string]any) string {
	t.Helper()
	eng, st := newExecCtxTestEngine(t)
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))
	sink["uri"] = uri
	now := time.Now().UTC()
	p := &models.Pipeline{
		ID: "empty-write", Name: "empty write", CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{
			{ID: "src", Type: models.NodeTypeSourceDB, Name: "Src", Config: map[string]any{"uri": uri, "query": query}},
			{ID: "sink", Type: models.NodeTypeSinkDB, Name: "Sink", Config: sink},
		},
		Edges: []models.Edge{{From: "src", To: "sink"}},
	}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := eng.RunPipeline(p.ID)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("status = %s: %s", run.Status, run.Error)
	}
	logs, err := st.GetLogs(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, l := range logs {
		out.WriteString(l.Message + "\n")
	}
	return out.String()
}

// #1212: whether an overwrite without rows emptied the table depended on
// whether the rows passed through the engine. Each way to write is run here.
func TestAnOverwriteWithoutRowsEmptiesTheTable(t *testing.T) {
	const inDatabase = "Kept in the database"
	const emptied = `the overwrite emptied "brokoli_empty"`
	ways := []struct {
		name string
		env  map[string]string
		says string // proves which way the run went
	}{
		{"in the database", nil, inDatabase},
		{"streamed", map[string]string{"BROKOLI_DATA_PLANE": "interpreted"}, emptied},
		{"statements", map[string]string{"BROKOLI_DATA_PLANE": "interpreted", "BROKOLI_SINK_COPY": "0"}, emptied},
	}
	databases := map[string]func(t *testing.T) string{
		"PostgreSQL": func(t *testing.T) string {
			uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
			if uri == "" {
				t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
			}
			return uri
		},
		"MySQL": mysqlTestURI,
	}
	for name, uriFor := range databases {
		for _, way := range ways {
			for mode, want := range map[string]int{"overwrite": 0, "append": 2} {
				t.Run(name+"/"+way.name+"/"+mode, func(t *testing.T) {
					uri := uriFor(t)
					seedTwoRows(t, uri, "brokoli_empty")
					for k, v := range way.env {
						t.Setenv(k, v)
					}
					log := runEmptyWrite(t, uri, "SELECT id, name FROM brokoli_empty WHERE id > 100",
						map[string]any{"table": "brokoli_empty", "mode": mode})
					if got := countRows(t, uri, "brokoli_empty"); got != want {
						t.Errorf("%d rows left, want %d", got, want)
					}
					if mode == "overwrite" && !strings.Contains(log, way.says) {
						t.Errorf("the log does not say %q, so this ran another way:\n%s", way.says, log)
					}
				})
			}
		}
	}
}

func seedTwoRows(t *testing.T, uri, table string) {
	t.Helper()
	if _, err := ExecuteSQL(uri, fmt.Sprintf(
		"DROP TABLE IF EXISTS %[1]s; CREATE TABLE %[1]s (id INT, name VARCHAR(20)); INSERT INTO %[1]s VALUES (1, 'a'), (2, 'b')", table)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ExecuteSQL(uri, "DROP TABLE IF EXISTS "+table) })
}

func countRows(t *testing.T, uri, table string) int {
	t.Helper()
	ds, err := QueryDatabase(uri, "SELECT id FROM "+table)
	if err != nil {
		t.Fatal(err)
	}
	return len(ds.Rows)
}

// An empty result has no column names when nothing upstream could name them,
// and the clear must not need them.
func TestAnOverwriteWithoutRowsNeedsNoColumns(t *testing.T) {
	uri := filepath.Join(t.TempDir(), "t.db")
	seedTwoRows(t, uri, "t")
	r := &Runner{}
	node := models.Node{ID: "sink", Type: models.NodeTypeSinkDB, Config: map[string]any{"uri": uri, "table": "t", "mode": "replace"}}
	if _, err := r.runSinkDB(context.Background(), node, &common.DataSet{}, columnSchema{}, 1); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, uri, "t"); got != 0 {
		t.Errorf("%d rows left, want none", got)
	}
}

// A table the node would create is left to the first run with rows, since
// only they tell its column types. One nobody creates is a mistake to report.
func TestAnOverwriteWithoutRowsIntoAMissingTable(t *testing.T) {
	databases := map[string]string{
		"SQLite":     filepath.Join(t.TempDir(), "t.db"),
		"PostgreSQL": os.Getenv("BROKOLI_TEST_POSTGRES_URL"),
		"MySQL":      os.Getenv("BROKOLI_TEST_MYSQL_URL"),
	}
	for name, uri := range databases {
		t.Run(name, func(t *testing.T) {
			if uri == "" {
				t.Skip("no test database")
			}
			r := &Runner{}
			node := models.Node{ID: "sink", Type: models.NodeTypeSinkDB, Config: map[string]any{
				"uri": uri, "table": "brokoli_not_there", "mode": "overwrite", "create_table": true}}
			empty := &common.DataSet{Columns: []string{"id"}}
			if _, err := r.runSinkDB(context.Background(), node, empty, columnSchema{}, 1); err != nil {
				t.Errorf("with create_table: %v", err)
			}
			if _, err := QueryDatabase(uri, "SELECT id FROM brokoli_not_there"); err == nil {
				t.Error("the table was created without rows to take its types from")
			}
			node.Config["create_table"] = false
			if _, err := r.runSinkDB(context.Background(), node, empty, columnSchema{}, 1); err == nil {
				t.Error("a table that is not there was not reported")
			}
		})
	}
}

// SQLite has no bulk writer, so migrate's own loop writes there, and it
// cleared the table with the first chunk of rows.
func TestMigrateOverwriteWithoutRowsEmptiesTheTable(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")
	seedTwoRows(t, src, "t")
	for mode, want := range map[string]int{"append": 2, "overwrite": 0} {
		seedTwoRows(t, dst, "t")
		run := runMigratePipeline(t, src, "SELECT id, name FROM t WHERE id > 100", dst, "t", mode, nil, "empty-"+mode)
		if run.Status != models.RunStatusSuccess {
			t.Fatalf("%s: %s: %s", mode, run.Status, run.Error)
		}
		if got := countRows(t, dst, "t"); got != want {
			t.Errorf("%s: %d rows left, want %d", mode, got, want)
		}
	}
}

func TestBigQueryOverwriteWithoutRowsEmptiesTheTable(t *testing.T) {
	if os.Getenv("BROKOLI_BIGQUERY_ENDPOINT") == "" {
		t.Skip("set BROKOLI_BIGQUERY_ENDPOINT to run the BigQuery emulator test")
	}
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	uri, table := "bigquery://test/brokoli_test", fmt.Sprintf("empty_rows_%d", time.Now().UnixNano())
	r := &Runner{}
	node := models.Node{ID: "sink", Type: models.NodeTypeSinkDB, Config: map[string]any{"uri": uri, "table": table, "mode": "overwrite"}}
	if _, err := r.runSinkDB(ctx, node, &common.DataSet{}, columnSchema{}, 1); err != nil {
		t.Fatalf("a table that is not there yet: %v", err)
	}
	for _, q := range []string{"CREATE TABLE %s (id INT64)", "INSERT INTO %s (id) VALUES (1), (2)"} {
		if _, err := QueryBigQuery(ctx, uri, fmt.Sprintf(q, table), nil, googleAuth{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		mode string
		want int
	}{{"append", 2}, {"overwrite", 0}} {
		node.Config["mode"] = step.mode
		if _, err := r.runSinkDB(ctx, node, &common.DataSet{}, columnSchema{}, 1); err != nil {
			t.Fatal(err)
		}
		got, err := QueryBigQuery(ctx, uri, "SELECT id FROM "+table, nil, googleAuth{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Rows) != step.want {
			t.Errorf("%s: %d rows left, want %d", step.mode, len(got.Rows), step.want)
		}
	}
}

func TestIsMissingTableError(t *testing.T) {
	for message, want := range map[string]bool{
		`ERROR: relation "t" does not exist (SQLSTATE 42P01)`:        true,
		`Error 1146 (42S02): Table 'db.t' doesn't exist`:             true,
		`SQL logic error: no such table: t (1)`:                      true,
		`mssql: Invalid object name 't'.`:                            true,
		`code: 60, message: Table default.t does not exist`:          true,
		`googleapi: Error 404: Not found: Table p:d.t was not found`: true,
		`failed to analyze: Table not found: t`:                      true,
		`FATAL: database "shop" does not exist (SQLSTATE 3D000)`:     false,
		`ERROR: permission denied for table t (SQLSTATE 42501)`:      false,
		`dial tcp 127.0.0.1:5432: connect: connection refused`:       false,
	} {
		if got := isMissingTableError(errors.New(message)); got != want {
			t.Errorf("%s: %v, want %v", message, got, want)
		}
	}
}
