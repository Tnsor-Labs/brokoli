package store

import (
	"fmt"
	"time"
)

// Dashboard aggregates, counted in the database (#608).
//
// The dashboard used to load up to 200 runs per pipeline and count them in
// Go. That bounded memory and it also bounded truth: a pipeline on a
// one-minute schedule produces 1,440 runs a day and reported 200, and the
// seven-day trend series had those same 200 rows to spread across seven
// days, so the older days emptied and the chart showed a decline that was
// an artifact of the cap.
//
// These count rows where they live. None of them returns run records.

// RunAggregate is one group of runs. Day is empty when the query does not
// group by day, PipelineID when it does not group by pipeline.
type RunAggregate struct {
	Day        string
	PipelineID string
	Status     string
	Count      int
}

// RunScope selects which runs an aggregate covers. It mirrors how the API
// resolves visibility: an organization when there is one, otherwise the
// workspace, which is community mode. An empty scope counts everything,
// which is what a single-tenant install is.
//
// Runs carry org_id directly. They have no workspace of their own, so a
// workspace scope reaches them through their pipeline.
type RunScope struct {
	OrgID       string
	WorkspaceID string
	// PipelineIDs limits the scope to these pipelines of it, if there are any.
	PipelineIDs []string
}

// dayBucketExpr returns SQL bucketing started_at into a calendar day at a
// fixed offset from UTC: the day to group by, and its text as 2026-12-31.
// Writing the text once for each day, and not for each run, is most of what
// PostgreSQL has to do here.
//
// The offset is minutes, not a zone name, because a zone name means
// different offsets on different days and the two dialects do not agree
// with Go about which. Minutes is one number both sides read the same way.
// It is an int, so formatting it into the statement cannot inject
// anything; every value that comes from a caller is still bound.
//
// Its limitation, stated rather than hidden: one offset is applied to the
// whole window, so a day on the far side of a DST change is bucketed with
// today's offset. For a seven-day series that misplaces at most the runs
// in one hour of one day per year, which is a better trade than depending
// on each dialect's zone database agreeing with Go's.
func dayBucketExpr(dialect string, offsetMinutes int) (day, text string) {
	if dialect == "postgres" {
		// AT TIME ZONE 'UTC' first, so the answer does not depend on the
		// session's TimeZone setting.
		day = fmt.Sprintf("CAST((started_at AT TIME ZONE 'UTC') + make_interval(mins => %d) AS date)", offsetMinutes)
		return day, "to_char(" + day + ", 'YYYY-MM-DD')"
	}
	// SQLite stores started_at as RFC 3339 text.
	day = fmt.Sprintf("substr(datetime(started_at, '%+d minutes'), 1, 10)", offsetMinutes)
	return day, day
}

// filter is the condition that keeps a query on runs to the scope, written
// with ? placeholders after an AND, and its arguments.
func (sc RunScope) filter() (string, []any) {
	filter, args := sc.tenant()
	if len(sc.PipelineIDs) > 0 {
		marks, ids := inList(sc.PipelineIDs)
		filter, args = filter+" AND pipeline_id IN "+marks, append(args, ids...)
	}
	return filter, args
}

func (sc RunScope) tenant() (string, []any) {
	switch {
	case sc.OrgID != "" && sc.WorkspaceID != "":
		// One workspace of an organization (ADR-049): the organization
		// alone counted every workspace's runs into each one's dashboard.
		return " AND org_id = ? AND pipeline_id IN (SELECT id FROM pipelines WHERE org_id = ? AND workspace_id = ?)",
			[]any{sc.OrgID, sc.OrgID, sc.WorkspaceID}
	case sc.OrgID != "":
		return " AND org_id = ?", []any{sc.OrgID}
	case sc.WorkspaceID != "":
		return " AND pipeline_id IN (SELECT id FROM pipelines WHERE workspace_id = ?)", []any{sc.WorkspaceID}
	default:
		return "", nil
	}
}

func (s sqlStore) AggregateRunsByPipelineStatus(since time.Time, scope RunScope) ([]RunAggregate, error) {
	return s.runAggregates("pipeline_id", "'', pipeline_id", since, scope)
}

func (s sqlStore) AggregateRunsByDayStatus(since time.Time, offsetMinutes int, scope RunScope) ([]RunAggregate, error) {
	day, text := dayBucketExpr(s.dialect, offsetMinutes)
	return s.runAggregates(day, text+", ''", since, scope)
}

// runAggregates runs one grouped count, by day or by pipeline. Grouping by
// both would multiply rows for no caller: the day series is a total and the
// pipeline series is a single window. The columns have no names, because a name
// in GROUP BY is that of the table's column where both exist: with an empty
// text AS pipeline_id the day series was grouped by pipeline too.
func (s sqlStore) runAggregates(group, dayAndPipeline string, since time.Time, scope RunScope) ([]RunAggregate, error) {
	filter, args := scope.filter()
	return collect(s, func(row scanner) (*RunAggregate, error) {
		var a RunAggregate
		return &a, row.Scan(&a.Day, &a.PipelineID, &a.Status, &a.Count)
	}, `SELECT `+dayAndPipeline+`, status, COUNT(*)
		FROM runs WHERE started_at >= ?`+filter+` GROUP BY `+group+`, status`, append([]any{s.at(since)}, args...)...)
}

// ListRunIDsByStatus lists the ids of runs in one status, newest first.
// Used for running_run_ids, which the UI reconciles its live-state store
// against, so it must be the authoritative set rather than a sample.
func (s sqlStore) ListRunIDsByStatus(status string, scope RunScope, limit int) ([]string, error) {
	filter, args := scope.filter()
	return s.ids(`SELECT id FROM runs WHERE status = ?`+filter+` ORDER BY started_at DESC, id DESC LIMIT ?`,
		append(append([]any{status}, args...), limit)...)
}

// OffsetMinutesFor returns t's offset from UTC in minutes, which is what
// AggregateRunsByDayStatus wants for its day boundary.
func OffsetMinutesFor(t time.Time) int {
	_, offsetSeconds := t.Zone()
	return offsetSeconds / 60
}
