package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// lateTypes is a dataset of n rows whose last row decides the types.
func lateTypes(n int) *common.DataSet {
	ds := &common.DataSet{Columns: []string{"small", "wide", "number", "words", "day", "flag", "never"}}
	for i := range n {
		row := common.DataRow{"small": fmt.Sprint(i), "wide": fmt.Sprint(i), "number": fmt.Sprint(i), "words": fmt.Sprint(i),
			"day": "2026-01-02", "flag": "true", "never": nil}
		if i == n-1 {
			row["wide"], row["number"], row["words"] = "9000000000", "1.5", "ten"
		}
		ds.Rows = append(ds.Rows, row)
	}
	return ds
}

// The types of a created table must not depend on whether the rows were in
// memory, and one that is carried needs no rows at all.
func TestColumnTypesAreInferredFromEveryBatch(t *testing.T) {
	ds := lateTypes(2*streamBatchRows + 1)
	outputs := streamOutputs(t)
	ref, err := outputs.PutStream(emitBatches(ds), func() []string { return ds.Columns })
	if err != nil {
		t.Fatal(err)
	}
	stored := sinkInput(func() (DatasetBatchReader, io.Closer, error) { return outputs.OpenBatches(ref) })
	got, err := stored.types(t.Context())(ds.Columns)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"small": "INTEGER", "wide": "BIGINT", "number": "FLOAT", "words": "TEXT", "day": "TIMESTAMP", "flag": "BOOLEAN", "never": "TEXT"}
	if inMemory := inferTypes(ds.Columns, ds.Rows); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(inMemory, want) {
		t.Errorf("from batches %v\nfrom rows %v\nwant %v", got, inMemory, want)
	}

	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := stored.types(stopped)(ds.Columns); !errors.Is(err, context.Canceled) {
		t.Errorf("a run that ended: %v", err)
	}
	lost := errors.New("the blob is gone")
	missing := sinkInput(func() (DatasetBatchReader, io.Closer, error) { return nil, nil, lost })
	cfg := SQLGenConfig{Dialect: "postgres", Table: "t", CreateTable: true}
	if _, err := bulkCreateReady(cfg, ds.Columns, missing.types(t.Context())); !errors.Is(err, lost) {
		t.Errorf("an input that cannot be read: %v", err)
	}
	cfg.ColumnTypes = columnSchema{"small": {Class: dbdialect.TypeInt, Bits: 64}}
	if _, err := bulkCreateReady(cfg, []string{"small"}, missing.types(t.Context())); err != nil {
		t.Errorf("read the rows for types that were all carried: %v", err)
	}
}

