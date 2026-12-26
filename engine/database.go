package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// dialectForURI maps a connection URI to the SQL dialect name GenerateSQL
// understands, via the same scheme detection DetectDriver uses. Anything
// unrecognized falls back to "generic" — append/overwrite work
// there, and upsert (which has no portable form) errors with a name.
func dialectForURI(uri string) string {
	// Pure scheme detection: the dialect GenerateSQL should target is a
	// property of the URI, not of which drivers this build happens to compile
	// in. Whether the connection can be opened is DetectDriver's business.
	// The claims are the registry's own (#361): each backend states the
	// schemes it speaks for next to the rest of its vocabulary.
	for _, c := range dbdialect.AllURIClaims() {
		if strings.HasPrefix(uri, c.Scheme+"://") {
			return c.Dialect
		}
	}
	// The adapter's recorded leftovers, matching detectDriver's: sqlite
	// filename suffixes, and the schemeless Postgres default. Refused
	// schemes have no registered dialect and fall to generic, exactly as
	// the driver switch used to send them.
	if strings.HasSuffix(uri, ".db") || strings.HasSuffix(uri, ".sqlite") {
		return "sqlite"
	}
	if !strings.Contains(uri, "://") {
		return "postgres"
	}
	return "generic"
}

// DetectDriver returns the Go sql driver name and DSN for a connection URI.
//
// A scheme this recognizes is not the same as a scheme this build can open:
// the connection catalog can offer database types this build has no driver
// for, while pgx, mysql, sqlite, ClickHouse, SQL Server, Oracle, Snowflake
// (engine/snowflake.go) and Databricks (engine/databricks.go) are registered
// here. Naming a driver that was never registered gets database/sql's
// "unknown driver (forgotten import?)", which reads like a build defect
// rather than an unsupported connection type, so check first and say which
// it is.
func DetectDriver(uri string) (string, string, error) {
	if err := refuseNativeDatabase(uri, "database/sql driver detection"); err != nil {
		return "", "", err
	}
	driver, dsn, err := detectDriver(uri)
	if err != nil {
		return "", "", err
	}
	if !driverRegistered(driver) {
		return "", "", errDriverOmitted(schemeOf(uri))
	}
	return driver, dsn, nil
}

// errDriverOmitted is the refusal of a connection type whose driver was left
// out of the binary by a build tag (docs/build-tags.md).
func errDriverOmitted(connType string) error {
	return fmt.Errorf("connection type %q is not supported by this build: its driver was left out by a build tag. "+
		"Run it with a standard build, or see docs/build-tags.md", connType)
}

// driverRegistered reports whether database/sql can open this driver name.
func driverRegistered(name string) bool {
	return slices.Contains(sql.Drivers(), name)
}

// schemeOf names the connection type in an error message without echoing the
// URI, which carries the password.
func schemeOf(uri string) string {
	if i := strings.Index(uri, "://"); i > 0 {
		return uri[:i]
	}
	return "unknown"
}

func detectDriver(uri string) (string, string, error) {
	// Scheme-owned URIs: the registry's own claims (#361). A backend
	// states its schemes, driver, and DSN shape next to the rest of its
	// vocabulary, so adding one means implementing URIClaims, not editing
	// this function.
	for _, c := range dbdialect.AllURIClaims() {
		if strings.HasPrefix(uri, c.Scheme+"://") {
			dsn := uri
			if c.DSN != nil {
				dsn = c.DSN(uri)
			}
			return c.Driver, dsn, nil
		}
	}

	// The adapter's recorded leftovers -- each here because it has no
	// claim to make, not because folding was forgotten:
	switch {
	case strings.HasSuffix(uri, ".db") || strings.HasSuffix(uri, ".sqlite"):
		// A filename, not a scheme: nothing to claim.
		return "sqlite", dbdialect.SQLiteDSN(uri), nil
	default:
		// A scheme nothing claims is refused by that name (#383). It
		// used to fall through to pgx, so bigquery://
		// produced a Postgres driver error about the wrong backend,
		// named confidently -- the failure ADR-024's survey called "a
		// default that guesses". Schemeless strings keep the pgx
		// default deliberately: libpq keyword DSNs and bare
		// host:port/db strings are historically Postgres, and the
		// mapping test pins that.
		if strings.Contains(uri, "://") {
			schemes := make([]string, 0, 12)
			for _, c := range dbdialect.AllURIClaims() {
				schemes = append(schemes, c.Scheme)
			}
			return "", "", fmt.Errorf(
				"connection scheme %q has no driver in this build (supported: %s)",
				schemeOf(uri), strings.Join(schemes, ", "))
		}
		return "pgx", uri, nil
	}
}

