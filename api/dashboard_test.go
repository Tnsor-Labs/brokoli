package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// oneReadStore counts the reads of run rows a dashboard makes, and fails
// the one it is told to.
type oneReadStore struct {
	store.Store
	runReads               int
	failRecent, failCounts bool
}

func (s *oneReadStore) ListRunsByPipeline(id string, limit int) ([]models.Run, error) {
	s.runReads++
	return s.Store.ListRunsByPipeline(id, limit)
}

func (s *oneReadStore) ListRecentRuns(scope store.RunScope, limit int) ([]models.Run, error) {
	s.runReads++
	if s.failRecent {
		return nil, errors.New("database is unavailable")
	}
	return s.Store.ListRecentRuns(scope, limit)
}

func (s *oneReadStore) ListRunIDsByStatus(status string, scope store.RunScope, limit int) ([]string, error) {
	if s.failCounts {
		return nil, errors.New("database is unavailable")
	}
	return s.Store.ListRunIDsByStatus(status, scope, limit)
}

// The runs of every pipeline come from one read. It was one read for each
// pipeline: 3,900 statements and 3.5 seconds with 2,000 of them.
func TestDashboardReadsTheRunsOfEveryPipelineAtOnce(t *testing.T) {
	s := &oneReadStore{Store: newDashboardTestStore(t)}
	for i := range 10 {
		seedRuns(t, s.Store, fmt.Sprintf("p%d", i), "Pipeline", 1, models.RunStatusSuccess, time.Duration(i+1)*time.Minute)
	}
	runs := getDashboard(t, s)["recent_runs"].([]any)
	if s.runReads != 1 {
		t.Errorf("the dashboard read runs %d times, want once", s.runReads)
	}
	if len(runs) != 10 {
		t.Fatalf("recent_runs has %d entries, want 10", len(runs))
	}
	for i, r := range runs {
		if got, want := r.(map[string]any)["pipeline_id"], fmt.Sprintf("p%d", i); got != want {
			t.Errorf("recent run %d is of %v, want %s: newest first", i, got, want)
		}
	}
}

// The sample is a convenience, so the counts are served without it. The
// counts are what the page is for, so losing one is an error.
func TestDashboardWithoutTheSampleOrWithoutTheCounts(t *testing.T) {
	base := newDashboardTestStore(t)
	seedRuns(t, base, "p1", "Pipeline", 3, models.RunStatusSuccess, time.Minute)

	got := getDashboard(t, &oneReadStore{Store: base, failRecent: true})
	if got["runs_24h_total"] != 3.0 || len(got["recent_runs"].([]any)) != 0 {
		t.Errorf("without the sample: total %v, recent runs %v; want 3 and an empty list", got["runs_24h_total"], got["recent_runs"])
	}

	rec := httptest.NewRecorder()
	dashboardHandler(&oneReadStore{Store: base, failCounts: true})(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("without the counts: status %d, want 500", rec.Code)
	}
}

func TestDashboardRunsNameTheirPipelineAndWhoStartedThem(t *testing.T) {
	s := newDashboardTestStore(t)
	seedRuns(t, s, "mine", "Mine", 1, models.RunStatusSuccess, time.Minute)
	seedRuns(t, s, "unlisted", "Unlisted", 1, models.RunStatusSuccess, time.Minute)
	if err := s.SetRunAttribution("mine-run-a", &models.RunAttribution{Kind: models.RunTriggerKindUser, UserID: "u1", UserName: "Ana"}); err != nil {
		t.Fatal(err)
	}
	got := recentDashboardRuns(s, store.RunScope{}, map[string]string{"mine": "Mine"})
	if len(got) != 1 || got[0].PipelineID != "mine" || got[0].PipelineName != "Mine" {
		t.Fatalf("got %+v, want only the run of the listed pipeline", got)
	}
	if by := got[0].TriggeredBy; by == nil || by.UserName != "Ana" {
		t.Errorf("triggered_by is %+v, want Ana", by)
	}
}

func TestDashboardRollupTakesTheNewestRunAsTheLast(t *testing.T) {
	counts := []store.RunAggregate{{PipelineID: "b", Status: "failed", Count: 1}, {PipelineID: "b", Status: "success", Count: 2}, {PipelineID: "a", Status: "running", Count: 1}}
	newestFirst := []dashboardRun{{PipelineID: "b", Status: "failed", StartedAt: "later"}, {PipelineID: "b", Status: "success", StartedAt: "earlier"}}
	got := dashboardRollups(counts, newestFirst, map[string]string{"a": "A", "b": "B"})
	want := []dashboardRollup{
		{PipelineID: "a", Name: "A", Total: 1, Running: 1},
		{PipelineID: "b", Name: "B", Total: 3, Success: 2, Failed: 1, LastStatus: "failed", LastStartedAt: "later"},
	}
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestDashboardRanksTheFiveMostFailing(t *testing.T) {
	var rollups []dashboardRollup
	for i, failed := range []int{1, 0, 4, 2, 4, 3, 1} {
		rollups = append(rollups, dashboardRollup{PipelineID: fmt.Sprintf("p%d", i), Failed: failed})
	}
	var got string
	for _, f := range mostFailing(rollups) {
		got += fmt.Sprintf("%s=%d ", f.PipelineID, f.FailCount)
	}
	if want := "p2=4 p4=4 p5=3 p3=2 p0=1 "; got != want {
		t.Errorf("ranking %q, want %q", got, want)
	}
}
