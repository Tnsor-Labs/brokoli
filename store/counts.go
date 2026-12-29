package store

import (
	"time"

	"github.com/google/uuid"

	"github.com/Tnsor-Labs/brokoli/models"
)

func (s sqlStore) CountPipelines(workspaceID string) (int, error) {
	return s.count(`SELECT COUNT(*) FROM pipelines WHERE workspace_id = ?`, workspaceID)
}

func (s sqlStore) CountRunsByPipeline(pipelineID string) (int, error) {
	return s.count(`SELECT COUNT(*) FROM runs WHERE pipeline_id = ?`, pipelineID)
}

// CountRunsByStatus totals runs per status in one pass, for /metrics.
func (s sqlStore) CountRunsByStatus() (map[string]int, error) {
	counts := make(map[string]int)
	err := s.each(func(row scanner) error {
		var status string
		var n int
		err := row.Scan(&status, &n)
		counts[status] = n
		return err
	}, `SELECT status, COUNT(*) FROM runs GROUP BY status`)
	return counts, err
}

// The tenant is that of the engine (tenantOf). The filter is there for the
// index that has only the unfinished runs.
const waitingRunsByTenant = `SELECT COUNT(*), MIN(r.id)
	FROM (SELECT id, pipeline_id FROM runs WHERE ` + nonTerminalRunStatusFilter + ` AND status = ?) r
	JOIN pipelines p ON p.id = r.pipeline_id
	GROUP BY COALESCE(NULLIF(p.org_id, ''), p.workspace_id)`

func (s sqlStore) CountWaitingRuns() (WaitingRuns, error) {
	var waiting WaitingRuns
	err := s.each(func(row scanner) error {
		var n int
		var first string
		if err := row.Scan(&n, &first); err != nil {
			return err
		}
		waiting.Tenants++
		waiting.Most = max(waiting.Most, n)
		if at := acceptedAt(first); !at.IsZero() && (waiting.Oldest.IsZero() || at.Before(waiting.Oldest)) {
			waiting.Oldest = at
		}
		return nil
	}, waitingRunsByTenant, string(models.RunStatusPending))
	return waiting, wrapStoreErr("CountWaitingRuns", "", err)
}

// acceptedAt returns when a run was accepted, which its id tells: a run that
// waits has no start, and the row has no other time.
func acceptedAt(runID string) time.Time {
	id, err := uuid.Parse(runID)
	if err != nil || id.Version() != 7 {
		return time.Time{}
	}
	return time.Unix(id.Time().UnixTime()).UTC()
}
