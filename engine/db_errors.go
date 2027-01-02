package engine

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// A managed data movement should not hand a person a raw driver error like
// `ERROR: column brk_src.updated_at does not exist (SQLSTATE 42703)`. The
// helpers here recognize the handful of failures that are really about the
// shape of the data -- a renamed or dropped column or table, a rejected
// credential, an unreachable database, a missing privilege -- and rewrite
// them into one sentence that names what is wrong and what to do about it.
//
// Matching is on the error text, which every driver fills, not on a
// driver-specific SQLSTATE type, so one set of rules covers postgres, mysql
// and sqlite alike. When nothing is recognized the original error is kept:
// a wrong friendly message is worse than an honest raw one.

// dbErrorHints carry what the caller knows about the failing query so the
// rewritten message can name the column, table or endpoint at fault.
type dbErrorHints struct {
	Role      string   // "source" or "destination"; defaults to "source"
	Table     string   // the table the query runs against, if known
	CursorCol string   // the incremental cursor column, if any
	KeyCols   []string // the upsert key columns, if any
}

var missingColumnRe = regexp.MustCompile(`(?i)column ["']?([a-z0-9_.]+)["']?`)

// humanizeDBError returns a plain, actionable message for a recognized
// database error, or "" when it recognizes nothing.
func humanizeDBError(err error, h dbErrorHints) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	role := h.Role
	if role == "" {
		role = "source"
	}
	where := "the " + role + " database"
	tbl := "table"
	if h.Table != "" {
		tbl = fmt.Sprintf("table %q", h.Table)
	}

	switch {
	case strings.Contains(msg, "does not exist") && strings.Contains(msg, "column"),
		strings.Contains(msg, "unknown column"),
		strings.Contains(msg, "no such column"):
		col := firstMatch(missingColumnRe, err.Error())
		col = strings.TrimPrefix(col, "brk_src.")
		col = strings.TrimPrefix(col, "brk_inc.")
		if h.CursorCol != "" && (col == "" || strings.EqualFold(col, h.CursorCol)) {
			return fmt.Sprintf("the incremental cursor column %q is no longer in the %s %s -- it was renamed or dropped. Update the sync's cursor column, or restore it at the %s.", h.CursorCol, role, tbl, role)
		}
		for _, k := range h.KeyCols {
			if col == "" || strings.EqualFold(col, k) {
				return fmt.Sprintf("the key column %q is no longer in the %s %s -- it was renamed or dropped. Update the sync's key, or restore it at the %s.", k, role, tbl, role)
			}
		}
		if col != "" {
			return fmt.Sprintf("the column %q is no longer in the %s %s -- it was renamed or dropped.", col, role, tbl)
		}
		return fmt.Sprintf("a column this sync reads is no longer in the %s %s -- it was renamed or dropped.", role, tbl)

	case isMissingTableError(err):
		return fmt.Sprintf("the %s %s was not found -- it was renamed or dropped, or the connection points at the wrong database.", role, tbl)

	case strings.Contains(msg, "password authentication failed"),
		strings.Contains(msg, "authentication failed"),
		strings.Contains(msg, "access denied for user"):
		return fmt.Sprintf("%s rejected the connection's credentials. Check the connection's user and password.", capitalize(where))

	case strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "could not connect"),
		strings.Contains(msg, "no such host"),
		strings.Contains(msg, "i/o timeout"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "server closed the connection"):
		return fmt.Sprintf("could not reach %s. Check the connection's host and port, and that the database is running.", where)

	case strings.Contains(msg, "permission denied"),
		strings.Contains(msg, "must be owner"),
		strings.Contains(msg, "insufficient privilege"):
		return fmt.Sprintf("the %s connection does not have permission for this operation. Grant it on %s.", role, where)
	}
	return ""
}

// isMissingTableError reports whether a statement failed because its table is
// not there, in the words of each database the engine writes to.
func isMissingTableError(err error) bool {
	msg := strings.ToLower(err.Error())
	named := strings.Contains(msg, "relation") || strings.Contains(msg, "table")
	return named && (strings.Contains(msg, "does not exist") || strings.Contains(msg, "doesn't exist") ||
		strings.Contains(msg, "no such table") || strings.Contains(msg, "not found: table") || // BigQuery
		strings.Contains(msg, "table not found")) || // its emulator
		strings.Contains(msg, "invalid object name") // SQL Server
}

// plainDBError is a database error in plain words. What the database said is
// its cause, which tells whether another attempt can help.
type plainDBError struct {
	text  string
	cause error
}

func (e *plainDBError) Error() string { return e.text }
func (e *plainDBError) Unwrap() error { return e.cause }

// humanizeOr wraps a database error with a plain message when one is
// recognized, or with the given fallback prefix (keeping the raw error)
// otherwise.
func humanizeOr(err error, h dbErrorHints, fallbackPrefix string) error {
	if friendly := humanizeDBError(err, h); friendly != "" {
		return &plainDBError{text: friendly, cause: err}
	}
	return fmt.Errorf("%s: %w", fallbackPrefix, err)
}

// deterministicDBErrorMarkers are substrings of errors that a later attempt
// would fail on in exactly the same way: the shape of the data or the grant
// is wrong, not the moment. Retrying these only delays the real error.
var deterministicDBErrorMarkers = []string{
	"does not exist", "doesn't exist", "unknown column", "no such column",
	"no such table", "authentication failed", "password authentication",
	"access denied", "permission denied", "must be owner", "insufficient privilege",
	"syntax error", "undefined function", "type mismatch", "cannot be cast",
	"invalid input syntax",
}

// rowDataErrorMarkers are substrings of errors a SINGLE row causes: a value
// the column will not hold, a constraint it breaks. These are per-row, not
// per-table -- replaying the batch one row at a time isolates the offending
// rows and lets the rest through. A schema error (a missing column or table)
// is NOT here: it fails every row alike, so routing would quarantine the
// whole batch, and it belongs in deterministicDBErrorMarkers instead.
var rowDataErrorMarkers = []string{
	"constraint", "not null", "not-null", "notnull", "unique", "duplicate",
	"violates", "value too long", "out of range", "invalid input",
	"datatype mismatch", "cannot be cast", "numeric value out of range",
	"conversion failed", "truncated", "check failed",
	"value: '", "data too long", "cannot be null", // MySQL
}

// isRowDataError reports whether an error is one a single row caused, so the
// batch can be replayed row by row and the offending rows quarantined while
// the rest are written.
func isRowDataError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range rowDataErrorMarkers {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// isNonRetryableDBError reports whether an error is a deterministic failure
// that must not be retried. Used to fail fast instead of burning a node's
// retry budget on an error that cannot clear. Both a schema error and a
// row-data violation are deterministic: neither clears on another attempt.
func isNonRetryableDBError(err error) bool {
	if err == nil {
		return false
	}
	var plain *plainDBError
	if errors.As(err, &plain) {
		return isNonRetryableDBError(plain.cause)
	}
	msg := strings.ToLower(err.Error())
	for _, s := range deterministicDBErrorMarkers {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return isRowDataError(err)
}

func firstMatch(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
