package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

func newDashboardTestStore(t *testing.T) store.Store {
	t.Helper()
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "dashboard.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// seedRuns creates a pipeline and n runs for it, all started `age` ago.
func seedRuns(t *testing.T, s store.Store, pipelineID, name string, n int, status models.RunStatus, age time.Duration) {
	t.Helper()
	if err := s.CreatePipeline(&models.Pipeline{
		ID: pipelineID, Name: name, Enabled: true,
		WorkspaceID: models.DefaultWorkspaceID,
		Nodes:       []models.Node{{ID: "s1", Type: models.NodeTypeSourceFile, Name: "src"}},
		CreatedAt:   time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create pipeline: %v", err)
	}
	started := time.Now().UTC().Add(-age)
	for i := range n {
		finished := started.Add(time.Second)
		if err := s.CreateRun(&models.Run{
			ID:         pipelineID + "-run-" + string(rune('a'+i)),
			PipelineID: pipelineID,
			Status:     status,
			StartedAt:  &started,
			FinishedAt: &finished,
		}); err != nil {
			t.Fatalf("create run: %v", err)
		}
	}
}

func getDashboard(t *testing.T, s store.Store) map[string]any {
	t.Helper()
	return getDashboardOf(t, s, "")
}

func getDashboardOf(t *testing.T, s store.Store, query string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	dashboardHandler(s)(rec, httptest.NewRequest(http.MethodGet, "/dashboard"+query, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

// The counterpart to pkg/sodp's eviction test: runs an hour old are long
// past the live-state TTL, but /api/dashboard reads the database, so they
// still count. This is why the dashboard reads its figures from here.
func TestDashboardHandler_CountsRunsOlderThanTheEvictionTTL(t *testing.T) {
	s := newDashboardTestStore(t)
	seedRuns(t, s, "pipe-1", "hourly-sync", 3, models.RunStatusSuccess, time.Hour)

	d := getDashboard(t, s)
	if got := d["runs_24h_total"]; got != float64(3) {
		t.Errorf("runs_24h_total = %v, want 3 — hour-old runs are well inside 24h", got)
	}
	// In the first hour after local midnight an hour-old run genuinely
	// belongs to yesterday, so derive the expected bucket from the seeded
	// timestamp instead of assuming "today". This is what made the test
	// flake for anyone running it between 00:00 and 01:00.
	seeded := time.Now().Add(-time.Hour).Local()
	wantToday, wantYesterday := float64(3), float64(0)
	if seeded.Format("2006-01-02") != time.Now().Local().Format("2006-01-02") {
		wantToday, wantYesterday = 0, 3
	}
	if got := d["runs_today"]; got != wantToday {
		t.Errorf("runs_today = %v, want %v", got, wantToday)
	}
	if got := d["runs_yesterday"]; got != wantYesterday {
		t.Errorf("runs_yesterday = %v, want %v", got, wantYesterday)
	}
}

// A grouped runs list needs the true per-pipeline count. Counting entries in
// the recent_runs sample would report the sample size (capped at 50), so a
// pipeline run far more than that would be badly understated.
func TestDashboardHandler_PipelineRollupsExceedTheRecentRunsSample(t *testing.T) {
	s := newDashboardTestStore(t)
	const runCount = 80 // deliberately larger than the 50-entry sample
	seedRuns(t, s, "pipe-1", "chatty", runCount, models.RunStatusSuccess, time.Minute)

	d := getDashboard(t, s)

	sample, _ := d["recent_runs"].([]any)
	if len(sample) > 50 {
		t.Fatalf("recent_runs = %d, expected it to stay a bounded sample", len(sample))
	}

	rollups, _ := d["pipeline_rollups"].([]any)
	if len(rollups) != 1 {
		t.Fatalf("pipeline_rollups = %d entries, want 1", len(rollups))
	}
	ru, _ := rollups[0].(map[string]any)
	if ru["name"] != "chatty" {
		t.Errorf("name = %v, want chatty", ru["name"])
	}
	if ru["total"] != float64(runCount) {
		t.Errorf("total = %v, want %d — the rollup must count every run, not the sample", ru["total"], runCount)
	}
	if ru["success"] != float64(runCount) {
		t.Errorf("success = %v, want %d", ru["success"], runCount)
	}
	// The whole point: the true count exceeds what the sample could show.
	if ru["total"].(float64) <= float64(len(sample)) {
		t.Errorf("rollup total (%v) should exceed the sample size (%d)", ru["total"], len(sample))
	}
}

func TestDashboardHandler_PipelineRollupsSplitSuccessAndFailure(t *testing.T) {
	s := newDashboardTestStore(t)
	seedRuns(t, s, "pipe-ok", "steady", 4, models.RunStatusSuccess, time.Minute)
	seedRuns(t, s, "pipe-bad", "flaky", 2, models.RunStatusFailed, time.Minute)

	d := getDashboard(t, s)
	rollups, _ := d["pipeline_rollups"].([]any)
	byName := map[string]map[string]any{}
	for _, r := range rollups {
		m, _ := r.(map[string]any)
		byName[m["name"].(string)] = m
	}

	if got := byName["steady"]; got == nil || got["success"] != float64(4) || got["failed"] != float64(0) {
		t.Errorf("steady rollup = %+v, want 4 success / 0 failed", got)
	}
	if got := byName["flaky"]; got == nil || got["failed"] != float64(2) || got["success"] != float64(0) {
		t.Errorf("flaky rollup = %+v, want 0 success / 2 failed", got)
	}
	// A grouped row must be able to show its last status without a second
	// request, so the failure is visible before anyone expands the group.
	if got := byName["flaky"]; got != nil && got["last_status"] != "failed" {
		t.Errorf("flaky last_status = %v, want failed", got["last_status"])
	}
}

// Runs outside the 24h window must not inflate the rollup.
func TestDashboardHandler_PipelineRollupsExcludeOlderThan24h(t *testing.T) {
	s := newDashboardTestStore(t)
	seedRuns(t, s, "pipe-1", "ancient", 5, models.RunStatusSuccess, 48*time.Hour)

	d := getDashboard(t, s)
	rollups, _ := d["pipeline_rollups"].([]any)
	if len(rollups) != 0 {
		t.Errorf("pipeline_rollups = %+v, want none — every run is two days old", rollups)
	}
}

// Without the pipelines, the dashboard says the same about the runs, and has
// only the rollups of the pipelines that its recent runs are of.
func TestDashboardHandler_WithoutThePipelines(t *testing.T) {
	s := newDashboardTestStore(t)
	seedRuns(t, s, "quiet", "quiet", 2, models.RunStatusFailed, 20*time.Hour)
	seedRuns(t, s, "busy", "busy", dashboardRecentRunsSample+5, models.RunStatusSuccess, time.Hour)

	whole, short := getDashboardOf(t, s, "?pipelines=true"), getDashboardOf(t, s, "?pipelines=false")
	if n := len(whole["pipelines"].([]any)); n != 2 || len(whole["pipeline_rollups"].([]any)) != 2 {
		t.Fatalf("the whole dashboard has %d pipelines and rollups %v, want 2 of each", n, whole["pipeline_rollups"])
	}
	if _, has := short["pipelines"]; has {
		t.Error("the pipelines are in the answer")
	}
	rollups := short["pipeline_rollups"].([]any)
	if len(rollups) != 1 || rollups[0].(map[string]any)["name"] != "busy" {
		t.Errorf("the rollups are %v, want that of busy alone", rollups)
	}
	for _, answer := range []map[string]any{whole, short} {
		delete(answer, "pipelines")
		delete(answer, "pipeline_rollups")
	}
	if !reflect.DeepEqual(whole, short) || short["top_failing"].([]any)[0].(map[string]any)["name"] != "quiet" {
		t.Errorf("without the pipelines: %v\nwith them: %v", short, whole)
	}
	empty := getDashboard(t, newDashboardTestStore(t))
	if list, ok := empty["pipelines"].([]any); !ok || len(list) != 0 {
		t.Errorf("a server without pipelines answers with %v, want an empty list", empty["pipelines"])
	}
}
