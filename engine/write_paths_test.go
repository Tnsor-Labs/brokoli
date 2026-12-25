package engine

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// writePaths is a database that compareWritePaths writes to.
type writePaths struct {
	uri, dialect string
	create       string                  // what follows the table's name, with a verb for the type of v
	clear        string                  // the statement that empties a table, up to its name
	read         func(typ string) string // v as text, with all that it holds
}

type valueList []any

// refusedValue is a value that the bulk path refuses, because the server would
// store another one.
type refusedValue struct{ v any }

type valueCase struct {
	types  []string
	values valueList
}

// compareWritePaths stores each value in each type twice, by the statement
// path and by the bulk path. Both must fail, or both must store the same.
func compareWritePaths(t *testing.T, w writePaths, cases []valueCase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	db := openFor(t, w.uri)
	const table = "brokoli_write_paths"
	exec := func(q string) error {
		_, err := db.ExecContext(ctx, q)
		return err
	}
	must := func(q string) {
		if err := exec(q); err != nil {
			t.Fatal(err)
		}
	}
	defer db.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+table) //nolint:errcheck
	cfg := SQLGenConfig{Table: table, Mode: ModeAppend, Dialect: w.dialect}
	bulk, ok := bulkWriterFor(cfg)
	if !ok {
		t.Fatal("no bulk path")
	}
	for _, tc := range cases {
		for _, typ := range tc.types {
			stored := func() (v sql.NullString) {
				if err := db.QueryRowContext(ctx, "SELECT "+w.read(typ)+" FROM "+table).Scan(&v); err != nil && err != sql.ErrNoRows {
					t.Fatal(err)
				}
				return v
			}
			must("DROP TABLE IF EXISTS " + table)
			must("CREATE TABLE " + table + " " + fmt.Sprintf(w.create, typ))
			for _, v := range tc.values {
				mark, isRefused := v.(refusedValue)
				if isRefused {
					v = mark.v
				}
				must(w.clear + table)
				stmtErr := exec("INSERT INTO " + table + " VALUES (" + getDialect(w.dialect).formatValue(v) + ")")
				stmtVal := stored()
				must(w.clear + table)
				_, bulkErr := bulkWriteRowsContext(ctx, bulk, w.uri, cfg,
					&common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": v}}})
				bulkVal := stored()

				switch {
				case isRefused && bulkErr == nil:
					t.Errorf("%#v into %s was stored as %q, want it refused", v, typ, bulkVal.String)
				case isRefused:
				case (stmtErr == nil) != (bulkErr == nil):
					t.Errorf("%#v into %s: statement path err=%v (stored %q), bulk path err=%v (stored %q)", v, typ, stmtErr, stmtVal.String, bulkErr, bulkVal.String)
				case stmtVal != bulkVal:
					t.Errorf("%#v into %s: statement path stored %q, bulk path %q", v, typ, stmtVal.String, bulkVal.String)
				}
			}
		}
	}
}
