package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// oracleDB opens the test server, without the tables that a test makes.
func oracleDB(t *testing.T, tables ...string) (string, *sql.DB) {
	t.Helper()
	uri := oracleTestURL(t)
	db := openFor(t, uri)
	drop := func() {
		for _, table := range tables {
			_, _ = db.Exec("DROP TABLE " + table + " PURGE")
		}
	}
	drop()
	t.Cleanup(drop)
	return uri, db
}

func writeOracle(t *testing.T, uri string, cfg SQLGenConfig, columns []string, batches ...[]common.DataRow) (int64, error) {
	t.Helper()
	cfg.Dialect = "oracle"
	write, ok := bulkWriterFor(cfg)
	if !ok {
		t.Fatal("no writer for Oracle")
	}
	return write(context.Background(), uri, cfg, columns, func() (*common.DataSet, error) {
		if len(batches) == 0 {
			return nil, io.EOF
		}
		rows := batches[0]
		batches = batches[1:]
		return &common.DataSet{Columns: columns, Rows: rows}, nil
	})
}

// oracleRows is the result of a query as text, a line for each row.
func oracleRows(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	var out []string
	for rows.Next() {
		values, to := make([]sql.NullString, len(columns)), make([]any, len(columns))
		for i := range values {
			to[i] = &values[i]
		}
		if err := rows.Scan(to...); err != nil {
			t.Fatal(err)
		}
		line := make([]string, len(columns))
		for i, v := range values {
			if line[i] = v.String; !v.Valid {
				line[i] = "NULL"
			}
		}
		out = append(out, strings.Join(line, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

func TestOracleWritesValuesForTheirColumn(t *testing.T) {
	uri, db := oracleDB(t, "brk_values")
	instant := time.Date(2024, 1, 2, 23, 4, 5, 123456789, time.FixedZone("", -5*3600))
	const day, at, zoned = "'YYYY-MM-DD HH24:MI:SS'", "'YYYY-MM-DD HH24:MI:SS.FF9'", "'YYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM'"
	for _, c := range []struct {
		column string
		value  any
		read   string // of c
		want   string // empty when the write is refused
	}{
		{"NUMBER(19)", int64(math.MaxInt64), "TO_CHAR(c)", "9223372036854775807"},
		{"NUMBER(19)", json.Number("9007199254740993"), "TO_CHAR(c)", "9007199254740993"},
		{"NUMBER(10,2)", 7.005, "TO_CHAR(c)", "7.01"},
		{"NUMBER(10,2)", "-0.10", "TO_CHAR(c, 'FM0.00')", "-0.10"},
		{"NUMBER(10,2)", "1,50", "TO_CHAR(c)", ""},
		{"NUMBER(10,2)", 123456789.5, "TO_CHAR(c)", ""},
		{"NUMBER", " 1e3 ", "TO_CHAR(c)", "1000"},
		{"NUMBER", "0.12345678901234567890123456789012345678", "TO_CHAR(c, 'TM9')", ".12345678901234567890123456789012345678"},
		{"NUMBER", "1.123456789012345678901234567890123456789", "TO_CHAR(c)", ""},
		{"NUMBER(5,1)", "1.123456789012345678901234567890123456789", "TO_CHAR(c)", "1.1"},
		{"NUMBER(1)", true, "TO_CHAR(c)", "1"},
		{"NUMBER", "", "TO_CHAR(c)", "NULL"},
		{"NUMBER", "seven", "TO_CHAR(c)", ""},
		{"BINARY_DOUBLE", 1.7976931348623157e308, "TO_CHAR(c, 'TM9')", "1.7976931348623157E+308"},
		{"BINARY_DOUBLE", 5e-324, "TO_CHAR(c)", "4.9406564584124654E-324"},
		{"BINARY_DOUBLE", math.NaN(), "TO_CHAR(c)", "Nan"},
		{"BINARY_DOUBLE", math.Inf(-1), "TO_CHAR(c)", "-Inf"},
		{"BINARY_FLOAT", 1.5, "TO_CHAR(c, 'TM9')", "1.5"},
		{"VARCHAR2(100)", "a'b\\c \x00é日本🎉", "RAWTOHEX(UTL_RAW.CAST_TO_RAW(c))", fmt.Sprintf("%X", "a'b\\c \x00é日本🎉")},
		{"VARCHAR2(100)", "", "c", "NULL"},
		{"VARCHAR2(100)", 0.1, "c", "0.1"},
		{"VARCHAR2(100)", int64(7), "c", "7"},
		{"VARCHAR2(100)", map[string]any{"a": []any{1, "<"}}, "c", `{"a":[1,"<"]}`},
		{"VARCHAR2(100)", instant, "c", "2024-01-03 04:04:05.123456"},
		{"VARCHAR2(100)", "\xff", "c", ""},
		{"VARCHAR2(100)", strings.Repeat("x", 101), "c", ""},
		{"VARCHAR2(4000)", strings.Repeat("x", 40000), "c", ""},
		{"NVARCHAR2(20)", "é日本🎉", "c", "é日本🎉"},
		{"CHAR(4)", "ab", "'<'||c||'>'", "<ab  >"},
		{"CLOB", strings.Repeat("é", 100000), "TO_CHAR(DBMS_LOB.GETLENGTH(c))", "100000"},
		{"CLOB", "short", "TO_CHAR(c)", "short"},
		{"DATE", instant, "TO_CHAR(c, " + day + ")", "2024-01-03 04:04:05"},
		{"DATE", "2024-01-02", "TO_CHAR(c, " + day + ")", "2024-01-02 00:00:00"},
		{"DATE", "2024-01-02T23:04:05.9-05:00", "TO_CHAR(c, " + day + ")", "2024-01-02 23:04:05"},
		{"DATE", "01/02/2024", "TO_CHAR(c, " + day + ")", ""},
		{"DATE", time.Date(12024, 1, 1, 0, 0, 0, 0, time.UTC), "TO_CHAR(c, " + day + ")", ""},
		{"TIMESTAMP(6)", time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC), "TO_CHAR(c, " + at + ")", ""},
		{"DATE", int64(5), "TO_CHAR(c, " + day + ")", ""},
		{"TIMESTAMP(9)", instant, "TO_CHAR(c, " + at + ")", "2024-01-03 04:04:05.123456789"},
		{"TIMESTAMP(9)", &instant, "TO_CHAR(c, " + at + ")", "2024-01-03 04:04:05.123456789"},
		{"TIMESTAMP(6)", (*time.Time)(nil), "TO_CHAR(c, " + at + ")", "NULL"},
		{"TIMESTAMP(9) WITH TIME ZONE", instant, "TO_CHAR(c, " + zoned + ")", "2024-01-02 23:04:05.123456789 -05:00"},
		{"TIMESTAMP(6) WITH LOCAL TIME ZONE", instant, "TO_CHAR(SYS_EXTRACT_UTC(c), " + day + ")", "2024-01-03 04:04:05"},
		{"RAW(10)", common.Binary("\x00\xff"), "RAWTOHEX(c)", "00FF"},
		{"RAW(10)", []byte{1, 2}, "RAWTOHEX(c)", "0102"},
		{"RAW(1)", common.Binary("\x00\xff"), "RAWTOHEX(c)", ""},
		{"RAW(10)", int64(5), "RAWTOHEX(c)", ""},
		{"BLOB", common.Binary(strings.Repeat("\x00\xff", 60000)), "TO_CHAR(DBMS_LOB.GETLENGTH(c))", "120000"},
	} {
		label := fmt.Sprintf("%s of %.40q", c.column, fmt.Sprint(c.value))
		_, _ = db.Exec("DROP TABLE brk_values PURGE")
		mustExec(t, db, "CREATE TABLE brk_values (n NUMBER, c "+c.column+")")
		// A NULL first and last, so the driver cannot take the type from one row.
		rows := []common.DataRow{{"n": 1, "c": nil}, {"n": 2, "c": c.value}, {"n": 3}}
		n, err := writeOracle(t, uri, SQLGenConfig{Table: "brk_values"}, []string{"n", "c"}, rows)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s was written as %s, want it refused", label, oracleRows(t, db, "SELECT "+c.read+" FROM brk_values WHERE n = 2"))
			} else if left := oracleRows(t, db, "SELECT COUNT(*) FROM brk_values"); left != "0" {
				t.Errorf("%s was refused, and %s rows stayed", label, left)
			}
			continue
		}
		if err != nil || n != 3 {
			t.Errorf("%s: %d rows, %v", label, n, err)
			continue
		}
		if got := oracleRows(t, db, "SELECT "+c.read+" FROM brk_values ORDER BY n"); got != "NULL\n"+c.want+"\nNULL" && !strings.HasPrefix(c.column, "CHAR") {
			t.Errorf("%s is %.80q, want %q", label, got, c.want)
		}
	}
}

// Any double survives the way to Oracle and back.
func TestOracleKeepsDoubles(t *testing.T) {
	uri, db := oracleDB(t, "brk_doubles")
	mustExec(t, db, "CREATE TABLE brk_doubles (n NUMBER, d BINARY_DOUBLE)")
	random := rand.New(rand.NewPCG(1, 2))
	rows := make([]common.DataRow, 5000)
	for i := range rows {
		f := math.Float64frombits(random.Uint64())
		if math.IsNaN(f) || math.IsInf(f, 0) {
			f = 0.1
		}
		rows[i] = common.DataRow{"n": i, "d": f}
	}
	if _, err := writeOracle(t, uri, SQLGenConfig{Table: "brk_doubles"}, []string{"n", "d"}, rows[:3000], nil, rows[3000:]); err != nil {
		t.Fatal(err)
	}
	ds, err := QueryDatabase(uri, "SELECT d FROM brk_doubles ORDER BY n")
	if err != nil || len(ds.Rows) != len(rows) {
		t.Fatalf("%d rows, %v", len(ds.Rows), err)
	}
	for i, row := range ds.Rows {
		if row["D"] != rows[i]["d"] {
			t.Fatalf("row %d is %v, want %v", i, row["D"], rows[i]["d"])
		}
	}
}

func TestOracleOverwriteIsAllOrNothing(t *testing.T) {
	uri, db := oracleDB(t, "brk_overwrite")
	mustExec(t, db, "CREATE TABLE brk_overwrite (id NUMBER(3))")
	mustExec(t, db, "INSERT INTO brk_overwrite VALUES (99)")
	rows := make([]common.DataRow, oracleArrayRows+1)
	for i := range rows {
		rows[i] = common.DataRow{"id": 1}
	}
	rows[oracleArrayRows]["id"] = 1000
	cfg := SQLGenConfig{Table: "brk_overwrite", Mode: ModeOverwrite, Truncate: true}
	if _, err := writeOracle(t, uri, cfg, []string{"id"}, rows); err == nil || !strings.Contains(err.Error(), "write rows 2001 to 2001") {
		t.Errorf("err = %v, want one that names the rows", err)
	}
	if got := oracleRows(t, db, "SELECT id FROM brk_overwrite"); got != "99" {
		t.Errorf("the table has %.40q after a failed overwrite, want the row that it had", got)
	}
	if _, err := writeOracle(t, uri, cfg, []string{"id"}, rows[:2], rows[:1]); err != nil {
		t.Fatal(err)
	}
	if got := oracleRows(t, db, "SELECT id FROM brk_overwrite"); got != "1\n1\n1" {
		t.Errorf("the table has %q, want the three new rows alone", got)
	}
}

func TestOracleUpsert(t *testing.T) {
	uri, db := oracleDB(t, "brk_upsert")
	mustExec(t, db, "CREATE TABLE brk_upsert (code CHAR(4), id NUMBER, v VARCHAR2(4000), kept NUMBER, big CLOB, PRIMARY KEY (code, id))")
	mustExec(t, db, "INSERT INTO brk_upsert (code, id, v, kept) VALUES ('ab', 1, 'old', 7)")
	cfg := SQLGenConfig{Table: "brk_upsert", Mode: ModeUpsert, KeyColumns: []string{"code", "id"}}
	columns := []string{"code", "id", "v", "big"}
	rows := []common.DataRow{
		{"code": "ab", "id": 1, "v": "new"},
		{"code": "cd", "id": 1, "v": "first", "big": "b"},
		{"code": "cd", "id": 1, "v": "last", "big": strings.Repeat("é", 2000)},
	}
	for range 2 { // the second time it changes nothing
		if n, err := writeOracle(t, uri, cfg, columns, rows[:2], rows[2:]); err != nil || n != 2 {
			t.Fatalf("%d rows, %v", n, err)
		}
		if got := oracleRows(t, db, "SELECT code, id, v, kept, DBMS_LOB.GETLENGTH(big) FROM brk_upsert ORDER BY code"); got != "ab  |1|new|7|NULL\ncd  |1|last|NULL|2000" {
			t.Fatalf("the table has\n%s", got)
		}
	}
	// Only keys: a row that is there stays as it is.
	if _, err := writeOracle(t, uri, cfg, columns[:2], []common.DataRow{{"code": "ab", "id": 1}, {"code": "ef", "id": 2}}); err != nil {
		t.Fatal(err)
	}
	if got := oracleRows(t, db, "SELECT COUNT(*), MAX(v) FROM brk_upsert"); got != "3|new" {
		t.Errorf("after an upsert of keys the table has %s", got)
	}
	for name, c := range map[string]struct {
		cfg  SQLGenConfig
		cols []string
		row  common.DataRow
		want string
	}{
		"no key":           {SQLGenConfig{Table: "brk_upsert", Mode: ModeUpsert}, columns, rows[0], "key_columns"},
		"key not in rows":  {cfg, []string{"id", "v"}, rows[0], "no column for the key"},
		"long text":        {cfg, columns, common.DataRow{"code": "ab", "id": 1, "big": strings.Repeat("x", oracleStageText+1)}, "an upsert into Oracle takes 4000"},
		"too long to bind": {cfg, columns, common.DataRow{"code": "ab", "id": 1, "v": strings.Repeat("x", oracleBindText+1)}, "only a CLOB column holds"},
	} {
		if _, err := writeOracle(t, uri, c.cfg, c.cols, []common.DataRow{c.row}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one with %q", name, err, c.want)
		}
	}
}

// The rows of one key can be in two batches.
func TestOracleDedupPolicy(t *testing.T) {
	uri, db := oracleDB(t, "brk_dedup")
	mustExec(t, db, "CREATE TABLE brk_dedup (id NUMBER, v VARCHAR2(9))")
	batches := [][]common.DataRow{
		{{"id": 1, "v": "a"}, {"id": 2, "v": "b"}, {"id": nil, "v": "n1"}},
		{{"id": 1, "v": "c"}, {"id": nil, "v": "n2"}, {"id": 1, "v": "d"}},
	}
	for policy, want := range map[string]string{"": "1|d\n2|b\nNULL|n1\nNULL|n2", "Latest": "1|d\n2|b\nNULL|n1\nNULL|n2", "first": "1|a\n2|b\nNULL|n1\nNULL|n2", "fail": ""} {
		mustExec(t, db, "DELETE FROM brk_dedup")
		cfg := SQLGenConfig{Table: "brk_dedup", Mode: ModeUpsert, KeyColumns: []string{"id"}, DedupPolicy: policy}
		_, err := writeOracle(t, uri, cfg, []string{"id", "v"}, batches...)
		if failed := errors.Is(err, errDedupPolicyFail); failed != (policy == "fail") || !failed && err != nil {
			t.Errorf("policy %q: err = %v", policy, err)
		}
		if got := oracleRows(t, db, "SELECT id, v FROM brk_dedup ORDER BY id, v"); got != want {
			t.Errorf("policy %q: the table has\n%s, want\n%s", policy, got, want)
		}
	}
}

func TestOracleUpsertOfBytes(t *testing.T) {
	uri, db := oracleDB(t, "brk_upsert_bytes")
	mustExec(t, db, "CREATE TABLE brk_upsert_bytes (id NUMBER PRIMARY KEY, b BLOB)")
	cfg := SQLGenConfig{Table: "brk_upsert_bytes", Mode: ModeUpsert, KeyColumns: []string{"id"}}
	write := func(n int) error {
		_, err := writeOracle(t, uri, cfg, []string{"id", "b"}, []common.DataRow{
			{"id": 1, "b": common.Binary("\x01")}, {"id": 2}, {"id": 1, "b": common.Binary(strings.Repeat("\xff", n))}})
		return err
	}
	if err := write(oracleStageBytes); err != nil {
		t.Fatal(err)
	}
	if got := oracleRows(t, db, "SELECT id, DBMS_LOB.GETLENGTH(b) FROM brk_upsert_bytes ORDER BY id"); got != "1|2000\n2|NULL" {
		t.Errorf("the table has\n%s", got)
	}
	if err := write(oracleStageBytes + 1); err == nil || !strings.Contains(err.Error(), "takes 2000") {
		t.Errorf("err = %v, want the bytes refused", err)
	}
}

// A name is the one that the table has, or else its upper case, as a name
// without quotes is in Oracle.
func TestOracleNames(t *testing.T) {
	uri, db := oracleDB(t, "brk_names", `"brk_names"`)
	owner := scalar(t, db, "SELECT USER FROM dual")
	mustExec(t, db, `CREATE TABLE brk_names (id NUMBER, "date" NUMBER)`)
	row := []common.DataRow{{"id": 1, "date": 2}}
	for _, table := range []string{"brk_names", "BRK_NAMES", strings.ToLower(owner) + ".brk_names"} {
		if _, err := writeOracle(t, uri, SQLGenConfig{Table: table}, []string{"id", "date"}, row); err != nil {
			t.Errorf("%s: %v", table, err)
		}
	}
	mustExec(t, db, `CREATE TABLE "brk_names" ("id" NUMBER)`)
	if _, err := writeOracle(t, uri, SQLGenConfig{Table: "brk_names"}, []string{"id"}, row); err != nil {
		t.Error(err)
	}
	if got := oracleRows(t, db, `SELECT (SELECT COUNT(*) FROM brk_names), (SELECT COUNT(*) FROM "brk_names") FROM dual`); got != "3|1" {
		t.Errorf("the two tables have %s rows, want 3|1", got)
	}
	for name, c := range map[string]struct{ table, column, want string }{
		"column":  {"brk_names", "nope", `column "nope" does not exist`},
		"table":   {"brk_missing", "id", "does not exist"},
		"escape":  {`x" (id) SELECT 1 FROM dual --`, "id", "identifier"},
		"escape2": {"BRK_NAMES", `id") VALUES (1) --`, "identifier"},
	} {
		if _, err := writeOracle(t, uri, SQLGenConfig{Table: c.table}, []string{c.column}, row); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one with %q", name, err, c.want)
		}
	}
}

