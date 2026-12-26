package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Writing rows to Oracle with array binding: one INSERT is sent with the values
// of many rows, and the server runs it for each.
//
// It is the only way that rows reach Oracle (bulkOnly). The statement writer
// puts several rows in one VALUES, which Oracle takes from 23ai on.
//
// Every value but bytes is bound as text, which the server converts to the type
// of the column. go-ora's own encoding of a float64 is wrong outside the range
// of a NUMBER: it stores 1.7976931348623157e308 as 1.7976931348623156e52, and
// says nothing.

// oracleArrayRows is how many rows one statement writes. More of them are
// hardly faster, and the driver holds all of their values.
const oracleArrayRows = 2000

// An upsert loads its rows into a temporary table that only its session sees,
// and one MERGE takes them from there, as COPY and a merge do on PostgreSQL. A
// MERGE for each row looks for its key on its own, and without an index on the
// key it reads the whole table every time.
//
// Such a table has no CLOB and no BLOB, so there they are a VARCHAR2 and a RAW.
const (
	oracleStage      = "ORA$PTT_BROKOLI" // the prefix is Oracle's
	oracleStageSeq   = "__brokoli_seq"
	oracleStageText  = 4000
	oracleStageBytes = 2000
)

// oracleBindText is the longest text that is bound as text. The driver sends a
// longer one as a CLOB, which only a CLOB column takes.
const oracleBindText = 32767

type oracleColumn struct {
	name string // as the table spells it
	typ  string // as go-ora names it
	// anyDigits is a NUMBER without a precision. It keeps 38 digits, and drops
	// the others without a word.
	anyDigits bool
	// staged is a column of the temporary table of an upsert.
	staged bool
}

func writeBatchesToOracle(ctx context.Context, uri string, cfg SQLGenConfig, columns []string, next func() (*common.DataSet, error)) (int64, error) {
	if err := cfg.validateIdentifiers(columns); err != nil {
		return 0, err
	}
	upsert := strings.EqualFold(strings.TrimSpace(cfg.Mode), ModeUpsert)
	if upsert && len(cfg.KeyColumns) == 0 {
		return 0, errors.New("an upsert needs key_columns to find the row that it updates")
	}

	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return 0, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return 0, RedactDSNError(err, dsn)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, RedactDSNError(err, dsn)
	}
	defer conn.Close()
	// The server reads the numbers from text, and not every territory has a
	// point in them.
	if _, err := conn.ExecContext(ctx, "ALTER SESSION SET NLS_NUMERIC_CHARACTERS = '.,'"); err != nil {
		return 0, fmt.Errorf("prepare the session: %w", err)
	}

	table, have, err := oracleTable(ctx, conn, cfg.Table)
	if cfg.CreateDDL != "" && err != nil && isMissingTableError(err) {
		// DDL commits, so it cannot be part of the write's transaction. A load
		// that fails leaves the empty table behind. Oracle 21 and older take no
		// semicolon.
		if _, err := conn.ExecContext(ctx, strings.TrimSuffix(cfg.CreateDDL, ";")); err != nil && !strings.Contains(err.Error(), "ORA-00955") {
			return 0, fmt.Errorf("create %s: %w", cfg.Table, err)
		}
		table, have, err = oracleTable(ctx, conn, cfg.Table)
	}
	if err != nil {
		return 0, err
	}
	into, err := oracleColumns(have, table, columns)
	if err != nil {
		return 0, err
	}
	var merge *oracleMerge
	target := into
	if upsert {
		if merge, err = newOracleMerge(ctx, conn, table, into, have, cfg); err != nil {
			return 0, err
		}
		target = merge.stage
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	// Also of a statement that failed: it keeps the rows before the bad one.
	defer func() { _ = tx.Rollback() }()
	if overwrites(cfg.Mode) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return 0, fmt.Errorf("clear %s: %w", table, err)
		}
	}
	statement := oracleInsert(table, target)
	if upsert {
		statement = oracleInsert(oracleStage, target)
	}
	var written int64
	for {
		batch, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("read batch: %w", err)
		}
		if batch == nil {
			continue
		}
		for rows := range slices.Chunk(batch.Rows, oracleArrayRows) {
			args := make([]any, len(into), len(target))
			for i, column := range target[:len(into)] {
				if args[i], err = column.bind(rows, columns[i]); err != nil {
					return 0, fmt.Errorf("column %s: %w", columns[i], err)
				}
			}
			if upsert {
				args = append(args, sequence(written, len(rows)))
			}
			if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
				return 0, fmt.Errorf("write rows %d to %d: %w", written+1, written+int64(len(rows)), err)
			}
			written += int64(len(rows))
		}
	}
	if upsert {
		if written, err = merge.run(ctx, tx); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return written, nil
}

