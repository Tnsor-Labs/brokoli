package store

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
