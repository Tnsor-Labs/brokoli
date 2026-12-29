package engine

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestMySQLLoadEscapeStructuralCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"plain":      "plain",
		"tab\there":  `tab\there`,
		"line\nfee":  `line\nfee`,
		"cr\rhere":   `cr\rhere`,
		`back\one`:   `back\\one`,
		`C:\Users\x`: `C:\\Users\\x`,
		`trailing\`:  `trailing\\`,
		// Quotes are data on a load stream, exactly as on COPY.
		`it's "q"`: `it's "q"`,
	} {
		if got := mysqlLoadEscape(in); got != want {
			t.Errorf("mysqlLoadEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMySQLLoadEscapeNullBoolTime(t *testing.T) {
	if got := mysqlLoadEscape(nil); got != `\N` {
		t.Errorf("nil = %q, want \\N", got)
	}
	if got := mysqlLoadEscape(""); got != "" {
		t.Errorf("empty string must stay empty (distinct from NULL), got %q", got)
	}
	// The keywords TRUE/FALSE would be the *string* TRUE in a load field,
	// which coerces to 0 in a numeric column. 1 and 0 are what the keywords
	// evaluate to on the statement path, in every column type.
	if got := mysqlLoadEscape(true); got != "1" {
		t.Errorf("true = %q, want 1", got)
	}
	if got := mysqlLoadEscape(false); got != "0" {
		t.Errorf("false = %q, want 0", got)
	}
	// Same layout and UTC conversion as the mysql dialect's literal, minus
	// the quotes fields do not carry.
	ts := time.Date(2026, 8, 24, 15, 4, 5, 123456000, time.FixedZone("X", 3600))
	if got, want := mysqlLoadEscape(ts), "2026-08-24 14:04:05.123456"; got != want {
		t.Errorf("time = %q, want %q", got, want)
	}
}

// mysqlComLoad reads the server's LOAD DATA statement counter -- the
// anti-vacuity instrument: a path assertion the Go side cannot fake.
func mysqlComLoad(t *testing.T, uri string) int {
	t.Helper()
	db := openMySQLForTest(t, uri)
	var name string
	var n int
	if err := db.QueryRow("SHOW GLOBAL STATUS LIKE 'Com_load'").Scan(&name, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The capability rule from ADR-024: the bulk path may exist only because
// this comparison proves it against the statement path. One corpus, both
// paths, byte-identical destination tables -- and the server's own counter
// proves LOAD DATA actually ran, so the equivalence cannot pass vacuously
// with both sides on the statement path.
func TestMySQLBulkEquivalence(t *testing.T) {
	uri := mysqlTestURI(t)
	db := openMySQLForTest(t, uri)

	for _, tbl := range []string{"bulk_eq_load", "bulk_eq_stmt"} {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + tbl); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE " + tbl + " (id INT, v TEXT, flag BOOLEAN, ts DATETIME(6))"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS " + tbl) })
	}

	ts := time.Date(2026, 8, 24, 15, 4, 5, 123456000, time.UTC)
	rows := []common.DataRow{}
	for i, hv := range hostileValues() {
		rows = append(rows, common.DataRow{"id": i, "v": hv.value, "flag": i%2 == 0, "ts": ts})
	}
	rows = append(rows, common.DataRow{"id": 1000, "v": nil, "flag": nil, "ts": nil})
	ds := &common.DataSet{Columns: []string{"id", "v", "flag", "ts"}, Rows: rows}

	before := mysqlComLoad(t, uri)
	if _, err := bulkWriteRows(loadBatchesToMySQL, uri, SQLGenConfig{
		Dialect: "mysql", Table: "bulk_eq_load", Mode: ModeAppend,
	}, ds); err != nil {
		t.Fatalf("bulk path: %v", err)
	}
	if after := mysqlComLoad(t, uri); after <= before {
		t.Fatal("Com_load did not increase: the bulk path did not actually use LOAD DATA, so this comparison proves nothing")
	}

	stmt, err := GenerateSQL(SQLGenConfig{Dialect: "mysql", Table: "bulk_eq_stmt", Mode: ModeAppend}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteSQL(uri, stmt); err != nil {
		t.Fatalf("statement path: %v", err)
	}

	// Byte-identical, row by row, NULLs included.
	q := func(tbl string) []string {
		var out []string
		rs, err := db.Query("SELECT id, COALESCE(v, '<NULL>'), COALESCE(CAST(flag AS CHAR), '<NULL>'), COALESCE(CAST(ts AS CHAR), '<NULL>') FROM " + tbl + " ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		for rs.Next() {
			var id int
			var v, f, tsv string
			if err := rs.Scan(&id, &v, &f, &tsv); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%d|%s|%s|%s", id, v, f, tsv))
		}
		if err := rs.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	got, want := q("bulk_eq_load"), q("bulk_eq_stmt")
	if len(got) != len(want) {
		t.Fatalf("row counts differ: bulk %d, statement %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("row %d differs:\n  bulk:      %s\n  statement: %s", i, got[i], want[i])
		}
	}
}

// LOAD DATA LOCAL turns the errors of an INSERT into warnings, so the bulk
// path once stored 0 for text in a number column, cut long strings and
// dropped duplicate keys, all with a successful run. Each of these rows must
// fail the write with what an INSERT says, and leave the table as it was.
func TestMySQLBulkRefusesWhatAnInsertRefuses(t *testing.T) {
	uri := mysqlTestURI(t)
	db := openMySQLForTest(t, uri)
	good := common.DataRow{"id": 2, "n": "7", "v": "ok"}

	for _, tc := range []struct {
		name string
		row  common.DataRow
		want string // what MySQL says; empty when it stores the row
		load string // what it says of a load, when that differs
	}{
		{"text in a number column", common.DataRow{"id": 3, "n": "a", "v": "x"}, "Incorrect integer value: 'a' for column 'n'", ""},
		{"an empty string in a number column", common.DataRow{"id": 3, "n": "", "v": "x"}, "Incorrect integer value: '' for column 'n'", ""},
		{"a string that is too long", common.DataRow{"id": 3, "n": 1, "v": "123456"}, "Data too long for column 'v'", "Data truncated for column 'v'"},
		{"a number out of range", common.DataRow{"id": 3, "n": int64(3000000000), "v": "x"}, "Out of range value for column 'n'", ""},
		{"a key that is already there", common.DataRow{"id": 1, "n": 1, "v": "x"}, "Duplicate entry '1' for key", ""},
		{"a key twice in the rows", common.DataRow{"id": 2, "n": 1, "v": "x"}, "Duplicate entry '2' for key", ""},
		{"a null in a not null column", common.DataRow{"id": 3, "n": 1, "v": nil}, "Column 'v' cannot be null", "NULL supplied to NOT NULL column 'v'"},
		{"a number that is rounded", common.DataRow{"id": 3, "n": "7.6", "v": "x"}, "", ""},
		{"spaces past the end of the column", common.DataRow{"id": 3, "n": 1, "v": "1234    "}, "", ""},
		{"a null for the server to number", common.DataRow{"id": nil, "n": 1, "v": "x"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := &common.DataSet{Columns: []string{"id", "n", "v"}, Rows: []common.DataRow{good, tc.row}}
			cfg := SQLGenConfig{Dialect: "mysql", Table: "bulk_refuse", Mode: ModeAppend}
			reset := func() {
				t.Helper()
				for _, stmt := range []string{
					"DROP TABLE IF EXISTS bulk_refuse",
					"CREATE TABLE bulk_refuse (id INT AUTO_INCREMENT PRIMARY KEY, n INT, v VARCHAR(5) NOT NULL)",
					"INSERT INTO bulk_refuse VALUES (1, 1, 'old')",
				} {
					if _, err := db.Exec(stmt); err != nil {
						t.Fatal(err)
					}
				}
			}
			t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS bulk_refuse") })

			reset()
			stmt, err := GenerateSQL(cfg, ds)
			if err != nil {
				t.Fatal(err)
			}
			_, insertErr := ExecuteSQL(uri, stmt)

			reset()
			before := mysqlComLoad(t, uri)
			_, loadErr := bulkWriteRows(loadBatchesToMySQL, uri, cfg, ds)
			if after := mysqlComLoad(t, uri); after <= before {
				t.Fatal("the rows did not take LOAD DATA, so this proves nothing")
			}

			wantRows := 3
			if tc.want != "" {
				wantRows = 1
				for _, got := range []struct {
					path, want string
					err        error
				}{{"INSERT", tc.want, insertErr}, {"LOAD DATA", cmp.Or(tc.load, tc.want), loadErr}} {
					if got.err == nil || !strings.Contains(got.err.Error(), got.want) {
						t.Errorf("%s gave %v, want %q", got.path, got.err, got.want)
					} else if !isRowDataError(got.err) {
						t.Errorf("the error of %s is not seen as one row's fault: %v", got.path, got.err)
					}
				}
			} else if insertErr != nil || loadErr != nil {
				t.Errorf("INSERT gave %v and LOAD DATA %v, want both to store the row", insertErr, loadErr)
			}
			var n int
			if err := db.QueryRow("SELECT COUNT(*) FROM bulk_refuse").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != wantRows {
				t.Errorf("the table has %d rows, want %d", n, wantRows)
			}
		})
	}
}

// A server that is not strict stores a changed value on an INSERT as well,
// so the load does too. It never leaves a row out.
func TestMySQLBulkOnALenientServer(t *testing.T) {
	uri := mysqlTestURI(t)
	separator := "?"
	if strings.Contains(uri, "?") {
		separator = "&"
	}
	lenient := uri + separator + "sql_mode=%27%27"
	db := openMySQLForTest(t, uri)
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS bulk_lenient") })
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS bulk_lenient",
		"CREATE TABLE bulk_lenient (id INT PRIMARY KEY, n INT)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := SQLGenConfig{Dialect: "mysql", Table: "bulk_lenient", Mode: ModeAppend}
	write := func(rows ...common.DataRow) error {
		_, err := bulkWriteRows(loadBatchesToMySQL, lenient, cfg, &common.DataSet{Columns: []string{"id", "n"}, Rows: rows})
		return err
	}
	if err := write(common.DataRow{"id": 1, "n": "a"}); err != nil {
		t.Errorf("a changed value failed the write on a server that allows it: %v", err)
	}
	err := write(common.DataRow{"id": 2, "n": "b"}, common.DataRow{"id": 1, "n": 5})
	if err == nil || !strings.Contains(err.Error(), "stored 1 of 2 rows") {
		t.Errorf("a dropped row gave %v, want an error", err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM bulk_lenient").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("the table has %d rows, want the 1 of the first write", n)
	}
}

// Overwrite through the bulk path keeps Phase 2's atomicity contract: a
// failure mid-stream rolls back both the clear and the partial load, so the
// table still holds what it held before the run started.
func TestMySQLBulkOverwriteAtomic(t *testing.T) {
	uri := mysqlTestURI(t)
	db := openMySQLForTest(t, uri)

	if _, err := db.Exec("DROP TABLE IF EXISTS bulk_atomic"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE bulk_atomic (id INT, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS bulk_atomic") })
	if _, err := db.Exec("INSERT INTO bulk_atomic VALUES (1, 'survivor'), (2, 'survivor')"); err != nil {
		t.Fatal(err)
	}

	sent := false
	_, err := loadBatchesToMySQL(context.Background(), uri, SQLGenConfig{
		Dialect: "mysql", Table: "bulk_atomic", Mode: ModeOverwrite,
	}, []string{"id", "v"}, func() (*common.DataSet, error) {
		if sent {
			return nil, fmt.Errorf("simulated source failure mid-stream")
		}
		sent = true
		return &common.DataSet{Columns: []string{"id", "v"},
			Rows: []common.DataRow{{"id": 10, "v": "doomed"}}}, nil
	})
	if err == nil {
		t.Fatal("a failing source must fail the write")
	}

	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM bulk_atomic WHERE v = 'survivor'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("overwrite failure must leave previous rows intact: want 2 survivors, got %d", n)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM bulk_atomic WHERE v = 'doomed'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("partial load must roll back: found %d doomed rows", n)
	}
}

// An upsert reports what MySQL counts: 1 for a new row and 2 for a changed one.
func TestMySQLBulkUpsertCount(t *testing.T) {
	uri := mysqlTestURI(t)
	db := openMySQLForTest(t, uri)
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS bulk_count") })
	for _, statement := range []string{
		"DROP TABLE IF EXISTS bulk_count",
		"CREATE TABLE bulk_count (id INT PRIMARY KEY, v VARCHAR(10))",
		"INSERT INTO bulk_count VALUES (1, 'old')",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	rows := &wholeDataset{ds: &common.DataSet{Columns: []string{"id", "v"}, Rows: []common.DataRow{{"id": 1, "v": "new"}, {"id": 2, "v": "new"}}}}
	cfg := SQLGenConfig{Dialect: "mysql", Table: "bulk_count", Mode: ModeUpsert, KeyColumns: []string{"id"}}
	affected, err := loadBatchesToMySQL(t.Context(), uri, cfg, []string{"id", "v"}, rows.Next)
	if err != nil {
		t.Fatal(err)
	}
	var changed int
	if err := db.QueryRow("SELECT COUNT(*) FROM bulk_count WHERE v = 'new'").Scan(&changed); err != nil {
		t.Fatal(err)
	}
	if affected != 3 || changed != 2 {
		t.Errorf("reported %d and %d rows are new, want 3 and 2", affected, changed)
	}
}

// A server with local_infile off gets the per-batch INSERT fallback: same
// transaction shape, same contents, no LOAD DATA -- proven by the server's
// own counter standing still. Needs root to toggle the global, so it skips
// where only the app user is available.
func TestMySQLBulkFallsBackWhenLocalInfileDisabled(t *testing.T) {
	uri := mysqlTestURI(t)
	rootURI := os.Getenv("BROKOLI_TEST_MYSQL_ROOT_URL")
	if rootURI == "" {
		t.Skip("BROKOLI_TEST_MYSQL_ROOT_URL not set")
	}
	root := openMySQLForTest(t, rootURI)
	if _, err := root.Exec("SET GLOBAL local_infile = 0"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := root.Exec("SET GLOBAL local_infile = 1"); err != nil {
			t.Errorf("restore local_infile: %v", err)
		}
	}()

	db := openMySQLForTest(t, uri)
	if _, err := db.Exec("DROP TABLE IF EXISTS bulk_fallback"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE bulk_fallback (id INT, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS bulk_fallback") })

	ds := &common.DataSet{Columns: []string{"id", "v"}}
	for i, hv := range hostileValues() {
		ds.Rows = append(ds.Rows, common.DataRow{"id": i, "v": hv.value})
	}

	before := mysqlComLoad(t, uri)
	affected, err := bulkWriteRows(loadBatchesToMySQL, uri, SQLGenConfig{
		Dialect: "mysql", Table: "bulk_fallback", Mode: ModeAppend,
	}, ds)
	if err != nil {
		t.Fatalf("the fallback must succeed where LOAD DATA is refused: %v", err)
	}
	if int(affected) != len(ds.Rows) {
		t.Errorf("affected = %d, want %d", affected, len(ds.Rows))
	}
	if after := mysqlComLoad(t, uri); after != before {
		t.Error("Com_load moved: the fallback still used LOAD DATA somehow")
	}
	for i, hv := range hostileValues() {
		var v string
		if err := db.QueryRow("SELECT v FROM bulk_fallback WHERE id = ?", i).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v != hv.value {
			t.Errorf("%s: fallback corrupted the value: got %q want %q", hv.name, v, hv.value)
		}
	}
}

// The whole point of Phase 3: a MySQL sink is now stream-eligible, and an
// end-to-end run through the engine takes the bulk path -- the server's
// counter, again, is what says so.
func TestSinkDBMySQLBulkEndToEnd(t *testing.T) {
	uri := mysqlTestURI(t)
	db := openMySQLForTest(t, uri)

	if _, err := db.Exec("DROP TABLE IF EXISTS bulk_e2e"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE bulk_e2e (id INT, name TEXT)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS bulk_e2e") })

	dir := t.TempDir()
	csv := dir + "/rows.csv"
	var sb strings.Builder
	sb.WriteString("id,name\n")
	for i := range 500 {
		fmt.Fprintf(&sb, "%d,name-%d\n", i, i)
	}
	writeSinkCSV(t, csv, sb.String())

	before := mysqlComLoad(t, uri)
	run := runSinkPipeline(t, csv, uri, "bulk_e2e", "append", nil)
	if run.Status != "success" {
		t.Fatalf("run status = %s (error: %s)", run.Status, run.Error)
	}
	if after := mysqlComLoad(t, uri); after <= before {
		t.Error("the end-to-end write did not take the LOAD DATA path")
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM bulk_e2e").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 500 {
		t.Errorf("rows = %d, want 500", n)
	}
}
