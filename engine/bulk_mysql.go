package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// The MySQL bulk write path: LOAD DATA LOCAL INFILE fed from an in-process
// reader, the driver's registered-handler mechanism, so the rows travel as
// a data stream instead of being rendered into SQL text for the server to
// parse back.
//
// LOAD DATA is DML -- it does not implicitly commit the way TRUNCATE and
// CREATE TABLE do -- so the overwrite's DELETE, the load, and the commit
// share one transaction and the atomicity contract Phase 2 restored holds
// here too: a failure anywhere leaves the previous contents in place.
//
// The server-side switch local_infile is off by default in MySQL 8. When
// the server refuses, the write degrades to per-batch INSERT statements
// inside the same transaction shape -- still bounded by one batch, still
// atomic, just slower.
//
// Measured at 1M rows (two columns, ~40-byte values, local MySQL 8.4,
// BenchmarkMySQLWritePaths, 2026-08-24):
//
//	LOAD DATA          7.0s   ~143k rows/s   O(batch) memory
//	INSERT fallback   11.5s    ~87k rows/s   O(batch) memory
//	statement path    11.0s    ~91k rows/s   O(dataset) memory + the SQL text
//
// The statement path's number flatters it: it also materializes the whole
// dataset and renders a ~60MB SQL string, which is the memory ceiling this
// path exists to remove. The fallback matching it in wall time while
// holding one batch is the point of the fallback.

// mysqlBulkSeq makes each registered reader name unique: the driver's
// handler registry is process-global, and two concurrent writes must not
// see each other's rows.
var mysqlBulkSeq atomic.Int64

// loadBatchesToMySQL writes rows pulled from next, which returns batches
// until io.EOF. The counterpart of copyBatchesToPostgres.
func loadBatchesToMySQL(ctx context.Context, uri string, cfg SQLGenConfig, columns []string, next func() (*common.DataSet, error)) (int64, error) {
	for _, id := range append([]string{cfg.Table}, columns...) {
		if err := validateIdentifier(id); err != nil {
			return 0, fmt.Errorf("invalid identifier %q: %w", id, err)
		}
	}

	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return 0, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", driver, err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	// One pinned session: the advisory lock below is session-scoped, so the
	// lock, the transaction and the load must share a connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Close()

	// The server decides whether LOAD DATA LOCAL is allowed at all. Probing
	// up front keeps the control flow straight: choose a path once, rather
	// than starting a load, failing, and reasoning about whether any rows
	// were consumed before retrying. An unreadable variable is treated as
	// disabled -- the statement fallback is always correct, only slower.
	var localInfile int
	var sqlMode string
	err = conn.QueryRowContext(ctx, "SELECT @@GLOBAL.local_infile, @@SESSION.sql_mode").Scan(&localInfile, &sqlMode)
	useLoadData := err == nil && localInfile == 1
	if useLoadData {
		// Notes, such as a decimal rounded to its column, are not problems
		// for an INSERT either. Without them, every warning is one.
		if _, err := conn.ExecContext(ctx, "SET SESSION sql_notes = 0"); err != nil {
			return 0, fmt.Errorf("prepare the load: %w", err)
		}
	}

	d := getDialect("mysql")
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	upsert := mode == ModeUpsert
	policy, err := cfg.dedup()
	if err != nil && upsert {
		return 0, err
	}

	// #376: create the table here rather than in a separate statement
	// before the load, so a create-and-load can use LOAD DATA. Unlike
	// Postgres this buys no atomicity -- MySQL commits DDL implicitly, so
	// the table survives a failed load either way, which is what
	// SQLGenConfig.CreateTable already documents. What it buys is the
	// fast path.
	// It comes first, so that an upsert finds the key it merges on.
	if cfg.CreateDDL != "" {
		if _, err := conn.ExecContext(ctx, cfg.CreateDDL); err != nil {
			return 0, fmt.Errorf("create %s: %w", cfg.Table, err)
		}
	}

	if upsert {
		if err := createMySQLStage(ctx, conn, uri, cfg); err != nil {
			return 0, err
		}
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed

	if mode == ModeOverwrite || mode == "replace" {
		// Serialize concurrent overwrites of the same table, as the
		// Postgres path does with LOCK TABLE. MySQL's LOCK TABLES
		// implicitly commits and is unusable inside the transaction, so
		// this is GET_LOCK: an advisory session lock that readers never
		// see and that dies with the connection if the worker does.
		// The name is hashed because GET_LOCK caps names at 64 characters.
		lockName := fmt.Sprintf("brokoli_overwrite_%x", sha256.Sum256([]byte(cfg.Table)))[:64]
		var got sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT GET_LOCK(?, 1800)", lockName).Scan(&got); err != nil {
			return 0, fmt.Errorf("acquire overwrite lock: %w", err)
		}
		if !got.Valid || got.Int64 != 1 {
			return 0, fmt.Errorf("overwrite of %s is already in progress elsewhere (advisory lock not acquired)", cfg.Table)
		}
		defer func() {
			// Session-scoped, so release explicitly; conn.Close is the
			// backstop if this errors.
			conn.ExecContext(ctx, "SELECT RELEASE_LOCK(?)", lockName) //nolint:errcheck
		}()
		if _, err := tx.ExecContext(ctx, d.clearTable(cfg.Table, cfg.Truncate)); err != nil {
			return 0, fmt.Errorf("clear table: %w", err)
		}
	}

	// An upsert loads the stage; append and overwrite load the target.
	loadTarget := cfg.Table
	if upsert {
		loadTarget = upsertStageName
	}

	var affected int64
	if useLoadData {
		affected, err = execLoadData(ctx, tx, d, loadTarget, columns, strings.Contains(sqlMode, "STRICT_"), next)
	} else {
		affected, err = execInsertBatches(ctx, tx, d, loadTarget, columns, next)
	}
	if err != nil {
		return 0, err
	}

	if upsert {
		if affected, err = mergeMySQLStage(ctx, tx, cfg, columns, policy); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return affected, nil
}

// createMySQLStage makes the temporary table that an upsert loads.
//
// It is created OUTSIDE the transaction, deliberately. CREATE TEMPORARY TABLE
// inside a transaction is forbidden under some binlog configurations, and
// being inside buys nothing on MySQL -- DDL commits implicitly, and a temp
// table dies with conn regardless.
func createMySQLStage(ctx context.Context, conn *sql.Conn, uri string, cfg SQLGenConfig) error {
	for _, k := range cfg.KeyColumns {
		if err := validateIdentifier(k); err != nil {
			return fmt.Errorf("invalid key column %q: %w", k, err)
		}
	}
	// Every upsert passes here, so the key is checked here too. The callers
	// that write for a node have warned of the table's other unique keys.
	if _, err := validateMySQLUpsertKey(ctx, uri, cfg.Table, cfg.KeyColumns); err != nil {
		return err
	}
	for _, ddl := range getDialect("mysql").upsertStageDDL(cfg.Table) {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create upsert stage for %s: %w", cfg.Table, err)
		}
	}
	return nil
}