func refuseNativeDatabase(uri, operation string) error {
	claim, ok := dbdialect.NativeURI(uri)
	if !ok {
		return nil
	}
	name := claim.Scheme
	if claim.Scheme == "bigquery" {
		name = "BigQuery"
	}
	return fmt.Errorf("%s does not support %s in this build", name, operation)
}

// QueryDatabase opens a connection, runs a query, and returns a DataSet.
// QueryDatabase runs a query and reads its whole result. args are bound to
// the query's placeholders (see bindSQLParams).
func QueryDatabase(uri, query string, args ...any) (*common.DataSet, error) {
	return QueryDatabaseContext(context.Background(), uri, query, args...)
}

// QueryDatabaseContext is QueryDatabase bounded by ctx as well as its own
// five-minute ceiling, so a node's read stops when its attempt does.
func QueryDatabaseContext(ctx context.Context, uri, query string, args ...any) (*common.DataSet, error) {
	if err := refuseNativeDatabase(uri, "query"); err != nil {
		return nil, err
	}
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", driver, RedactDSNError(err, dsn))
	}
	defer db.Close()

	// 5 minute query timeout
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping %s: %w", driver, RedactDSNError(err, dsn))
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("columns: %w", err)
	}

	// Guard the in-memory dataset against the worker's memory budget.
	// Without this, a query returning more than the pod can hold takes
	// the whole process down with an OOM kill — losing every other run
	// on that worker and leaving this one to be failed later by
	// recovery with "interrupted mid-execution", which tells the author
	// nothing about what actually went wrong.
	budget := datasetMemoryBudget()
	var sampledBytes int64
	var maxRows int

	var dataRows []common.DataRow
	scan, err := newRowScannerFor(driver, rows, columns)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		row, err := scan.next(rows)
		if err != nil {
			return nil, err
		}
		dataRows = append(dataRows, row)

		if budget > 0 {
			// Size the first rows, then compare a count — estimating
			// every row would cost more than the guard is worth.
			if len(dataRows) <= datasetSampleRows {
				sampledBytes += estimateRowBytes(row)
				if len(dataRows) == datasetSampleRows {
					avg := max(sampledBytes/int64(datasetSampleRows), 1)
					maxRows = int(budget / avg)
				}
			} else if maxRows > 0 && len(dataRows) > maxRows {
				avg := sampledBytes / int64(datasetSampleRows)
				return nil, fmt.Errorf(
					"query result is too large to hold in memory: stopped after %d rows at about %s (budget %s, roughly %d bytes per row). "+
						"Narrow the query with a WHERE clause or LIMIT, split it across runs, or give the worker more memory "+
						"(BROKOLI_DATASET_MEMORY_BUDGET overrides the budget)",
					len(dataRows), humanBytes(int64(len(dataRows))*avg), humanBytes(budget), avg)
			}
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration: %w", err)
	}

	return &common.DataSet{
		Columns: columns,
		Rows:    dataRows,
	}, nil
}

// ExecuteSQL opens a connection and executes SQL statements (for sink_db).
func ExecuteSQL(uri, sqlStatements string) (int64, error) {
	return ExecuteSQLContext(context.Background(), uri, sqlStatements)
}

