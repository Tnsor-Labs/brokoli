package engine

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// cursorIdentifier is a conservative column name -- letters, digits and
// underscores -- so it cannot inject SQL into the predicate built around the
// source query.
var cursorIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// numericWatermark matches an integer or decimal cursor value, injected as
// a bare literal rather than a quoted string.
var numericWatermark = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// prepareIncrementalMigrate returns the source query filtered to rows at or
// past the stored high-water mark, and a function that advances the mark
// (called by the caller only after a successful write). When the store
// cannot keep a watermark, it returns the base query and a nil save, logging
// that the run reads in full.
func (r *Runner) prepareIncrementalMigrate(ctx context.Context, node models.Node, mark *copyMark, sourceURI, baseQuery, cursorCol string) (string, func(), error) {
	if !cursorIdentifier.MatchString(cursorCol) {
		return "", nil, fmt.Errorf("cursor_column %q is not a simple column name", cursorCol)
	}
	if mark == nil {
		r.log(node.ID, models.LogLevelWarning, "incremental: this runner cannot keep a high-water mark; reading the source in full")
		return baseQuery, nil, nil
	}
	last, anew, err := mark.read()
	if err != nil {
		return "", nil, fmt.Errorf("read watermark: %w", err)
	}

	cursorSQL := cursorInQuery(ctx, sourceURI, baseQuery, cursorCol)

	// Data check: rows whose cursor is NULL are never read by an incremental
	// run (they sort outside every "cursor >= mark" window), so they are
	// silently lost. When the sync asks us to, count them and either stop the
	// run or warn before any rows move. Off by default (empty policy).
	if policy := strings.ToLower(strings.TrimSpace(getStr(node.Config, "cursor_null_policy"))); policy == "stop" || policy == "warn" {
		nulls, err := r.nullCursorCount(ctx, sourceURI, baseQuery, cursorSQL)
		if err != nil {
			return "", nil, humanizeOr(err, dbErrorHints{
				Role: "source", Table: getStr(node.Config, "source_table"), CursorCol: cursorCol,
			}, "check the cursor column for null values")
		}
		if nulls > 0 {
			table := getStr(node.Config, "source_table")
			if policy == "stop" {
				return "", nil, fmt.Errorf("the data check stopped the run: %d row(s) in %q have no %s value. An incremental sync reads forward on %s, so rows without a value are not re-read after the first run and later changes to them are lost. Fix the source data or the cursor column, or set this check to warn instead of stop",
					nulls, table, cursorCol, cursorCol)
			}
			r.log(node.ID, models.LogLevelWarning, "data check: %d row(s) in %q have a null %s; an incremental sync does not re-read rows without a cursor value, so later changes to them are missed", nulls, table, cursorCol)
		}
	}

	// The new high-water mark is the source's current maximum cursor value,
	// read before the copy and stored only after the write succeeds.
	newHW, err := r.maxCursorValue(ctx, sourceURI, baseQuery, cursorSQL)
	if err != nil {
		return "", nil, humanizeOr(err, dbErrorHints{
			Role:      "source",
			Table:     getStr(node.Config, "source_table"),
			CursorCol: cursorCol,
		}, "read source high-water mark")
	}

	filtered := baseQuery
	if anew == "" {
		// ">=" with upsert: re-reading the boundary rows is idempotent and
		// avoids missing a row written at exactly the last mark. A numeric
		// mark is injected unquoted -- quoting it as text compares wrong
		// where a subquery has dropped the column's numeric affinity
		// (SQLite); a timestamp or string mark is quoted.
		literal := "'" + strings.ReplaceAll(last, "'", "''") + "'"
		if numericWatermark.MatchString(last) {
			literal = last
		}
		filtered = fmt.Sprintf("SELECT * FROM (%s) AS brk_inc WHERE brk_inc.%s >= %s", baseQuery, cursorSQL, literal)
		r.log(node.ID, models.LogLevelInfo, "incremental: reading rows with %s >= the last high-water mark", cursorCol)
	} else {
		r.log(node.ID, models.LogLevelInfo, "incremental: %s, so the source is read in full and its high-water mark recorded", anew)
	}

	save := func() {
		if newHW == "" {
			return // source empty / all-null cursor: keep the previous mark
		}
		if serr := mark.advance(newHW); serr != nil {
			r.log(node.ID, models.LogLevelWarning, "incremental: could not store the new high-water mark: %v", serr)
			return
		}
		r.log(node.ID, models.LogLevelInfo, "incremental: high-water mark advanced to %s", newHW)
	}
	return filtered, save, nil
}

// cursorInQuery is the cursor column as SQL names it. PostgreSQL reads a name
// without quotes in lower case, so a column that has capitals needs them. A
// name that only differs from its column in case keeps working without.
func cursorInQuery(ctx context.Context, sourceURI, baseQuery, cursorCol string) string {
	if d := dialectForURI(sourceURI); cursorCol == strings.ToLower(cursorCol) || d != "postgres" && d != "redshift" {
		return cursorCol
	}
	ds, err := QueryDatabaseContext(ctx, sourceURI, fmt.Sprintf("SELECT * FROM (%s) AS brk_src WHERE 1 = 0", baseQuery))
	if err != nil || !slices.Contains(ds.Columns, cursorCol) {
		return cursorCol // the query that follows says what is wrong
	}
	return pgQuoteIdent(cursorCol)
}

// nullCursorCount counts rows of the base source query whose cursor column is
// NULL: rows an incremental run would silently skip. cursorSQL comes from
// cursorInQuery.
func (r *Runner) nullCursorCount(ctx context.Context, sourceURI, baseQuery, cursorSQL string) (int64, error) {
	q := fmt.Sprintf("SELECT COUNT(*) AS brk_nulls FROM (%s) AS brk_src WHERE brk_src.%s IS NULL", baseQuery, cursorSQL)
	ds, err := QueryDatabaseContext(ctx, sourceURI, q)
	if err != nil {
		return 0, err
	}
	if len(ds.Rows) == 0 || len(ds.Columns) == 0 {
		return 0, nil
	}
	return asInt64(ds.Rows[0][ds.Columns[0]]), nil
}

// maxCursorValue reads the highest cursorSQL over the base source query as a string.
// An empty string means the source has no rows (or an all-null cursor), in
// which case the mark is left unchanged.
func (r *Runner) maxCursorValue(ctx context.Context, sourceURI, baseQuery, cursorSQL string) (string, error) {
	q := fmt.Sprintf("SELECT MAX(brk_src.%s) AS brk_max FROM (%s) AS brk_src", cursorSQL, baseQuery)
	ds, err := QueryDatabaseContext(ctx, sourceURI, q)
	if err != nil {
		return "", err
	}
	if len(ds.Rows) == 0 || len(ds.Columns) == 0 {
		return "", nil
	}
	return watermarkString(ds.Rows[0][ds.Columns[0]]), nil
}

// watermarkString renders a cursor value to the canonical string stored and
// later injected as a literal. Numbers and timestamps are rendered so they
// compare correctly when the database casts the literal back.
func watermarkString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprintf("%v", x)
	}
}