// The same sink, once with its rows in memory and once streamed, makes the
// same table.
func TestASinkThatCreatesItsTableStreams(t *testing.T) {
	for _, env := range []string{"BROKOLI_TEST_POSTGRES_URL", "BROKOLI_TEST_MYSQL_URL"} {
		t.Run(env, func(t *testing.T) {
			uri := os.Getenv(env)
			if uri == "" {
				t.Skip(env + " not set")
			}
			dir := t.TempDir()
			t.Setenv("BROKOLI_DATA_DIRS", dir)
			ds := lateTypes(2*streamBatchRows + 1)
			if err := os.WriteFile(filepath.Join(dir, "in.csv"), marshalCSV(ds), 0o600); err != nil {
				t.Fatal(err)
			}
			run := func(table string, streamed bool, source map[string]any, mode map[string]any) string {
				t.Helper()
				t.Cleanup(func() { _, _ = ExecuteSQL(uri, "DROP TABLE IF EXISTS "+table) })
				eng, s := newResumeTestEngine(t)
				eng.ArtifactStore = NewLocalDiskArtifactStore(t.TempDir())
				eng.SpillThresholdBytes, eng.StreamThresholdBytes = 1, 1
				if !streamed {
					eng.StreamThresholdBytes = -1
				}
				kind := models.NodeTypeSourceDB
				if source["path"] != nil {
					kind = models.NodeTypeSourceFile
				}
				sink := map[string]any{"uri": uri, "table": table, "create_table": true}
				for k, v := range mode {
					sink[k] = v
				}
				p := &models.Pipeline{ID: "create-" + table, Name: table, Enabled: true, Nodes: []models.Node{
					{ID: "in", Name: "in", Type: kind, Config: source},
					// Keeps the write from being pushed down into the database.
					{ID: "gate", Name: "gate", Type: models.NodeTypeTransform, Config: map[string]any{"rules": []any{
						map[string]any{"type": "drop_columns", "columns": []any{"flag"}}}}},
					{ID: "out", Name: "out", Type: models.NodeTypeSinkDB, Config: sink},
				}, Edges: []models.Edge{{From: "in", To: "gate"}, {From: "gate", To: "out"}}}
				if err := s.CreatePipeline(p); err != nil {
					t.Fatal(err)
				}
				for range 2 { // the table is there the second time
					done, err := eng.RunPipeline(p.ID)
					if err != nil {
						t.Fatal(err)
					}
					logs, err := s.GetLogs(done.ID)
					if err != nil {
						t.Fatal(err)
					}
					byReference := false
					for _, l := range logs {
						byReference = byReference || l.NodeID == "out" && strings.Contains(l.Message, "never materialized")
					}
					if byReference != streamed {
						t.Fatalf("%s: streamed is %v, want %v", table, byReference, streamed)
					}
				}
				columns, err := QueryDatabase(uri, "SELECT column_name AS n, data_type AS t FROM information_schema.columns WHERE table_name = '"+table+"' ORDER BY ordinal_position")
				if err != nil {
					t.Fatal(err)
				}
				rows, err := QueryDatabase(uri, "SELECT * FROM "+table+" ORDER BY wide, words")
				if err != nil {
					t.Fatal(err)
				}
				return string(marshalCSV(columns)) + string(marshalCSV(rows))
			}
			file := map[string]any{"path": filepath.Join(dir, "in.csv")}
			overwrite := map[string]any{"mode": "overwrite"}
			upsert := map[string]any{"mode": "upsert", "key_columns": []any{"wide"}}
			whole := run("sink_bulk_whole", false, file, overwrite)
			if !strings.Contains(strings.ToLower(whole), "wide,bigint") || strings.Count(whole, "\n") != len(ds.Rows)+len(ds.Columns)-1+2 {
				t.Fatalf("the table is\n%.600s", whole)
			}
			if got := run("sink_bulk_streamed", true, file, overwrite); got != whole {
				t.Errorf("streamed:\n%.600s\nin memory:\n%.600s", got, whole)
			}
			table := map[string]any{"uri": uri, "query": "SELECT * FROM sink_bulk_whole"}
			carried := run("sink_bulk_carried_whole", false, table, upsert)
			if got := run("sink_bulk_carried", true, table, upsert); got != carried {
				t.Errorf("streamed with carried types:\n%.600s\nin memory:\n%.600s", got, carried)
			}
		})
	}
}

// A generated script that is large enough to be stored is still a script.
func TestAStoredScriptIsRunAndNotLoaded(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	t.Cleanup(func() { _, _ = ExecuteSQL(uri, "DROP TABLE IF EXISTS sink_bulk_script") })
	outputs := streamOutputs(t)
	script := &common.DataSet{Columns: []string{"sql_output"}, Rows: []common.DataRow{{"sql_output": "CREATE TABLE sink_bulk_script AS SELECT 42 AS answer"}}}
	ref, err := outputs.PutStream(emitBatches(script), func() []string { return script.Columns })
	if err != nil {
		t.Fatal(err)
	}
	node := models.Node{ID: "out", Type: models.NodeTypeSinkDB, Config: map[string]any{"uri": uri, "table": "sink_bulk_script", "create_table": true}}
	if _, err := (&Runner{ctx: t.Context()}).runSinkDBStreamed(t.Context(), node, ref, nil, outputs, 1); err != nil {
		t.Fatal(err)
	}
	got, err := QueryDatabase(uri, "SELECT * FROM sink_bulk_script")
	if err != nil {
		t.Fatal(err)
	}
	if want := []common.DataRow{{"answer": int64(42)}}; !reflect.DeepEqual(got.Rows, want) {
		t.Errorf("the table holds %v, want %v", got.Rows, want)
	}
}

