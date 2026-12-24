package store

import (
	"database/sql"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// runColumns is what scanRuns and scanRunsPG read, in their order.
const runColumns = `id, pipeline_id, status, started_at, finished_at, trace_id, error, params, pipeline_version, resumed_from_run_id, org_id, cancel_requested, trigger_type, data_interval_start, data_interval_end`

// queryRecentRuns returns the newest runs of a scope. Runs that have not
// started come after every run that has, newest first.
//
// It asks twice because each question alone can be answered from the index
// on started_at. One ORDER BY that covers both cannot, and sorted every run
// of the scope to return one page.
func queryRecentRuns(db *sql.DB, dialect string, scope RunScope, limit int) ([]models.Run, error) {
	started, err := queryRunsWhere(db, dialect, scope, "started_at IS NOT NULL", "started_at DESC, id DESC", limit)
	if err != nil || len(started) >= limit {
		return started, err
	}
	waiting, err := queryRunsWhere(db, dialect, scope, "started_at IS NULL", "id DESC", limit-len(started))
	return append(started, waiting...), err
}

// queryRunsWhere reads the runs of a scope that meet a condition. Condition
// and order are constants of this file, never a caller's value.
func queryRunsWhere(db *sql.DB, dialect string, scope RunScope, condition, order string, limit int) ([]models.Run, error) {
	ph := nextPlaceholder(dialect)
	clause, args := scope.scopeSQL(ph)
	query := "SELECT " + runColumns + " FROM runs WHERE " + condition + clause +
		" ORDER BY " + order + " LIMIT " + ph()
	rows, err := db.Query(query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuns(dialect, rows)
}

// scanRuns drains a query over runColumns.
func scanRuns(dialect string, rows *sql.Rows) ([]models.Run, error) {
	if dialect == "postgres" {
		return scanRunsPG(rows)
	}
	var runs []models.Run
	for rows.Next() {
		run, err := scanRunRows(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, *run)
	}
	return runs, rows.Err()
}

// recentRunsPG reads each pipeline's newest runs from the front of
// idx_runs_pipeline, so the cost follows the number of pipelines and not
// how many runs they have. DISTINCT ON read and sorted all of them.
const recentRunsPG = `SELECT r.* FROM unnest($1::text[]) AS p(id) CROSS JOIN LATERAL (
	SELECT ` + runColumns + ` FROM runs WHERE pipeline_id = p.id
	ORDER BY started_at DESC NULLS FIRST, id DESC LIMIT $2) r
	ORDER BY r.pipeline_id, r.started_at DESC NULLS FIRST, r.id DESC`

// recentRunsByPipeline groups the newest runs of each pipeline, newest
// first, waiting runs before started ones, as ListRunsByPipeline orders
// them. A pipeline without runs is not in the map.
func recentRunsByPipeline(db *sql.DB, dialect string, ids []string, perPipeline int) (map[string][]models.Run, error) {
	out := make(map[string][]models.Run, len(ids))
	ids = distinctIDs(ids)
	if len(ids) == 0 {
		return out, nil
	}
	query, args := recentRunsPG, []any{ids, perPipeline}
	if dialect != "postgres" {
		query, args = recentRunsSQLite(ids, perPipeline)
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs, err := scanRuns(dialect, rows)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		out[run.PipelineID] = append(out[run.PipelineID], run)
	}
	return out, nil
}

func recentRunsSQLite(ids []string, perPipeline int) (string, []any) {
	args := make([]any, 0, len(ids)+1)
	for _, id := range ids {
		args = append(args, id)
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	return `SELECT ` + runColumns + ` FROM (
		SELECT ` + runColumns + `, ROW_NUMBER() OVER (PARTITION BY pipeline_id
			ORDER BY (started_at IS NULL) DESC, started_at DESC, id DESC) AS place
		FROM runs WHERE pipeline_id IN (` + in + `))
	WHERE place <= ? ORDER BY pipeline_id, place`, append(args, perPipeline)
}

// latestRunByPipeline is the first of each pipeline's recent runs.
func latestRunByPipeline(recent map[string][]models.Run) map[string]*models.Run {
	out := make(map[string]*models.Run, len(recent))
	for id, runs := range recent {
		out[id] = &runs[0]
	}
	return out
}

// distinctIDs is ids sorted, without empty and repeated ones.
func distinctIDs(ids []string) []string {
	out := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *SQLiteStore) ListRecentRuns(scope RunScope, limit int) ([]models.Run, error) {
	return queryRecentRuns(s.db, "sqlite", scope, limit)
}

func (s *PostgresStore) ListRecentRuns(scope RunScope, limit int) ([]models.Run, error) {
	return queryRecentRuns(s.db, "postgres", scope, limit)
}

func (s *SQLiteStore) ListRecentRunsByPipelineIDs(ids []string, perPipeline int) (map[string][]models.Run, error) {
	return recentRunsByPipeline(s.db, "sqlite", ids, perPipeline)
}

func (s *PostgresStore) ListRecentRunsByPipelineIDs(ids []string, perPipeline int) (map[string][]models.Run, error) {
	return recentRunsByPipeline(s.db, "postgres", ids, perPipeline)
}

func (s *SQLiteStore) GetLatestRunsByPipelineIDs(ids []string) (map[string]*models.Run, error) {
	recent, err := s.ListRecentRunsByPipelineIDs(ids, 1)
	return latestRunByPipeline(recent), err
}

func (s *PostgresStore) GetLatestRunsByPipelineIDs(ids []string) (map[string]*models.Run, error) {
	recent, err := s.ListRecentRunsByPipelineIDs(ids, 1)
	return latestRunByPipeline(recent), err
}
