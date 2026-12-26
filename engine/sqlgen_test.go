package engine

import (
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

func sqlDS() *common.DataSet {
	return &common.DataSet{
		Columns: []string{"id", "name", "amount", "active", "created_at"},
		Rows: []common.DataRow{
			{"id": "1", "name": "Alice", "amount": "150.50", "active": "true", "created_at": "2024-01-15"},
			{"id": "2", "name": "Bob", "amount": "200", "active": "false", "created_at": "2024-02-20"},
			{"id": "3", "name": "Charlie", "amount": "75.25", "active": "true", "created_at": "2024-03-10"},
		},
	}
}

func TestGenerateSQL_Basic(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "generic", Table: "users", BatchSize: 100,
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, `INSERT INTO "users"`) {
		t.Error("should contain INSERT INTO users")
	}
	if !strings.Contains(sql, "'Alice'") {
		t.Error("should contain Alice")
	}
}

func TestGenerateSQL_CreateTable(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "postgres", Table: "users", BatchSize: 100, CreateTable: true,
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "CREATE TABLE") {
		t.Error("should contain CREATE TABLE")
	}
	if !strings.Contains(sql, "INTEGER") {
		t.Error("should infer INTEGER for id column")
	}
	if !strings.Contains(sql, "DOUBLE PRECISION") {
		t.Error("should infer DOUBLE PRECISION for amount column")
	}
}

func TestGenerateSQL_Postgres(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "postgres", Table: "t", CreateTable: true,
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, `"t"`) {
		t.Error("postgres should use double-quote identifiers")
	}
}

func TestGenerateSQL_MySQL(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "mysql", Table: "t", CreateTable: true,
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "`t`") {
		t.Error("mysql should use backtick identifiers")
	}
	if !strings.Contains(sql, "DOUBLE") {
		t.Error("mysql should use DOUBLE for float")
	}
}

func TestGenerateSQL_SQLite(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "sqlite", Table: "t", CreateTable: true,
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "REAL") {
		t.Error("sqlite should use REAL for float")
	}
}

func TestGenerateSQL_SQLServer(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "sqlserver", Table: "t", CreateTable: true,
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "[t]") {
		t.Error("sqlserver should use bracket identifiers")
	}
}

func TestGenerateSQL_Batching(t *testing.T) {
	ds := &common.DataSet{
		Columns: []string{"id"},
		Rows:    make([]common.DataRow, 5),
	}
	for i := range ds.Rows {
		ds.Rows[i] = common.DataRow{"id": i + 1}
	}

	sql, err := GenerateSQL(SQLGenConfig{
		Table: "t", BatchSize: 2,
	}, ds)
	if err != nil {
		t.Fatal(err)
	}
	count := strings.Count(sql, "INSERT INTO")
	if count != 3 {
		t.Errorf("expected 3 INSERT statements for 5 rows with batch 2, got %d", count)
	}
}

