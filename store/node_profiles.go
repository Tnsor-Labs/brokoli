package store

import "time"

func (s sqlStore) SaveNodeProfile(runID, nodeID, profileJSON, schemaJSON, driftJSON string) error {
	_, err := s.exec(`INSERT INTO node_profiles (run_id, node_id, profile, schema_snapshot, drift_alerts, created_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id, node_id) DO UPDATE SET
			profile = excluded.profile, schema_snapshot = excluded.schema_snapshot,
			drift_alerts = excluded.drift_alerts, created_at = excluded.created_at`,
		runID, nodeID, jsonText(profileJSON), jsonText(schemaJSON), jsonText(driftJSON), s.at(time.Now()))
	return err
}

func (s sqlStore) GetNodeProfile(runID, nodeID string) (profile, schema, drift string, err error) {
	err = s.queryRow(`SELECT profile, schema_snapshot, drift_alerts FROM node_profiles WHERE run_id = ? AND node_id = ?`, runID, nodeID).
		Scan(&profile, &schema, &drift)
	return profile, schema, drift, err
}

func (s sqlStore) GetLatestNodeProfile(pipelineID, nodeID string) (profile, schema string, err error) {
	err = s.queryRow(`SELECT np.profile, np.schema_snapshot FROM node_profiles np JOIN runs r ON r.id = np.run_id
		WHERE r.pipeline_id = ? AND np.node_id = ? ORDER BY np.created_at DESC LIMIT 1`, pipelineID, nodeID).
		Scan(&profile, &schema)
	return profile, schema, err
}

// GetLatestNodeProfilesForPipelines is GetLatestNodeProfile for every node
// of the pipelines, in one query, by "pipeline:node".
func (s sqlStore) GetLatestNodeProfilesForPipelines(pipelineIDs []string) (map[string]NodeProfileRecord, error) {
	ids := distinctIDs(pipelineIDs)
	out := make(map[string]NodeProfileRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	marks, args := inList(ids)
	err := s.each(func(row scanner) error {
		var pipelineID, nodeID string
		var p NodeProfileRecord
		err := row.Scan(&pipelineID, &nodeID, &p.ProfileJSON, &p.SchemaJSON, &p.RunID, dbTime{&p.ObservedAt})
		out[pipelineID+":"+nodeID] = p
		return err
	}, `SELECT pipeline_id, node_id, profile, schema_snapshot, run_id, created_at FROM (
			SELECT r.pipeline_id, np.node_id, np.profile, np.schema_snapshot, np.run_id, np.created_at,
				ROW_NUMBER() OVER (PARTITION BY r.pipeline_id, np.node_id ORDER BY np.created_at DESC) AS place
			FROM node_profiles np JOIN runs r ON r.id = np.run_id
			WHERE r.pipeline_id IN `+marks+`) latest
		WHERE place = 1`, args...)
	return out, wrapStoreErr("GetLatestNodeProfilesForPipelines", "", err)
}
