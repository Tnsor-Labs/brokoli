package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// uncopiedTables hold what belongs to one database or to the servers running
// on it now, not data to take along.
var uncopiedTables = map[string]bool{
	"schema_migrations": true,
	"sqlite_sequence":   true,
	"scheduler_leader":  true,
	"connection_slots":  true,
	"generator_answers": true, // an answer in transit to a worker
}

// ErrTargetNotEmpty is why CopyAll left a database alone that somebody uses.
var ErrTargetNotEmpty = errors.New("the target database is already in use")

// CopyOptions says how CopyAll copies.
type CopyOptions struct {
	// Overwrite replaces what a target that is in use holds.
	Overwrite bool
	// DryRun checks and counts, and writes nothing.
	DryRun bool
}

// CopiedTable is one table CopyAll copied, or would have.
type CopiedTable struct {
	Name string
	Rows int64
}

// CopyAll replaces what the database of dst holds with what the one of src
// does. Both have been opened, so both have the schema of this version, and
// their tables and columns are read from the databases: a list kept here
// would miss the next column somebody adds. It is one transaction: if
// anything cannot be copied, dst stays as it was.
func CopyAll(ctx context.Context, src, dst Store, opts CopyOptions) ([]CopiedTable, error) {
	from, err := openCopySide(ctx, src, true)
	if err != nil {
		return nil, fmt.Errorf("read the source: %w", err)
	}
	defer func() { _ = from.tx.Rollback() }()
	to, err := openCopySide(ctx, dst, false)
	if err != nil {
		return nil, fmt.Errorf("read the target: %w", err)
	}
	defer func() { _ = to.tx.Rollback() }()

	order, err := to.parentsFirst(ctx)
	if err != nil {
		return nil, err
	}
	tables, err := planCopy(ctx, from, to, order)
	if err != nil {
		return nil, err
	}
	if !opts.Overwrite {
		if err := to.refuseInUse(ctx); err != nil {
			return nil, err
		}
	}
	if opts.DryRun {
		return tables, nil
	}

	for _, name := range slices.Backward(order) {
		if _, err := to.tx.ExecContext(ctx, "DELETE FROM "+quoteName(name)); err != nil { // #nosec G202 -- a quoted name read from the database
			return nil, fmt.Errorf("clear %s: %w", name, err)
		}
	}
	for _, t := range tables {
		if err := copyTable(ctx, from, to, t.Name); err != nil {
			return nil, fmt.Errorf("copy %s: %w", t.Name, err)
		}
	}
	if err := to.tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return tables, nil
}