// oracleTable finds the table, and returns its quoted name and its columns.
func oracleTable(ctx context.Context, conn *sql.Conn, table string) (string, []oracleColumn, error) {
	d := getDialect("oracle")
	var missing error
	for _, name := range d.namesOf(table) {
		quoted := d.quoteIdent(name)
		rows, err := conn.QueryContext(ctx, "SELECT * FROM "+quoted+" WHERE 1 = 0")
		if err != nil {
			if !isMissingTableError(err) {
				return "", nil, fmt.Errorf("look up %s: %w", table, err)
			}
			missing = err
			continue
		}
		types, err := rows.ColumnTypes()
		_ = rows.Close()
		if err != nil {
			return "", nil, fmt.Errorf("columns of %s: %w", table, err)
		}
		columns := make([]oracleColumn, len(types))
		for i, t := range types {
			_, scale, _ := t.DecimalSize()
			columns[i] = oracleColumn{name: t.Name(), typ: t.DatabaseTypeName(), anyDigits: t.DatabaseTypeName() == "NUMBER" && scale == 255}
		}
		return quoted, columns, nil
	}
	return "", nil, missing
}

// oracleColumns are the columns of the table with the given names.
func oracleColumns(have []oracleColumn, table string, names []string) ([]oracleColumn, error) {
	out := make([]oracleColumn, len(names))
	for i, name := range names {
		found := -1
		for _, spelling := range getDialect("oracle").namesOf(name) {
			if found = slices.IndexFunc(have, func(c oracleColumn) bool { return c.name == spelling }); found >= 0 {
				break
			}
		}
		if found < 0 {
			return nil, fmt.Errorf("column %q does not exist in %s", name, table)
		}
		out[i] = have[found]
	}
	return out, nil
}

// value is the expression that makes the bound value n one of the column.
func (c oracleColumn) value(n int) string {
	bound := fmt.Sprintf(":%d", n)
	switch c.typ {
	case "IBDouble":
		return "TO_BINARY_DOUBLE(" + bound + ")"
	case "IBFloat":
		return "TO_BINARY_FLOAT(" + bound + ")"
	case "DATE":
		return "TO_DATE(" + bound + ", 'YYYY-MM-DD HH24:MI:SS')"
	case "TimeStampDTY":
		return "TO_TIMESTAMP(" + bound + ", 'YYYY-MM-DD HH24:MI:SS.FF9')"
	case "TimeStampTZ_DTY", "TimeStampLTZ_DTY":
		return "TO_TIMESTAMP_TZ(" + bound + ", 'YYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM')"
	}
	return bound
}

func oracleInsert(table string, columns []oracleColumn) string {
	d := getDialect("oracle")
	names, values := make([]string, len(columns)), make([]string, len(columns))
	for i, c := range columns {
		names[i], values[i] = d.quotePart(c.name), c.value(i+1)
	}
	return "INSERT INTO " + table + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"
}

// oracleMerge is the second half of an upsert.
type oracleMerge struct {
	table       string
	stage, keys []oracleColumn // stage ends with the number of the row
	policy      string
}

