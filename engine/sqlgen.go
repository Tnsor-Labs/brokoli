package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// Write modes for GenerateSQL.
const (
	ModeAppend    = "append"    // add rows to whatever is already in the table
	ModeOverwrite = "overwrite" // clear the table first, then add the rows
	ModeUpsert    = "upsert"    // insert, updating rows that collide on KeyColumns
)

// SQLGenConfig holds settings for SQL generation.
type SQLGenConfig struct {
	Dialect   string `json:"dialect"`
	Table     string `json:"table"`
	BatchSize int    `json:"batch_size"`
	// CreateTable emits a CREATE TABLE before the writes, from the
	// dataset's inferred types or from ColumnTypes where an upstream could
	// report them. On MySQL, DDL implicitly commits, so a run that creates
	// its table and then fails leaves the empty table behind -- the row
	// write itself still rolls back. Postgres rolls back the creation too.
	//
	// That holds on both write paths. The statement path emits the DDL and
	// the rows as one script; the bulk path takes the DDL through
	// CreateDDL and runs it inside the load's own transaction (#376). The
	// second exists because putting them in one string pinned every row to
	// the statement path, at about 7x on 50k rows.
	CreateTable bool     `json:"create_table"`
	Mode        string   `json:"mode"`        // append (default), overwrite, upsert
	KeyColumns  []string `json:"key_columns"` // conflict target for upsert
	// DedupPolicy decides which row wins when several rows of an upsert share
	// a key: "" or "latest" keeps the last (last-write-wins, the default),
	// "first" keeps the earliest, "fail" stops the run instead of collapsing
	// them. An upsert that cannot apply it fails (see dedup).
	DedupPolicy string `json:"dedup_policy,omitempty"`
	// Partitioned marks an upsert whose ranges are proven disjoint by the
	// migration planner. Postgres can then avoid serializing writers with a
	// table-wide lock.
	Partitioned bool `json:"-"`

	// CreateDDL is a rendered CREATE TABLE for a bulk write to execute
	// inside its own transaction, before the rows (#376).
	//
	// It exists so that creating a table does not cost the bulk path. The
	// DDL and the rows used to be one SQL string, which pinned the whole
	// write to the statement path over one statement -- measured at about
	// 7x on 50k rows. Handing the writers the DDL separately lets the rows
	// go through COPY or LOAD DATA while the creation stays in the same
	// transaction as the load, so Postgres still rolls the table back when
	// the load fails. On MySQL, DDL commits implicitly whatever we do,
	// which is what SQLGenConfig.CreateTable already documents.
	//
	// Set by the caller that renders it; CreateTable is cleared at the same
	// time, since the statement path must not emit it a second time. Not
	// serialised, for the same reason ColumnTypes is not.
	CreateDDL string `json:"-"`

	// TableEngine overrides the ClickHouse ENGINE clause create_table
	// renders (ADR-027: "a stated, overridable default"). The value is the
	// clause body -- "MergeTree ORDER BY (id)" -- written by the pipeline
	// author, who can already run arbitrary SQL through transform and
	// sql_generate nodes, so this is configuration, not untrusted data.
	// Ignored by every other dialect. Not serialised, like the fields
	// below, because it travels from node config to writer in-process.
	TableEngine string `json:"-"`

	// ColumnTypes are the real types an upstream node was able to report
	// for these columns (#363), used in place of inferring them from a
	// sample of values. Per column: anything absent still gets inferred,
	// so a dataset where one column was rewritten by a transform keeps
	// exact types for the rest.
	//
	// Not serialised. It is run-scoped state, and a config that arrived
	// over a wire has no upstream to have learned it from.
	ColumnTypes columnSchema `json:"-"`

	// BinaryColumns are the columns of the table that hold bytes, in a
	// database where a statement writes bytes to one in another way than to a
	// column of text. Nil when that is not known, as for a table that is still
	// to be created. See binaryColumnsOf.
	BinaryColumns map[string]bool `json:"-"`

	// Truncate clears an overwrite's table with TRUNCATE instead of
	// DELETE.
	//
	// DELETE leaves one dead tuple per removed row for autovacuum to
	// collect later, so a table that is fully replaced on every run sits
	// at a multiple of its live size and every subsequent clear scans the
	// bloat. Measured over ten overwrite cycles of a 50,000-row table:
	//
	//	DELETE     7013ms   500,000 dead tuples   137 MB
	//	TRUNCATE   2591ms           0 dead tuples  13 MB
	//
	// It is off by default because it is not a free win: TRUNCATE takes
	// an ACCESS EXCLUSIVE lock, so anything reading the table blocks for
	// the whole load, where DELETE lets readers keep seeing the previous
	// contents through MVCC until the commit. For a table nobody queries
	// mid-load that is the better trade by an order of magnitude; for one
	// backing a dashboard it is not, and the platform cannot tell which
	// it is looking at.
	//
	// On MySQL the request always degrades to DELETE: TRUNCATE implicitly
	// commits there, which would break overwrite's clear-then-insert
	// atomicity. See clearTable.
	Truncate bool `json:"truncate"`

	// EmptyStringAsNull writes "" as NULL instead of an empty literal.
	// Off by default: a database source distinguishes the two already,
	// and collapsing them loses information the source took care to
	// carry. It exists for file sources, where an empty field is
	// genuinely ambiguous and a numeric target column cannot accept ''.
	EmptyStringAsNull bool `json:"empty_string_as_null"`
}