func TestSinkWriteConfigCarriesEverySetting(t *testing.T) {
	uri, got := sinkWriteConfig(models.Node{Config: map[string]any{
		"uri": "clickhouse://h/db", "table": "staging.t", "mode": "upsert", "key_columns": []any{"id", "region"},
		"dedup_policy": "fail", "create_table": true, "truncate": true, "table_engine": "Log",
	}})
	want := SQLGenConfig{Dialect: "clickhouse", Table: "staging.t", Mode: "upsert", KeyColumns: []string{"id", "region"},
		DedupPolicy: "fail", CreateTable: true, Truncate: true, TableEngine: "Log"}
	if uri != "clickhouse://h/db" || !reflect.DeepEqual(got, want) {
		t.Errorf("%s\ngot  %+v\nwant %+v", uri, got, want)
	}
}

// The warnings about rows that may be there twice, or merge on another key,
// must reach the log of a run whose sink streams.
func TestAStreamedSinkWarns(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"id", "code"}, Rows: []common.DataRow{{"id": int64(1), "code": "a"}, {"id": int64(2), "code": "b"}}}
	warnings := func(t *testing.T, config map[string]any) (string, error) {
		t.Helper()
		_, s := newResumeTestEngine(t)
		p := &models.Pipeline{ID: "p", Name: "p"}
		if err := s.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		r := NewRunner(s, nil, p, nil, nil, nil, nil, "", nil)
		r.run = &models.Run{ID: "again", PipelineID: "p", Status: models.RunStatusRunning, ResumedFromRunID: "first"}
		if err := s.CreateRun(r.run); err != nil {
			t.Fatal(err)
		}
		outputs := streamOutputs(t)
		ref, err := outputs.PutStream(emitBatches(ds), func() []string { return ds.Columns })
		if err != nil {
			t.Fatal(err)
		}
		_, sinkErr := r.runSinkDBStreamed(t.Context(), models.Node{ID: "out", Type: models.NodeTypeSinkDB, Config: config}, ref, nil, outputs, 1)
		r.flushLogs()
		logs, err := s.GetLogs("again")
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, l := range logs {
			if l.Level == models.LogLevelWarning {
				b.WriteString(l.Message + "\n")
			}
		}
		return b.String(), sinkErr
	}
	t.Run("clickhouse", func(t *testing.T) {
		// Nothing listens there: the warning comes before the write.
		got, err := warnings(t, map[string]any{"uri": "clickhouse://127.0.0.1:1/db", "table": "t"})
		if err == nil || !strings.Contains(got, "re-runs a ClickHouse write") {
			t.Errorf("warned %q, error %v", got, err)
		}
	})
	t.Run("mysql", func(t *testing.T) {
		uri := os.Getenv("BROKOLI_TEST_MYSQL_URL")
		if uri == "" {
			t.Skip("BROKOLI_TEST_MYSQL_URL not set")
		}
		_, _ = ExecuteSQL(uri, "DROP TABLE IF EXISTS sink_bulk_keys")
		t.Cleanup(func() { _, _ = ExecuteSQL(uri, "DROP TABLE IF EXISTS sink_bulk_keys") })
		if _, err := ExecuteSQL(uri, "CREATE TABLE sink_bulk_keys (id INT PRIMARY KEY, code VARCHAR(9) UNIQUE)"); err != nil {
			t.Fatal(err)
		}
		got, err := warnings(t, map[string]any{"uri": uri, "table": "sink_bulk_keys", "mode": "upsert", "key_columns": []any{"id"}})
		if err != nil || !strings.Contains(got, "any unique index collision") {
			t.Errorf("warned %q, error %v", got, err)
		}
	})
}
