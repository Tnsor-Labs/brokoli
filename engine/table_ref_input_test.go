package engine

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
	"github.com/go-sql-driver/mysql"
)

// A node that is offered a table reference and cannot use it reads the
// rows. It ran against an empty dataset, and the run reported success with
// nothing written. A dbt node offers a reference to whatever comes after
// it, so any node can meet one.
func TestANodeThatCannotUseATableReferenceReadsItsRows(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	table := "brokoli_ref_" + strings.ReplaceAll(common.NewID(), "-", "")
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE ` + table + ` AS SELECT g::bigint AS id, 'city' || g AS city FROM generate_series(1, 3) g`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE ` + table) })
	ref := &TableRef{ConnURI: uri, Query: "SELECT id, city FROM " + table + " ORDER BY id", Columns: []string{"id", "city"}, Dialect: "postgres", Absorbed: []string{"model"}}
	refused := (&TableRef{ConnURI: uri, Query: ref.Query, Columns: ref.Columns, Dialect: "postgres", Absorbed: ref.Absorbed}).
		with("larger", "SELECT id, city, id * 1e308::float8 * 1e10 AS x FROM "+table, []string{"id", "city", "x"}, []TransformRule{{Type: "add_column", Name: "x", Expression: "id * 1e308 * 1e10"}})
	inline := &common.DataSet{Columns: []string{"id", "city"}, Rows: []common.DataRow{{"id": int64(2), "city": "other"}}}

	file := filepath.Join(t.TempDir(), "out.csv")
	for _, c := range []struct {
		name string
		node models.Node
		// other says that a second input arrives as rows.
		other bool
		// ref is the reference, when it is not the usual one.
		ref *TableRef
		// rows is the row count the node reports, out the rows it hands on.
		rows, out int
	}{
		{name: "transform that does not compile", rows: 3, out: 3, node: models.Node{Type: models.NodeTypeTransform,
			Config: map[string]any{"rules": []any{map[string]any{"type": "aggregate", "group_by": []any{"city"},
				"agg_fields": []any{map[string]any{"column": "id", "function": "sum", "alias": "n"}}}}}}},
		{name: "quality check", rows: 3, out: 3, node: models.Node{Type: models.NodeTypeQualityCheck,
			Config: map[string]any{"rules": []any{map[string]any{"column": "id", "rule": "not_null", "on_failure": "block"}}}}},
		{name: "file sink", rows: 3, node: models.Node{Type: models.NodeTypeSinkFile, Config: map[string]any{"path": file, "format": "csv"}}},
		{name: "sink on another server", rows: 3, node: models.Node{Type: models.NodeTypeSinkDB,
			Config: map[string]any{"uri": "sqlite://" + filepath.Join(t.TempDir(), "x.db"), "table": "t", "create_table": true}}},
		{name: "quality check on what the database cannot compute", ref: refused, rows: 3, out: 3, node: models.Node{Type: models.NodeTypeQualityCheck,
			Config: map[string]any{"rules": []any{map[string]any{"column": "x", "rule": "max_null_pct", "on_failure": "warn"}}}}},
		{name: "file sink of what the database cannot compute", ref: refused, rows: 3, node: models.Node{Type: models.NodeTypeSinkFile, Config: map[string]any{"path": file + ".x", "format": "csv"}}},
		{name: "union with a second input", other: true, rows: 4, out: 4, node: models.Node{Type: models.NodeTypeUnion, Config: map[string]any{}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.node.ID, c.node.Name = "node", "node"
			states, others := []edgeResolution{edgeActive}, []string(nil)
			if c.other {
				states, others = append(states, edgeActive), []string{"other"}
			}
			r := runnerForOneNode(t, c.node, others...)
			outputs := r.newOutputs()
			outputs.PutTable("model", cmp.Or(c.ref, ref))
			if c.other {
				outputs.putInline("other", inline)
			}

			if _, err := r.executeNode(c.node, outputs, states, time.Now()); err != nil {
				t.Fatal(err)
			}
			attempts, err := r.store.ListNodeRunsByRun(r.run.ID)
			if err != nil || len(attempts) != 1 {
				t.Fatalf("attempts %+v, %v", attempts, err)
			}
			if attempts[0].RowCount != c.rows {
				t.Errorf("the node reports %d rows, want %d", attempts[0].RowCount, c.rows)
			}
			got, _, err := outputs.Get("node")
			if err != nil {
				t.Fatal(err)
			}
			if c.out > 0 && (got == nil || len(got.Rows) != c.out) {
				t.Errorf("the node hands on %+v, want %d rows", got, c.out)
			}
		})
	}
	written, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if want := "id,city\n1,city1\n2,city2\n3,city3\n"; string(written) != want {
		t.Errorf("the file holds %q, want %q", written, want)
	}
}