// ExecuteSQLContext is ExecuteSQL bounded by ctx as well as its own
// ten-minute ceiling. A node's write passes its attempt's context, so a
// timed-out or cancelled attempt stops writing; it used to run on a
// background context and carry on after its attempt had given up.
func ExecuteSQLContext(ctx context.Context, uri, sqlStatements string) (int64, error) {
	if err := refuseNativeDatabase(uri, "SQL execution"); err != nil {
		return 0, err
	}
	if err := refuseDatabricksWrite(uri); err != nil {
		return 0, err
	}
	if err := refuseRedshiftWrite(uri); err != nil {
		return 0, err
	}
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return 0, err
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", driver, RedactDSNError(err, dsn))
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return 0, fmt.Errorf("ping %s: %w", driver, RedactDSNError(err, dsn))
	}

	// Execute in a transaction
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}

	// Split on semicolons and execute each statement
	statements := splitStatements(sqlStatements)
	var totalAffected int64

	for _, stmt := range statements {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		result, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			tx.Rollback()
			return 0, fmt.Errorf("exec: %w", err)
		}
		affected, _ := result.RowsAffected()
		totalAffected += affected
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}

	return totalAffected, nil
}

// errMySQLNoTable is what validateMySQLUpsertKey says of a table that does
// not exist, which is no fault if the node is about to create it.
var errMySQLNoTable = errors.New("the table does not exist")

// checkMySQLUpsertKey runs validateMySQLUpsertKey for an upsert into MySQL,
// and warns about the other unique indexes a row could merge on.
func (r *Runner) checkMySQLUpsertKey(ctx context.Context, nodeID, uri string, cfg SQLGenConfig) error {
	if cfg.Dialect != "mysql" || !strings.EqualFold(cfg.Mode, ModeUpsert) {
		return nil
	}
	others, err := validateMySQLUpsertKey(ctx, uri, cfg.Table, cfg.KeyColumns)
	if cfg.CreateTable && errors.Is(err, errMySQLNoTable) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(others) > 0 {
		r.log(nodeID, models.LogLevelWarning,
			"MySQL merges on any unique index collision, not only key_columns: %s also has %s",
			cfg.Table, strings.Join(others, "; "))
	}
	return nil
}