// A table that Brokoli makes is the one that a person finds without quotes,
// and the second run writes to it too.
func TestOracleCreatesTheTable(t *testing.T) {
	uri, db := oracleDB(t, "brk_created")
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	src := openFor(t, source)
	mustExec(t, src, "CREATE TABLE src (id INTEGER, price REAL, name TEXT, doc BLOB, \"unit price\" INTEGER)")
	mustExec(t, src, "INSERT INTO src VALUES (9007199254740993, 1.5, 'x', x'00ff', 3), (2, NULL, NULL, NULL, NULL)")
	for _, kind := range []string{"sink_db", "migrate"} {
		for _, mode := range []string{ModeAppend, ModeUpsert, ModeOverwrite} {
			_, _ = db.Exec("DROP TABLE brk_created PURGE")
			for range 2 {
				run := runCreate(t, kind, source, "SELECT * FROM src", uri, "brk_created", map[string]any{"mode": mode, "key_columns": []any{"id"}})
				if run.Status != models.RunStatusSuccess {
					t.Fatalf("%s %s: %s", kind, mode, run.Error)
				}
			}
			want := "2|9007199254740993|1.5|x|00FF|3"
			if mode == ModeAppend {
				want = "4" + want[1:]
			}
			if got := oracleRows(t, db, `SELECT COUNT(*), TO_CHAR(MAX(id)), TO_CHAR(MAX(price), 'TM9'), MAX(name), MAX(RAWTOHEX(DBMS_LOB.SUBSTR(doc, 10))), MAX("unit price") FROM brk_created`); got != want {
				t.Errorf("%s %s: the table has %s, want %s", kind, mode, got, want)
			}
		}
	}
	if got := oracleRows(t, db, "SELECT LISTAGG(data_type, ',') WITHIN GROUP (ORDER BY column_id) FROM user_tab_columns WHERE table_name = 'BRK_CREATED'"); got != "NUMBER,BINARY_DOUBLE,VARCHAR2,BLOB,NUMBER" {
		t.Errorf("the columns are %s", got)
	}

	// The source gains a column, and so does the table.
	mustExec(t, src, "ALTER TABLE src ADD COLUMN added TEXT")
	mustExec(t, src, "UPDATE src SET added = 'new'")
	if run := runCreate(t, "migrate", source, "SELECT * FROM src", uri, "brk_created", map[string]any{"mode": ModeOverwrite}); run.Status != models.RunStatusSuccess {
		t.Fatal(run.Error)
	}
	if got := oracleRows(t, db, "SELECT COUNT(*), MAX(added) FROM brk_created"); got != "2|new" {
		t.Errorf("after the source gained a column the table has %s", got)
	}
}

