package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// The recovery sweep runs every 20 seconds, so its cost must follow what is
// unfinished and not the length of the run history.
func TestTheRecoverySweepReadsOnlyUnfinishedRuns(t *testing.T) {
	readsOnlyUnfinishedRuns(t, `SELECT `+runColumns+` FROM runs WHERE `+nonTerminalRunStatusFilter+` AND id > '' ORDER BY id ASC LIMIT 101`)
}

// The metrics are read every few seconds.
func TestTheWaitingRunsAreCountedFromUnfinishedRuns(t *testing.T) {
	readsOnlyUnfinishedRuns(t, strings.Replace(waitingRunsByTenant, "?", "'pending'", 1))
}

func readsOnlyUnfinishedRuns(t *testing.T, query string) {
	t.Helper()
	usesIndex(t, query, "idx_runs_unfinished", `DROP INDEX idx_runs_pipeline_status, idx_runs_pipeline; ALTER TABLE runs DROP CONSTRAINT runs_pkey CASCADE`)
}

// Every run that ends asks which pipelines it starts, so the cost must not
// follow the number of pipelines.
func TestTheDependentsAreReadFromTheirIndex(t *testing.T) {
	usesIndex(t, `SELECT id, depends_on FROM pipelines WHERE ('org' = '' OR org_id = 'org') AND `+dependentPipelines+` ORDER BY id`,
		"idx_pipelines_dependents", `ALTER TABLE pipelines DROP CONSTRAINT pipelines_pkey CASCADE`)
}

// usesIndex checks that both databases can answer query from the index. others
// drops the indexes that Postgres could take instead while the tables are empty.
func usesIndex(t *testing.T, query, index, others string) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		rows, err := aggregateTestStore(t).db.Query("EXPLAIN QUERY PLAN " + query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan += detail + "\n"
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, index) {
			t.Errorf("the query does not use %s:\n%s", index, plan)
		}
	})
	t.Run("postgres", func(t *testing.T) {
		s := openTestPostgresStoreOnly(t)
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck // read only
		// An empty table is cheapest to read whole; the question is
		// whether the index can answer.
		if _, err := tx.Exec(`SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; ` + others); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query("EXPLAIN " + query)
		if err != nil {
			t.Fatal(err)
		}
		if plan := readPlan(t, rows); !strings.Contains(plan, index) {
			t.Errorf("the query does not use %s:\n%s", index, plan)
		}
	})
}

// Every status is either finished or in the index, so a sweep over the
// index finds what a sweep over the table did.
func TestListNonTerminalRunsFindsEachUnfinishedStatus(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		pipeline, now := prefix+"p", time.Now().UTC()
		if err := s.CreatePipeline(&models.Pipeline{ID: pipeline, Name: "p"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.DeletePipeline(pipeline) })
		for _, status := range []models.RunStatus{
			models.RunStatusPending, models.RunStatusRunning, models.RunStatusSuccess, models.RunStatusFailed,
			models.RunStatusCancelled, models.RunStatusBlocked, models.RunStatusWaiting,
		} {
			if err := s.CreateRun(&models.Run{ID: prefix + string(status), PipelineID: pipeline, Status: status, StartedAt: &now}); err != nil {
				t.Fatal(err)
			}
		}
		found := func() (got []string) {
			for after, more := "", true; more; {
				runs, hasNext, err := s.ListNonTerminalRuns(after, 1)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range runs {
					after = r.ID
					if r.PipelineID == pipeline {
						got = append(got, string(r.Status))
					}
				}
				more = hasNext
			}
			return got
		}
		if got := strings.Join(found(), " "); got != "pending running" {
			t.Errorf("unfinished runs: %q, want pending and running", got)
		}
		// A run leaves the index when it finishes.
		if err := s.UpdateRun(&models.Run{ID: prefix + "running", PipelineID: pipeline, Status: models.RunStatusSuccess, StartedAt: &now, FinishedAt: &now}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(found(), " "); got != "pending" {
			t.Errorf("after one finished: %q, want pending", got)
		}
	})
}

func TestPingNeedsTheDatabaseAndItsSchema(t *testing.T) {
	empty, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = empty.Close() }()
	if err := empty.PingContext(context.Background()); err != nil {
		t.Fatalf("the empty database must be reachable, or this proves nothing: %v", err)
	}
	if err := (sqlStore{db: empty}).Ping(context.Background()); err == nil {
		t.Error("a database without the tables passes")
	}

	recentRunsStores(t, func(t *testing.T, s Store, _ string) {
		if err := s.Ping(context.Background()); err != nil {
			t.Errorf("a working store: %v", err)
		}
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.Ping(cancelled); err == nil {
			t.Error("a probe that gave up got an answer")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s.Ping(context.Background()); err == nil {
			t.Error("a closed store answers")
		}
	})
}
