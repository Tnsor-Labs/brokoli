package store

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Who started a run (#241).
//
// Kept in its own table rather than as columns on `runs`.
//
// The run row is read through seventeen SELECT lists and two shared
// scanners across the two dialects, all positional. Widening it means
// editing every one of them in step, and a single list left un-widened
// scans the next column into the wrong field -- a silent wrong answer,
// not a failure. Attribution is also read in three places, not
// everywhere a run is read, so the join is paid where it is wanted
// instead of on every run query in the product.
//
// The trade is one extra query on the paths that show attribution. They
// batch by run id, so it is one query per page rather than one per run.

// createRunAttributionTable is called from both dialects' migrations.
// Written once so a column cannot be added to one path and not the
// other; that is what broke the enterprise invite feature on Postgres.
func createRunAttributionTable(db *sql.DB, dialect string) {
	// run_id is the primary key: one attribution per run, and a re-write
	// replaces rather than accumulates.
	//
	// ON DELETE CASCADE, the same as every other per-run table here
	// (node_profiles, execution_attempts and four more). Deleting a run
	// takes its attribution with it, through every path that deletes a
	// run rather than only the ones somebody remembered to wire.
	//
	// The first version of this table had no foreign key, on the stated
	// grounds that a purge "would either make the purge fail or silently
	// take rows with it depending on the dialect", with orphans to be
	// cleared by DeleteRunAttribution instead. Both halves were wrong.
	// Taking the rows with it is precisely what is wanted and what every
	// sibling table already does, SQLite runs with foreign_keys(1) so the
	// two dialects behave identically, and DeleteRunAttribution was
	// called from nowhere in the product -- so the rows were not cleared
	// by anything and outlived their runs permanently.
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS run_attribution (
		run_id TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		user_id TEXT NOT NULL DEFAULT '',
		user_name TEXT NOT NULL DEFAULT '',
		token_name TEXT NOT NULL DEFAULT '',
		on_behalf_of TEXT NOT NULL DEFAULT '',
		FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_run_attribution_user ON run_attribution(user_id)`)
	addRunAttributionForeignKey(db, dialect)
	// The person an agent acted for (ADR-046). After the rebuild above,
	// which keeps the original columns; "already exists" is the normal
	// case on every boot.
	_, _ = db.Exec(`ALTER TABLE run_attribution ADD COLUMN on_behalf_of TEXT NOT NULL DEFAULT ''`)
}

// addRunAttributionForeignKey retrofits the cascade onto a table created
// before it existed.
//
// CREATE TABLE IF NOT EXISTS does nothing to a table that is already
// there, so a deployment that ran any earlier version keeps the
// constraint-free table and keeps accumulating orphans. This is the half
// that fixes those.
//
// Idempotent and best effort, like the rest of this migration path: a
// failure here leaves the old table in place and working, which is worse
// than the fix and much better than a boot that fails.
func addRunAttributionForeignKey(db *sql.DB, dialect string) {
	if dialect == "postgres" {
		// Orphans first: ADD CONSTRAINT validates existing rows and would
		// fail on any row whose run is already gone, which on an old
		// deployment is most of them.
		_, _ = db.Exec(`DELETE FROM run_attribution WHERE run_id NOT IN (SELECT id FROM runs)`)
		// IF NOT EXISTS is not available for ADD CONSTRAINT, so this is
		// allowed to fail when the constraint is already there.
		_, _ = db.Exec(`ALTER TABLE run_attribution
			ADD CONSTRAINT run_attribution_run_id_fkey
			FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE`)
		return
	}

	// SQLite cannot add a constraint to an existing table, so the table
	// is rebuilt. Only when it needs to be: an unconditional rebuild on
	// every boot would rewrite the table forever.
	var fkCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_list('run_attribution')`).Scan(&fkCount); err != nil || fkCount > 0 {
		return
	}

	// Nothing references run_attribution, so the rename below cannot
	// redirect another table's constraint and the rebuild is safe with
	// foreign keys left on.
	//
	// The WHERE clause does the orphan cleanup and the migration in one
	// step: a row whose run is gone would violate the new constraint on
	// insert, so it is dropped here rather than deleted in a separate
	// pass that could be interrupted between the two.
	tx, err := db.Begin()
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range []string{
		`CREATE TABLE run_attribution_new (
			run_id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			user_name TEXT NOT NULL DEFAULT '',
			token_name TEXT NOT NULL DEFAULT '',
			FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
		)`,
		`INSERT INTO run_attribution_new (run_id, kind, user_id, user_name, token_name)
			SELECT run_id, kind, user_id, user_name, token_name FROM run_attribution
			WHERE run_id IN (SELECT id FROM runs)`,
		`DROP TABLE run_attribution`,
		`ALTER TABLE run_attribution_new RENAME TO run_attribution`,
		`CREATE INDEX IF NOT EXISTS idx_run_attribution_user ON run_attribution(user_id)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return
		}
	}
	_ = tx.Commit()
}

// SetRunAttribution records what started a run, replacing any previous
// value.
func (s sqlStore) SetRunAttribution(runID string, a *models.RunAttribution) error {
	if a == nil || a.Kind == "" {
		return nil
	}
	if !models.ValidRunTriggerKind(a.Kind) {
		// Refused rather than stored. A kind nothing renders shows as a
		// blank in the UI, which looks exactly like an attribution that
		// was never recorded.
		return fmt.Errorf("set run attribution %s: unknown kind %q", runID, a.Kind)
	}
	if _, err := s.exec(`INSERT INTO run_attribution (run_id, kind, user_id, user_name, token_name, on_behalf_of) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id) DO UPDATE SET kind = excluded.kind, user_id = excluded.user_id,
			user_name = excluded.user_name, token_name = excluded.token_name, on_behalf_of = excluded.on_behalf_of`,
		runID, string(a.Kind), a.UserID, a.UserName, a.TokenName, a.OnBehalfOf); err != nil {
		return fmt.Errorf("set run attribution %s: %w", runID, err)
	}
	return nil
}

// GetRunAttribution reads attribution for a set of runs, keyed by run id.
// Runs with no record are absent from the map: absence means "not
// recorded", which is every run created before this existed, and is not
// the same as "started by nobody".
func (s sqlStore) GetRunAttribution(runIDs []string) (map[string]models.RunAttribution, error) {
	out := map[string]models.RunAttribution{}
	if len(runIDs) == 0 {
		return out, nil
	}
	marks, args := inList(runIDs)
	if err := s.each(func(row scanner) error {
		var runID string
		var a models.RunAttribution
		err := row.Scan(&runID, &a.Kind, &a.UserID, &a.UserName, &a.TokenName, &a.OnBehalfOf)
		out[runID] = a
		return err
	}, `SELECT run_id, kind, user_id, user_name, token_name, on_behalf_of FROM run_attribution WHERE run_id IN `+marks, args...); err != nil {
		return nil, fmt.Errorf("get run attribution: %w", err)
	}
	return out, nil
}

// ListRunIDsStartedBy returns run ids a person started, newest first.
// Ordered by run id, which is a UUIDv7 and therefore in creation order,
// so this needs no join back to runs.
func (s sqlStore) ListRunIDsStartedBy(userID string, limit int) ([]string, error) {
	if userID == "" {
		return nil, nil
	}
	ids, err := s.ids(`SELECT run_id FROM run_attribution WHERE user_id = ? ORDER BY run_id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("list runs started by %s: %w", userID, err)
	}
	return ids, nil
}

// DeleteRunAttribution removes attribution for specific runs.
//
// NOT the cleanup path for a purge: the foreign key's ON DELETE CASCADE
// is, and it covers every route that deletes a run. This removes the
// attribution without removing the run.
func (s sqlStore) DeleteRunAttribution(runIDs []string) error {
	if len(runIDs) == 0 {
		return nil
	}
	marks, args := inList(runIDs)
	if _, err := s.exec(`DELETE FROM run_attribution WHERE run_id IN `+marks, args...); err != nil {
		return fmt.Errorf("delete run attribution: %w", err)
	}
	return nil
}

// rewritePlaceholders turns ? into $N for Postgres.
func rewritePlaceholders(dialect, query string) string {
	if dialect != "postgres" {
		return query
	}
	var b strings.Builder
	n := 1
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteString(fmt.Sprintf("$%d", n))
			n++
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}