// planCopy returns the tables of the source that hold rows, in order. Data in
// a table or column the target does not have is an error: it would be left
// behind.
func planCopy(ctx context.Context, from, to *copySide, order []string) ([]CopiedTable, error) {
	var problems []error
	for _, name := range slices.Sorted(maps.Keys(from.tables)) {
		if uncopiedTables[name] {
			continue
		}
		target, known := to.tables[name]
		if !known {
			if rows, err := from.count(ctx, name); err != nil {
				return nil, err
			} else if rows > 0 {
				problems = append(problems, fmt.Errorf("table %s has %d rows, and this version of Brokoli does not know it", name, rows))
			}
			continue
		}
		for _, c := range from.tables[name] {
			if slices.ContainsFunc(target, func(t copyColumn) bool { return t.name == c.name }) {
				continue
			}
			if used, err := from.columnInUse(ctx, name, c); err != nil {
				return nil, err
			} else if used {
				problems = append(problems, fmt.Errorf("column %s.%s holds data, and the target does not have it", name, c.name))
			}
		}
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	var tables []CopiedTable
	for _, name := range order {
		if from.tables[name] == nil {
			continue
		}
		rows, err := from.count(ctx, name)
		if err != nil {
			return nil, err
		}
		if rows > 0 {
			tables = append(tables, CopiedTable{Name: name, Rows: rows})
		}
	}
	return tables, nil
}

type copyColumn struct {
	name     string
	kind     columnKind
	notNull  bool
	fallback string // its default, if that is text
	sequence bool   // Postgres numbers it
}

type columnKind int

const (
	plainColumn columnKind = iota
	boolColumn
	timeColumn
	jsonColumn
	bytesColumn
)

// copySide is one database of a copy, in the one transaction it is read or
// written in, so that a server still writing to the source cannot make the
// copy inconsistent.
type copySide struct {
	tx       *sql.Tx
	postgres bool
	tables   map[string][]copyColumn
}

func openCopySide(ctx context.Context, s Store, readOnly bool) (*copySide, error) {
	db, ok := s.RawDB().(*sql.DB)
	if !ok {
		return nil, fmt.Errorf("%T is not a database this can copy", s)
	}
	_, postgres := s.(*PostgresStore)
	var opts *sql.TxOptions
	if postgres {
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: readOnly}
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	side := &copySide{tx: tx, postgres: postgres}
	if side.tables, err = side.readTables(ctx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return side, nil
}

func (s *copySide) readTables(ctx context.Context) (map[string][]copyColumn, error) {
	query := `SELECT m.name, c.name, lower(c.type), c."notnull", coalesce(c.dflt_value, '')
		FROM sqlite_master m JOIN pragma_table_info(m.name) c
		WHERE m.type = 'table' ORDER BY m.name, c.cid`
	if s.postgres {
		query = `SELECT c.table_name, c.column_name, c.data_type, c.is_nullable = 'NO', coalesce(c.column_default, '')
			FROM information_schema.columns c JOIN information_schema.tables t USING (table_schema, table_name)
			WHERE c.table_schema = current_schema() AND t.table_type = 'BASE TABLE'
			ORDER BY c.table_name, c.ordinal_position`
	}
	rows, err := s.tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tables := make(map[string][]copyColumn)
	for rows.Next() {
		var table, dataType, byDefault string
		var c copyColumn
		if err := rows.Scan(&table, &c.name, &dataType, &c.notNull, &byDefault); err != nil {
			return nil, err
		}
		switch dataType {
		case "boolean":
			c.kind = boolColumn
		case "timestamp with time zone":
			c.kind = timeColumn
		case "json", "jsonb":
			c.kind = jsonColumn
		case "bytea", "blob":
			c.kind = bytesColumn
		}
		// 'a word' in SQLite, and 'a word'::text in Postgres.
		if rest, ok := strings.CutPrefix(byDefault, "'"); ok {
			c.fallback, _, _ = strings.Cut(rest, "'")
		}
		c.sequence = strings.HasPrefix(byDefault, "nextval(")
		tables[table] = append(tables[table], c)
	}
	return tables, rows.Err()
}

func (s *copySide) count(ctx context.Context, table string) (n int64, err error) {
	err = s.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoteName(table)).Scan(&n) // #nosec G202 -- a quoted name read from the database
	return n, err
}

// columnInUse reports whether any row has something in a column that is not
// its default.
func (s *copySide) columnInUse(ctx context.Context, table string, c copyColumn) (used bool, err error) {
	name := quoteName(c.name)
	err = s.tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM "+quoteName(table)+ // #nosec G202 -- quoted names read from the database
		" WHERE "+name+" IS NOT NULL AND CAST("+name+" AS TEXT) NOT IN ('', '0', 'false', $1))", c.fallback).Scan(&used)
	return used, err
}

// refuseInUse returns ErrTargetNotEmpty if somebody uses the database. A new
// one is not empty: opening it writes the built-in roles and a workspace.
func (s *copySide) refuseInUse(ctx context.Context) error {
	for _, table := range []string{"users", "pipelines", "connections", "variables"} {
		if n, err := s.count(ctx, table); err != nil {
			return err
		} else if n > 0 {
			return fmt.Errorf("%w: %s has %d rows", ErrTargetNotEmpty, table, n)
		}
	}
	return nil
}

// parentsFirst returns the tables to copy so that each comes after the ones
// its foreign keys refer to.
func (s *copySide) parentsFirst(ctx context.Context) ([]string, error) {
	query := `SELECT m.name, f."table" FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) f WHERE m.type = 'table'`
	if s.postgres {
		query = `SELECT child.relname, parent.relname FROM pg_constraint f
			JOIN pg_class child ON child.oid = f.conrelid JOIN pg_class parent ON parent.oid = f.confrelid
			WHERE f.contype = 'f' AND child.relnamespace = current_schema()::regnamespace`
	}
	rows, err := s.tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	parents := make(map[string][]string)
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, err
		}
		parents[child] = append(parents[child], parent)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var order []string
	seen := make(map[string]bool)
	var visit func(string)
	visit = func(table string) {
		if seen[table] || uncopiedTables[table] {
			return
		}
		seen[table] = true
		for _, parent := range parents[table] {
			visit(parent)
		}
		order = append(order, table)
	}
	for _, table := range slices.Sorted(maps.Keys(s.tables)) {
		visit(table)
	}
	return order, nil
}

