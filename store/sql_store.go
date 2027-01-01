package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// sqlStore is what SQLiteStore and PostgresStore do in the same way, which
// is most of it. Both embed it. A statement is written once, with ?
// placeholders, and a value whose type differs between the two goes through
// at or dbTime.
//
// The two had a copy each before, and a fix made to one did not always
// reach the other. What only one of them can do stays in its own file.
type sqlStore struct {
	db      *sql.DB
	dialect string
	assign  AlertAssigner
}

func (s sqlStore) exec(statement string, args ...any) (sql.Result, error) {
	return s.db.Exec(rewritePlaceholders(s.dialect, statement), args...)
}

func (s sqlStore) queryRow(statement string, args ...any) *sql.Row {
	return s.db.QueryRow(rewritePlaceholders(s.dialect, statement), args...)
}

func (s sqlStore) count(statement string, args ...any) (int, error) {
	var n int
	err := s.queryRow(statement, args...).Scan(&n)
	return n, err
}

// change runs a statement that must change something, and fails with
// "<what> not found" when it does not.
func (s sqlStore) change(what, id, statement string, args ...any) error {
	result, err := s.exec(statement, args...)
	if err != nil {
		return err
	}
	return checkRowsAffected(result, what, id)
}

// execer runs a statement on the database, or in a transaction.
type execer interface {
	Exec(statement string, args ...any) (sql.Result, error)
}

// execQuerier is execer for what also reads a row back.
type execQuerier interface {
	execer
	QueryRow(query string, args ...any) *sql.Row
}

// won runs a statement that changes a row only while it is as the statement
// says, and reports whether it did. Of several callers at once, one wins.
func (s sqlStore) won(db execer, op, id, statement string, args ...any) (bool, error) {
	result, err := db.Exec(rewritePlaceholders(s.dialect, statement), args...)
	if err != nil {
		return false, wrapStoreErr(op, id, err)
	}
	n, err := result.RowsAffected()
	return n == 1, wrapStoreErr(op, id, err)
}

// inList is the placeholders of an IN list with these values, which are not
// empty, and the values as arguments.
func inList[T ~string](values []T) (marks string, args []any) {
	args = make([]any, len(values))
	for i, v := range values {
		args[i] = string(v)
	}
	return "(?" + strings.Repeat(",?", len(values)-1) + ")", args
}

// each calls scan for every row of a query.
func (s sqlStore) each(scan func(scanner) error, query string, args ...any) error {
	rows, err := s.db.Query(rewritePlaceholders(s.dialect, query), args...)
	if err != nil {
		return err
	}
	defer rows.Close() //nolint:errcheck // rows.Err has what went wrong
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ids reads a query that selects one column of text. Without a row it
// returns an empty list and not nil, which the API would answer as null.
func (s sqlStore) ids(query string, args ...any) ([]string, error) {
	ids := []string{}
	err := s.each(func(row scanner) error {
		var id string
		err := row.Scan(&id)
		ids = append(ids, id)
		return err
	}, query, args...)
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// collect reads every row of a query with scan.
func collect[T any](s sqlStore, scan func(scanner) (*T, error), query string, args ...any) ([]T, error) {
	var out []T
	err := s.each(func(row scanner) error {
		item, err := scan(row)
		if err == nil {
			out = append(out, *item)
		}
		return err
	}, query, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// at is a time as the database keeps it: a timestamp, or text in SQLite.
func (s sqlStore) at(t time.Time) any {
	if s.dialect == "postgres" {
		return t.UTC()
	}
	return formatTime(t)
}

// atOrNull is at for a time that may not be there.
func (s sqlStore) atOrNull(t *time.Time) any {
	if t == nil {
		return nil
	}
	return s.at(*t)
}

// dbTime scans a time written by at. No value, or text that is no time,
// reads as the zero time.
type dbTime struct{ to *time.Time }

func (d dbTime) Scan(v any) error {
	*d.to = time.Time{}
	switch v := v.(type) {
	case nil:
	case time.Time:
		*d.to = v.UTC()
	case string:
		*d.to, _ = parseTime(v)
	case []byte:
		*d.to, _ = parseTime(string(v))
	default:
		return fmt.Errorf("a time cannot be read from %T", v)
	}
	return nil
}

// dbTimePtr is dbTime for a time that may not be there, which reads as nil.
type dbTimePtr struct{ to **time.Time }

func (d dbTimePtr) Scan(v any) error {
	var t time.Time
	if err := (dbTime{&t}).Scan(v); err != nil {
		return err
	}
	*d.to = nil
	if !t.IsZero() {
		*d.to = &t
	}
	return nil
}

// dbTimeText is dbTime for the models that carry a time as text.
type dbTimeText struct{ to *string }

func (d dbTimeText) Scan(v any) error {
	var t time.Time
	if err := (dbTime{&t}).Scan(v); err != nil {
		return err
	}
	*d.to = ""
	if !t.IsZero() {
		*d.to = formatTime(t)
	}
	return nil
}

func (s sqlStore) Close() error { return s.db.Close() }

func (s sqlStore) RawDB() any { return s.db }

// Ping is one read that also needs the schema to be there: opening a
// connection alone succeeds on an empty database.
func (s sqlStore) Ping(ctx context.Context) error {
	var found bool
	return s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations)").Scan(&found)
}

// WithTx executes a function within a database transaction.
func (s sqlStore) WithTx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	// Deferred so a panic in fn rolls back too: it used to leave the
	// transaction open, and on SQLite every later write then failed with
	// "database is locked". After Commit this is a no-op.
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return committed(tx.Commit())
}

// GetSetting returns "" for a setting that was never made.
func (s sqlStore) GetSetting(key string) (string, error) {
	var value string
	err := s.queryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

func (s sqlStore) SetSetting(key, value string) error {
	_, err := s.exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (s sqlStore) RecordLoginAttempt(username, ip string, success bool) error {
	_, err := s.exec(`INSERT INTO login_attempts (username, ip, success, attempted_at) VALUES (?, ?, ?, ?)`,
		username, ip, success, s.at(time.Now()))
	return err
}

func (s sqlStore) GetRecentFailedAttempts(username string, since time.Time) (int, error) {
	return s.count(`SELECT COUNT(*) FROM login_attempts WHERE username = ? AND success = ? AND attempted_at > ?`,
		username, false, s.at(since))
}

func (s sqlStore) ClearLoginAttempts(username string) error {
	_, err := s.exec(`DELETE FROM login_attempts WHERE username = ?`, username)
	return err
}