// mergeMySQLStage moves the staged rows on in one ordered merge. ORDER BY the
// staging sequence is what carries last-write-wins: rows merge in dataset
// order, so a later duplicate updates the earlier row -- the same behaviour
// the statement path's VALUES form always had, now guaranteed rather than
// left to select order.
//
// MySQL counts 1 for an inserted row and 2 for an updated one, exactly as the
// statement path's ON DUPLICATE KEY always reported. Kept, not corrected: the
// number means the same thing on both paths.
func mergeMySQLStage(ctx context.Context, tx *sql.Tx, cfg SQLGenConfig, columns []string, policy string) (int64, error) {
	d := getDialect("mysql")
	if policy == dedupFail {
		var rows int64
		if err := tx.QueryRowContext(ctx, upsertDuplicateCountSQL(d.quoteIdent(upsertStageName), d.quoteIdents(cfg.KeyColumns))).Scan(&rows); err != nil {
			return 0, fmt.Errorf("check for duplicate keys in %s: %w", cfg.Table, err)
		}
		if rows > 0 {
			return 0, duplicateKeysError(rows, cfg.Table)
		}
	}
	merge, err := d.upsertMergeSQL(cfg.Table, columns, cfg.KeyColumns, policy)
	if err != nil {
		return 0, err
	}
	var affected int64
	for _, stmt := range merge {
		res, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			return 0, fmt.Errorf("merge upsert stage into %s: %w", cfg.Table, err)
		}
		n, _ := res.RowsAffected()
		affected += n
	}
	return affected, nil
}