// GenerateSQL produces SQL statements from a DataSet. The statements are
// meant to run as one transaction (ExecuteSQLContext splits on ";"), so overwrite's
// clear-then-insert is atomic.
func GenerateSQL(cfg SQLGenConfig, ds *common.DataSet) (string, error) {
	if len(ds.Columns) == 0 {
		return "", fmt.Errorf("no columns in dataset")
	}

	if cfg.Table == "" {
		cfg.Table = "data"
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.Dialect == "" {
		cfg.Dialect = "generic"
	}
	// SQL Server rejects an INSERT with more than 1,000 row-value
	// expressions. Keep the public batch-size option, but cap it at the
	// server's hard limit so migration and sink paths cannot generate a
	// statement the destination will refuse.
	if (strings.EqualFold(cfg.Dialect, "sqlserver") || strings.EqualFold(cfg.Dialect, "mssql")) && cfg.BatchSize > 1000 {
		cfg.BatchSize = 1000
	}

	// Every identifier that will reach quoteIdent -- the table name, every
	// column, and (for upsert) the conflict-target key columns -- is
	// validated up front, in the one place all of them pass through,
	// rather than threading error returns through quoteIdent and every
	// dialect method that calls it (createTable, insertBatch,
	// upsertBatch). quoteIdent wraps an identifier in the dialect's quote
	// character but never escapes an embedded occurrence of it, so an
	// identifier containing that character breaks out of the quoted
	// token into the surrounding SQL text. Column names in particular are
	// not operator-authored config -- they come from ds.Columns, which
	// for a CSV/Excel source is the file's own header row -- so this is a
	// second-order injection: a pipeline builder who wrote a completely
	// safe sink_db config is still exposed if the upstream file's headers
	// aren't. Rejecting outright is deliberate: no legitimate identifier
	// needs a quote character or a statement terminator in it. quoteIdent
	// also doubles any quote it is handed, as a second layer for paths
	// that quote names this check never saw.
	if err := cfg.validateIdentifiers(ds.Columns); err != nil {
		return "", err
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	switch mode {
	case "", ModeAppend, "replace", ModeOverwrite, ModeUpsert:
	default:
		return "", fmt.Errorf("unsupported write mode %q: expected append, overwrite, or upsert", cfg.Mode)
	}

	if mode == ModeUpsert {
		// Each statement sees only its own rows, and the last one wins.
		if policy, err := cfg.dedup(); err != nil {
			return "", err
		} else if policy != dedupLatest {
			return "", fmt.Errorf("an upsert into %s that runs as statements keeps the last row of a key, and cannot apply dedup_policy %q", cfg.Dialect, policy)
		}
	}

	d := getDialect(cfg.Dialect)
	d.emptyStringAsNull = cfg.EmptyStringAsNull
	d.binaryColumns = cfg.BinaryColumns
	if cfg.TableEngine != "" && d.createTableSuffix != "" {
		d.createTableSuffix = " ENGINE = " + cfg.TableEngine
	}
	var sb strings.Builder

	if cfg.CreateTable {
		columns, err := createdColumns(d, cfg, ds.Columns, typesFromRows(ds.Rows))
		if err != nil {
			return "", err
		}
		if d.binaryColumns == nil { // the table is not there to ask
			d.binaryColumns = make(map[string]bool)
			for _, c := range columns {
				d.binaryColumns[c.name] = isBinaryType(c.sqlType)
			}
		}
		sb.WriteString(d.createTableFrom(d.createTableHead(cfg.Table), columns, cfg.createdKey()))
		sb.WriteString("\n\n")
	}

	// Overwrite clears the table before the inserts, in the same transaction.
	if mode == ModeOverwrite || mode == "replace" {
		sb.WriteString(d.clearTable(cfg.Table, cfg.Truncate) + d.terminator + "\n")
	}

	// Generate INSERT (or upsert) statements in batches.
	for i := 0; i < len(ds.Rows); i += cfg.BatchSize {
		end := min(i+cfg.BatchSize, len(ds.Rows))
		batch := ds.Rows[i:end]
		if mode == ModeUpsert {
			stmt, err := d.upsertBatch(cfg.Table, ds.Columns, cfg.KeyColumns, batch)
			if err != nil {
				return "", err
			}
			sb.WriteString(stmt)
		} else {
			sb.WriteString(d.insertBatch(cfg.Table, ds.Columns, batch))
		}
		sb.WriteString("\n")
	}

	return sb.String(), nil
}

const (
	dedupLatest = "latest"
	dedupFirst  = "first"
	dedupFail   = "fail"
)

// dedup is the DedupPolicy of an upsert, spelled as one of the constants.
func (cfg SQLGenConfig) dedup() (string, error) {
	switch policy := strings.ToLower(strings.TrimSpace(cfg.DedupPolicy)); policy {
	case "":
		return dedupLatest, nil
	case dedupLatest, dedupFirst, dedupFail:
		return policy, nil
	}
	return "", fmt.Errorf("unsupported dedup_policy %q: expected latest, first or fail", cfg.DedupPolicy)
}

// validateIdentifiers checks the names that statements for columns contain.
func (cfg SQLGenConfig) validateIdentifiers(columns []string) error {
	for _, id := range append([]string{cfg.Table}, columns...) {
		if err := validateIdentifier(id); err != nil {
			return fmt.Errorf("invalid identifier %q: %w", id, err)
		}
	}
	for _, id := range cfg.KeyColumns {
		if err := validateIdentifier(id); err != nil {
			return fmt.Errorf("invalid key column %q: %w", id, err)
		}
	}
	return nil
}

// --- Type inference ---

// A typeSource gives the types of columns that nothing but their values can
// tell.
type typeSource func(columns []string) (map[string]string, error)

func typesFromRows(rows []common.DataRow) typeSource {
	return func(columns []string) (map[string]string, error) { return inferTypes(columns, rows), nil }
}

func inferTypes(columns []string, rows []common.DataRow) map[string]string {
	types := make(map[string]string, len(columns))
	for _, col := range columns {
		types[col] = inferColumnType(col, rows)
	}
	return types
}

func inferColumnType(col string, rows []common.DataRow) string {
	var seen seenValues
	for _, row := range rows {
		seen.add(row[col])
	}
	return seen.columnType()
}

// seenValues counts the kinds of values in a column.
type seenValues struct {
	ints, floats, bools, dates, bytes, total int
	// wide records that at least one integer does not fit in 32 bits.
	// Without it the column was declared INTEGER, which every dialect
	// renders as a 32-bit type, so a table created from a bigint column
	// could not hold its own rows: the script generated cleanly and
	// failed on load with "integer out of range" (#547).
	wide bool
}

func (s *seenValues) add(val any) {
	if val == nil {
		return
	}
	s.total++
	switch kind, n := inferKind(val); kind {
	case kindInt:
		s.ints++
		if n > math.MaxInt32 || n < math.MinInt32 {
			s.wide = true
		}
	case kindFloat:
		s.floats++
	case kindBool:
		s.bools++
	case kindDate:
		s.dates++
	case kindBytes:
		s.bytes++
	}
}

// columnType returns a type that holds every value. A type that only fits most
// of them creates a table which refuses the rest.
func (s *seenValues) columnType() string {
	switch s.total {
	case 0:
		return "TEXT"
	case s.ints:
		if s.wide {
			return "BIGINT"
		}
		return "INTEGER"
	case s.ints + s.floats:
		return "FLOAT"
	case s.bools:
		return "BOOLEAN"
	case s.dates:
		return "TIMESTAMP"
	case s.bytes:
		return "BINARY"
	}
	return "TEXT"
}

var dateFormats = []string{
	time.RFC3339,
	"2006-01-02",
	"2006-01-02 15:04:05",
	"01/02/2006",
	"02-01-2006",
}

// The kinds inferKind tells apart.
const (
	kindOther = iota
	kindInt
	kindFloat
	kindBool
	kindDate
	kindBytes
)

// inferKind classifies one value for inferColumnType, as its %v text reads:
// an integer (returned as n), a float, a boolean, a date, or none of them.
// Bytes are bytes, whatever they read as.
// The checks are tried in that order, and each value lands in the first
// that matches.
//
// The text is not always built. An int64, int or bool cell is what its %v
// reads as. A float64 cell reads as an integer when it is whole and below
// a million in magnitude, the only whole floats %v prints as plain digits
// (1e6 prints as 1e+06), and as a float otherwise, NaN and the infinities
// included. Text is parsed
// only as far as it can match: a number starts with a digit, a sign, a
// point, or the i or n of inf and nan; a boolean is four or five bytes; a
// date is at least ten bytes and starts with a digit (see dateFormats).
func inferKind(val any) (int, int64) {
	var s string
	switch v := val.(type) {
	case int64:
		return kindInt, v
	case int:
		return kindInt, int64(v)
	case bool:
		return kindBool, 0
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1e6 {
			return kindInt, int64(v)
		}
		return kindFloat, 0
	case string:
		s = v
	case common.Binary:
		return kindBytes, 0
	default:
		s = fmt.Sprintf("%v", val)
	}
	if s == "" {
		return kindOther, 0
	}
	if mayBeParsedNumber(s) {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return kindInt, n
		}
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return kindFloat, 0
		}
	}
	if len(s) == 4 || len(s) == 5 {
		if lower := strings.ToLower(s); lower == "true" || lower == "false" {
			return kindBool, 0
		}
	}
	if len(s) >= 10 && s[0] >= '0' && s[0] <= '9' && isDate(s) {
		return kindDate, 0
	}
	return kindOther, 0
}

