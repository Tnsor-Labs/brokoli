package store

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// recentRunsStores runs a test on SQLite, and on PostgreSQL where one is
// configured. Ids carry a prefix of their own, so a shared database works.
func recentRunsStores(t *testing.T, test func(t *testing.T, s Store, prefix string)) {
	t.Run("sqlite", func(t *testing.T) { test(t, aggregateTestStore(t), "") })
	t.Run("postgres", func(t *testing.T) { test(t, openTestPostgresStoreOnly(t), common.NewID()+"-") })
}

type seededRun struct {
	pipeline, id string
	// minutesAgo is when the run started; negative means it has not.
	minutesAgo int
}

func seedRecentRuns(t *testing.T, s Store, prefix string, now time.Time, runs []seededRun) (ws string) {
	t.Helper()
	ws = "ws-" + prefix
	made := map[string]bool{}
	for _, r := range runs {
		if !made[r.pipeline] {
			made[r.pipeline] = true
			if err := s.CreatePipeline(&models.Pipeline{
				ID: prefix + r.pipeline, Name: r.pipeline, WorkspaceID: ws,
				Nodes: []models.Node{}, Edges: []models.Edge{}, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.DeletePipeline(prefix + r.pipeline) })
		}
		run := &models.Run{ID: prefix + r.id, PipelineID: prefix + r.pipeline, Status: models.RunStatusPending, Params: map[string]string{"run": r.id}}
		if r.minutesAgo >= 0 {
			at := now.Add(-time.Duration(r.minutesAgo) * time.Minute)
			run.StartedAt, run.Status = &at, models.RunStatusSuccess
		}
		if err := s.CreateRun(run); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

func runIDs(runs []models.Run, prefix string) string {
	ids := make([]string, len(runs))
	for i, r := range runs {
		ids[i] = strings.TrimPrefix(r.ID, prefix)
	}
	return strings.Join(ids, " ")
}

var recentRunsFixture = []seededRun{
	{"a", "a1", 50}, {"a", "a2", 40}, {"a", "a3", 5}, {"a", "a4", -1},
	{"b", "b1", 10}, {"b", "b2", 10}, {"b", "b3", 60},
	{"c", "c1", -1},
}

// The batched read answers what one ListRunsByPipeline per pipeline does.
func TestListRecentRunsByPipelineIDsMatchesTheSingleRead(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, time.Now().UTC(), recentRunsFixture)
		if err := s.CreatePipeline(&models.Pipeline{ID: prefix + "quiet", Name: "quiet", Nodes: []models.Node{}, Edges: []models.Edge{}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.DeletePipeline(prefix + "quiet") })

		ids := []string{prefix + "c", prefix + "a", "", prefix + "b", prefix + "a", prefix + "quiet", prefix + "missing"}
		asked := slices.Clone(ids)
		for _, limit := range []int{1, 2, 3, 100} {
			got, err := s.ListRecentRunsByPipelineIDs(ids, limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 3 {
				t.Errorf("limit %d: %d pipelines, want the 3 that have runs", limit, len(got))
			}
			for _, p := range []string{"a", "b", "c"} {
				want, err := s.ListRunsByPipeline(prefix+p, limit)
				if err != nil {
					t.Fatal(err)
				}
				if g, w := fmt.Sprintf("%+v", runIDs(got[prefix+p], prefix)), runIDs(want, prefix); g != w {
					t.Errorf("limit %d, pipeline %s: %q, want %q", limit, p, g, w)
				}
			}
		}
		if !slices.Equal(ids, asked) {
			t.Errorf("the caller's ids were changed to %v", ids)
		}

		latest, err := s.GetLatestRunsByPipelineIDs(ids)
		if err != nil {
			t.Fatal(err)
		}
		// A waiting run is the latest one, and a tie goes to the higher id.
		for p, want := range map[string]string{"a": "a4", "b": "b2", "c": "c1"} {
			if r := latest[prefix+p]; r == nil || r.ID != prefix+want || r.Params["run"] != want {
				t.Errorf("latest run of %s is %+v, want %s", p, r, want)
			}
		}
		if len(latest) != 3 {
			t.Errorf("latest has %d pipelines, want 3", len(latest))
		}
	})
}

func TestListRecentRunsKeepsToTheScopeAndPutsWaitingRunsLast(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		now := time.Now().UTC()
		ws := seedRecentRuns(t, s, prefix, now, recentRunsFixture)
		seedRecentRuns(t, s, prefix+"other-", now, []seededRun{{"d", "d1", 1}, {"d", "d2", -1}})

		for limit, want := range map[int]string{
			1:   "a3",
			3:   "a3 b2 b1",
			6:   "a3 b2 b1 a2 a1 b3",
			7:   "a3 b2 b1 a2 a1 b3 c1",
			100: "a3 b2 b1 a2 a1 b3 c1 a4",
		} {
			got, err := s.ListRecentRuns(RunScope{WorkspaceID: ws}, limit)
			if err != nil {
				t.Fatal(err)
			}
			if ids := runIDs(got, prefix); ids != want {
				t.Errorf("limit %d: %q, want %q", limit, ids, want)
			}
		}
	})
}

// The cost of both reads must not grow with the runs a pipeline has: each
// is answered from the front of an index. Sorting them all took half a
// second at 300,000 runs.
func TestRecentRunsReadFromAnIndexOnPostgres(t *testing.T) {
	s := openTestPostgresStoreOnly(t)
	plan := func(query string, args ...any) string {
		t.Helper()
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck // read only
		// The test table is small, where reading and sorting all of it is
		// as good a plan. What matters is that the index can answer the query.
		if _, err := tx.Exec(`SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; SET LOCAL enable_sort = off`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query("EXPLAIN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		return readPlan(t, rows)
	}
	perPipeline := plan(rewritePlaceholders("postgres", recentRunsPG("")), []string{"a", "b"}, 5)
	if !strings.Contains(perPipeline, "Presorted Key: runs.started_at") {
		t.Errorf("the newest runs of each pipeline are not read in index order:\n%s", perPipeline)
	}
}

func readPlan(t *testing.T, rows *sql.Rows) string {
	t.Helper()
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		b.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
