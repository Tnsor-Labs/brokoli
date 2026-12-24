package store

import (
	"fmt"
	"time"
)

// SavePipelineVersion computes the next version number and inserts a
// snapshot row. The two are not atomic, so two callers for the same
// pipeline (every run of one with no saved version calls this) can read the
// same number. The unique index on (pipeline_id, version) refuses the
// second, which then reads again and becomes the version after.
func (s sqlStore) SavePipelineVersion(pipelineID, snapshot, message string) (int, error) {
	const maxAttempts = 100
	var lastErr error
	for range maxAttempts {
		latest, err := s.count(`SELECT COALESCE(MAX(version), 0) FROM pipeline_versions WHERE pipeline_id = ?`, pipelineID)
		if err != nil {
			lastErr = err
			continue
		}
		_, err = s.exec(`INSERT INTO pipeline_versions (pipeline_id, version, snapshot, message, created_at) VALUES (?, ?, ?, ?, ?)`,
			pipelineID, latest+1, snapshot, message, s.at(time.Now()))
		if err == nil {
			return latest + 1, nil
		}
		lastErr = err
	}
	return 0, wrapStoreErr("SavePipelineVersion", pipelineID, fmt.Errorf("after %d attempts (likely concurrent version creation): %w", maxAttempts, lastErr))
}

func (s sqlStore) ListPipelineVersions(pipelineID string) ([]PipelineVersion, error) {
	return collect(s, func(row scanner) (*PipelineVersion, error) {
		var v PipelineVersion
		err := row.Scan(&v.Version, &v.Message, dbTimeText{&v.CreatedAt})
		return &v, err
	}, `SELECT version, message, created_at FROM pipeline_versions WHERE pipeline_id = ? ORDER BY version DESC LIMIT 50`, pipelineID)
}

func (s sqlStore) GetPipelineVersion(pipelineID string, version int) (string, error) {
	var snapshot string
	err := s.queryRow(`SELECT snapshot FROM pipeline_versions WHERE pipeline_id = ? AND version = ?`, pipelineID, version).Scan(&snapshot)
	return snapshot, err
}
