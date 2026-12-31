package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// decodePreviewRows reads a stored preview's rows with every integer kept
// exact. json.Unmarshal would make each number a float64, so an id above
// 2^53 that SaveNodePreview wrote exactly came back rounded (#965). An
// integer that fits becomes an int64, as a run's own rows have it; any
// other number is a float64.
func decodePreviewRows(raw []byte) ([]common.DataRow, error) {
	decoded, err := common.DecodeJSONValue(raw)
	if err != nil {
		return nil, fmt.Errorf("unmarshal rows: %w", err)
	}
	if decoded == nil {
		return nil, nil
	}
	list, ok := decoded.([]any)
	if !ok {
		return nil, fmt.Errorf("unmarshal rows: stored preview rows are a %T, not a list", decoded)
	}
	rows := make([]common.DataRow, len(list))
	for i, item := range list {
		switch row := item.(type) {
		case map[string]any:
			rows[i] = row
		case nil:
		default:
			return nil, fmt.Errorf("unmarshal rows: stored preview row %d is a %T, not an object", i, item)
		}
	}
	return rows, nil
}

// storedPreview is a NodePreview as it is written, with at most
// NodePreviewRowLimit rows.
type storedPreview struct {
	Output    string          `json:"output"`
	Columns   json.RawMessage `json:"columns"`
	Rows      json.RawMessage `json:"rows"`
	Truncated bool            `json:"truncated"`
	TotalRows *int64          `json:"total_rows"`
}

func (p NodePreview) stored() (storedPreview, error) {
	s := storedPreview{Output: p.Output, TotalRows: p.TotalRows}
	if s.TotalRows == nil && len(p.Rows) > NodePreviewRowLimit {
		n := int64(len(p.Rows))
		s.TotalRows = &n
	}
	s.Truncated = p.Truncated || len(p.Rows) > NodePreviewRowLimit || (s.TotalRows != nil && *s.TotalRows > NodePreviewRowLimit)
	var err error
	if s.Columns, err = json.Marshal(p.Columns); err != nil {
		return s, fmt.Errorf("marshal columns: %w", err)
	}
	if s.Rows, err = common.MarshalJSON(p.Rows[:min(len(p.Rows), NodePreviewRowLimit)]); err != nil {
		return s, fmt.Errorf("marshal rows: %w", err)
	}
	return s, nil
}

func (s storedPreview) preview() (p NodePreview, err error) {
	p = NodePreview{Output: s.Output, Truncated: s.Truncated, TotalRows: s.TotalRows}
	if err := json.Unmarshal(s.Columns, &p.Columns); err != nil {
		return NodePreview{}, fmt.Errorf("unmarshal columns: %w", err)
	}
	if p.Rows, err = decodePreviewRows(s.Rows); err != nil {
		return NodePreview{}, err
	}
	return p, nil
}

// SaveNodePreview keeps the first rows of what a node made. The caller says
// whether they are all there are and how many there are in full; a preview
// with more rows than NodePreviewRowLimit is cut here in any case.
func (s sqlStore) SaveNodePreview(runID, nodeID string, preview NodePreview) error {
	return s.saveNodePreview(s.db, runID, nodeID, preview)
}

func (s sqlStore) SaveNodePreviewTx(tx *sql.Tx, runID, nodeID string, preview NodePreview) error {
	return s.saveNodePreview(tx, runID, nodeID, preview)
}

func (s sqlStore) saveNodePreview(db execer, runID, nodeID string, preview NodePreview) error {
	first, err := preview.stored()
	if err != nil {
		return err
	}
	more := make([]storedPreview, len(preview.More))
	for i, other := range preview.More {
		if more[i], err = other.stored(); err != nil {
			return fmt.Errorf("output %s: %w", other.Output, err)
		}
	}
	moreJSON, err := json.Marshal(more)
	if err != nil {
		return fmt.Errorf("marshal outputs: %w", err)
	}
	var total32, total64 any
	if first.TotalRows != nil {
		total32, total64 = count32(*first.TotalRows), count64(*first.TotalRows)
	}
	_, err = db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO node_previews (run_id, node_id, columns, rows, truncated, total_rows, total_rows_64, output_name, more_outputs)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id, node_id) DO UPDATE SET
			columns = excluded.columns, rows = excluded.rows, truncated = excluded.truncated,
			total_rows = excluded.total_rows, total_rows_64 = excluded.total_rows_64,
			output_name = excluded.output_name, more_outputs = excluded.more_outputs`),
		runID, nodeID, jsonText(first.Columns), jsonText(first.Rows), first.Truncated, total32, total64, first.Output, jsonText(moreJSON))
	return wrapStoreErr("SaveNodePreview", nodeID, err)
}

func (s sqlStore) GetNodePreview(runID, nodeID string) (NodePreview, error) {
	var first storedPreview
	var columns, rows, moreJSON []byte
	var total64 sql.NullInt64
	err := s.queryRow(`SELECT columns, rows, truncated, total_rows, total_rows_64, output_name, more_outputs FROM node_previews WHERE run_id = ? AND node_id = ?`, runID, nodeID).
		Scan(&columns, &rows, &first.Truncated, &first.TotalRows, &total64, &first.Output, &moreJSON)
	if err != nil {
		return NodePreview{}, err
	}
	first.Columns, first.Rows = columns, rows
	if total64.Valid && first.TotalRows != nil && *first.TotalRows == math.MaxInt32 {
		first.TotalRows = &total64.Int64
	}
	p, err := first.preview()
	if err != nil {
		return NodePreview{}, err
	}
	var more []storedPreview
	if err := json.Unmarshal(moreJSON, &more); err != nil {
		return NodePreview{}, fmt.Errorf("unmarshal outputs: %w", err)
	}
	for _, other := range more {
		o, err := other.preview()
		if err != nil {
			return NodePreview{}, fmt.Errorf("output %s: %w", other.Output, err)
		}
		p.More = append(p.More, o)
	}
	return p, nil
}
