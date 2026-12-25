package store

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
)

const insertLog = `INSERT INTO logs (run_id, node_id, level, message, timestamp, trace_id, span_id, attempt, metadata) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

// logArgs are entry's values for insertLog.
func (s sqlStore) logArgs(entry *models.LogEntry) ([]any, error) {
	metadata := "{}"
	if entry.Metadata != nil {
		raw, err := json.Marshal(entry.Metadata)
		if err != nil {
			return nil, fmt.Errorf("marshal log metadata: %w", err)
		}
		metadata = string(raw)
	}
	return []any{entry.RunID, entry.NodeID, string(entry.Level), entry.Message, s.at(entry.Timestamp),
		entry.TraceID, entry.SpanID, entry.Attempt, metadata}, nil
}

func (s sqlStore) AppendLog(entry *models.LogEntry) error {
	args, err := s.logArgs(entry)
	if err != nil {
		return err
	}
	_, err = s.exec(insertLog, args...)
	return err
}

// AppendLogs inserts entries in order in one transaction, through one
// prepared statement: all of them or, on any error, none.
func (s sqlStore) AppendLogs(entries []*models.LogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	return s.WithTx(func(tx *sql.Tx) error {
		insert, err := tx.Prepare(rewritePlaceholders(s.dialect, insertLog))
		if err != nil {
			return err
		}
		defer insert.Close() //nolint:errcheck // the transaction's end closes it too
		for i, entry := range entries {
			args, err := s.logArgs(entry)
			if err != nil {
				return fmt.Errorf("log entry %d: %w", i, err)
			}
			if _, err := insert.Exec(args...); err != nil {
				return fmt.Errorf("log entry %d: %w", i, err)
			}
		}
		return nil
	})
}

// GetLogs returns the lines of a run in the order of their times, and those
// of the same time in the order they were written.
func (s sqlStore) GetLogs(runID string) ([]models.LogEntry, error) {
	return collect(s, func(row scanner) (*models.LogEntry, error) {
		var entry models.LogEntry
		var metadata string
		err := row.Scan(&entry.RunID, &entry.NodeID, &entry.Level, &entry.Message, dbTime{&entry.Timestamp},
			&entry.TraceID, &entry.SpanID, &entry.Attempt, &metadata)
		if metadata != "" && metadata != "{}" {
			_ = json.Unmarshal([]byte(metadata), &entry.Metadata)
		}
		return &entry, err
	}, `SELECT run_id, node_id, level, message, timestamp, trace_id, span_id, attempt, metadata
		FROM logs WHERE run_id = ? ORDER BY timestamp, id`, runID)
}