// An edge into a node that does not use its input only says what runs
// first, so a relation that may be large is not read for it.
func TestATableReferenceIsNotReadForANodeWithoutInput(t *testing.T) {
	file := filepath.Join(t.TempDir(), "in.csv")
	if err := os.WriteFile(file, []byte("a\n1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := models.Node{ID: "node", Name: "node", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": file, "format": "csv"}}
	r := runnerForOneNode(t, next)
	outputs := r.newOutputs()
	outputs.PutTable("model", &TableRef{ConnURI: "postgres://nobody@127.0.0.1:1/none", Query: "SELECT 1", Columns: []string{"a"}, Dialect: "postgres"})
	if _, err := r.executeNode(next, outputs, []edgeResolution{edgeActive}, time.Now()); err != nil {
		t.Errorf("the relation was read: %v", err)
	}
}

// runnerForOneNode is a runner in the middle of a run: a dbt node "model"
// is done, and node comes after it, then after each of the others.
func runnerForOneNode(t *testing.T, node models.Node, others ...string) *Runner {
	t.Helper()
	_, s := newExecCtxTestEngine(t)
	pipe := &models.Pipeline{ID: common.NewID(), Name: "ref", Enabled: true,
		Nodes: []models.Node{{ID: "model", Name: "model", Type: models.NodeTypeDBT, Config: map[string]any{}}, node},
		Edges: []models.Edge{{From: "model", To: node.ID}}}
	for _, id := range others {
		pipe.Nodes = append(pipe.Nodes, models.Node{ID: id, Name: id, Type: models.NodeTypeSourceFile, Config: map[string]any{}})
		pipe.Edges = append(pipe.Edges, models.Edge{From: id, To: node.ID})
	}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(s, nil, pipe, nil, nil, nil, nil, "", nil)
	r.ctx = context.Background()
	r.run = &models.Run{ID: common.NewID(), PipelineID: pipe.ID, Status: models.RunStatusRunning}
	if err := s.CreateRun(r.run); err != nil {
		t.Fatal(err)
	}
	return r
}

// Only what the pipeline's transforms computed can be done in the engine. A
// source's own query that fails would fail there as well.
func TestASourceThatFailsIsNotRefused(t *testing.T) {
	d, _ := dbdialect.For("mysql")
	failed := fmt.Errorf("write: %w", &mysql.MySQLError{Number: 1690})
	if !d.(dbdialect.Doubles).OutOfRange(failed) {
		t.Fatal("the error is not one of a number out of range")
	}
	source := &TableRef{Query: "SELECT f * 10 AS f FROM t", Columns: []string{"f"}, Dialect: "mysql"}
	computed := source.with("t", "SELECT f, f * 2 AS g FROM t", []string{"f", "g"}, []TransformRule{{Type: "add_column", Name: "g", Expression: "f * 2"}})
	var none *TableRef
	if source.refusedBy(failed) || none.refusedBy(failed) || computed.refusedBy(nil) || computed.refusedBy(errors.New("no such table")) || !computed.refusedBy(failed) {
		t.Error("the wrong failures are taken for a number that does not fit")
	}
}