// newOracleMerge makes the temporary table. It is gone when the transaction
// ends, and making it commits nothing.
func newOracleMerge(ctx context.Context, conn *sql.Conn, table string, into, have []oracleColumn, cfg SQLGenConfig) (*oracleMerge, error) {
	policy, err := cfg.dedup()
	if err != nil {
		return nil, err
	}
	keys, err := oracleColumns(have, table, cfg.KeyColumns)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if !slices.Contains(into, k) {
			return nil, fmt.Errorf("the rows have no column for the key %s", k.name)
		}
	}
	d := getDialect("oracle")
	m := &oracleMerge{table: table, keys: keys, policy: policy}
	columns := make([]string, len(into))
	for i, c := range into {
		name := d.quotePart(c.name)
		columns[i] = name
		switch {
		case c.isLOB() && !c.isBytes():
			columns[i] = fmt.Sprintf("CAST(NULL AS VARCHAR2(%d)) AS %s", oracleStageText, name)
		case c.isLOB():
			columns[i] = fmt.Sprintf("CAST(NULL AS RAW(%d)) AS %s", oracleStageBytes, name)
		}
		c.staged = true
		m.stage = append(m.stage, c)
	}
	m.stage = append(m.stage, oracleColumn{name: oracleStageSeq, typ: "NUMBER"})
	statement := "CREATE PRIVATE TEMPORARY TABLE " + oracleStage + " AS SELECT " + strings.Join(columns, ", ") +
		", 0 AS " + d.quotePart(oracleStageSeq) + " FROM " + table + " WHERE 1 = 0"
	if _, err := conn.ExecContext(ctx, statement); err != nil {
		return nil, fmt.Errorf("an upsert needs a private temporary table, which takes Oracle 18c and the CREATE TABLE privilege: %w", err)
	}
	return m, nil
}

// run writes the rows of the temporary table, and returns how many. Of the
// rows with one key the dedup policy keeps the last or the first. Keys with a
// NULL equal nothing, so all of those are inserted, as in a unique index.
func (m *oracleMerge) run(ctx context.Context, tx *sql.Tx) (int64, error) {
	d := getDialect("oracle")
	isKey := func(name string) bool {
		return slices.ContainsFunc(m.keys, func(k oracleColumn) bool { return k.name == name })
	}
	var names, set, values []string
	for _, c := range m.stage[:len(m.stage)-1] {
		name := d.quotePart(c.name)
		names, values = append(names, name), append(values, "s."+name)
		if !isKey(c.name) {
			set = append(set, "t."+name+" = s."+name)
		}
	}
	keys, on, null := make([]string, len(m.keys)), make([]string, len(m.keys)), make([]string, len(m.keys))
	for i, k := range m.keys {
		keys[i] = d.quotePart(k.name)
		on[i] = "t." + keys[i] + " = s." + keys[i]
		null[i] = keys[i] + " IS NULL"
	}
	order := " DESC"
	if m.policy == dedupFirst {
		order = ""
	}
	// A row that is not kept has another one before it, or after it.
	staged := "SELECT " + strings.Join(names, ", ") + ", CASE WHEN " + strings.Join(null, " OR ") + " THEN 1 ELSE ROW_NUMBER() OVER (PARTITION BY " +
		strings.Join(keys, ", ") + " ORDER BY " + d.quotePart(oracleStageSeq) + order + ") END AS nth FROM " + oracleStage

	if m.policy == dedupFail {
		var rows int64
		if err := tx.QueryRowContext(ctx, upsertDuplicateCountSQL(oracleStage, keys)).Scan(&rows); err != nil {
			return 0, fmt.Errorf("check for duplicate keys in %s: %w", m.table, err)
		}
		if rows > 0 {
			return 0, duplicateKeysError(rows, m.table)
		}
	}
	merge := "MERGE INTO " + m.table + " t USING (SELECT * FROM (" + staged + ") WHERE nth = 1) s ON (" + strings.Join(on, " AND ") + ")"
	if len(set) > 0 {
		merge += " WHEN MATCHED THEN UPDATE SET " + strings.Join(set, ", ")
	}
	merge += " WHEN NOT MATCHED THEN INSERT (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"
	result, err := tx.ExecContext(ctx, merge)
	if err != nil {
		return 0, fmt.Errorf("merge into %s: %w", m.table, err)
	}
	return result.RowsAffected()
}

