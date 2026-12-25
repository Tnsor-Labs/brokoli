package store

import (
	"fmt"
	"slices"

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
	ids, err := s.ids(`SELECT r.id FROM runs r WHERE r.started_at < ? AND `+filter,
		append([]any{s.startedBefore(days)}, args...)...)
	if err != nil {
		return nil, err
	}
	deleted := 0
	for batch := range slices.Chunk(ids, 500) {
		marks, args := inList(batch)
		if _, err := s.exec(`DELETE FROM runs WHERE id IN `+marks, args...); err != nil {
			return ids[:deleted], fmt.Errorf("purge runs: %w", err)
		}
		deleted += len(batch)
	}
	return ids, nil
}
