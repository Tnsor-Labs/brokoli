package store

import (
	"fmt"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// PurgeRunsIn deletes the runs older than days that the scope lists (the
// current workspace's) and returns their ids. Purge by organization
// deleted every workspace's run history for an admin of any one of them
// (ADR-049). The ids are selected first and exactly those are deleted, so
// the files removed afterwards match the rows removed.
func (s sqlStore) PurgeRunsIn(scope tenancy.Scope, days int) ([]string, error) {
	filter, args, err := scope.ListFilter("runs", "r")
	if err != nil {
		return nil, err
	}
	cutoff := s.at(time.Now().AddDate(0, 0, -days))
	ids, err := queryRunIDs(s.db, rewritePlaceholders(s.dialect,
		`SELECT r.id FROM runs r WHERE r.started_at < ? AND r.started_at IS NOT NULL AND `+filter),
		append([]any{cutoff}, args...)...)
	if err != nil {
		return nil, err
	}
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		end := min(start+chunk, len(ids))
		batch := ids[start:end]
		params := make([]any, len(batch))
		for i, id := range batch {
			params[i] = id
		}
		query := `DELETE FROM runs WHERE id IN (?` + strings.Repeat(",?", len(batch)-1) + `)`
		if _, err := s.exec(query, params...); err != nil {
			return ids[:start], fmt.Errorf("purge runs: %w", err)
		}
	}
	return ids, nil
}