// mayBeParsedNumber is false for text that strconv's ParseInt and
// ParseFloat both refuse on its first character after a sign.
func mayBeParsedNumber(s string) bool {
	if s[0] == '+' || s[0] == '-' {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	switch c := s[0]; {
	case c >= '0' && c <= '9', c == '.':
		return true
	case c == 'i', c == 'I', c == 'n', c == 'N': // inf, infinity, nan
		return true
	}
	return false
}

// isDate reports whether s parses with one of dateFormats. Every one of
// them starts with a digit and is at least ten bytes long (a four-digit
// year and two two-digit fields), which inferKind relies on to skip it.
func isDate(s string) bool {
	for _, f := range dateFormats {
		if _, err := time.Parse(f, s); err == nil {
			return true
		}
	}
	return false
}

// --- Dialects ---

// clearTable renders the statement that empties a table for an overwrite.
//
// TRUNCATE is asked for, not assumed: it is faster and leaves no dead
// tuples, but takes a stronger lock (see SQLGenConfig.Truncate). SQLite
// is the exception — it has no TRUNCATE, and its planner already turns a
// WHERE-less DELETE into the same whole-table drop, so the request is
// satisfied by the statement it would have emitted anyway.
func (d dialect) clearTable(table string, truncate bool) string {
	// ClickHouse always truncates, whatever the flag says. A bare DELETE
	// does not exist there -- DELETE is a lightweight delete that demands
	// a WHERE clause and runs as a background mutation -- and the reason
	// the other backends prefer DELETE (it rolls back inside the write's
	// transaction) is void on a backend with no transactions: nothing
	// rolls back either way, so the honest statement is the fast one.
	if d.name == "clickhouse" {
		return "TRUNCATE TABLE " + d.quoteIdent(table)
	}
	// MySQL is excluded even when truncate is requested: TRUNCATE TABLE
	// implicitly commits there, which breaks the one-transaction contract
	// GenerateSQL states. A failure after the clear would leave the table
	// emptied with nothing to roll back -- the previous rows destroyed and
	// the new ones absent. DELETE is transactional on MySQL, so the truncate
	// request degrades to the correct statement rather than the fast one.
	// Oracle likewise: TRUNCATE is DDL there and commits.
	if truncate && d.name != "sqlite" && d.name != "generic" && d.name != "mysql" && d.name != "oracle" {
		return "TRUNCATE TABLE " + d.quoteIdent(table)
	}
	return "DELETE FROM " + d.quoteIdent(table)
}

type dialect struct {
	name       string
	quoteChar  string
	strQuote   string
	terminator string
	boolTrue   string
	boolFalse  string
	typeMap    map[string]string

	// tsLayout is how a time.Time is rendered for this dialect, and
	// tsUTC says the dialect's literal carries no zone — those are
	// converted to UTC first so the instant survives instead of being
	// silently reinterpreted in the session's timezone.
	tsLayout string
	tsUTC    bool

	// backslashEscapes says the dialect treats a backslash as an escape
	// character inside a string literal, so one in a value has to be escaped
	// to survive.
	//
	// MySQL does this unless NO_BACKSLASH_ESCAPES is set, which is not the
	// default. Postgres does not, because standard_conforming_strings has
	// been on since 9.1 — escaping there would corrupt the value in the other
	// direction, turning one backslash into two. So this is a property of the
	// dialect and not a safety measure to apply everywhere.
	backslashEscapes bool

	// emptyStringAsNull mirrors SQLGenConfig.EmptyStringAsNull; set by
	// GenerateSQL rather than getDialect, since it is a per-write choice
	// and not a property of the dialect.
	emptyStringAsNull bool

	// binaryColumns is SQLGenConfig.BinaryColumns.
	binaryColumns map[string]bool

	// booleanColumns are the ones where the text true or false is written as a
	// boolean, because the database does not read the text as one.
	booleanColumns map[string]bool

	// createTableSuffix is what this dialect requires after the column
	// list of a CREATE TABLE. Empty for every backend but ClickHouse,
	// whose language has no default: a table must declare an ENGINE, and
	// MergeTree ORDER BY tuple() is the one valid for any schema with no
	// ordering assumption smuggled in (ADR-027). A caller with a real
	// sort key overrides it per node (table_engine).
	createTableSuffix string
	// createIfNotExists: see dbdialect.WriteSyntax.CreateIfNotExists.
	createIfNotExists bool
	// keyTextType and keyBinaryType: see dbdialect.WriteSyntax.
	keyTextType, keyBinaryType string
	// upperCaseNames and emptyIsNull: see dbdialect.WriteSyntax.
	upperCaseNames, emptyIsNull bool
}

func getDialect(name string) dialect {
	// One table of backends (#361): the vocabulary lives on each dialect
	// in pkg/dbdialect, and this adapter is all that remains of the switch
	// that used to duplicate it. The aliases and the default-to-generic
	// are the old switch's behaviour, preserved exactly and pinned by
	// TestGetDialectMatchesLegacyTable.
	n := strings.ToLower(name)
	switch n {
	case "postgresql":
		n = "postgres"
	case "mssql":
		n = "sqlserver"
	}
	dd, ok := dbdialect.For(n)
	if !ok {
		n = "generic"
		dd, _ = dbdialect.For(n)
	}
	// Every registered dialect carries the write vocabulary -- a backend
	// the generator cannot spell for could not be a backend at all. The
	// totality is pinned by a test over the whole registry, so a future
	// registration cannot forget it; the panic is for the impossible case
	// the test exists to prevent.
	sw, ok := dd.(dbdialect.StatementWriter)
	if !ok {
		panic("dialect " + n + " registered without a write vocabulary; see StatementWriter")
	}
	ws := sw.WriteSyntax()
	return dialect{
		name: n, quoteChar: ws.QuoteChar, strQuote: ws.StrQuote,
		terminator: ws.Terminator, boolTrue: ws.BoolTrue, boolFalse: ws.BoolFalse,
		typeMap: ws.TypeMap, tsLayout: ws.TSLayout, tsUTC: ws.TSUTC,
		backslashEscapes: ws.BackslashEscapes, createTableSuffix: ws.CreateTableSuffix,
		createIfNotExists: ws.CreateIfNotExists, keyTextType: ws.KeyTextType, keyBinaryType: ws.KeyBinaryType,
		upperCaseNames: ws.UpperCaseNames, emptyIsNull: ws.EmptyIsNull,
	}
}

func (d dialect) quoteIdent(s string) string {
	// A dotted name is schema-qualified ("analytics.daily_revenue") and
	// has to be quoted part by part. Wrapping the whole string in one
	// pair of quotes asks the database for a table whose *name* contains
	// a dot, in the default schema — so a sink pointed at another schema
	// failed with "relation does not exist" while that relation plainly
	// existed.
	//
	// A quote inside a part is doubled, which is how each of these
	// dialects writes one inside a quoted identifier, so a part cannot end
	// its quotes early. That used to rest on every caller having run
	// validateIdentifier, and the same-server migrate path quotes column
	// names read from the source query's result, which nothing validates.
	parts := strings.Split(s, ".")
	for i, part := range parts {
		parts[i] = d.quotePart(part)
	}
	return strings.Join(parts, ".")
}

func (d dialect) quoteIdents(names []string) []string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = d.quoteIdent(name)
	}
	return quoted
}

