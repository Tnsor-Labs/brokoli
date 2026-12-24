package store

import (
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

func (s sqlStore) AddToDLQ(pipelineID, runID, nodeID, nodeName, errMsg, payload string) error {
	id := common.NewID()
	_, err := s.exec(`INSERT INTO dead_letter_queue (id, pipeline_id, run_id, error, node_id, node_name, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, pipelineID, runID, errMsg, nodeID, nodeName, payload, s.at(time.Now()))
	return wrapStoreErr("AddToDLQ", id, err)
}

func (s sqlStore) ResolveDLQ(id string) error {
	_, err := s.exec(`UPDATE dead_letter_queue SET resolved = ?, resolved_at = ? WHERE id = ?`, true, s.at(time.Now()), id)
	return wrapStoreErr("ResolveDLQ", id, err)
}

// deadLetters reads the newest entries d of pipelines p that meet filter.
// An entry has no organization or workspace of its own, only its pipeline's.
func (s sqlStore) deadLetters(filter string, args []any, includeResolved bool, limit int) ([]DLQEntry, error) {
	if !includeResolved {
		filter, args = filter+" AND d.resolved = ?", append(args, false)
	}
	return collect(s, func(row scanner) (*DLQEntry, error) {
		var e DLQEntry
		err := row.Scan(&e.ID, &e.PipelineID, &e.RunID, &e.Error, &e.NodeID, &e.NodeName, &e.Payload,
			dbTimeText{&e.CreatedAt}, &e.Resolved, dbTimeText{&e.ResolvedAt}, &e.PipelineName)
		return &e, err
	}, `SELECT d.id, d.pipeline_id, d.run_id, d.error, d.node_id, d.node_name, d.payload, d.created_at, d.resolved, d.resolved_at, p.name
		FROM dead_letter_queue d JOIN pipelines p ON p.id = d.pipeline_id
		WHERE `+filter+` ORDER BY d.created_at DESC, d.id DESC LIMIT ?`, append(args, limit)...)
}

func (s sqlStore) ListDLQ(pipelineID string, includeResolved bool, limit int) ([]DLQEntry, error) {
	return s.deadLetters("d.pipeline_id = ?", []any{pipelineID}, includeResolved, limit)
}

// defaultDLQLimit is how many entries a listing across pipelines has when
// the caller sets no limit.
const defaultDLQLimit = 100

// ListDLQByOrg is ListDLQ across the pipelines of an organization.
func (s sqlStore) ListDLQByOrg(orgID string, includeResolved bool, limit int) ([]DLQEntry, error) {
	if limit <= 0 {
		limit = defaultDLQLimit
	}
	return s.deadLetters("p.org_id = ?", []any{orgID}, includeResolved, limit)
}

// ListDLQIn is ListDLQByOrg kept to the pipelines the scope lists: the
// current workspace's dead-letter entries.
func (s sqlStore) ListDLQIn(scope tenancy.Scope, includeResolved bool, limit int) ([]DLQEntry, error) {
	filter, args, err := scope.ListFilter("pipelines", "p")
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultDLQLimit
	}
	entries, err := s.deadLetters(filter, args, includeResolved, limit)
	if entries == nil {
		entries = []DLQEntry{}
	}
	return entries, err
}
