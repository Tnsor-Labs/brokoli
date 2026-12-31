package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// summaryStore fails the reads the summary makes, one at a time, the way a
// database blip does.
type summaryStore struct {
	store.Store
	failList, failCounts, failRuns bool
}

var errSummaryBlip = errors.New("database is unavailable")

func (s summaryStore) ListPipelineOutlinesIn(orgID, workspaceID string) ([]store.PipelineOutline, error) {
	if s.failList {
		return nil, errSummaryBlip
	}
	return s.Store.ListPipelineOutlinesIn(orgID, workspaceID)
}

func (s summaryStore) PipelinePage(orgID, workspaceID string, q store.PipelineQuery) (store.PipelinePage, error) {
	if s.failList {
		return store.PipelinePage{}, errSummaryBlip
	}
	return s.Store.PipelinePage(orgID, workspaceID, q)
}

func (s summaryStore) AggregateRunsByPipelineStatus(since time.Time, scope store.RunScope) ([]store.RunAggregate, error) {
	if s.failCounts {
		return nil, errSummaryBlip
	}
	counts, err := s.Store.AggregateRunsByPipelineStatus(since, scope)
	// One of a pipeline made after the list was read.
	return append(counts, store.RunAggregate{PipelineID: "new", Status: "failed", Count: 7}), err
}

func (s summaryStore) ListRecentRunsByPipelineIDs(ids []string, perPipeline int) (map[string][]models.Run, error) {
	if s.failRuns {
		return nil, errSummaryBlip
	}
	return s.Store.ListRecentRunsByPipelineIDs(ids, perPipeline)
}

type summaryEntry struct {
	ID            string   `json:"id"`
	LastRunStatus string   `json:"last_run_status"`
	RunsTotal     int      `json:"runs_total"`
	RunsSuccess   int      `json:"runs_success"`
	RunsFailed    int      `json:"runs_failed"`
	RunsRunning   int      `json:"runs_running"`
	RunHistory    []string `json:"run_history"`
}

func getSummary(t *testing.T, s store.Store) (int, []summaryEntry) {
	t.Helper()
	return getSummaryOf(t, s, "")
}

func getSummaryOf(t *testing.T, s store.Store, query string) (int, []summaryEntry) {
	t.Helper()
	rec := httptest.NewRecorder()
	pipelineSummaryHandler(s, nil)(rec, httptest.NewRequest(http.MethodGet, "/api/pipelines/summary"+query, nil))
	var out []summaryEntry
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	return rec.Code, out
}