// quotePart quotes one name, whatever is in it.
func (d dialect) quotePart(name string) string {
	if d.quoteChar == "[" {
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	}
	return d.quoteChar + strings.ReplaceAll(name, d.quoteChar, d.quoteChar+d.quoteChar) + d.quoteChar
}

// namesOf are the names that something called name in a node can have in the
// database, the likeliest first. Where a name without quotes is upper case,
// "orders" is ORDERS, unless someone did quote it.
func (d dialect) namesOf(name string) []string {
	if upper := strings.ToUpper(name); d.upperCaseNames && upper != name {
		return []string{name, upper}
	}
	return []string{name}
}

// createdName is the name that something new gets for a name in a node: the
// one that a person finds without writing quotes.
func (d dialect) createdName(name string) string {
	if d.upperCaseNames && !strings.ContainsFunc(name, func(r rune) bool {
		return r != '.' && r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) {
		return strings.ToUpper(name)
	}
	return name
}

// identifierBreakoutChars are the characters that let an identifier break
// out of quoteIdent's wrapping into the surrounding SQL text: every
// dialect's own quote character (so this list is dialect-independent --
// an identifier destined for one dialect can't smuggle another dialect's
// quote char through either), plus the statement terminator ExecuteSQLContext
// splits generated SQL text on (engine/database.go), which a naive split
// doesn't understand quoting well enough to skip over even inside an
// otherwise-safely-quoted identifier.
const identifierBreakoutChars = "\"`[];\x00"

// validateIdentifier rejects a table/column name that could break out of
// quoteIdent's wrapping, or that's empty. Called once, up front in
// GenerateSQL, for every identifier before any of it reaches a dialect
// method -- see GenerateSQL's call site for why this is checked there
// instead of inside quoteIdent itself.
func validateIdentifier(s string) error {
	if s == "" {
		return fmt.Errorf("identifier cannot be empty")
	}
	if strings.ContainsAny(s, identifierBreakoutChars) {
		return fmt.Errorf("identifier contains a character that cannot be used in a quoted SQL identifier")
	}
	// A dotted identifier is schema-qualified and quoteIdent will quote
	// each part separately, so every part has to stand on its own: an
	// empty one ("a..b", ".t", "t.") would produce an empty quoted
	// token rather than a name.
	if strings.Contains(s, ".") {
		if slices.Contains(strings.Split(s, "."), "") {
			return fmt.Errorf("qualified identifier has an empty part")
		}
	}
	return nil
}

// formatValue renders one value as a SQL literal.
//
// The decision is driven by the value's Go type, not by re-parsing its
// rendered text. Guessing from text silently corrupted ordinary data,
// because a string that happens to look like something else was emitted
// as that something else:
//
//	"00123"            -> 00123     a zip code or account number,
//	                                stored as 123
//	"4111111111111111" -> unquoted  a card number, stored as a numeric
//	"1.50"             -> 1.50      stored as 1.5
//	"true"             -> TRUE      a text column handed a boolean,
//	                                which Postgres rejects outright
//	""                 -> NULL      empty and unknown collapsed together
//
// Quoting a string is safe for non-text targets: every dialect here
// coerces a quoted literal into a numeric, boolean or date column. The
// reverse — emitting a bare token into a text column — is what breaks.
func (d dialect) formatValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "NULL"
	case time.Time:
		return d.formatTime(t)
	case *time.Time:
		if t == nil {
			return "NULL"
		}
		return d.formatTime(*t)
	case bool:
		if t {
			return d.boolTrue
		}
		return d.boolFalse
	case []byte:
		return d.formatBinary(string(t))
	case common.Binary:
		return d.formatBinary(string(t))
	case string:
		if t == "" && d.emptyStringAsNull {
			return "NULL"
		}
		return d.quoteString(t)
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64:
		return fmt.Sprintf("%v", t)
	case float32, float64:
		text := fmt.Sprintf("%v", t)
		if strings.ContainsAny(text, "NI") { // NaN, +Inf or -Inf, which a database takes for a name
			return d.quoteString(text)
		}
		return text
	case json.Number:
		return t.String()
	default:
		// Anything else (a nested value, a struct a driver handed back) is
		// rendered and quoted rather than emitted bare.
		return d.quoteString(valueText(t))
	}
}