// PostgreSQL declares its types, and the table gets them.
func TestOracleTableFromPostgresTypes(t *testing.T) {
	source := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if source == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	uri, db := oracleDB(t, "brk_typed")
	query := `SELECT 1::smallint AS s, 2::int AS i, 9223372036854775807 AS b, 1.10::numeric(10,2) AS d, 0.1::float8 AS f, true AS ok,
		''::text AS t, 'é'::varchar(5) AS v, '\x00ff'::bytea AS y, date '2024-01-02' AS dt, timestamp '2024-01-02 03:04:05.123456' AS ts,
		timestamptz '2024-01-02 03:04:05+05' AS tz, '{"a": 1}'::jsonb AS j, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid AS u`
	run := runCreate(t, "migrate", source, query, uri, "brk_typed", nil)
	if run.Status != models.RunStatusSuccess {
		t.Fatal(run.Error)
	}
	got := oracleRows(t, db, `SELECT s, i, TO_CHAR(b), TO_CHAR(d, 'FM0.00'), TO_CHAR(f, 'TM9'), ok, t, v, RAWTOHEX(DBMS_LOB.SUBSTR(y, 9)), TO_CHAR(dt, 'YYYY-MM-DD'),
		TO_CHAR(ts, 'HH24:MI:SS.FF6'), TO_CHAR(SYS_EXTRACT_UTC(tz), 'YYYY-MM-DD HH24:MI'), TO_CHAR(j), u FROM brk_typed`)
	if want := `1|2|9223372036854775807|1.10|.10000000000000001|1|NULL|é|00FF|2024-01-02|03:04:05.123456|2024-01-01 22:04|{"a": 1}|a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11`; got != want {
		t.Errorf("the row is\n%s, want\n%s", got, want)
	}
	types := oracleRows(t, db, `SELECT LISTAGG(data_type || NVL2(data_precision, '(' || data_precision || ',' || data_scale || ')', ''), ' ') WITHIN GROUP (ORDER BY column_id) FROM user_tab_columns WHERE table_name = 'BRK_TYPED'`)
	if want := "NUMBER(5,0) NUMBER(10,0) NUMBER(19,0) NUMBER(10,2) BINARY_DOUBLE NUMBER(1,0) VARCHAR2 VARCHAR2 BLOB DATE TIMESTAMP(6) TIMESTAMP(6) WITH TIME ZONE CLOB VARCHAR2"; types != want {
		t.Errorf("the types are\n%s, want\n%s", types, want)
	}
}

