package engine

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// textFlags is what a CSV file gives for a column of booleans, with one value
// that a node before the sink has made.
func textFlags() *common.DataSet {
	ds := &common.DataSet{Columns: []string{"id", "flag"}}
	for i, flag := range []any{"true", "false", "TRUE", "False", nil, true, false} {
		ds.Rows = append(ds.Rows, common.DataRow{"id": fmt.Sprint(i), "flag": flag})
	}
	return ds
}

func checkTextFlags(t *testing.T, uri, table string) {
	t.Helper()
	got, err := QueryDatabase(uri, "SELECT id, flag FROM "+table+" ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var flags []string
	for _, row := range got.Rows {
		flags = append(flags, strings.NewReplacer("1", "true", "0", "false").Replace(fmt.Sprint(row["flag"])))
	}
	if have := strings.Join(flags, " "); have != "true false true false <nil> true false" {
		t.Errorf("the table holds %s", have)
	}
}

// A sink makes a boolean column for text that is always true or false, so the
// column must take that text.
func TestACreatedTableTakesBooleansThatAreText(t *testing.T) {
	for _, env := range []string{"BROKOLI_TEST_POSTGRES_URL", "BROKOLI_TEST_MYSQL_URL", "BROKOLI_TEST_SQLSERVER_URL"} {
		t.Run(env, func(t *testing.T) {
			uri := os.Getenv(env)
			if uri == "" {
				t.Skip(env + " not set")
			}
			const table = "text_booleans"
			_, _ = ExecuteSQL(uri, "DROP TABLE IF EXISTS "+table)
			t.Cleanup(func() { _, _ = ExecuteSQL(uri, "DROP TABLE IF EXISTS "+table) })
			node := models.Node{ID: "out", Type: models.NodeTypeSinkDB, Config: map[string]any{"uri": uri, "table": table, "create_table": true}}
			if _, err := (&Runner{ctx: t.Context()}).runSinkDB(t.Context(), node, textFlags(), nil, 1); err != nil {
				t.Fatal(err)
			}
			checkTextFlags(t, uri, table)
		})
	}
}

// A MySQL server need not allow LOAD DATA, and a column that is no boolean
// keeps the text.
func TestMySQLInsertsBooleansThatAreText(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_MYSQL_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_MYSQL_URL not set")
	}
	db := openFor(t, uri)
	for table, column := range map[string]string{"text_booleans_number": "BOOLEAN", "text_booleans_text": "VARCHAR(9)"} {
		_, _ = db.Exec("DROP TABLE IF EXISTS " + table)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
		if _, err := db.Exec("CREATE TABLE " + table + " (id INT, flag " + column + ")"); err != nil {
			t.Fatal(err)
		}
		inTransaction(t, db, func(ctx context.Context, tx *sql.Tx) error {
			_, err := execInsertBatches(ctx, tx, getDialect("mysql"), table, []string{"id", "flag"}, batchesOf(textFlags(), 3).Next)
			return err
		})
	}
	checkTextFlags(t, uri, "text_booleans_number")
	var kept string
	if err := db.QueryRow("SELECT flag FROM text_booleans_text WHERE id = 2").Scan(&kept); err != nil || kept != "TRUE" {
		t.Errorf("a column of text holds %q, want TRUE: %v", kept, err)
	}
}

func inTransaction(t *testing.T, db *sql.DB, f func(context.Context, *sql.Tx) error) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f(t.Context(), tx); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