// formatBinary renders the bytes of a binary cell. As a string literal where
// that stores the same bytes, since it also fits a column of text, and as a
// literal of bytes where it does not: a string must be valid UTF-8, and SQLite
// ends one at a NUL. Postgres turns bytes into their hexadecimal spelling for
// a column of text, and SQLite keeps what the literal is and not what the
// column is declared as, so there the column decides: see binaryColumns.
func (d dialect) formatBinary(s string) string {
	valid := utf8.ValidString(s)
	switch d.name {
	case "mysql":
		if !valid {
			return fmt.Sprintf("x'%x'", s)
		}
	case "sqlite":
		if !valid || strings.Contains(s, "\x00") {
			return fmt.Sprintf("x'%x'", s)
		}
	}
	return d.formatValue(s)
}

// quoteString wraps a value in the dialect's string quote so that it arrives
// as data rather than as SQL.
//
// Doubling the quote character is not sufficient on its own. On a dialect
// where a backslash escapes, a value ending in one escapes the quote meant to
// close the literal, and everything after it is parsed as SQL instead of
// data — so a Windows path silently loses a character and a hostile value
// escapes the literal entirely. Backslashes are therefore escaped first,
// before the quote is doubled: doing it the other way round would escape the
// backslash that the doubling introduced.
func (d dialect) quoteString(s string) string {
	if d.backslashEscapes {
		s = strings.ReplaceAll(s, `\`, `\\`)
	}
	quoted := d.strQuote + strings.ReplaceAll(s, d.strQuote, d.strQuote+d.strQuote) + d.strQuote
	if d.name == "sqlserver" && !isASCII(s) {
		// Without the N, a literal is in the encoding of the database, and
		// what that does not have is a question mark, in an nvarchar too.
		return "N" + quoted
	}
	return quoted
}

// formatTime renders an instant as a quoted literal for this dialect.
func (d dialect) formatTime(t time.Time) string {
	return d.strQuote + d.timeText(t) + d.strQuote
}

// timeText is the text of an instant in the dialect's own layout.
func (d dialect) timeText(t time.Time) string {
	layout := d.tsLayout
	if layout == "" {
		layout = "2006-01-02 15:04:05.999999"
	}
	if d.tsUTC {
		t = t.UTC()
	}
	return t.Format(layout)
}

// createTableHead opens a CREATE TABLE that does nothing when the table
// is already there, which is what create_table promises: "create the table
// if it does not exist". A plain CREATE TABLE failed every run of a
// pipeline after its first. SQL Server has no IF NOT EXISTS clause, so the
// statement is guarded with OBJECT_ID instead; a backend the generator
// knows nothing about gets the plain form.
func (d dialect) createTableHead(table string) string {
	q := d.quoteIdent(d.createdName(table))
	switch {
	case d.createIfNotExists:
		return "CREATE TABLE IF NOT EXISTS " + q
	case d.name == "sqlserver":
		return "IF OBJECT_ID(N" + strings.TrimPrefix(d.quoteString(q), "N") + ", N'U') IS NULL CREATE TABLE " + q
	default:
		return "CREATE TABLE " + q
	}
}

// columnDef is one column of a CREATE TABLE.
type columnDef struct {
	name, sqlType string
	notNull       bool
}

func (d dialect) inferredColumn(col string, inferred map[string]string) columnDef {
	sqlType := d.typeMap[inferred[col]]
	if sqlType == "" {
		sqlType = "TEXT"
	}
	return columnDef{name: col, sqlType: sqlType}
}

// createTableFrom completes the CREATE TABLE that head opens. A key makes the
// table upsertable: an ON CONFLICT / ON DUPLICATE KEY write needs a PRIMARY
// KEY or UNIQUE on these columns to merge on.
func (d dialect) createTableFrom(head string, columns []columnDef, keyColumns []string) string {
	lines := make([]string, 0, len(columns)+1)
	for _, c := range columns {
		if slices.Contains(keyColumns, c.name) {
			switch {
			case d.keyTextType != "" && c.sqlType == d.typeMap["TEXT"]:
				c.sqlType = d.keyTextType
			case d.keyBinaryType != "" && isBinaryType(c.sqlType):
				c.sqlType = d.keyBinaryType
			}
		}
		line := "  " + d.quoteIdent(d.createdName(c.name)) + " " + c.sqlType
		if c.notNull && !(d.emptyIsNull && holdsEmpty(c.sqlType)) {
			line += " NOT NULL"
		}
		lines = append(lines, line)
	}
	if len(keyColumns) > 0 {
		quoted := make([]string, len(keyColumns))
		for i, k := range keyColumns {
			quoted[i] = d.quoteIdent(d.createdName(k))
		}
		lines = append(lines, "  PRIMARY KEY ("+strings.Join(quoted, ", ")+")")
	}
	return head + " (\n" + strings.Join(lines, ",\n") + "\n)" + d.createTableSuffix + d.terminator
}

// holdsEmpty reports whether a column of an Oracle type can be given an empty
// text or no bytes. Oracle stores both as NULL, so NOT NULL would refuse a
// value that the source has.
func holdsEmpty(sqlType string) bool {
	return strings.HasPrefix(sqlType, "VARCHAR2") || strings.HasPrefix(sqlType, "RAW") || strings.HasSuffix(sqlType, "LOB")
}

func (d dialect) insertBatch(table string, columns []string, rows []common.DataRow) string {
	if len(rows) == 0 {
		return ""
	}

	quotedCols := make([]string, len(columns))
	for i, c := range columns {
		quotedCols[i] = d.quoteIdent(c)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("INSERT INTO %s (%s) VALUES\n",
		d.quoteIdent(table), strings.Join(quotedCols, ", ")))

	for i, row := range rows {
		vals := make([]string, len(columns))
		for j, col := range columns {
			b, ok := row[col].(common.Binary)
			switch {
			case d.booleanColumns[col]:
				vals[j] = d.formatValue(textAsBool(row[col]))
			case !ok || !d.binaryColumns[col]:
				vals[j] = d.formatValue(row[col])
			case d.name == "postgres":
				vals[j] = fmt.Sprintf(`'\x%x'`, string(b))
			case d.name == "sqlserver":
				vals[j] = fmt.Sprintf("0x%x", string(b))
			default:
				vals[j] = fmt.Sprintf("x'%x'", string(b))
			}
		}
		sb.WriteString("  (" + strings.Join(vals, ", ") + ")")
		if i < len(rows)-1 {
			sb.WriteString(",\n")
		}
	}
	sb.WriteString(d.terminator)
	return sb.String()
}

// upsertBatch builds an INSERT that updates rows colliding on keyCols. The
// conflict clause hangs off a normal multi-row INSERT, so all rows in the
// batch share it. Postgres and SQLite name the key columns in the statement
// (ON CONFLICT); MySQL merges on whichever unique index collides
// (ON DUPLICATE KEY), so its key_columns are validated against the table
// before execution instead. Other dialects have no portable form and error,
// so an unsupported upsert fails with a name instead of silently inserting.
func (d dialect) upsertBatch(table string, columns, keyCols []string, rows []common.DataRow) (string, error) {
	insert := strings.TrimSuffix(d.insertBatch(table, columns, rows), d.terminator)

	inKeys := make(map[string]bool, len(keyCols))
	for _, k := range keyCols {
		inKeys[k] = true
	}

	switch d.name {
	case "postgres", "sqlite":
		if len(keyCols) == 0 {
			return "", fmt.Errorf("upsert requires key_columns for %s (the conflict target)", d.name)
		}
		quotedKeys := make([]string, len(keyCols))
		for i, k := range keyCols {
			quotedKeys[i] = d.quoteIdent(k)
		}
		var sets []string
		for _, col := range columns {
			if inKeys[col] {
				continue
			}
			sets = append(sets, d.quoteIdent(col)+" = EXCLUDED."+d.quoteIdent(col))
		}
		if len(sets) == 0 {
			// Every column is part of the key — nothing to update.
			return insert + " ON CONFLICT (" + strings.Join(quotedKeys, ", ") + ") DO NOTHING" + d.terminator, nil
		}
		return insert + " ON CONFLICT (" + strings.Join(quotedKeys, ", ") + ") DO UPDATE SET " + strings.Join(sets, ", ") + d.terminator, nil
	case "mysql":
		// MySQL cannot be told which index to merge on: ON DUPLICATE KEY
		// UPDATE fires on whatever unique index the inserted row collides
		// with. key_columns is therefore an assertion rather than an
		// instruction -- required here so the configuration states the merge
		// key, and verified against the table's actual unique indexes before
		// execution (validateMySQLUpsertKey), because merging on a different
		// key than the one configured rewrites rows the user did not
		// address.
		if len(keyCols) == 0 {
			return "", fmt.Errorf("upsert requires key_columns for mysql (the unique index the merge keys on)")
		}
		// The row alias replaces VALUES(), which MySQL 8.0.20 deprecated
		// and warns about on every statement. The alias form needs 8.0.20+
		// (April 2020); anything older is an unpatched 8.0, and MariaDB --
		// which has no alias form -- is not in the catalog.
		const alias = "brokoli_new"
		var sets []string
		for _, col := range columns {
			if inKeys[col] {
				continue
			}
			sets = append(sets, d.quoteIdent(col)+" = "+alias+"."+d.quoteIdent(col))
		}
		if len(sets) == 0 {
			// Every column is part of the key -- assign the keys to
			// themselves, which is MySQL's idiom for "do nothing" and leaves
			// existing rows untouched.
			for _, col := range columns {
				sets = append(sets, d.quoteIdent(col)+" = "+alias+"."+d.quoteIdent(col))
			}
		}
		return insert + " AS " + alias + " ON DUPLICATE KEY UPDATE " + strings.Join(sets, ", ") + d.terminator, nil
	default:
		return "", fmt.Errorf("upsert is not supported for dialect %q", d.name)
	}
}

// --- Staged upsert (#377) ---
//
// An upsert used to be the one write that could not use a bulk protocol:
// COPY and LOAD DATA insert, and that is all they do, so every upsert was
// rendered as INSERT ... ON CONFLICT text for the server to parse back --
// measured at 22-28k rows/sec on Postgres against 250-400k for COPY, with
// all-inserts and all-conflicts within 15% of each other. The cost was the
// parsing, not the update work.
//
// The shape that fixes it: bulk-load the rows into a session temp table,
// then merge with one statement, all inside the transaction the writers
// already open. The renderers below produce the statements; the writers own
// the sequencing.
//
// # The duplicate-key rule, chosen rather than inherited
//
// Two rows with the same key in one dataset used to behave differently per
// backend, and on Postgres differently per row position: both rows in one
// 100-row batch was an error ("ON CONFLICT DO UPDATE command cannot affect
// row a second time"), while rows in different batches quietly applied
// last-write-wins. MySQL always applied last-write-wins. The staged path
// makes one rule and applies it everywhere: THE LAST ROW IN THE DATASET
// WINS. On Postgres that is a behaviour change -- a run that errored can
// now succeed -- and it is deliberate: the error depended on where a batch
// boundary happened to fall, which is not a contract, it is an accident.
//
// Postgres enforces the rule by deleting all but the last staged row per
// key before merging (the seq column records staging order). MySQL gets it
// from the merge itself: INSERT ... SELECT ... ORDER BY seq processes rows
// in staging order, and a later duplicate updates the earlier row, which is
// the same behaviour its VALUES form always had.
//
// # Why the stage tables look the way they do
//
// Postgres: CREATE TEMP TABLE (LIKE target) copies columns and NOT NULL but
// not indexes, which is exactly right -- a unique index on the stage would
// reject the in-set duplicates the dedup step exists to resolve. ON COMMIT
// DROP ties cleanup to the transaction.
//
// MySQL: LIKE would copy the target's unique indexes, so the stage is
// created with AS SELECT ... WHERE 1=0, which copies only the columns.
// Verified against MySQL 8.4. The synthetic AUTO_INCREMENT key exists
// because MySQL requires AUTO_INCREMENT to be a key; it collides with
// nothing, since it is the one column the load never writes.

// upsertStageName is the session-scoped staging table. A constant name is
// safe because temp tables are per-session and each bulk write opens its
// own connection.
const upsertStageName = "brokoli_upsert_stage"

// upsertStageDDL renders the statements that create the stage. Executed one
// at a time by the writer -- Postgres inside the load's transaction, MySQL
// before it, because CREATE TEMPORARY TABLE inside a transaction is
// forbidden under some binlog configurations and buys nothing there anyway
// (MySQL DDL commits implicitly).
func (d dialect) upsertStageDDL(table string) []string {
	switch d.name {
	case "postgres":
		return []string{
			"CREATE TEMP TABLE " + d.quoteIdent(upsertStageName) +
				" (LIKE " + d.quoteIdent(table) + ") ON COMMIT DROP",
			"ALTER TABLE " + d.quoteIdent(upsertStageName) +
				" ADD COLUMN __brokoli_seq BIGSERIAL",
		}
	case "mysql":
		return []string{
			"CREATE TEMPORARY TABLE " + d.quoteIdent(upsertStageName) +
				" AS SELECT * FROM " + d.quoteIdent(table) + " WHERE 1=0",
			"ALTER TABLE " + d.quoteIdent(upsertStageName) +
				" ADD COLUMN __brokoli_seq BIGINT AUTO_INCREMENT PRIMARY KEY",
		}
	}
	return nil
}

// upsertDedupSQL deletes the staged rows that the policy does not keep: those
// with a later row of the same key, or with an earlier one for "first".
// Postgres only -- MySQL's merge applies the rule by processing order instead,
// because MySQL cannot reference a temp table twice in one statement (ERROR
// 1137).
//
// NULL keys are deliberately not deduplicated: NULL never equals NULL, so
// the target's unique index does not collide such rows either, and they
// all insert -- the same outcome the statement path had.
func (d dialect) upsertDedupSQL(keyCols []string, policy string) string {
	conds := make([]string, 0, len(keyCols)+1)
	for _, k := range keyCols {
		conds = append(conds, "a."+d.quoteIdent(k)+" = b."+d.quoteIdent(k))
	}
	if policy == dedupFirst {
		conds = append(conds, "a.__brokoli_seq > b.__brokoli_seq")
	} else {
		conds = append(conds, "a.__brokoli_seq < b.__brokoli_seq")
	}
	stage := d.quoteIdent(upsertStageName)
	return "DELETE FROM " + stage + " a USING " + stage + " b WHERE " + strings.Join(conds, " AND ")
}

// upsertDuplicateCountSQL counts the staged rows that share a key with
// another, for the "fail" policy. The stage and the keys are quoted.
func upsertDuplicateCountSQL(stage string, keys []string) string {
	list := strings.Join(keys, ", ")
	return "SELECT COALESCE(SUM(n), 0) FROM (SELECT COUNT(*) AS n FROM " + stage +
		" WHERE " + strings.Join(keys, " IS NOT NULL AND ") + " IS NOT NULL GROUP BY " + list + " HAVING COUNT(*) > 1) d"
}

// upsertMergeSQL renders the statements that move the staged rows into the
// target, executed in order inside the writer's transaction.
//
// Postgres deliberately does NOT use INSERT ... ON CONFLICT here. Measured
// on 50k rows against Postgres 16, merging the same staged set:
//
//	INSERT ... ON CONFLICT DO UPDATE     1578ms (all conflicts) / 1358ms (all inserts)
//	UPDATE join + INSERT anti-join        471ms                 /  254ms
//	MERGE (Postgres 15+)                  460ms                 /  219ms
//
// ON CONFLICT pays for per-row speculative insertion into the unique index,
// which is also why the statement-path upsert was slow: the cost was never
// only the SQL-text parsing. The update-then-insert pair gets the same
// result 3-6x faster and works on every supported server version, where
// MERGE would pin Postgres 15. It is only correct under the EXCLUSIVE lock
// the writer takes -- a concurrent insert between the two statements would
// otherwise produce a duplicate-key failure -- and only when the key
// columns are unique, which the writer validates first: an UPDATE joined on
// a non-unique key would update every matching row, where the statement
// path refuses.
//
// The SET list follows upsertBatch's rules: key columns excluded, and the
// all-keys case degrades to insert-only (ON CONFLICT DO NOTHING's meaning).
//
// MySQL is one statement: INSERT ... SELECT ... ORDER BY seq with ON
// DUPLICATE KEY UPDATE. The ORDER BY is what carries last-write-wins --
// rows merge in staging order, so a later duplicate updates the earlier
// row, the same behaviour its VALUES form always had. For the "first" policy
// they merge in the opposite order.
func (d dialect) upsertMergeSQL(table string, columns, keyCols []string, policy string) ([]string, error) {
	if len(keyCols) == 0 {
		return nil, fmt.Errorf("upsert requires key_columns for %s", d.name)
	}
	inKeys := make(map[string]bool, len(keyCols))
	for _, k := range keyCols {
		inKeys[k] = true
	}
	quotedCols := make([]string, len(columns))
	for i, c := range columns {
		quotedCols[i] = d.quoteIdent(c)
	}
	colList := strings.Join(quotedCols, ", ")
	stage := d.quoteIdent(upsertStageName)
	target := d.quoteIdent(table)

	switch d.name {
	case "postgres":
		joins := make([]string, len(keyCols))
		for i, k := range keyCols {
			joins[i] = "t." + d.quoteIdent(k) + " = s." + d.quoteIdent(k)
		}
		joinCond := strings.Join(joins, " AND ")

		var sets []string
		for _, col := range columns {
			if inKeys[col] {
				continue
			}
			sets = append(sets, d.quoteIdent(col)+" = s."+d.quoteIdent(col))
		}

		insert := "INSERT INTO " + target + " (" + colList + ") SELECT " + colList +
			" FROM " + stage + " s WHERE NOT EXISTS (SELECT 1 FROM " + target + " t WHERE " + joinCond + ")"
		if len(sets) == 0 {
			// Every column is part of the key: existing rows have nothing
			// to learn, so only the new ones move.
			return []string{insert}, nil
		}
		update := "UPDATE " + target + " t SET " + strings.Join(sets, ", ") +
			" FROM " + stage + " s WHERE " + joinCond
		return []string{update, insert}, nil

	case "mysql":
		var sets []string
		for _, col := range columns {
			if inKeys[col] {
				continue
			}
			sets = append(sets, d.quoteIdent(col)+" = "+stage+"."+d.quoteIdent(col))
		}
		if len(sets) == 0 {
			for _, col := range columns {
				sets = append(sets, d.quoteIdent(col)+" = "+stage+"."+d.quoteIdent(col))
			}
		}
		order := ""
		if policy == dedupFirst {
			order = " DESC"
		}
		return []string{"INSERT INTO " + target + " (" + colList + ") SELECT " + colList +
			" FROM " + stage + " ORDER BY __brokoli_seq" + order + " ON DUPLICATE KEY UPDATE " +
			strings.Join(sets, ", ")}, nil
	}
	return nil, fmt.Errorf("staged upsert is not supported for dialect %q", d.name)
}
