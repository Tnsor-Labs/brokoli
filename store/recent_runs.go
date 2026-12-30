package store

import (
	"slices"

	"github.com/Tnsor-Labs/brokoli/models"
)

// ListRecentRuns returns the newest runs of a scope. Runs that have not
// started come after every run that has, newest first.
//
// It asks twice because each question alone can be answered from the index
// on started_at. One ORDER BY that covers both cannot, and sorted every run
// of the scope to return one page.
func (s sqlStore) ListRecentRuns(scope RunScope, limit int) ([]models.Run, error) {
	started, err := s.runsWhere(scope, "started_at IS NOT NULL", "started_at DESC, id DESC", limit)
	if err != nil || len(started) >= limit {
		return started, err
	}
	waiting, err := s.runsWhere(scope, "started_at IS NULL", "id DESC", limit-len(started))
	return append(started, waiting...), err
}

// runsWhere reads the runs of a scope that meet a condition. Condition and
// order are constants of this file, never a caller's value.
func (s sqlStore) runsWhere(scope RunScope, condition, order string, limit int) ([]models.Run, error) {
	clause, args := scope.filter()
	return collect(s, scanRun, `SELECT `+runColumns+` FROM runs WHERE `+condition+clause+` ORDER BY `+order+` LIMIT ?`,
		append(args, limit)...)
}

// recentRunsPG reads each pipeline's newest runs from the front of
// idx_runs_pipeline, so the cost follows the number of pipelines and not
// how many runs they have. DISTINCT ON read and sorted all of them.
func recentRunsPG(which string) string {
	return `SELECT r.* FROM unnest(?::text[]) AS p(id) CROSS JOIN LATERAL (
	SELECT ` + runColumns + ` FROM runs WHERE pipeline_id = p.id` + which + `
	ORDER BY ` + newestRunsFirst + ` LIMIT ?) r
	ORDER BY r.pipeline_id, r.started_at DESC NULLS FIRST, r.id DESC`
}

// ListRecentRunsByPipelineIDs groups the newest runs of each pipeline, as
// ListRunsByPipeline orders them. A pipeline without runs is not in the map.
func (s sqlStore) ListRecentRunsByPipelineIDs(ids []string, perPipeline int) (map[string][]models.Run, error) {
	return s.recentRuns(ids, perPipeline, "")
}

// recentRuns considers only the runs that which selects, a condition of this
// file.
func (s sqlStore) recentRuns(ids []string, perPipeline int, which string) (map[string][]models.Run, error) {
	out := make(map[string][]models.Run, len(ids))
	ids = distinctIDs(ids)
	if len(ids) == 0 {
		return out, nil
	}
	query, args := recentRunsPG(which), []any{ids, perPipeline}
	if s.dialect != "postgres" {
		query, args = recentRunsSQLite(ids, perPipeline, which)
	}
	runs, err := collect(s, scanRun, query, args...)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		out[run.PipelineID] = append(out[run.PipelineID], run)
	}
	return out, nil
}

func recentRunsSQLite(ids []string, perPipeline int, which string) (string, []any) {
	marks, args := inList(ids)
	return `SELECT ` + runColumns + ` FROM (
		SELECT ` + runColumns + `, ROW_NUMBER() OVER (PARTITION BY pipeline_id ORDER BY ` + newestRunsFirst + `) AS place
		FROM runs WHERE pipeline_id IN ` + marks + which + `)
	WHERE place <= ? ORDER BY pipeline_id, place`, append(args, perPipeline)
}

// GetLatestRunsByPipelineIDs returns the first of each pipeline's recent runs
// that did not stand behind another one. Such a run was skipped or has yet to
// start, so it says nothing about how the pipeline did last.
func (s sqlStore) GetLatestRunsByPipelineIDs(ids []string) (map[string]*models.Run, error) {
	recent, err := s.recentRuns(ids, 1, ` AND blocked_by_run_id = ''`)
	out := make(map[string]*models.Run, len(recent))
	for id, runs := range recent {
		out[id] = &runs[0]
	}
	return out, err
}

// distinctIDs is ids sorted, without empty and repeated ones.
func distinctIDs(ids []string) []string {
	out := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
	slices.Sort(out)
	return slices.Compact(out)
}