func seedSummaryPipeline(t *testing.T, s store.Store, succeeded, failed int) {
	t.Helper()
	if err := s.CreatePipeline(&models.Pipeline{ID: "busy", PipelineID: "busy", Name: "Busy", WorkspaceID: models.DefaultWorkspaceID, Nodes: []models.Node{}, Edges: []models.Edge{}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < succeeded+failed; i++ {
		status := models.RunStatusSuccess
		if i >= succeeded {
			status = models.RunStatusFailed
		}
		at := start.Add(time.Duration(i) * time.Second)
		if err := s.CreateRun(&models.Run{ID: fmt.Sprintf("r%03d", i), PipelineID: "busy", Status: status, StartedAt: &at}); err != nil {
			t.Fatal(err)
		}
	}
}

// The counts are every run's, not the newest 200's (#624): a pipeline with
// 250 runs reports 250, and its history and last run come from the newest.
func TestPipelineSummaryCountsEveryRun(t *testing.T) {
	s := newOrgCheckStore(t)
	seedSummaryPipeline(t, s, 205, 45)
	code, got := getSummary(t, s)
	if code != http.StatusOK || len(got) != 1 {
		t.Fatalf("status=%d entries=%v", code, got)
	}
	e := got[0]
	if e.RunsTotal != 250 || e.RunsSuccess != 205 || e.RunsFailed != 45 || e.RunsRunning != 0 {
		t.Errorf("counts total=%d success=%d failed=%d running=%d, want 250, 205, 45, 0", e.RunsTotal, e.RunsSuccess, e.RunsFailed, e.RunsRunning)
	}
	if len(e.RunHistory) != 5 || e.RunHistory[0] != "failed" || e.LastRunStatus != "failed" {
		t.Errorf("history=%v last=%q, want the five newest runs, newest failed", e.RunHistory, e.LastRunStatus)
	}
}

// The counts can be those of the last days. The last run is the last one
// however long ago it was.
func TestPipelineSummaryCountsTheRunsOfTheLastDays(t *testing.T) {
	s := newOrgCheckStore(t)
	seedSummaryPipeline(t, s, 0, 0)
	for id, run := range map[string]struct {
		daysAgo int
		status  models.RunStatus
	}{"a": {40, models.RunStatusSuccess}, "b": {31, models.RunStatusSuccess}, "c": {29, models.RunStatusSuccess}, "d": {9, models.RunStatusFailed}} {
		at := time.Now().UTC().AddDate(0, 0, -run.daysAgo)
		if err := s.CreateRun(&models.Run{ID: id, PipelineID: "busy", Status: run.status, StartedAt: &at}); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string][3]int{"": {4, 3, 1}, "?days=30": {2, 1, 1}, "?days=10": {1, 0, 1}, "?days=5": {0, 0, 0}} {
		code, got := getSummaryOf(t, s, query)
		if code != http.StatusOK || len(got) != 1 {
			t.Fatalf("%q: status=%d entries=%v", query, code, got)
		}
		if e := got[0]; [3]int{e.RunsTotal, e.RunsSuccess, e.RunsFailed} != want || e.LastRunStatus != "failed" || len(e.RunHistory) != 4 {
			t.Errorf("%q: total, success and failed are %d, %d, %d, want %v; last run %q, history %v", query, e.RunsTotal, e.RunsSuccess, e.RunsFailed, want, e.LastRunStatus, e.RunHistory)
		}
	}
	for _, query := range []string{"?days=0", "?days=-1", "?days=30d", "?days=99999"} {
		if code, _ := getSummaryOf(t, s, query); code != http.StatusBadRequest {
			t.Errorf("%s is answered with %d, want 400", query, code)
		}
	}
}

// A failed read answers 500, not a 200 that makes an outage look like an
// empty workspace or a pipeline that never ran (#591).
func TestPipelineSummaryReportsAFailedReadAsAnError(t *testing.T) {
	base := newOrgCheckStore(t)
	seedSummaryPipeline(t, base, 1, 0)
	for name, s := range map[string]summaryStore{
		"pipeline list": {Store: base, failList: true},
		"run counts":    {Store: base, failCounts: true},
		"recent runs":   {Store: base, failRuns: true},
	} {
		if code, got := getSummary(t, s); code != http.StatusInternalServerError {
			t.Errorf("%s failing: status %d (%v), want 500", name, code, got)
		}
	}
}

type summaryPage struct {
	Total, Page, Pages int
	Items              []summaryEntry
	Health             map[string]int
	Tags               []string
}

func getSummaryPage(t *testing.T, s store.Store, query string) (code int, page summaryPage) {
	t.Helper()
	rec := httptest.NewRecorder()
	pipelineSummaryHandler(s, nil)(rec, httptest.NewRequest(http.MethodGet, "/api/pipelines/summary?page="+query, nil))
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	return rec.Code, page
}

// A page says the same about each of its pipelines as the whole summary, and
// what a list needs to offer its filters.
func TestAPageOfThePipelineSummary(t *testing.T) {
	base := newOrgCheckStore(t)
	seedSummaryPipeline(t, base, 3, 1)
	for i := range 4 {
		p := models.Pipeline{ID: fmt.Sprint("p", i), Name: fmt.Sprint("Quiet ", i), WorkspaceID: models.DefaultWorkspaceID, Enabled: i > 0, Tags: []string{"calm"}}
		if err := base.CreatePipeline(&p); err != nil {
			t.Fatal(err)
		}
	}
	_, whole := getSummary(t, base)
	if _, again := getSummary(t, summaryStore{Store: base}); !reflect.DeepEqual(again, whole) {
		t.Errorf("the runs of a pipeline that is not in the list changed it to %+v", again)
	}
	byID := map[string]summaryEntry{}
	for _, e := range whole {
		byID[e.ID] = e
	}
	for query, want := range map[string]struct {
		ids          string
		total, pages int
	}{
		"1&page_size=2":                {"busy p0", 5, 3},
		"3&page_size=2":                {"p3", 5, 3},
		"4&page_size=2":                {"", 5, 3},
		"1&q=QUIET&page_size=3":        {"p0 p1 p2", 4, 2},
		"1&id=p1&id=p3&id=gone":        {"p1 p3", 2, 1},
		"1&tag=calm&health=never":      {"p1 p2 p3", 3, 1},
		"1&health=paused&sort=updated": {"busy p0", 2, 1},
		"1&last_run=failing&days=30":   {"busy", 1, 1},
		"1&sort=last_run&page_size=1":  {"busy", 5, 5},
	} {
		code, page := getSummaryPage(t, base, query)
		ids := []string{}
		for _, e := range page.Items {
			ids = append(ids, e.ID)
			if !reflect.DeepEqual(e, byID[e.ID]) {
				t.Errorf("page=%s says %+v, and the whole summary %+v", query, e, byID[e.ID])
			}
		}
		if got := strings.Join(ids, " "); code != http.StatusOK || got != want.ids || page.Total != want.total || page.Pages != want.pages {
			t.Errorf("page=%s: status %d, %q, %d in total on %d pages; want %+v", query, code, got, page.Total, page.Pages, want)
		}
		if page.Items == nil || !maps.Equal(page.Health, map[string]int{"paused": 2, "never": 3}) || !slices.Equal(page.Tags, []string{"calm"}) {
			t.Errorf("page=%s: items %v, health %v, tags %v", query, page.Items, page.Health, page.Tags)
		}
	}
	for _, query := range []string{"1&health=bad", "1&last_run=paused", "1&sort=id", "1&days=0"} {
		if code, _ := getSummaryPage(t, base, query); code != http.StatusBadRequest {
			t.Errorf("page=%s is answered with %d, want 400", query, code)
		}
	}
	for name, s := range map[string]summaryStore{"pipelines": {Store: base, failList: true}, "run counts": {Store: base, failCounts: true}, "recent runs": {Store: base, failRuns: true}} {
		if code, _ := getSummaryPage(t, s, "1"); code != http.StatusInternalServerError {
			t.Errorf("%s failing: status %d, want 500", name, code)
		}
	}

	// A person in no organization of a server that has them sees nothing.
	resolver := OrgResolverFunc
	OrgResolverFunc = func(string) string { return "" }
	t.Cleanup(func() { OrgResolverFunc = resolver })
	if code, page := getSummaryPage(t, base, "1"); code != http.StatusOK || page.Items == nil || len(page.Items)+page.Total+len(page.Health)+len(page.Tags) != 0 {
		t.Errorf("without an organization: status %d, %+v", code, page)
	}
}

// An item of a page has its runs of the last day and its next run too, and the
// next schedules can be asked for alone.
func TestAPageOfTheSummaryHasTheLastDayAndTheNextRun(t *testing.T) {
	s := newOrgCheckStore(t)
	eng := engine.NewEngine(s)
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	sched := engine.NewScheduler(eng, s, nil)
	seedSummaryPipeline(t, s, 2, 1)
	soon := time.Now().UTC().Add(time.Hour)
	for id, schedule := range map[string]string{"daily": fmt.Sprintf("%d %d * * *", soon.Minute(), soon.Hour()), "never": "0 0 30 2 *", "yearly": "0 0 1 1 *", "draft": "0 0 1 1 *"} {
		if err := s.CreatePipeline(&models.Pipeline{ID: id, Name: id, WorkspaceID: models.DefaultWorkspaceID, Enabled: true, Draft: id == "draft", Schedule: schedule}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sched.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sched.Stop)
	old := time.Now().UTC().AddDate(0, 0, -2)
	if err := s.CreateRun(&models.Run{ID: "old", PipelineID: "daily", Status: models.RunStatusFailed, StartedAt: &old}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	pipelineSummaryHandler(s, sched)(rec, httptest.NewRequest(http.MethodGet, "/api/pipelines/summary?page=1&sort=attention&days=30", nil))
	var page struct {
		Enabled, Drafts int
		Items           []struct {
			ID         string
			RunsFailed int        `json:"runs_failed"`
			LastDay    runCounts  `json:"last_day"`
			NextRun    *time.Time `json:"next_run"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	got := []string{}
	for _, p := range page.Items {
		got = append(got, fmt.Sprint(p.ID, " ", p.RunsFailed, " ", p.LastDay, " ", p.NextRun != nil))
	}
	want := []string{"busy 1 {3 2 1 0} false", "daily 1 {0 0 0 0} true", "never 0 {0 0 0 0} false", "yearly 0 {0 0 0 0} true", "draft 0 {0 0 0 0} false"}
	if !slices.Equal(got, want) || page.Enabled != 3 || page.Drafts != 1 {
		t.Errorf("the page has %q, %d enabled and %d drafts, want %q, 3 and 1", got, page.Enabled, page.Drafts, want)
	}

	for query, want := range map[string]int{"": 3, "?limit=1": 1} {
		rec := httptest.NewRecorder()
		schedulerStatusHandler(sched, s)(rec, httptest.NewRequest(http.MethodGet, "/api/scheduler/status"+query, nil))
		var infos []engine.ScheduleInfo
		if err := json.Unmarshal(rec.Body.Bytes(), &infos); err != nil || len(infos) != want || infos[0].PipelineID != "daily" && infos[0].PipelineID != "yearly" {
			t.Errorf("%q: %s, want %d schedules, the next one first", query, rec.Body, want)
		}
	}
}
