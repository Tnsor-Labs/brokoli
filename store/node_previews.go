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

// SaveNodePreview keeps the first rows of what a node made. The caller says
// whether they are all there are and how many there are in full; a preview
// with more rows than NodePreviewRowLimit is cut here in any case.
func (s sqlStore) SaveNodePreview(runID, nodeID string, preview NodePreview) error {
	rows, total := preview.Rows, preview.TotalRows
	if total == nil && len(rows) > NodePreviewRowLimit {
		n := int64(len(rows))
		total = &n
	}
	truncated := preview.Truncated || len(rows) > NodePreviewRowLimit || (total != nil && *total > NodePreviewRowLimit)
	columnsJSON, err := json.Marshal(preview.Columns)
	if err != nil {
		return fmt.Errorf("marshal columns: %w", err)
	}
	rowsJSON, err := common.MarshalJSON(rows[:min(len(rows), NodePreviewRowLimit)])
	if err != nil {
		return fmt.Errorf("marshal rows: %w", err)
	}
	var total32, total64 any
	if total != nil {
		total32, total64 = count32(*total), count64(*total)
	}
	_, err = s.exec(`INSERT INTO node_previews (run_id, node_id, columns, rows, truncated, total_rows, total_rows_64) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id, node_id) DO UPDATE SET
			columns = excluded.columns, rows = excluded.rows, truncated = excluded.truncated,
			total_rows = excluded.total_rows, total_rows_64 = excluded.total_rows_64`,
		runID, nodeID, jsonText(columnsJSON), jsonText(rowsJSON), truncated, total32, total64)
	return wrapStoreErr("SaveNodePreview", nodeID, err)
}

func (s sqlStore) GetNodePreview(runID, nodeID string) (NodePreview, error) {
	var columns, rows []byte
	var p NodePreview
	var total64 sql.NullInt64
	err := s.queryRow(`SELECT columns, rows, truncated, total_rows, total_rows_64 FROM node_previews WHERE run_id = ? AND node_id = ?`, runID, nodeID).
		Scan(&columns, &rows, &p.Truncated, &p.TotalRows, &total64)
	if err != nil {
		return NodePreview{}, err
	}
	if total64.Valid && p.TotalRows != nil && *p.TotalRows == math.MaxInt32 {
		p.TotalRows = &total64.Int64
	}
	if err := json.Unmarshal(columns, &p.Columns); err != nil {
		return NodePreview{}, fmt.Errorf("unmarshal columns: %w", err)
	}
	if p.Rows, err = decodePreviewRows(rows); err != nil {
		return NodePreview{}, err
	}
	return p, nil
}