// validateMySQLUpsertKey checks that key_columns names a unique index of the
// target table before an upsert runs.
//
// MySQL's ON DUPLICATE KEY UPDATE merges on whichever unique index the
// inserted row collides with; the statement cannot name one. So key_columns
// is an assertion about the table, and this is where it is checked: the named
// columns must be exactly the column set of some unique index (PRIMARY
// included, order and case ignored, as ON CONFLICT ignores them too).
// Refusing costs the run an error message; not checking lets rows merge on a
// key the user never configured, which rewrites data silently.
//
// The returned list names the table's other unique indexes, if any. They are
// not an error -- the configured key is real -- but a row can still collide
// on one of them and merge there instead, so the caller surfaces them as a
// warning rather than this function pretending the check makes that
// impossible.
func validateMySQLUpsertKey(ctx context.Context, uri, table string, keyCols []string) ([]string, error) {
	if len(keyCols) == 0 {
		return nil, fmt.Errorf("upsert requires key_columns for mysql (the unique index the merge keys on)")
	}
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", driver, RedactDSNError(err, dsn))
	}
	defer db.Close()

	// The table may arrive schema-qualified; otherwise it lives in the
	// connection's default schema.
	schema, tbl := "", table
	if before, after, ok := strings.Cut(table, "."); ok {
		schema, tbl = before, after
	}
	query := `SELECT index_name, column_name
		FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND table_name = ? AND non_unique = 0
		ORDER BY index_name, seq_in_index`
	args := []any{tbl}
	if schema != "" {
		query = strings.Replace(query, "DATABASE()", "?", 1)
		args = []any{schema, tbl}
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("inspect unique indexes on %s: %w", table, err)
	}
	defer rows.Close()

	indexCols := map[string][]string{}
	var indexOrder []string
	for rows.Next() {
		var idx, col string
		if err := rows.Scan(&idx, &col); err != nil {
			return nil, err
		}
		if _, seen := indexCols[idx]; !seen {
			indexOrder = append(indexOrder, idx)
		}
		indexCols[idx] = append(indexCols[idx], col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(indexCols) == 0 {
		var n int
		exists := `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		if schema != "" {
			exists = strings.Replace(exists, "DATABASE()", "?", 1)
		}
		if err := db.QueryRowContext(ctx, exists, args...).Scan(&n); err != nil {
			return nil, fmt.Errorf("look for %s: %w", table, err)
		}
		if n == 0 {
			return nil, fmt.Errorf("upsert into %s: %w", table, errMySQLNoTable)
		}
		return nil, fmt.Errorf(
			"upsert into %s: the table has no unique index, so MySQL's ON DUPLICATE KEY UPDATE can never merge -- every row would insert",
			table)
	}

	want := map[string]bool{}
	for _, k := range keyCols {
		want[strings.ToLower(k)] = true
	}
	sameSet := func(cols []string) bool {
		if len(cols) != len(want) {
			return false
		}
		for _, c := range cols {
			if !want[strings.ToLower(c)] {
				return false
			}
		}
		return true
	}

	matched := ""
	var others []string
	for _, idx := range indexOrder {
		if matched == "" && sameSet(indexCols[idx]) {
			matched = idx
			continue
		}
		others = append(others, fmt.Sprintf("%s (%s)", idx, strings.Join(indexCols[idx], ", ")))
	}
	if matched == "" {
		return nil, fmt.Errorf(
			"upsert into %s: key_columns (%s) does not match any unique index; the table's unique indexes are: %s",
			table, strings.Join(keyCols, ", "), strings.Join(others, "; "))
	}
	return others, nil
}

// splitStatements splits SQL text on semicolons, respecting quoted strings.
func splitStatements(sql string) []string {
	var stmts []string
	var current strings.Builder
	inQuote := false
	quoteChar := byte(0)

	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if inQuote {
			current.WriteByte(c)
			if c == quoteChar {
				// Check for escaped quote
				if i+1 < len(sql) && sql[i+1] == quoteChar {
					current.WriteByte(sql[i+1])
					i++
				} else {
					inQuote = false
				}
			}
		} else if c == '\'' || c == '"' {
			inQuote = true
			quoteChar = c
			current.WriteByte(c)
		} else if c == ';' {
			s := strings.TrimSpace(current.String())
			if s != "" {
				stmts = append(stmts, s)
			}
			current.Reset()
		} else {
			current.WriteByte(c)
		}
	}

	s := strings.TrimSpace(current.String())
	if s != "" {
		stmts = append(stmts, s)
	}
	return stmts
}

const (
	// datasetSampleRows is how many rows are measured to derive an
	// average row size. Large enough to be representative of a result
	// set, small enough that the measuring itself is free.
	datasetSampleRows = 200

	// datasetBudgetFraction is the share of the process memory limit a
	// single materialised dataset may occupy. Deliberately well under
	// half: a node holds its input while building its output, the sink
	// encodes another copy on the way out, and the Go allocator does not
	// hand memory back promptly. A third leaves room for all three.
	datasetBudgetFraction = 0.30
)

// datasetMemoryBudget reports how many bytes one materialised dataset may
// occupy, or 0 when no limit is known — on a bare host with no memory
// limit set, behaviour is exactly as it was before this guard existed.
func datasetMemoryBudget() int64 {
	if v := os.Getenv("BROKOLI_DATASET_MEMORY_BUDGET"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	limit := debug.SetMemoryLimit(-1)
	if limit <= 0 || limit == math.MaxInt64 {
		return 0
	}
	return int64(float64(limit) * datasetBudgetFraction)
}

// estimateRowBytes approximates a row's resident size: the data itself
// plus the per-entry cost of holding it in a map of interfaces, which for
// narrow rows dominates the values.
func estimateRowBytes(row common.DataRow) int64 {
	const perEntryOverhead = 48 // map bucket slot + interface header + key header
	var n int64
	for k, v := range row {
		n += int64(len(k)) + perEntryOverhead
		switch t := v.(type) {
		case string:
			n += int64(len(t))
		case common.Binary:
			n += int64(len(t))
		case []byte:
			n += int64(len(t))
		case nil:
			// nothing beyond the entry itself
		default:
			n += 16
		}
	}
	return n
}

// humanBytes renders a byte count the way an operator reads it.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// rowScanner turns *sql.Rows into DataRows. It exists so the materializing
// and streaming query paths cannot drift apart on how a value is converted
// — a difference there would mean the same query produced different data
// depending on which path the planner chose, which is the kind of bug that
// is invisible until someone diffs two loads of the same table.
type rowScanner struct {
	columns []string
	values  []any
	ptrs    []any
	// decode, when set, converts a column's value as the driver has it; nil
	// entries keep it.
	decode []func(any) any
	// binary says which columns hold bytes rather than text.
	binary []bool
}

// newRowScannerFor is newRowScanner plus the conversions one driver needs.
//
// go-ora scans every Oracle NUMBER -- which is how Oracle stores integers
// too -- as its decimal text, so without this an ID column arrives as the
// string "42" and compares, sorts and loads as text. Each NUMBER value is
// decoded as exactly as its text allows: see decodeDecimalText.
func newRowScannerFor(driver string, rows *sql.Rows, columns []string) (*rowScanner, error) {
	s := newRowScanner(columns)
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("column types: %w", err)
	}
	for i, ct := range types {
		if i >= len(columns) {
			break
		}
		s.binary[i] = isBinaryType(ct.DatabaseTypeName())
		var decode func(any) any
		switch {
		case driver == "oracle" && ct.DatabaseTypeName() == "NUMBER":
			decode = decodeDecimalText
		case driver == "clickhouse":
			if err := checkClickHouseColumn(columns[i], ct.DatabaseTypeName()); err != nil {
				return nil, err
			}
			decode = clickhouseValue
		}
		if decode != nil {
			if s.decode == nil {
				s.decode = make([]func(any) any, len(columns))
			}
			s.decode[i] = decode
		}
	}
	return s, nil
}

// isBinaryType reports whether a database's name for a column's type is one
// that holds bytes. Drivers return text as []byte too, so the value alone does
// not say.
func isBinaryType(name string) bool {
	name, _, _ = strings.Cut(name, "(") // VARBINARY(MAX)
	switch strings.ToUpper(name) {
	case "BYTEA", // PostgreSQL
		"BINARY", "VARBINARY", "TINYBLOB", "BLOB", "MEDIUMBLOB", "LONGBLOB", // MySQL, SQLite, SQL Server and others
		"IMAGE",           // SQL Server
		"RAW", "LONG RAW": // Oracle
		return true
	}
	return false
}

// decodeDecimalText turns the text of a decimal, such as an Oracle NUMBER,
// into the value it is, without losing anything:
//
//   - a whole number that fits in 64 bits becomes int64, exactly, all the
//     way to 9223372036854775807 (a float64 would round anything past 2^53);
//   - a number with at most 15 significant digits becomes float64, which
//     round-trips any 15-digit decimal to the same text;
//   - anything longer (NUMBER holds 38 digits) stays text, the one form that
//     keeps every digit.
func decodeDecimalText(v any) any {
	text, ok := v.(string)
	if !ok {
		return v
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n
	}
	if significantDigits(text) > 15 {
		return text
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil {
		return f
	}
	return text
}

// significantDigits counts the significant digits of a decimal's text,
// ignoring sign, point, exponent, and leading zeros -- and trailing zeros
// after the point, which carry no value. It errs high, never low.
func significantDigits(text string) int {
	mantissa := strings.TrimLeft(text, "+-")
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		mantissa = mantissa[:i]
	}
	if strings.Contains(mantissa, ".") {
		mantissa = strings.TrimRight(mantissa, "0")
	}
	digits := strings.TrimLeft(strings.ReplaceAll(mantissa, ".", ""), "0")
	return len(digits)
}

// RedactDSNError removes the password in dsn from err's text (see
// replaceSecretToken for where a bare password counts). Some drivers
// quote the whole DSN when they cannot parse it -- go-ora reports a bad host
// as `parse "oracle://user:secret@bad host:1521/x": invalid character` --
// and the error reaches the run log. Both the URL-encoded and the decoded
// password are removed, and dsn does not have to parse: a DSN that fails to
// parse is exactly the case that leaks.
func RedactDSNError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	rest := dsn
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return err
	}
	colon := strings.IndexByte(rest[:at], ':')
	if colon < 0 || colon == at-1 {
		return err
	}
	encoded := rest[colon+1 : at]
	msg := err.Error()
	// Replaced only as a token of its own, so a short password does not
	// also remove the letters it shares with other words (#780). Where a
	// driver quotes its DSN, the password sits between ":" and "@", so it is
	// still removed there and the host stays readable.
	redacted := replaceSecretToken(msg, encoded, "xxxxx")
	if decoded, derr := url.PathUnescape(encoded); derr == nil && decoded != "" {
		redacted = replaceSecretToken(redacted, decoded, "xxxxx")
	}
	if redacted == msg {
		return err
	}
	return errors.New(redacted)
}

func newRowScanner(columns []string) *rowScanner {
	s := &rowScanner{
		columns: columns,
		values:  make([]any, len(columns)),
		ptrs:    make([]any, len(columns)),
		binary:  make([]bool, len(columns)),
	}
	for i := range s.values {
		s.ptrs[i] = &s.values[i]
	}
	return s
}

func (s *rowScanner) next(rows *sql.Rows) (common.DataRow, error) {
	if err := rows.Scan(s.ptrs...); err != nil {
		return nil, fmt.Errorf("scan row: %w", err)
	}
	row := make(common.DataRow, len(s.columns))
	for i, col := range s.columns {
		v := s.values[i]
		if s.decode != nil && s.decode[i] != nil {
			v = s.decode[i](v)
		}
		if b, ok := v.([]byte); ok {
			if s.binary[i] {
				v = common.Binary(b)
			} else {
				v = string(b)
			}
		}
		row[col] = v
	}
	return row, nil
}

// StreamQueryDatabase runs a query and hands the rows to emit in batches,
// never holding more than one batch.
//
// This is the counterpart of QueryDatabase for results that do not fit in
// memory. QueryDatabase has to guess a ceiling and refuse anything above it
// (see datasetMemoryBudget) because the whole result becomes one slice;
// here there is no ceiling to enforce, since the resident set is one batch
// regardless of how many rows the query returns. That is the point:
// dataset size stops being bounded by worker memory.
//
// emit must not retain the batch after returning — the rows behind it are
// reused. ctx governs the whole scan, so a cancelled run stops mid-result
// instead of reading to the end of a large table first.
func StreamQueryDatabase(ctx context.Context, uri, query string, batchSize int, emit func(*common.DataSet) error) ([]string, int64, error) {
	return streamQueryDatabase(ctx, uri, query, nil, batchSize, emit)
}

// streamQueryDatabase is StreamQueryDatabase with args bound to the query's
// placeholders (see bindSQLParams).
func streamQueryDatabase(ctx context.Context, uri, query string, args []any, batchSize int, emit func(*common.DataSet) error) ([]string, int64, error) {
	if err := refuseNativeDatabase(uri, "streaming query"); err != nil {
		return nil, 0, err
	}
	if batchSize <= 0 {
		batchSize = streamBatchRows
	}
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return nil, 0, err
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, 0, fmt.Errorf("open %s: %w", driver, RedactDSNError(err, dsn))
	}
	defer db.Close()

	if err := db.PingContext(ctx); err != nil {
		return nil, 0, fmt.Errorf("ping %s: %w", driver, RedactDSNError(err, dsn))
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, 0, fmt.Errorf("columns: %w", err)
	}

	scan, err := newRowScannerFor(driver, rows, columns)
	if err != nil {
		return nil, 0, err
	}
	batch := &common.DataSet{Columns: columns, Rows: make([]common.DataRow, 0, batchSize)}
	total := int64(0)
	for rows.Next() {
		// Checked per row rather than per batch: a cancelled run should
		// stop at the next row, not at the next thousand.
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		row, err := scan.next(rows)
		if err != nil {
			return nil, 0, err
		}
		batch.Rows = append(batch.Rows, row)
		if len(batch.Rows) >= batchSize {
			total += int64(len(batch.Rows))
			if err := emit(batch); err != nil {
				return nil, 0, err
			}
			batch.Rows = batch.Rows[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("rows iteration: %w", err)
	}
	if len(batch.Rows) > 0 {
		total += int64(len(batch.Rows))
		if err := emit(batch); err != nil {
			return nil, 0, err
		}
	}
	return columns, total, nil
}