func TestGenerateSQL_NullHandling(t *testing.T) {
	ds := &common.DataSet{
		Columns: []string{"id", "name"},
		Rows: []common.DataRow{
			{"id": "1", "name": nil},
			{"id": "2", "name": ""},
		},
	}
	// nil is NULL. An empty string is an empty string: a database source
	// distinguishes the two, and collapsing them here destroyed that.
	// File sources, where the distinction genuinely does not exist, now
	// resolve it at the loader (an empty CSV field arrives as nil), and
	// EmptyStringAsNull restores the old behaviour for anyone who wants
	// it at the sink.
	sql, err := GenerateSQL(SQLGenConfig{Table: "t"}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(sql, "NULL"); got != 1 {
		t.Errorf("expected 1 NULL (the nil), got %d in:\n%s", got, sql)
	}
	if !strings.Contains(sql, "''") {
		t.Errorf("expected the empty string to survive as an empty literal:\n%s", sql)
	}

	sql, err = GenerateSQL(SQLGenConfig{Table: "t", EmptyStringAsNull: true}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(sql, "NULL"); got != 2 {
		t.Errorf("with EmptyStringAsNull, expected 2 NULLs, got %d", got)
	}
}

func TestGenerateSQL_QuoteEscaping(t *testing.T) {
	ds := &common.DataSet{
		Columns: []string{"name"},
		Rows:    []common.DataRow{{"name": "O'Brien"}},
	}
	sql, err := GenerateSQL(SQLGenConfig{Table: "t"}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "O''Brien") {
		t.Error("should escape single quotes")
	}
}

func TestGenerateSQL_EmptyDataset(t *testing.T) {
	ds := &common.DataSet{Columns: []string{}, Rows: nil}
	_, err := GenerateSQL(SQLGenConfig{Table: "t"}, ds)
	if err == nil {
		t.Error("should error on empty columns")
	}
}

func TestTypeInference(t *testing.T) {
	tests := []struct {
		name     string
		values   []any
		expected string
	}{
		{"integers", []any{"1", "2", "3", "4", "5"}, "INTEGER"},
		{"floats", []any{"1.5", "2.3", "3.7"}, "FLOAT"},
		{"mixed_int_float", []any{"1", "2.5", "3", "4.1"}, "FLOAT"},
		{"booleans", []any{"true", "false", "true"}, "BOOLEAN"},
		{"dates", []any{"2024-01-01", "2024-02-15", "2024-03-20"}, "TIMESTAMP"},
		{"text", []any{"hello", "world", "foo"}, "TEXT"},
		{"empty", []any{nil, nil, nil}, "TEXT"},
		{"bytes", []any{common.Binary("1"), nil, common.Binary("")}, "BINARY"},
		{"text_among_bytes", []any{common.Binary("a"), "a"}, "TEXT"},
		// The type holds every value, not most of them.
		{"one_text_among_integers", []any{"1", "2", "3", "4", "5", "6", "7", "8", "9", "n/a"}, "TEXT"},
		{"one_float_among_integers", []any{1, 2, 3, 4, 5, 6, 7, 8, 9, 1.5}, "FLOAT"},
		{"one_text_among_dates", []any{"2024-01-01", "2024-01-02", "2024-01-03", "2024-01-04", "2024-01-05", "later"}, "TEXT"},
		{"an_integer_among_booleans", []any{true, true, true, true, true, 1}, "TEXT"},
		{"missing_values", []any{1, nil, 3, nil}, "INTEGER"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := make([]common.DataRow, len(tt.values))
			for i, v := range tt.values {
				rows[i] = common.DataRow{"col": v}
			}
			result := inferColumnType("col", rows)
			if result != tt.expected {
				t.Errorf("inferColumnType(%s) = %q, want %q", tt.name, result, tt.expected)
			}
		})
	}
}

func TestSplitStatements(t *testing.T) {
	input := `CREATE TABLE t (id INT);INSERT INTO t VALUES (1, 'hello;world');INSERT INTO t VALUES (2, 'test')`
	stmts := splitStatements(input)
	if len(stmts) != 3 {
		t.Errorf("expected 3 statements, got %d: %v", len(stmts), stmts)
	}
	if !strings.Contains(stmts[1], "hello;world") {
		t.Error("should preserve semicolons inside quotes")
	}
}

// brokoli-sdk#12: write modes for standalone sink_db.

func TestGenerateSQL_Overwrite(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "postgres", Table: "users", Mode: "overwrite",
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, `DELETE FROM "users";`) {
		t.Errorf("overwrite should clear the table first:\n%s", sql)
	}
	if !strings.Contains(sql, `INSERT INTO "users"`) {
		t.Errorf("overwrite should still insert:\n%s", sql)
	}
	if strings.Index(sql, "DELETE FROM") > strings.Index(sql, "INSERT INTO") {
		t.Error("DELETE must come before INSERT")
	}
}

func TestGenerateSQL_UpsertPostgres(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "postgres", Table: "users", Mode: "upsert", KeyColumns: []string{"id"},
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, `ON CONFLICT ("id") DO UPDATE SET`) {
		t.Errorf("postgres upsert should use ON CONFLICT DO UPDATE:\n%s", sql)
	}
	if !strings.Contains(sql, `"name" = EXCLUDED."name"`) {
		t.Errorf("should set non-key columns from EXCLUDED:\n%s", sql)
	}
	if strings.Contains(sql, `"id" = EXCLUDED."id"`) {
		t.Error("must not update the key column itself")
	}
}

func TestGenerateSQL_UpsertMySQL(t *testing.T) {
	sql, err := GenerateSQL(SQLGenConfig{
		Dialect: "mysql", Table: "users", Mode: "upsert", KeyColumns: []string{"id"},
	}, sqlDS())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "ON DUPLICATE KEY UPDATE") {
		t.Errorf("mysql upsert should use ON DUPLICATE KEY UPDATE:\n%s", sql)
	}
	if !strings.Contains(sql, "AS brokoli_new ON DUPLICATE KEY UPDATE") {
		t.Errorf("mysql upsert should use the row alias, not deprecated VALUES():\n%s", sql)
	}
	if !strings.Contains(sql, "`name` = brokoli_new.`name`") {
		t.Errorf("should set columns from the row alias:\n%s", sql)
	}
	if strings.Contains(sql, "VALUES(`") {
		t.Errorf("VALUES() is deprecated since MySQL 8.0.20 and must not be emitted:\n%s", sql)
	}
	// The key column is asserted, not updated.
	if strings.Contains(sql, "`id` = brokoli_new.`id`") {
		t.Error("must not update the key column itself")
	}
}