// execLoadData streams the batches through LOAD DATA LOCAL INFILE. The
// format clause is explicit rather than relying on server defaults, so the
// escape below and the server's parser agree by construction.
//
// LOCAL makes the server treat a bad row as LOAD DATA IGNORE does, whatever
// its sql_mode: text in a number column is stored as 0, a string too long is
// cut, and a row that breaks a unique key is dropped, each with only a
// warning. An INSERT of the same rows fails, and so does this load.
func execLoadData(ctx context.Context, tx *sql.Tx, d dialect, table string, columns []string, strict bool, next func() (*common.DataSet, error)) (int64, error) {
	var sent int64
	counted := func() (*common.DataSet, error) {
		batch, err := next()
		if err == nil {
			sent += int64(len(batch.Rows))
		}
		return batch, err
	}
	name := fmt.Sprintf("brokoli-bulk-%d", mysqlBulkSeq.Add(1))
	targets, conversions, fields := mysqlLoadColumns(ctx, tx, d, table, columns)
	mysql.RegisterReaderHandler(name, func() io.Reader {
		return textRowReader(columns, fields, counted)
	})
	defer mysql.DeregisterReaderHandler(name)

	stmt := fmt.Sprintf(
		"LOAD DATA LOCAL INFILE 'Reader::%s' INTO TABLE %s CHARACTER SET utf8mb4 FIELDS TERMINATED BY '\\t' ESCAPED BY '\\\\' LINES TERMINATED BY '\\n' (%s)%s",
		name, d.quoteIdent(table), strings.Join(targets, ", "), conversions)

	res, err := tx.ExecContext(ctx, stmt)
	if err != nil {
		return 0, fmt.Errorf("load data: %w", err)
	}
	warning, err := firstMySQLWarning(ctx, tx)
	if err != nil {
		return 0, fmt.Errorf("load data: read its warnings: %w", err)
	}
	if strict && warning != nil {
		return 0, fmt.Errorf("load data: %w", warning)
	}
	// A server that is not strict changes a bad value on an INSERT too, but
	// it never leaves out a row.
	stored, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if stored < sent {
		if warning == nil {
			return 0, fmt.Errorf("load data: MySQL stored %d of %d rows and gave no reason", stored, sent)
		}
		return 0, fmt.Errorf("load data: MySQL stored %d of %d rows: %w", stored, sent, warning)
	}
	return stored, nil
}

// mysqlLoadColumns returns how a load names its columns, the SET clause that
// goes with them, and the writer of each. A column of bytes is sent in
// hexadecimal and converted by the server, which checks everything else it
// reads as utf8mb4.
//
// See mysqlColumnTypes for a user who may not read the types: every column is
// then sent as text.
func mysqlLoadColumns(ctx context.Context, tx *sql.Tx, d dialect, table string, columns []string) (targets []string, conversions string, fields []fieldWriter) {
	targets = make([]string, len(columns))
	fields = make([]fieldWriter, len(columns))
	for i, c := range columns {
		targets[i] = d.quoteIdent(c)
		fields[i] = appendMySQLLoadField
	}
	var sets []string
	for i, name := range mysqlColumnTypes(ctx, tx, d, table, columns) {
		switch {
		case isBinaryType(name):
			variable := fmt.Sprintf("@b%d", i)
			sets = append(sets, targets[i]+" = UNHEX("+variable+")")
			targets[i], fields[i] = variable, appendMySQLHexField
		case name == mysqlBoolean:
			fields[i] = func(dst []byte, v any) []byte { return appendMySQLLoadField(dst, textAsBool(v)) }
		}
	}
	if len(sets) > 0 {
		conversions = " SET " + strings.Join(sets, ", ")
	}
	return targets, conversions, fields
}

// mysqlBoolean is the type that MySQL makes of BOOLEAN.
const mysqlBoolean = "TINYINT"

// textAsBool returns the boolean that v spells as text, and v if it does not.
// A file has only text, and MySQL does not read true or false in a number.
func textAsBool(v any) any {
	if s, ok := v.(string); ok {
		switch {
		case strings.EqualFold(s, "true"):
			return true
		case strings.EqualFold(s, "false"):
			return false
		}
	}
	return v
}

// mysqlColumnTypes returns the names of the columns' types. Reading them takes
// the right to SELECT, which a write does not. Without it there are none.
func mysqlColumnTypes(ctx context.Context, tx *sql.Tx, d dialect, table string, columns []string) []string {
	// #nosec G202 -- the names were validated by the caller and are quoted.
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(d.quoteIdents(columns), ", ")+" FROM "+d.quoteIdent(table)+" LIMIT 0")
	if err != nil {
		return nil
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil
	}
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = t.DatabaseTypeName()
	}
	return names
}