// copyBatch is how many rows one INSERT writes, and copyParams what SQLite
// allows one statement to bind.
const (
	copyBatch  = 200
	copyParams = 32766
)

func copyTable(ctx context.Context, from, to *copySide, table string) error {
	var columns []copyColumn
	var names []string
	for _, c := range to.tables[table] {
		if slices.ContainsFunc(from.tables[table], func(f copyColumn) bool { return f.name == c.name }) {
			columns = append(columns, c)
			names = append(names, quoteName(c.name))
		}
	}
	list := strings.Join(names, ", ")
	rows, err := from.tx.QueryContext(ctx, "SELECT "+list+" FROM "+quoteName(table)) // #nosec G202 -- quoted names read from the database
	if err != nil {
		return err
	}
	defer rows.Close()

	size := min(copyBatch, copyParams/len(columns))
	into := "INSERT INTO " + quoteName(table) + " (" + list + ") VALUES "
	full, err := to.tx.PrepareContext(ctx, into+to.placeholders(size, len(columns)))
	if err != nil {
		return err
	}
	defer full.Close()

	values := make([]any, 0, size*len(columns))
	row := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range row {
		targets[i] = &row[i]
	}
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		for i, c := range columns {
			v, err := to.convert(c, row[i])
			if err != nil {
				return fmt.Errorf("column %s: %w", c.name, err)
			}
			values = append(values, v)
		}
		if len(values) == cap(values) {
			if _, err := full.ExecContext(ctx, values...); err != nil {
				return err
			}
			values = values[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(values) > 0 {
		if _, err := to.tx.ExecContext(ctx, into+to.placeholders(len(values)/len(columns), len(columns)), values...); err != nil {
			return err
		}
	}
	return to.advanceSequences(ctx, table)
}

// advanceSequences makes Postgres number the next row after the copied ones.
func (s *copySide) advanceSequences(ctx context.Context, table string) error {
	for _, c := range s.tables[table] {
		if !c.sequence {
			continue
		}
		// #nosec G202 -- quoted names read from the database
		if _, err := s.tx.ExecContext(ctx, "SELECT setval(pg_get_serial_sequence($1, $2), max("+quoteName(c.name)+")) FROM "+quoteName(table),
			quoteName(table), c.name); err != nil {
			return fmt.Errorf("number the next row: %w", err)
		}
	}
	return nil
}

// convert returns v, as either database returned it, the way this one stores
// it in column c.
func (s *copySide) convert(c copyColumn, v any) (any, error) {
	if b, ok := v.([]byte); ok && c.kind != bytesColumn {
		v = string(b)
	}
	if !s.postgres {
		switch v := v.(type) {
		case time.Time:
			return formatTime(v), nil
		case bool:
			if v {
				return int64(1), nil
			}
			return int64(0), nil
		}
		return v, nil
	}
	text, isText := v.(string)
	switch {
	case c.kind == boolColumn:
		if n, ok := v.(int64); ok {
			return n != 0, nil
		}
	case c.kind == timeColumn && isText:
		if text == "" {
			// SQLite's way to say never.
			if c.notNull {
				return time.Time{}, nil
			}
			return nil, nil
		}
		return parseTime(text)
	case c.kind == jsonColumn && isText:
		return cmp.Or(text, c.fallback), nil
	case isText:
		// Postgres text cannot hold a NUL.
		return strings.ReplaceAll(text, "\x00", ""), nil
	}
	return v, nil
}

func (s *copySide) placeholders(rows, columns int) string {
	var b strings.Builder
	for r := range rows {
		if r > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for c := range columns {
			if c > 0 {
				b.WriteString(", ")
			}
			if s.postgres {
				fmt.Fprintf(&b, "$%d", r*columns+c+1)
			} else {
				b.WriteByte('?')
			}
		}
		b.WriteByte(')')
	}
	return b.String()
}

// quoteName quotes a table or column name for both databases.
func quoteName(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
