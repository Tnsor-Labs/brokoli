package api

import (
	"cmp"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

const (
	// dashboardRecentRunsSample is how many runs the "Recent activity"
	// list may hold. It is a sample and nothing else: every count on the
	// dashboard is an aggregate from the database (#608).
	dashboardRecentRunsSample = 50

	// dashboardRunningIDsCap bounds running_run_ids. A client uses it to
	// clear stale live entries, so it has to be the whole set in practice;
	// this is a guard against a pathological backlog, not a page size.
	dashboardRunningIDsCap = 5000

	// dashboardTopFailing is how many pipelines the failure ranking lists.
	dashboardTopFailing = 5

	// dashboardWindow is the period of the totals, the rollups and the
	// failure ranking.
	dashboardWindow = 24 * time.Hour

	// dashboardTrendDays is how many calendar days the trend covers.
	dashboardTrendDays = 7
)

// dashboardResponse is the body of GET /dashboard. A client should read the
// counts from it and not derive them from RecentRuns, which is a sample.
type dashboardResponse struct {
	Pipelines       []PipelineSummary   `json:"pipelines,omitzero"`
	RecentRuns      []dashboardRun      `json:"recent_runs"`
	Trends          []dashboardDay      `json:"trends"`
	TopFailing      []dashboardFailures `json:"top_failing"`
	PipelineRollups []dashboardRollup   `json:"pipeline_rollups"`

	RunsToday     int `json:"runs_today"`
	RunsYesterday int `json:"runs_yesterday"`

	// RunningRunIDs is every run now marked running, whatever its age. The
	// UI clears each live entry that is not in it, and a run left running
	// since last week is exactly the entry it needs told about.
	RunsRunning   int      `json:"runs_running"`
	RunningRunIDs []string `json:"running_run_ids"`

	Runs24hTotal   int `json:"runs_24h_total"`
	Runs24hSuccess int `json:"runs_24h_success"`
	Runs24hFailed  int `json:"runs_24h_failed"`
	// Runs24hFinished is the denominator of SuccessRate24h, sent so that a
	// client can show "3 of 4" and agree with the server.
	Runs24hFinished int `json:"runs_24h_finished"`
	// SuccessRate24h is over the runs that finished (#606): a run still in
	// flight, or cancelled, has neither succeeded nor failed. It is null
	// when nothing finished, because 100 would read as "all is well".
	SuccessRate24h *int `json:"success_rate_24h"`

	// TopFailingWindowHours lets the panel say which period it covers.
	TopFailingWindowHours int `json:"top_failing_window_hours"`
	RecentRunsSampleSize  int `json:"recent_runs_sample_size"`
}

type dashboardRun struct {
	PipelineID   string `json:"pipeline_id"`
	PipelineName string `json:"pipeline_name"`
	RunID        string `json:"run_id"`
	Status       string `json:"status"`
	Error        string `json:"error,omitempty"`
	StartedAt    string `json:"started_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	// DurationMs is measured from the stored timestamps at full precision,
	// so that a run shorter than a second does not read as zero (#607).
	DurationMs int64 `json:"duration_ms,omitempty"`
	// TriggeredBy is who started the run (#241).
	TriggeredBy *models.RunAttribution `json:"triggered_by,omitempty"`
}

type dashboardDay struct {
	Date    string `json:"date"`
	Success int    `json:"success"`
	Failed  int    `json:"failed"`
	Total   int    `json:"total"`
}

type dashboardFailures struct {
	PipelineID string `json:"pipeline_id"`
	Name       string `json:"name"`
	FailCount  int    `json:"fail_count"`
}

// dashboardRollup is one pipeline's runs over the window. A UI that shows
// consecutive runs of a pipeline as one row takes the count from here:
// counting RecentRuns would report the size of the sample.
type dashboardRollup struct {
	PipelineID string `json:"pipeline_id"`
	Name       string `json:"name"`
	Total      int    `json:"total"`
	Success    int    `json:"success"`
	Failed     int    `json:"failed"`
	Running    int    `json:"running"`
	// LastStatus and LastStartedAt come from the sample, and are absent
	// when the pipeline's latest run is not in it.
	LastStatus    string `json:"last_status,omitempty"`
	LastStartedAt string `json:"last_started_at,omitempty"`
}

// dashboardHandler answers GET /dashboard. A failed read of the pipelines
// or of a count answers 500: zeroes with a 200 would present an outage as a
// quiet system. The sample of recent runs is a convenience, so losing it is
// logged and the rest is still served.
//
// With ?pipelines=false the list of pipelines is left out, and the rollups are
// those of the pipelines in the sample: the parts that grow with the number of
// pipelines, which the summary has in pages.
func dashboardHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var names map[string]string
		var summaries []PipelineSummary
		var err error
		short := r.URL.Query().Get("pipelines") == "false"
		if short {
			names, err = pipelineNamesForRequest(s, r)
		} else {
			var pipelines []store.PipelineOutline
			pipelines, err = listOutlinesForRequest(s, r)
			names, summaries = make(map[string]string, len(pipelines)), make([]PipelineSummary, len(pipelines))
			for i, p := range pipelines {
				names[p.ID], summaries[i] = p.Name, toPipelineSummary(p)
			}
		}
		if err != nil {
			log.Printf("dashboard: list pipelines: %v", err)
			writeError(w, http.StatusInternalServerError, "pipelines unavailable")
			return
		}

		scope, now := requestRunScope(r), time.Now()
		resp := dashboardResponse{
			Pipelines:             summaries,
			RecentRuns:            recentDashboardRuns(s, scope, names),
			TopFailingWindowHours: int(dashboardWindow.Hours()),
			RecentRunsSampleSize:  dashboardRecentRunsSample,
		}
		if err := resp.count(s, scope, now, names); err != nil {
			log.Printf("dashboard: run counts: %v", err)
			writeError(w, http.StatusInternalServerError, "run counts unavailable")
			return
		}
		if short {
			resp.PipelineRollups = slices.DeleteFunc(resp.PipelineRollups, func(p dashboardRollup) bool { return p.LastStatus == "" })
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// count fills in every figure, each from an aggregate in the database.
func (d *dashboardResponse) count(s store.Store, scope store.RunScope, now time.Time, names map[string]string) error {
	byPipeline, err := s.AggregateRunsByPipelineStatus(now.Add(-dashboardWindow), scope)
	if err != nil {
		return err
	}
	// The server's calendar days, which is what "today" means on this page.
	firstDay := time.Date(now.Year(), now.Month(), now.Day()-(dashboardTrendDays-1), 0, 0, 0, 0, now.Location())
	byDay, err := s.AggregateRunsByDayStatus(firstDay, store.OffsetMinutesFor(now), scope)
	if err != nil {
		return err
	}
	running, err := s.ListRunIDsByStatus(string(models.RunStatusRunning), scope, dashboardRunningIDsCap)
	if err != nil {
		return err
	}
	d.RunningRunIDs = append([]string{}, running...)
	d.RunsRunning = len(d.RunningRunIDs)

	d.Trends = dashboardTrend(byDay, now)
	d.RunsToday = d.Trends[dashboardTrendDays-1].Total
	d.RunsYesterday = d.Trends[dashboardTrendDays-2].Total

	d.PipelineRollups = dashboardRollups(byPipeline, d.RecentRuns, names)
	d.TopFailing = mostFailing(d.PipelineRollups)
	for _, p := range d.PipelineRollups {
		d.Runs24hTotal += p.Total
		d.Runs24hSuccess += p.Success
		d.Runs24hFailed += p.Failed
	}
	d.Runs24hFinished = d.Runs24hSuccess + d.Runs24hFailed
	if d.Runs24hFinished > 0 {
		rate := int(float64(d.Runs24hSuccess) / float64(d.Runs24hFinished) * 100)
		d.SuccessRate24h = &rate
	}
	return nil
}

// recentDashboardRuns is the newest runs of the scope, across its pipelines,
// with who started each.
func recentDashboardRuns(s store.Store, scope store.RunScope, names map[string]string) []dashboardRun {
	out := make([]dashboardRun, 0, dashboardRecentRunsSample)
	if len(names) == 0 {
		return out
	}
	runs, err := s.ListRecentRuns(scope, dashboardRecentRunsSample)
	if err != nil {
		log.Printf("dashboard: recent runs unavailable: %v", err)
		return out
	}
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		if name, listed := names[run.PipelineID]; listed {
			out = append(out, toDashboardRun(run, name))
			ids = append(ids, run.ID)
		}
	}
	startedBy, err := s.GetRunAttribution(ids)
	if err != nil {
		log.Printf("dashboard: could not read who started these runs: %v", err)
		return out
	}
	for i := range out {
		if by, ok := startedBy[out[i].RunID]; ok {
			out[i].TriggeredBy = &by
		}
	}
	return out
}

func toDashboardRun(run models.Run, pipelineName string) dashboardRun {
	run.PopulateError()
	d := dashboardRun{
		PipelineID:   run.PipelineID,
		PipelineName: pipelineName,
		RunID:        run.ID,
		Status:       string(run.Status),
		Error:        run.Error,
	}
	if run.StartedAt != nil {
		d.StartedAt = run.StartedAt.Format(time.RFC3339Nano)
	}
	if run.FinishedAt != nil {
		d.FinishedAt = run.FinishedAt.Format(time.RFC3339Nano)
	}
	if run.StartedAt != nil && run.FinishedAt != nil {
		d.DurationMs = max(0, run.FinishedAt.Sub(*run.StartedAt).Milliseconds())
	}
	return d
}

// dashboardTrend is one entry for each of the last days, oldest first, with
// zeroes for a day without runs.
func dashboardTrend(byDay []store.RunAggregate, now time.Time) []dashboardDay {
	days := make([]dashboardDay, dashboardTrendDays)
	index := make(map[string]*dashboardDay, dashboardTrendDays)
	for i := range days {
		days[i].Date = now.AddDate(0, 0, i-(dashboardTrendDays-1)).Format(time.DateOnly)
		index[days[i].Date] = &days[i]
	}
	for _, a := range byDay {
		day, ok := index[a.Day]
		if !ok {
			continue
		}
		day.Total += a.Count
		switch models.RunStatus(a.Status) {
		case models.RunStatusSuccess:
			day.Success += a.Count
		case models.RunStatusFailed:
			day.Failed += a.Count
		}
	}
	return days
}

// dashboardRollups groups the counts by pipeline, ordered by pipeline id.
func dashboardRollups(byPipeline []store.RunAggregate, recent []dashboardRun, names map[string]string) []dashboardRollup {
	index := make(map[string]*dashboardRollup)
	for _, a := range byPipeline {
		p := index[a.PipelineID]
		if p == nil {
			p = &dashboardRollup{PipelineID: a.PipelineID, Name: names[a.PipelineID]}
			index[a.PipelineID] = p
		}
		p.Total += a.Count
		switch models.RunStatus(a.Status) {
		case models.RunStatusSuccess:
			p.Success += a.Count
		case models.RunStatusFailed:
			p.Failed += a.Count
		case models.RunStatusRunning:
			p.Running += a.Count
		}
	}
	// Oldest first, so that the newest run of a pipeline is what stays.
	for _, run := range slices.Backward(recent) {
		if p := index[run.PipelineID]; p != nil {
			p.LastStatus, p.LastStartedAt = run.Status, run.StartedAt
		}
	}
	out := make([]dashboardRollup, 0, len(index))
	for _, p := range index {
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b dashboardRollup) int { return cmp.Compare(a.PipelineID, b.PipelineID) })
	return out
}

// mostFailing ranks the pipelines that failed, most failures first and ties
// by pipeline id. It covers the same window as the rollups (#610).
func mostFailing(rollups []dashboardRollup) []dashboardFailures {
	out := make([]dashboardFailures, 0, dashboardTopFailing)
	for _, p := range rollups {
		if p.Failed > 0 {
			out = append(out, dashboardFailures{p.PipelineID, p.Name, p.Failed})
		}
	}
	slices.SortStableFunc(out, func(a, b dashboardFailures) int { return cmp.Compare(b.FailCount, a.FailCount) })
	return out[:min(len(out), dashboardTopFailing)]
}