func TestGenerateSQL_UpsertMySQLRequiresKeyColumns(t *testing.T) {
	// MySQL merges on whatever unique index collides, so without
	// key_columns there is nothing to validate the table against and the
	// merge key would be whatever the schema happens to contain.
	_, err := GenerateSQL(SQLGenConfig{
		Dialect: "mysql", Table: "users", Mode: "upsert",
	}, sqlDS())
	if err == nil {
		t.Fatal("mysql upsert without key_columns must error")
	}
	if !strings.Contains(err.Error(), "key_columns") {
		t.Errorf("error should name key_columns: %v", err)
	}
}

func TestGenerateSQL_UpsertRequiresKeyColumns(t *testing.T) {
	_, err := GenerateSQL(SQLGenConfig{
		Dialect: "postgres", Table: "users", Mode: "upsert",
	}, sqlDS())
	if err == nil {
		t.Fatal("postgres upsert without key_columns must error")
	}
	if !strings.Contains(err.Error(), "key_columns") {
		t.Errorf("error should name key_columns: %v", err)
	}
}

func TestGenerateSQL_UpsertUnsupportedDialect(t *testing.T) {
	_, err := GenerateSQL(SQLGenConfig{
		Dialect: "sqlserver", Table: "users", Mode: "upsert", KeyColumns: []string{"id"},
	}, sqlDS())
	if err == nil {
		t.Fatal("upsert on an unsupported dialect must error, not silently insert")
	}
}

func TestGenerateSQL_UnknownModeErrors(t *testing.T) {
	_, err := GenerateSQL(SQLGenConfig{
		Dialect: "postgres", Table: "users", Mode: "merge",
	}, sqlDS())
	if err == nil {
		t.Fatal("an unknown write mode must error")
	}
}

func TestDialectForURI(t *testing.T) {
	cases := map[string]string{
		"postgres://x":   "postgres",
		"mysql://x":      "mysql",
		"/tmp/a.db":      "sqlite",
		"sqlserver://x":  "sqlserver",
		"snowflake://x":  "snowflake",
		"oracle://x":     "oracle",
		"databricks://x": "databricks",
	}
	for uri, want := range cases {
		if got := dialectForURI(uri); got != want {
			t.Errorf("dialectForURI(%q) = %q, want %q", uri, got, want)
		}
	}
}