// sequence numbers n rows that follow the first after.
func sequence(after int64, n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = after + int64(i)
	}
	return out
}

// bind returns the values of a column in the rows as one array.
func (c oracleColumn) bind(rows []common.DataRow, column string) (any, error) {
	if c.isBytes() {
		out := make([][]byte, len(rows))
		for i, row := range rows {
			var err error
			if out[i], err = oracleBytes(row[column]); err != nil {
				return nil, err
			}
			if c.staged && len(out[i]) > oracleStageBytes {
				return nil, tooLongToMerge(len(out[i]), oracleStageBytes)
			}
		}
		return out, nil
	}
	out := make([]sql.NullString, len(rows))
	for i, row := range rows {
		v := row[column]
		if at, ok := v.(*time.Time); ok {
			if v = nil; at != nil {
				v = *at
			}
		}
		if v == nil {
			continue
		}
		text, err := c.text(v)
		if err != nil {
			return nil, err
		}
		if c.staged && c.isLOB() && len(text) > oracleStageText {
			return nil, tooLongToMerge(len(text), oracleStageText)
		}
		if len(text) > oracleBindText && !c.isLOB() {
			return nil, fmt.Errorf("a value has %d bytes, which only a CLOB column holds", len(text))
		}
		out[i] = sql.NullString{String: text, Valid: true}
	}
	return out, nil
}

func tooLongToMerge(size, limit int) error {
	return fmt.Errorf("a value has %d bytes, and an upsert into Oracle takes %d in a CLOB or BLOB column; append it or overwrite the table", size, limit)
}

// go-ora calls a CLOB LongVarChar, a BLOB LongRaw and a JSON OCIBlobLocator.
func (c oracleColumn) isBytes() bool { return c.typ == "RAW" || c.typ == "LongRaw" }
func (c oracleColumn) isLOB() bool {
	return c.typ == "LongVarChar" || c.typ == "LongRaw" || c.typ == "OCIBlobLocator"
}

func oracleBytes(v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case common.Binary:
		return []byte(t), nil
	case []byte:
		return t, nil
	case string:
		return []byte(t), nil
	}
	return nil, fmt.Errorf("%s is not bytes", shortQuoted(fmt.Sprint(v)))
}

// text is a value as the server reads it for the column.
func (c oracleColumn) text(v any) (string, error) {
	if number, ok := v.(json.Number); ok {
		v = plainNumber(number)
	}
	switch c.typ {
	case "DATE":
		return oracleClock(v, "2006-01-02 15:04:05")
	case "TimeStampDTY":
		return oracleClock(v, "2006-01-02 15:04:05.000000000")
	case "TimeStampTZ_DTY", "TimeStampLTZ_DTY":
		at, err := oracleTime(v)
		if err != nil {
			return "", err
		}
		return at.Format("2006-01-02 15:04:05.000000000 -07:00"), nil
	}
	text, err := columnText("oracle", v)
	if err == nil && c.anyDigits && len(text) > 38 && significantDigits(text) > 38 {
		return "", fmt.Errorf("%s has more than the 38 digits of a NUMBER", shortQuoted(text))
	}
	return text, err
}

// oracleClock is a date and time for a column without a zone. An instant
// becomes the clock of UTC, as from every other writer. Text keeps the clock
// that it shows.
func oracleClock(v any, layout string) (string, error) {
	at, err := oracleTime(v)
	if err != nil {
		return "", err
	}
	if _, isText := v.(string); !isText {
		at = at.UTC()
	}
	return at.Format(layout), nil
}

// oracleTime leaves it to the server to refuse a year that it does not have.
func oracleTime(v any) (time.Time, error) {
	switch t := v.(type) {
	case time.Time:
		return t, nil
	case string:
		return parseTimeText(strings.TrimSpace(t), time.UTC)
	}
	return time.Time{}, fmt.Errorf("%s is not a date", shortQuoted(fmt.Sprint(v)))
}
