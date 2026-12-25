package store

import "time"

// Runs are purged by the time they started. A run that never started has
// none, and stays.

func (s sqlStore) startedBefore(days int) any { return s.at(time.Now().AddDate(0, 0, -days)) }

// PurgeRunsOlderThan deletes the runs that started more than days ago, with
// all that belongs to them.
func (s sqlStore) PurgeRunsOlderThan(days int) (int64, error) {
	result, err := s.exec(`DELETE FROM runs WHERE started_at < ?`, s.startedBefore(days))
	if err != nil {
		return 0, wrapStoreErr("PurgeRunsOlderThan", "", err)
	}
	return result.RowsAffected()
}

func (s sqlStore) PurgeRunsOlderThanByOrg(days int, orgID string) (int64, error) {
	result, err := s.exec(`DELETE FROM runs WHERE started_at < ? AND org_id = ?`, s.startedBefore(days), orgID)
	if err != nil {
		return 0, wrapStoreErr("PurgeRunsOlderThanByOrg", orgID, err)
	}
	return result.RowsAffected()
}

// ListRunIDsOlderThan returns the runs that PurgeRunsOlderThan would delete.
func (s sqlStore) ListRunIDsOlderThan(days int) ([]string, error) {
	ids, err := s.ids(`SELECT id FROM runs WHERE started_at < ?`, s.startedBefore(days))
	return ids, wrapStoreErr("ListRunIDsOlderThan", "", err)
}

// ListRunIDsOlderThanByOrg returns the runs that PurgeRunsOlderThanByOrg
// would delete.
func (s sqlStore) ListRunIDsOlderThanByOrg(days int, orgID string) ([]string, error) {
	ids, err := s.ids(`SELECT id FROM runs WHERE started_at < ? AND org_id = ?`, s.startedBefore(days), orgID)
	return ids, wrapStoreErr("ListRunIDsOlderThanByOrg", orgID, err)
}