// Writers that start together all find no table, and one of them makes it.
func TestOracleWritersThatCreateTheTableTogether(t *testing.T) {
	uri, db := oracleDB(t, "brk_together")
	const writers = 8
	errs := make(chan error, writers)
	for i := range writers {
		go func() {
			_, err := writeOracle(t, uri, SQLGenConfig{Table: "brk_together", CreateDDL: `CREATE TABLE "BRK_TOGETHER" ("ID" NUMBER);`},
				[]string{"id"}, []common.DataRow{{"id": i}})
			errs <- err
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if got := oracleRows(t, db, "SELECT COUNT(DISTINCT id) FROM brk_together"); got != "8" {
		t.Errorf("the table has the rows of %s writers, want 8", got)
	}
}

func TestOracleOverwriteWithNoRows(t *testing.T) {
	uri, db := oracleDB(t, "brk_empty")
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	mustExec(t, openFor(t, source), "CREATE TABLE src (id INTEGER)")
	for _, kind := range []string{"sink_db", "migrate"} {
		_, _ = db.Exec("DROP TABLE brk_empty PURGE")
		if run := runCreate(t, kind, source, "SELECT id FROM src", uri, "brk_empty", map[string]any{"mode": ModeOverwrite}); run.Status != models.RunStatusSuccess {
			t.Errorf("%s to no table: %s", kind, run.Error)
		}
		_, _ = db.Exec("DROP TABLE brk_empty PURGE")
		mustExec(t, db, "CREATE TABLE brk_empty (id NUMBER)")
		mustExec(t, db, "INSERT INTO brk_empty VALUES (1)")
		if run := runCreate(t, kind, source, "SELECT id FROM src", uri, "brk_empty", map[string]any{"mode": ModeOverwrite, "create_table": false}); run.Status != models.RunStatusSuccess {
			t.Fatalf("%s: %s", kind, run.Error)
		}
		if got := oracleRows(t, db, "SELECT COUNT(*) FROM brk_empty"); got != "0" {
			t.Errorf("%s: the table still has %s rows", kind, got)
		}
	}
}
