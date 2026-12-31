package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Per-run provenance (ADR-039 part 4).
//
// One row per (run, node), holding what that execution consumed and
// produced. The facts are stored as JSON rather than as columns: the
// shape is a list of inputs whose length varies by node, and widening
// this table positionally is the trap run_attribution was created to
// avoid.
//
// ON DELETE CASCADE, like node_profiles and every other per-run table.
// The ADR is explicit that provenance is written for every run and
// deleted with the run: a record that outlives what it describes inflates
// the table and answers questions about something that no longer exists.
// That is not a hypothetical here -- run_attribution shipped without the
// constraint and its rows outlived their runs until #632.

// createRunProvenanceTable is called from both dialects' migrations.
// Written once so a column cannot be added to one path and not the other.
func createRunProvenanceTable(db *sql.DB, dialect string) {
	jsonType, timestamp := "TEXT", "TIMESTAMP"
	if dialect == "postgres" {
		jsonType, timestamp = "JSONB", "TIMESTAMPTZ"
	}
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS run_provenance (
		run_id TEXT NOT NULL,
		node_id TEXT NOT NULL,
		facts ` + jsonType + ` NOT NULL,
		recorded_at ` + timestamp + ` NOT NULL,
		PRIMARY KEY (run_id, node_id),
		FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_run_provenance_run ON run_provenance(run_id)`)
}

// SaveNodeProvenance records one node execution, replacing any previous
// record for the same (run, node).
//
// Replacing rather than accumulating: a retried node execution describes
// the same node in the same run, and the last attempt is the one whose
// output downstream nodes actually consumed.
func (s sqlStore) SaveNodeProvenance(p *models.NodeProvenance) error {
	return s.saveNodeProvenance(s.db, p)
}

func (s sqlStore) SaveNodeProvenanceTx(tx *sql.Tx, p *models.NodeProvenance) error {
	return s.saveNodeProvenance(tx, p)
}

func (s sqlStore) saveNodeProvenance(db execer, p *models.NodeProvenance) error {
	if p == nil || p.RunID == "" || p.NodeID == "" {
		return nil
	}
	if p.RecordedAt.IsZero() {
		p.RecordedAt = time.Now().UTC()
	}
	facts, err := json.Marshal(struct {
		Inputs    []models.DatasetFact   `json:"inputs,omitempty"`
		Output    *models.DatasetFact    `json:"output,omitempty"`
		Outputs   []models.DatasetFact   `json:"outputs,omitempty"`
		Relations []models.BuiltRelation `json:"relations,omitempty"`
	}{p.Inputs, p.Output, p.Outputs, p.Relations})
	if err != nil {
		return fmt.Errorf("save provenance %s/%s: %w", p.RunID, p.NodeID, err)
	}

	if _, err := db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO run_provenance (run_id, node_id, facts, recorded_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (run_id, node_id) DO UPDATE SET facts = excluded.facts, recorded_at = excluded.recorded_at`),
		p.RunID, p.NodeID, jsonText(facts), s.at(p.RecordedAt)); err != nil {
		return fmt.Errorf("save provenance %s/%s: %w", p.RunID, p.NodeID, err)
	}
	return nil
}

// GetRunProvenance reads every node's record for one run, in node order.
func (s sqlStore) GetRunProvenance(runID string) ([]models.NodeProvenance, error) {
	if runID == "" {
		return nil, nil
	}
	out, err := s.provenance(`run_id = ? ORDER BY node_id`, runID)
	if err != nil {
		return nil, fmt.Errorf("get provenance for %s: %w", runID, err)
	}
	return out, nil
}

// GetNodeProvenanceForRuns returns every record for the given runs, keyed
// by run id. A run with no records is absent from the map. The lineage graph
// needs the record behind every node it draws: this is one query for all the
// runs its profiles came from, not one per pipeline.
//
// The run ids travel as one JSON array, so there is no ceiling on how many
// ids one query can take.
//
// Deliberately not part of store.Store. The lineage handler reaches it by
// type assertion, as it reaches the profile store; adding it to the
// interface would break every out-of-tree implementation for a read that
// only the API server's own store needs.
func (s sqlStore) GetNodeProvenanceForRuns(runIDs []string) (map[string][]models.NodeProvenance, error) {
	byRun := map[string][]models.NodeProvenance{}
	if len(runIDs) == 0 {
		return byRun, nil
	}
	ids, err := json.Marshal(runIDs)
	if err != nil {
		return nil, fmt.Errorf("provenance for runs: %w", err)
	}
	among := `SELECT value FROM json_each(?)`
	if s.dialect == "postgres" {
		among = `SELECT jsonb_array_elements_text(?::jsonb)`
	}
	records, err := s.provenance(`run_id IN (`+among+`) ORDER BY run_id, node_id`, string(ids))
	if err != nil {
		return nil, fmt.Errorf("provenance for runs: %w", err)
	}
	for _, rec := range records {
		byRun[rec.RunID] = append(byRun[rec.RunID], rec)
	}
	return byRun, nil
}

// GetRecentNodeProvenance returns the last records of some nodes of one
// pipeline, at most limit of each, the newest first. As with
// GetNodeProvenanceForRuns, the lineage handler reaches it by type assertion.
func (s sqlStore) GetRecentNodeProvenance(pipelineID string, nodeIDs []string, limit int) ([]models.NodeProvenance, error) {
	if len(nodeIDs) == 0 {
		return nil, nil
	}
	marks, args := inList(nodeIDs)
	out, err := s.provenance(`(run_id, node_id) IN (SELECT run_id, node_id FROM (
			SELECT p.run_id, p.node_id, ROW_NUMBER() OVER (PARTITION BY p.node_id ORDER BY p.recorded_at DESC) AS place
			FROM run_provenance p JOIN runs r ON r.id = p.run_id
			WHERE r.pipeline_id = ? AND p.node_id IN `+marks+`) latest
		WHERE place <= ?) ORDER BY recorded_at DESC`, append(append([]any{pipelineID}, args...), limit)...)
	return out, wrapStoreErr("GetRecentNodeProvenance", pipelineID, err)
}

// provenance reads the records that meet a condition.
//
// One this build cannot decode is left out rather than failing the whole
// request: an unreadable node must not hide the rest of the provenance
// somebody is looking at.
func (s sqlStore) provenance(condition string, args ...any) ([]models.NodeProvenance, error) {
	var out []models.NodeProvenance
	err := s.each(func(row scanner) error {
		var rec models.NodeProvenance
		var facts string
		if err := row.Scan(&rec.RunID, &rec.NodeID, &facts, dbTime{&rec.RecordedAt}); err != nil {
			return err
		}
		var decoded struct {
			Inputs    []models.DatasetFact   `json:"inputs"`
			Output    *models.DatasetFact    `json:"output"`
			Outputs   []models.DatasetFact   `json:"outputs"`
			Relations []models.BuiltRelation `json:"relations"`
		}
		if json.Unmarshal([]byte(facts), &decoded) == nil {
			rec.Inputs, rec.Output, rec.Outputs, rec.Relations = decoded.Inputs, decoded.Output, decoded.Outputs, decoded.Relations
			out = append(out, rec)
		}
		return nil
	}, `SELECT run_id, node_id, facts, recorded_at FROM run_provenance WHERE `+condition, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}