// #377: the staged-upsert renderers. The live behaviour is pinned in
// bulk_upsert_test.go; these pin the SQL shapes, which is what a reviewer
// and a future dialect need to see.
func TestUpsertMergeSQLPostgres(t *testing.T) {
	d := getDialect("postgres")
	stmts, err := d.upsertMergeSQL("t", []string{"id", "name", "age"}, []string{"id"})
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 2 {
		t.Fatalf("want update+insert, got %d statements", len(stmts))
	}
	update, insert := stmts[0], stmts[1]
	if !strings.Contains(update, `UPDATE "t" t SET "name" = s."name", "age" = s."age"`) {
		t.Errorf("update shape wrong: %s", update)
	}
	if strings.Contains(update, `"id" = s."id",`) || strings.Contains(update, `SET "id"`) {
		t.Errorf("the key column must not be in the SET list: %s", update)
	}
	if !strings.Contains(insert, "WHERE NOT EXISTS") || !strings.Contains(insert, `t."id" = s."id"`) {
		t.Errorf("insert must anti-join on the key: %s", insert)
	}
	if strings.Contains(update, "ON CONFLICT") || strings.Contains(insert, "ON CONFLICT") {
		t.Error("the staged merge must not use ON CONFLICT -- measured 3-6x slower (see upsertMergeSQL)")
	}

	// Every column in the key: nothing to update, insert-only.
	stmts, err = d.upsertMergeSQL("t", []string{"a", "b"}, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 1 || !strings.Contains(stmts[0], "WHERE NOT EXISTS") {
		t.Errorf("all-keys should degrade to the anti-join insert alone: %v", stmts)
	}
}

func TestUpsertMergeSQLMySQL(t *testing.T) {
	d := getDialect("mysql")
	stmts, err := d.upsertMergeSQL("t", []string{"id", "name"}, []string{"id"})
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 1 {
		t.Fatalf("want one statement, got %d", len(stmts))
	}
	m := stmts[0]
	// ORDER BY is what carries last-write-wins on this backend.
	if !strings.Contains(m, "ORDER BY __brokoli_seq") {
		t.Errorf("the merge must order by staging sequence: %s", m)
	}
	if !strings.Contains(m, "ON DUPLICATE KEY UPDATE `name` = `brokoli_upsert_stage`.`name`") {
		t.Errorf("update values must come from the stage: %s", m)
	}
	if strings.Contains(m, "VALUES(") {
		t.Errorf("VALUES() is deprecated since MySQL 8.0.20: %s", m)
	}
}

func TestUpsertStageAndDedupSQL(t *testing.T) {
	pg := getDialect("postgres")
	ddl := pg.upsertStageDDL("t")
	if len(ddl) != 2 || !strings.Contains(ddl[0], "ON COMMIT DROP") || !strings.Contains(ddl[1], "BIGSERIAL") {
		t.Errorf("postgres stage DDL wrong: %v", ddl)
	}
	dedup := pg.upsertDedupSQL([]string{"id", "region"})
	for _, want := range []string{`a."id" = b."id"`, `a."region" = b."region"`, "a.__brokoli_seq < b.__brokoli_seq"} {
		if !strings.Contains(dedup, want) {
			t.Errorf("dedup missing %q: %s", want, dedup)
		}
	}

	my := getDialect("mysql")
	ddl = my.upsertStageDDL("t")
	// AS SELECT rather than LIKE: LIKE would copy the target's unique
	// indexes, and a unique index on the stage rejects exactly the in-set
	// duplicates the last-write-wins rule exists to resolve.
	if len(ddl) != 2 || !strings.Contains(ddl[0], "AS SELECT * FROM `t` WHERE 1=0") {
		t.Errorf("mysql stage DDL wrong: %v", ddl)
	}
	if !strings.Contains(ddl[1], "AUTO_INCREMENT") {
		t.Errorf("mysql stage needs the sequence column: %v", ddl)
	}

	// A dialect with no staged path says so.
	if _, err := getDialect("sqlserver").upsertMergeSQL("t", []string{"a"}, []string{"a"}); err == nil {
		t.Error("an unsupported dialect must refuse, not render something")
	}
	if _, err := pg.upsertMergeSQL("t", []string{"a"}, nil); err == nil {
		t.Error("a merge without key columns must refuse")
	}
}

func TestUpsertDedupPolicySQL(t *testing.T) {
	pg := getDialect("postgres")
	// keep-latest (default/empty) deletes rows with a SMALLER seq than another.
	for _, pol := range []string{"", "latest"} {
		if sql := pg.upsertDedupSQLPolicy([]string{"id"}, pol); !strings.Contains(sql, "a.__brokoli_seq < b.__brokoli_seq") {
			t.Errorf("policy %q should keep latest: %s", pol, sql)
		}
	}
	// keep-first deletes rows with a LARGER seq than another.
	if sql := pg.upsertDedupSQLPolicy([]string{"id"}, "first"); !strings.Contains(sql, "a.__brokoli_seq > b.__brokoli_seq") {
		t.Errorf("first policy should keep first: %s", sql)
	}
	// the duplicate-count query (for "fail") matches rows sharing a key with a
	// different-seq row, scoped to the key columns.
	cnt := pg.upsertDuplicateCountSQL([]string{"id", "region"})
	for _, want := range []string{"COUNT(*)", `a."id" = b."id"`, `a."region" = b."region"`, "a.__brokoli_seq <> b.__brokoli_seq", "EXISTS"} {
		if !strings.Contains(cnt, want) {
			t.Errorf("duplicate-count SQL missing %q: %s", want, cnt)
		}
	}
}

// #361: getDialect's switch moved into pkg/dbdialect, and this is the
// behaviour-preservation pin -- every field of every dialect, including
// the aliases and the default-to-generic, asserted against the values the
// old switch carried. The values deliberately live in this test rather
// than referencing the new source: a refactor that changed one would fail
// here instead of agreeing with itself.
func TestGetDialectMatchesLegacyTable(t *testing.T) {
	type row struct {
		name             string
		quoteChar        string
		boolTrue         string
		tsLayout         string
		tsUTC            bool
		backslashEscapes bool
		typeInteger      string
		typeTimestamp    string
		createSuffix     string
	}
	cases := map[string]row{
		"postgres":   {"postgres", `"`, "TRUE", "2006-01-02 15:04:05.999999-07:00", false, false, "INTEGER", "TIMESTAMP", ""},
		"postgresql": {"postgres", `"`, "TRUE", "2006-01-02 15:04:05.999999-07:00", false, false, "INTEGER", "TIMESTAMP", ""},
		"mysql":      {"mysql", "`", "TRUE", "2006-01-02 15:04:05.999999", true, true, "INT", "DATETIME", ""},
		"clickhouse": {"clickhouse", "`", "true", "2006-01-02 15:04:05.999999", true, true, "Int64", "DateTime64(6, 'UTC')", " ENGINE = MergeTree ORDER BY tuple()"},
		"sqlite":     {"sqlite", `"`, "1", "2006-01-02T15:04:05.999999Z07:00", false, false, "INTEGER", "TEXT", ""},
		"sqlserver":  {"sqlserver", "[", "1", "2006-01-02 15:04:05.9999999", true, false, "INT", "DATETIME2", ""},
		"mssql":      {"sqlserver", "[", "1", "2006-01-02 15:04:05.9999999", true, false, "INT", "DATETIME2", ""},
		"generic":    {"generic", `"`, "TRUE", "2006-01-02 15:04:05.999999", true, false, "INTEGER", "TIMESTAMP", ""},
		"oracle":     {"oracle", `"`, "1", "2006-01-02 15:04:05.999999", true, false, "NUMBER(19)", "TIMESTAMP(6)", ""},
		// Unknown names fall to generic, as the old default: arm did.
		"": {"generic", `"`, "TRUE", "2006-01-02 15:04:05.999999", true, false, "INTEGER", "TIMESTAMP", ""},
	}
	for in, want := range cases {
		d := getDialect(in)
		if d.name != want.name || d.quoteChar != want.quoteChar || d.boolTrue != want.boolTrue ||
			d.tsLayout != want.tsLayout || d.tsUTC != want.tsUTC ||
			d.backslashEscapes != want.backslashEscapes ||
			d.typeMap["INTEGER"] != want.typeInteger || d.typeMap["TIMESTAMP"] != want.typeTimestamp ||
			d.createTableSuffix != want.createSuffix {
			t.Errorf("getDialect(%q) = %+v, diverged from the legacy table (want %+v)", in, d, want)
		}
		if d.strQuote != "'" || d.terminator != ";" {
			t.Errorf("getDialect(%q): strQuote/terminator changed", in)
		}
	}
}

// The totality the adapter leans on: every registered dialect carries the
// write vocabulary. This is what turns getDialect's panic into dead code.
func TestEveryRegisteredDialectHasWriteSyntax(t *testing.T) {
	for _, name := range []string{"postgres", "mysql", "clickhouse", "sqlite", "sqlserver", "generic"} {
		d, ok := dbdialect.For(name)
		if !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		sw, ok := d.(dbdialect.StatementWriter)
		if !ok {
			t.Errorf("%s registered without a write vocabulary", name)
			continue
		}
		ws := sw.WriteSyntax()
		if ws.QuoteChar == "" || ws.StrQuote == "" || ws.Terminator == "" ||
			ws.BoolTrue == "" || ws.BoolFalse == "" || len(ws.TypeMap) == 0 || ws.TSLayout == "" {
			t.Errorf("%s has an incomplete write vocabulary: %+v", name, ws)
		}
	}
}

// The new write-only registrations must not have widened any claim: no
// Addresser (nothing compiles against them) and no TypeReader/TypeRenderer
// (typed DDL still falls back to inference). The registry comment calls
// these tiers; this is the tiers as assertions.
func TestWriteOnlyDialectsClaimNothingMore(t *testing.T) {
	for _, name := range []string{"sqlite", "sqlserver", "generic"} {
		d, _ := dbdialect.For(name)
		if _, ok := d.(dbdialect.Addresser); ok {
			t.Errorf("%s implements Addresser; compilation requires a differential corpus", name)
		}
		if _, ok := d.(dbdialect.TypeReader); ok {
			t.Errorf("%s implements TypeReader without the live coverage that earns it", name)
		}
		if _, ok := d.(dbdialect.TypeRenderer); ok {
			t.Errorf("%s implements TypeRenderer without the equivalence tests that earn it", name)
		}
	}
}