// firstMySQLWarning returns the first warning of the statement that ran
// last, as the error an INSERT would have given, or nil.
func firstMySQLWarning(ctx context.Context, tx *sql.Tx) (*mysql.MySQLError, error) {
	var level string
	var warning mysql.MySQLError
	err := tx.QueryRowContext(ctx, "SHOW WARNINGS LIMIT 1").Scan(&level, &warning.Number, &warning.Message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &warning, nil
}

// execInsertBatches is the fallback when the server disallows LOAD DATA
// LOCAL: each batch becomes one multi-row INSERT inside the transaction.
// Memory stays bounded by a batch; only the round trips multiply.
func execInsertBatches(ctx context.Context, tx *sql.Tx, d dialect, table string, columns []string, next func() (*common.DataSet, error)) (int64, error) {
	d.booleanColumns = make(map[string]bool)
	for i, name := range mysqlColumnTypes(ctx, tx, d, table, columns) {
		d.booleanColumns[columns[i]] = name == mysqlBoolean
	}
	var affected int64
	for {
		batch, err := next()
		if err == io.EOF {
			return affected, nil
		}
		if err != nil {
			return 0, err
		}
		if len(batch.Rows) == 0 {
			continue
		}
		stmt := strings.TrimSuffix(d.insertBatch(table, columns, batch.Rows), d.terminator)
		res, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			return 0, fmt.Errorf("insert batch: %w", err)
		}
		n, _ := res.RowsAffected()
		affected += n
	}
}

// appendMySQLLoadField appends one value as a LOAD DATA text field to
// dst, mirroring appendCopyField: the value's Go type decides, never its printed form, and only
// the characters the format clause treats as structure are escaped.
//
// Two renderings deliberately differ from the statement path's literals:
//
//   - Booleans become 1 and 0, not the keywords. In SQL text, TRUE is a
//     keyword the server evaluates to 1; in a LOAD DATA field it would be
//     the string "TRUE", which coerces to 0 in a numeric column. 1 and 0
//     load as the same values the keywords evaluate to, in every column
//     type.
//   - Times are unquoted, because fields are not quoted here. The layout
//     and the UTC conversion match the mysql dialect's exactly, so both
//     paths store the same instant.
func appendMySQLLoadField(dst []byte, v any) []byte {
	switch t := v.(type) {
	case nil:
		return append(dst, `\N`...)
	case string:
		return appendBackslashEscaped(dst, t, true)
	case int64:
		return strconv.AppendInt(dst, t, 10)
	case int:
		return strconv.AppendInt(dst, int64(t), 10)
	case bool:
		if t {
			return append(dst, '1')
		}
		return append(dst, '0')
	case float64:
		// %v's rendering, the statement path's for a float, without fmt.
		return strconv.AppendFloat(dst, t, 'g', -1, 64)
	case time.Time:
		return t.UTC().AppendFormat(dst, mysqlLoadTimeLayout)
	case *time.Time:
		if t == nil {
			return append(dst, `\N`...)
		}
		return t.UTC().AppendFormat(dst, mysqlLoadTimeLayout)
	case json.Number:
		return appendBackslashEscaped(dst, string(t), true)
	case common.Binary:
		return appendBackslashEscaped(dst, string(t), true)
	case []byte:
		return appendBackslashEscaped(dst, t, true)
	default:
		return appendBackslashEscaped(dst, valueText(t), true)
	}
}

// appendMySQLHexField appends one value as the hexadecimal digits of the bytes
// it would be stored as.
func appendMySQLHexField(dst []byte, v any) []byte {
	switch t := v.(type) {
	case nil:
		return append(dst, `\N`...)
	case string:
		return hex.AppendEncode(dst, []byte(t))
	case common.Binary:
		return hex.AppendEncode(dst, []byte(t))
	case []byte:
		return hex.AppendEncode(dst, t)
	case int, int64, float64, bool, time.Time: // nothing in these is escaped
		return hex.AppendEncode(dst, appendMySQLLoadField(nil, t))
	case *time.Time:
		if t == nil {
			return append(dst, `\N`...)
		}
		return appendMySQLHexField(dst, *t)
	default:
		return hex.AppendEncode(dst, []byte(valueText(t)))
	}
}

const mysqlLoadTimeLayout = "2006-01-02 15:04:05.999999"
