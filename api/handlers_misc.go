package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

// dlqListHandler handles GET /pipelines/{id}/dlq — returns dead letter queue entries.
func dlqListHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		includeResolved := r.URL.Query().Get("include_resolved") == "true"
		limit := 50
		if l := r.URL.Query().Get("limit"); l != "" {
			if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 500 {
				limit = n
			}
		}
		entries, err := scopedStore(s, r).PipelineDLQ(chi.URLParam(r, "id"), includeResolved, limit)
		if errors.Is(err, store.ErrNotVisible) {
			AuditAuthzDenial(r, "authz.cross_tenant_denied", "pipeline", chi.URLParam(r, "id"), map[string]any{"reason": "resource_outside_actor_tenant", "path": r.URL.Path, "method": r.Method})
			writeError(w, http.StatusNotFound, "pipeline not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if entries == nil {
			entries = []store.DLQEntry{}
		}
		writeJSON(w, http.StatusOK, entries)
	}
}

// dlqResolveHandler handles POST /pipelines/{id}/dlq/{dlqId}/resolve — marks a DLQ entry as resolved.
//
// The entry must be the pipeline's: a check of the pipeline in the path
// alone let a caller pass their own pipeline and any entry id, including
// another tenant's. The scoped store checks both, and answers not found
// for either, so the answers do not say which ids exist elsewhere.
func dlqResolveHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := scopedStore(s, r).ResolveDLQ(chi.URLParam(r, "id"), chi.URLParam(r, "dlqId"), maxListLimit)
		if errors.Is(err, store.ErrNotVisible) {
			AuditAuthzDenial(r, "authz.cross_tenant_denied", "dlq_entry", chi.URLParam(r, "dlqId"), map[string]any{"reason": "resource_outside_actor_tenant", "path": r.URL.Path, "method": r.Method})
			writeError(w, http.StatusNotFound, "dead-letter entry not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		AuditLog(r, "resolve", "dlq_entry", chi.URLParam(r, "dlqId"), nil, map[string]any{"pipeline_id": chi.URLParam(r, "id")})
		writeJSON(w, http.StatusOK, map[string]string{"status": "resolved"})
	}
}

var webhookLimiter = struct {
	sync.Mutex
	last map[string]time.Time
}{last: make(map[string]time.Time)}

// webhookMinInterval is the shortest gap allowed between two triggers of
// the same pipeline's webhook.
const webhookMinInterval = 10 * time.Second

// claimWebhookSlot reports whether this pipeline may trigger now, and
// records the attempt when it may.
//
// Only ever called for a caller that has already proved it holds the
// pipeline's webhook token. That ordering is the point. The check used
// to run first, on the raw {id} from the URL and before any of the
// checks below it, which meant an unauthenticated caller could hold a
// real pipeline's slot indefinitely by sending one request every ten
// seconds: the legitimate sender then received 429 forever while the
// attacker's own 401s cost it nothing. It also meant the map took an
// entry for any {id} anyone sent, including ids matching no pipeline,
// and nothing ever removed one.
//
// Expired entries are dropped on each successful claim. That sweep is
// O(entries), but it runs at most once per pipeline per interval and
// the map now holds only real, authenticated pipelines, so it stays
// proportional to recently active webhooks rather than to total
// requests ever received.
func claimWebhookSlot(pipelineID string, now time.Time) bool {
	webhookLimiter.Lock()
	defer webhookLimiter.Unlock()

	if last, ok := webhookLimiter.last[pipelineID]; ok && now.Sub(last) < webhookMinInterval {
		return false
	}
	for id, at := range webhookLimiter.last {
		if now.Sub(at) >= webhookMinInterval {
			delete(webhookLimiter.last, id)
		}
	}
	webhookLimiter.last[pipelineID] = now
	return true
}

// webhookTriggerHandler handles POST /pipelines/{id}/webhook — triggers a pipeline run via webhook token.
func webhookTriggerHandler(s store.Store, e *engine.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")

		token := r.URL.Query().Get("token")
		if token == "" {
			token = r.Header.Get("X-Webhook-Token")
		}
		p, err := s.GetPipeline(id)
		if err != nil {
			// Same 404 body as the other pre-auth failures so callers cannot
			// tell missing pipelines apart from unconfigured or bad-token ones.
			log.Printf("webhook %q: pipeline not found", id)
			DenyOrgAccess(w, r)
			return
		}
		if p.WebhookToken == "" {
			log.Printf("webhook %q: webhook not configured", id)
			DenyOrgAccess(w, r)
			return
		}
		if !engine.ValidateWebhookToken(token, p.WebhookToken) {
			log.Printf("webhook %q: invalid webhook token", id)
			DenyOrgAccess(w, r)
			return
		}

		// Rate limit: max 1 webhook trigger per pipeline per 10 seconds.
		// Claimed only now that the caller has proved it may trigger this
		// pipeline at all (#534).
		if !claimWebhookSlot(p.ID, time.Now()) {
			writeError(w, http.StatusTooManyRequests, "webhook rate limit exceeded, try again in 10 seconds")
			return
		}

		// Bound the body before any decode. Webhook tokens are pasted into
		// third-party systems by design, so size the allocation even after
		// auth (Tnsor-Labs/brokoli#59 review).
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)

		// Optional JSON body {"parameters": {...}} — typed run params
		// validated against the pipeline's declarations. Only decode when
		// Content-Type is application/json so form/plain callers keep the
		// pre-#59 behaviour of an ignored body.
		var typedParams map[string]any
		ct := r.Header.Get("Content-Type")
		if strings.HasPrefix(ct, "application/json") {
			var body struct {
				Parameters map[string]any `json:"parameters"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
				if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
					writeError(w, http.StatusRequestEntityTooLarge, "request body too large (max 64 KiB)")
					return
				}
				writeError(w, http.StatusBadRequest, "invalid request body: expected JSON object with optional parameters")
				return
			}
			typedParams = body.Parameters
		}

		// The caller is another system, which gives up long before a run
		// ends, and is not owed why it failed.
		// #241: a webhook is nobody in particular, but it is not the
		// scheduler and it is not a person, and saying so is the point.
		runID, err := e.RunPipelineAsyncOpts(p.ID, engine.RunOptions{
			TypedParams: typedParams,
			TriggeredBy: &models.RunAttribution{Kind: models.RunTriggerKindWebhook},
		})
		if err != nil {
			writeStartError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"run_id": runID, "status": models.RunStatusPending})
	}
}

// pipelineDepsHandler handles GET /pipelines/{id}/deps — returns dependency status for a pipeline.
func pipelineDepsHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		p, ok := pipelineToRead(w, r, s, id)
		if !ok {
			return
		}
		satisfied, statuses, reason := engine.CheckDependencies(s, p, time.Now().UTC())
		// An upstream in a workspace the caller does not belong to keeps
		// its id and whether it is satisfied, which is what explains a
		// blocked run; its name, status and timing are not the caller's to
		// read (ADR-049). The summary reason names upstreams, so it is
		// rebuilt from what may be shown.
		scoped := scopedStore(s, r)
		hidden := map[string]bool{}
		for _, st := range statuses {
			if !st.Missing && !scoped.Visible("pipelines", st.Rule.PipelineID) {
				hidden[st.Rule.PipelineID] = true
			}
		}
		if len(hidden) > 0 && !satisfied {
			var blockers []string
			for _, st := range statuses {
				if st.Satisfied || st.Rule.Mode != models.DepModeGate {
					continue
				}
				switch {
				case hidden[st.Rule.PipelineID]:
					blockers = append(blockers, st.Rule.PipelineID+": not satisfied (in another workspace)")
				case st.UpstreamName != "":
					blockers = append(blockers, st.UpstreamName+": "+st.Reason)
				default:
					blockers = append(blockers, st.Rule.PipelineID+": "+st.Reason)
				}
			}
			reason = "dependencies not satisfied: " + strings.Join(blockers, "; ")
		}
		enriched := make([]map[string]any, 0, len(statuses))
		for _, st := range statuses {
			if hidden[st.Rule.PipelineID] {
				enriched = append(enriched, map[string]any{
					"pipeline_id": st.Rule.PipelineID,
					"state":       st.Rule.State,
					"mode":        st.Rule.Mode,
					"satisfied":   st.Satisfied,
					"reason":      "in a workspace you are not a member of",
					"missing":     false,
				})
				continue
			}
			entry := map[string]any{
				"pipeline_id": st.Rule.PipelineID,
				"state":       st.Rule.State,
				"mode":        st.Rule.Mode,
				"satisfied":   st.Satisfied,
				"reason":      st.Reason,
				"missing":     st.Missing,
			}
			if st.UpstreamName != "" {
				entry["name"] = st.UpstreamName
			}
			if st.LastStatus != "" {
				entry["last_status"] = st.LastStatus
			}
			if st.LastRunAt != nil {
				entry["last_run_at"] = st.LastRunAt.Format(time.RFC3339)
			}
			enriched = append(enriched, entry)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"satisfied": satisfied,
			"reason":    reason,
			"deps":      enriched,
		})
	}
}

// pipelineDependentsHandler handles GET /pipelines/{id}/dependents — lists pipelines that depend on this one.
// Scoped to the caller's org via the lightweight adjacency query (no nodes/edges blob load).
func pipelineDependentsHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		p, ok := pipelineToRead(w, r, s, id)
		if !ok {
			return
		}
		deps, err := dependentsOf(s, r, p)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// A dependent in a workspace the caller does not belong to is not
		// named to them (ADR-049).
		out := make([]map[string]any, 0, len(deps.visible))
		for _, d := range deps.visible {
			out = append(out, map[string]any{"id": d.ID, "name": d.Name})
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// maxGraphNodes caps the dependency-graph payload so a single slow client can't force the
// server to serialize tens of thousands of pipelines into one JSON response.
const maxGraphNodes = 2000

// pipelineDependencyGraphHandler handles GET /pipelines/dependency-graph — returns the
// caller's org dep graph, capped at maxGraphNodes to bound response size.
func pipelineDependencyGraphHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID := GetOrgIDFromRequest(r)
		// An empty org means "no filter" to the store, so this returned
		// every pipeline in the deployment -- names, ids and the
		// dependency structure of every tenant -- to a caller whose org
		// could not be resolved. listOutlinesForRequest already gets
		// this right a few hundred lines away: in multi-tenant mode, a
		// user without an org sees nothing rather than everything.
		if orgID == "" && OrgResolverFunc != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"nodes": []map[string]any{},
				"edges": []map[string]any{},
			})
			return
		}
		summaries, err := s.ListPipelineDepsByOrg(orgID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// The current workspace's pipelines (ADR-049). The dependency read
		// is the organization's, so every workspace's graph showed every
		// pipeline in the organization by name. Only where workspaces are
		// kept apart; without a workspace registry there is one.
		if RequestScope(r).ByWorkspace() {
			listed, err := listPipelinesForRequest(s, r)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			inWorkspace := make(map[string]bool, len(listed))
			for _, p := range listed {
				inWorkspace[p.ID] = true
			}
			kept := summaries[:0]
			for _, sum := range summaries {
				if inWorkspace[sum.ID] {
					kept = append(kept, sum)
				}
			}
			summaries = kept
		}
		truncated := false
		if len(summaries) > maxGraphNodes {
			summaries = summaries[:maxGraphNodes]
			truncated = true
		}
		nodes := make([]map[string]any, 0, len(summaries))
		edges := make([]map[string]any, 0)
		inGraph := make(map[string]bool, len(summaries))
		for _, sum := range summaries {
			inGraph[sum.ID] = true
			nodes = append(nodes, map[string]any{
				"id":   sum.ID,
				"name": sum.Name,
			})
		}
		for _, sum := range summaries {
			for _, rule := range sum.EffectiveDependencies() {
				// Only draw edges to nodes that are in the graph — drops dangling references
				// so the client never has to handle edges pointing at nothing.
				if !inGraph[rule.PipelineID] {
					continue
				}
				edges = append(edges, map[string]any{
					"from":  rule.PipelineID,
					"to":    sum.ID,
					"state": rule.State,
					"mode":  rule.Mode,
				})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"nodes":     nodes,
			"edges":     edges,
			"truncated": truncated,
		})
	}
}

// defaultCalendarDays is the window when the caller does not ask for one.
const defaultCalendarDays = 90

// daysOf is the days parameter of a request, or fallback without one. A value
// that is no number in the range is answered with 400 and false: a client that
// got the default for it would not know which window it shows.
func daysOf(w http.ResponseWriter, r *http.Request, fallback int) (int, bool) {
	given := r.URL.Query().Get("days")
	if given == "" {
		return fallback, true
	}
	n, err := strconv.Atoi(strings.TrimSpace(given))
	if err != nil || n < store.MinCalendarDays || n > store.MaxCalendarDays {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("days must be a whole number between %d and %d", store.MinCalendarDays, store.MaxCalendarDays))
		return 0, false
	}
	return n, true
}

// calendarHandler handles GET /runs/calendar — returns run calendar data.
//
// Days are UTC calendar days. That is a deliberate choice rather than an
// accident of the SQL: it is stable for every viewer of a shared install,
// whereas the dashboard's local-day buckets follow the server's zone. A
// client rendering a grid must key it in UTC to line up (#611).
func calendarHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		days, ok := daysOf(w, r, defaultCalendarDays)
		if !ok {
			return
		}

		// The current workspace's runs where workspaces are kept apart
		// (ADR-049); by organization otherwise, as before.
		var cal []store.CalendarDay
		var err error
		if scope := RequestScope(r); scope.ByWorkspace() {
			cal, err = s.GetRunCalendarIn(scope, days)
		} else {
			cal, err = s.GetRunCalendarByOrg(days, GetOrgIDFromRequest(r))
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		// Fill every day in the window. The query returns only days that
		// have runs, so a quiet period was absent rather than zero and the
		// response carried no indication of the range it covered. A client
		// had to synthesise the missing days from the request it sent, and
		// could not check the two agreed.
		counts := make(map[string]store.CalendarDay, len(cal))
		for _, d := range cal {
			counts[d.Date] = d
		}
		filled := make([]store.CalendarDay, 0, days)
		for _, date := range store.CalendarWindowDates(days) {
			if d, ok := counts[date]; ok {
				filled = append(filled, d)
				continue
			}
			filled = append(filled, store.CalendarDay{Date: date})
		}
		writeJSON(w, http.StatusOK, filled)
	}
}

// listPipelinesForRequest returns the pipelines of the request's workspace
// with their nodes. A handler that does not read the nodes wants
// listOutlinesForRequest.
func listPipelinesForRequest(s store.Store, r *http.Request) ([]models.Pipeline, error) {
	if seesNoPipelines(r) {
		return []models.Pipeline{}, nil
	}
	return scopedStore(s, r).ListPipelines()
}

// listOutlinesForRequest is listPipelinesForRequest without the nodes and
// edges of each pipeline, which are most of what there is to read.
func listOutlinesForRequest(s store.Store, r *http.Request) ([]store.PipelineOutline, error) {
	if seesNoPipelines(r) {
		return []store.PipelineOutline{}, nil
	}
	return scopedStore(s, r).PipelineOutlines()
}

// pipelineNamesForRequest is the names of the same pipelines, by their id.
func pipelineNamesForRequest(s store.Store, r *http.Request) (map[string]string, error) {
	if seesNoPipelines(r) {
		return map[string]string{}, nil
	}
	return scopedStore(s, r).PipelineNames()
}

// seesNoPipelines reports a person who is in no organization of a server
// that has them.
func seesNoPipelines(r *http.Request) bool {
	return GetOrgIDFromRequest(r) == "" && OrgResolverFunc != nil
}

// requestRunScope is which runs a request may see, for database
// aggregates. Runs carry org_id; in community mode there is no org, and the
// workspace reaches them through the pipeline. This mirrors
// listPipelinesForRequest, which decides the pipeline list the counts sit
// next to. Where workspaces are kept apart, the counts are the current
// workspace's (ADR-049).
func requestRunScope(r *http.Request) store.RunScope {
	orgID := GetOrgIDFromRequest(r)
	scope := store.RunScope{OrgID: orgID}
	if orgID == "" && OrgResolverFunc == nil {
		scope.WorkspaceID = GetWorkspaceID(r)
	}
	if rs := RequestScope(r); rs.ByWorkspace() {
		scope.WorkspaceID = rs.Workspace
	}
	return scope
}

// pipelineSummaryRecentRuns is how many of a pipeline's newest runs the
// summary reads, for its last run and its run history. The counts do not
// come from these: they are database aggregates over every run.
const pipelineSummaryRecentRuns = 5

// pipelineWithRuns is a pipeline of the summary, with its last run, its newest
// run statuses and its run counts.
type pipelineWithRuns struct {
	PipelineSummary
	LastRunStatus string   `json:"last_run_status"`
	LastRunAt     string   `json:"last_run_at,omitempty"`
	LastRunError  string   `json:"last_run_error,omitempty"`
	RunsTotal     int      `json:"runs_total"`
	RunsSuccess   int      `json:"runs_success"`
	RunsFailed    int      `json:"runs_failed"`
	RunsRunning   int      `json:"runs_running"`
	RunHistory    []string `json:"run_history"`
}

// pipelineSummaryItem is a pipeline on a page of the summary.
type pipelineSummaryItem struct {
	pipelineWithRuns
	LastDay runCounts  `json:"last_day"`
	NextRun *time.Time `json:"next_run,omitempty"`
}

type runCounts struct {
	Total   int `json:"total"`
	Success int `json:"success"`
	Failed  int `json:"failed"`
	Running int `json:"running"`
}

// pipelineSummaryPage is one page of the summary. What is not in PageResult is
// over all pipelines of the workspace, so that a list can offer its filters.
type pipelineSummaryPage struct {
	store.PageResult
	Health  map[string]int `json:"health"`
	Enabled int            `json:"enabled"`
	Drafts  int            `json:"drafts"`
	Tags    []string       `json:"tags"`
}

// pipelineSummaryHandler handles GET /pipelines/summary: every pipeline the
// request can see, or with ?page=1 one page of them.
//
// A failed read answers 500. Answering 200 with an empty list, or with a
// pipeline that looks as if it never ran, presented an outage as a quiet
// workspace (#591). The counts are over every run that started, from the
// database; they were counted here over each pipeline's newest 200 runs,
// so a busy pipeline was undercounted (#624). With ?days=30 they are over the
// runs of that time, which takes as long however old the history is.
func pipelineSummaryHandler(s store.Store, sched *engine.Scheduler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		days, ok := daysOf(w, r, 0)
		if !ok {
			return
		}
		var since time.Time
		if days > 0 {
			since = time.Now().UTC().AddDate(0, 0, -days)
		}
		asked := r.URL.Query()
		if !asked.Has("page") {
			pipelines, err := listOutlinesForRequest(s, r)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "pipelines unavailable")
				return
			}
			if results, ok := withRuns(w, s, pipelines, since, requestRunScope(r)); ok {
				writeJSON(w, http.StatusOK, results)
			}
			return
		}

		query := store.PipelineQuery{
			IDs:    asked["id"],
			Search: asked.Get("q"), Tag: asked.Get("tag"), Health: asked.Get("health"), LastRun: asked.Get("last_run"),
			Sort: asked.Get("sort"), PageParams: ParsePageParams(r),
		}
		if err := query.Check(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		page := store.PipelinePage{Health: map[string]int{}, Tags: []string{}}
		if !seesNoPipelines(r) {
			var err error
			if page, err = scopedStore(s, r).PipelinePage(query); err != nil {
				writeError(w, http.StatusInternalServerError, "pipelines unavailable")
				return
			}
		}
		scope := requestRunScope(r)
		for _, p := range page.Items {
			scope.PipelineIDs = append(scope.PipelineIDs, p.ID)
		}
		results, ok := withRuns(w, s, page.Items, since, scope)
		if !ok {
			return
		}
		items, place := make([]pipelineSummaryItem, len(results)), make(map[string]int, len(results))
		for i, p := range results {
			items[i].pipelineWithRuns, place[p.ID] = p, i
		}
		if len(items) > 0 {
			day, err := s.AggregateRunsByPipelineStatus(time.Now().UTC().Add(-dashboardWindow), scope)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "run counts unavailable")
				return
			}
			for id, counts := range countRuns(day) {
				if i, ok := place[id]; ok {
					items[i].LastDay = counts
				}
			}
		}
		if sched != nil && len(items) > 0 {
			for _, next := range sched.Upcoming(0, func(id string) bool { _, ok := place[id]; return ok }) {
				if !next.NextRun.IsZero() {
					items[place[next.PipelineID]].NextRun = &next.NextRun
				}
			}
		}
		writeJSON(w, http.StatusOK, pipelineSummaryPage{
			store.NewPageResult(items, page.Total, query.PageParams), page.Health, page.Enabled, page.Drafts, page.Tags,
		})
	}
}

func countRuns(rows []store.RunAggregate) map[string]runCounts {
	counts := map[string]runCounts{}
	for _, row := range rows {
		c := counts[row.PipelineID]
		c.Total += row.Count
		switch row.Status {
		case "completed", "success":
			c.Success += row.Count
		case "failed":
			c.Failed += row.Count
		case "running":
			c.Running += row.Count
		}
		counts[row.PipelineID] = c
	}
	return counts
}

// withRuns adds to each pipeline what the summary says about its runs. It
// answers the request itself when they cannot be read.
func withRuns(w http.ResponseWriter, s store.Store, pipelines []store.PipelineOutline, since time.Time, scope store.RunScope) ([]pipelineWithRuns, bool) {
	results := make([]pipelineWithRuns, len(pipelines))
	if len(pipelines) == 0 {
		return results, true
	}
	rows, err := s.AggregateRunsByPipelineStatus(since, scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "run counts unavailable")
		return nil, false
	}
	counts, ids := countRuns(rows), make([]string, len(pipelines))
	for i, p := range pipelines {
		c := counts[p.ID]
		ids[i] = p.ID
		results[i] = pipelineWithRuns{
			PipelineSummary: toPipelineSummary(p),
			RunsTotal:       c.Total, RunsSuccess: c.Success, RunsFailed: c.Failed, RunsRunning: c.Running,
		}
	}
	recent, err := s.ListRecentRunsByPipelineIDs(ids, pipelineSummaryRecentRuns)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "runs unavailable")
		return nil, false
	}
	for i := range results {
		p, runs := &results[i], recent[ids[i]]
		for _, run := range runs {
			status := string(run.Status)
			if status == "completed" || status == "success" {
				status = "succeeded"
			}
			p.RunHistory = append(p.RunHistory, status)
		}
		if len(runs) == 0 {
			continue
		}
		newest := &runs[0]
		p.LastRunStatus = string(newest.Status)
		if newest.StartedAt != nil {
			p.LastRunAt = newest.StartedAt.Format("2006-01-02T15:04:05Z07:00")
		}
		newest.PopulateError()
		p.LastRunError = newest.Error
	}
	return results, true
}

// searchHandler handles GET /search — searches across pipelines, connections, and variables.
func searchHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := strings.ToLower(r.URL.Query().Get("q"))
		limit := 30
		if l := r.URL.Query().Get("limit"); l != "" {
			if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 100 {
				limit = n
			}
		}

		type SearchResult struct {
			Type        string `json:"type"`
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description,omitempty"`
			Meta        string `json:"meta,omitempty"`
		}

		var results []SearchResult

		// Search pipelines
		if pipes, err := listOutlinesForRequest(s, r); err == nil {
			for _, p := range pipes {
				if strings.Contains(strings.ToLower(p.Name), q) || strings.Contains(strings.ToLower(p.Description), q) {
					results = append(results, SearchResult{Type: "pipeline", ID: p.ID, Name: p.Name, Description: p.Description, Meta: p.Schedule})
				}
				if len(results) >= limit {
					break
				}
			}
		}

		// Search connections
		if len(results) < limit {
			if conns, err := scopedStore(s, r).Connections(); err == nil {
				for _, c := range conns {
					if strings.Contains(strings.ToLower(c.ConnID), q) || strings.Contains(strings.ToLower(c.Description), q) || strings.Contains(strings.ToLower(string(c.Type)), q) {
						results = append(results, SearchResult{Type: "connection", ID: c.ID, Name: c.ConnID, Description: c.Description, Meta: string(c.Type)})
					}
					if len(results) >= limit {
						break
					}
				}
			}
		}

		// Search variables
		if len(results) < limit {
			if vars, err := scopedStore(s, r).Variables(); err == nil {
				for _, v := range vars {
					if strings.Contains(strings.ToLower(v.Key), q) || strings.Contains(strings.ToLower(v.Description), q) {
						results = append(results, SearchResult{Type: "variable", ID: v.Key, Name: v.Key, Description: v.Description, Meta: string(v.Type)})
					}
					if len(results) >= limit {
						break
					}
				}
			}
		}

		if results == nil {
			results = []SearchResult{}
		}
		writeJSON(w, http.StatusOK, results)
	}
}

// NotificationSettingsHandler groups handlers for notification settings CRUD.
type NotificationSettingsHandler struct {
	store store.Store
	ext   *extensions.Registry
}

// NewNotificationSettingsHandler creates a new NotificationSettingsHandler.
func NewNotificationSettingsHandler(s store.Store, ext *extensions.Registry) *NotificationSettingsHandler {
	return &NotificationSettingsHandler{store: s, ext: ext}
}

// Get handles GET /settings/notifications.
func (h *NotificationSettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	webhook, _ := h.store.GetSetting("slack_webhook")
	channel, _ := h.store.GetSetting("slack_channel")
	username, _ := h.store.GetSetting("slack_username")
	// Mask webhook URL for security — only show last 8 chars
	maskedWebhook := ""
	if webhook != "" {
		if len(webhook) > 12 {
			maskedWebhook = "****" + webhook[len(webhook)-8:]
		} else {
			maskedWebhook = "****"
		}
	}
	// Teams
	teamsWH, _ := h.store.GetSetting("teams_webhook")
	maskedTeams := ""
	if teamsWH != "" {
		if len(teamsWH) > 12 {
			maskedTeams = "****" + teamsWH[len(teamsWH)-8:]
		} else {
			maskedTeams = "****"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"webhook_configured":   webhook != "",
		"webhook_masked":       maskedWebhook,
		"channel":              channel,
		"username":             username,
		"teams_configured":     teamsWH != "",
		"teams_webhook_masked": maskedTeams,
	})
}

// Update handles PUT /settings/notifications.
func (h *NotificationSettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Webhook      string `json:"webhook"`
		Channel      string `json:"channel"`
		Username     string `json:"username"`
		TeamsWebhook string `json:"teams_webhook"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.Webhook != "" {
		h.store.SetSetting("slack_webhook", req.Webhook)
	}
	h.store.SetSetting("slack_channel", req.Channel)
	h.store.SetSetting("slack_username", req.Username)
	if req.TeamsWebhook != "" {
		h.store.SetSetting("teams_webhook", req.TeamsWebhook)
	}

	// Reconfigure the notifier if extensions support it
	if h.ext != nil && h.ext.Notifier != nil {
		// The notifier reads from env, but we also support DB-stored config
		// For now just log it — the notifier will pick up env vars on next restart
	}

	// The addresses are credentials: whoever has one can post.
	AuditLog(r, "update", "notification_settings", "", nil, map[string]any{
		"channel": req.Channel, "webhook_changed": req.Webhook != "", "teams_webhook_changed": req.TeamsWebhook != "",
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

// Test handles POST /settings/notifications/test.
func (h *NotificationSettingsHandler) Test(w http.ResponseWriter, r *http.Request) {
	webhook, _ := h.store.GetSetting("slack_webhook")
	if webhook == "" {
		writeError(w, http.StatusBadRequest, "no webhook URL configured")
		return
	}
	channel, _ := h.store.GetSetting("slack_channel")
	username, _ := h.store.GetSetting("slack_username")
	if username == "" {
		username = "Brokoli"
	}

	// Send test message
	payload := map[string]any{
		"username": username,
		"attachments": []map[string]any{{
			"color":  "#0d9488",
			"title":  "Brokoli Test Notification",
			"text":   "If you see this, Slack alerts are working correctly.",
			"footer": "Brokoli Orchestrator",
		}},
	}
	if channel != "" {
		payload["channel"] = channel
	}
	data, _ := json.Marshal(payload)
	client := netguard.Outbound().Client(10 * time.Second)
	resp, err := client.Post(webhook, "application/json", strings.NewReader(string(data)))
	if err != nil {
		writeError(w, http.StatusBadGateway, "webhook request failed: "+err.Error())
		return
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Slack returned HTTP %d", resp.StatusCode))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

// Delete handles DELETE /settings/notifications.
func (h *NotificationSettingsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	h.store.SetSetting("slack_webhook", "")
	h.store.SetSetting("slack_channel", "")
	h.store.SetSetting("slack_username", "")
	h.store.SetSetting("teams_webhook", "")
	AuditLog(r, "delete", "notification_settings", "", nil, nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// recentBuilds is how many of the last runs of a dbt step the lineage graph looks
// through for what the step builds. More than one, because a run may stop or
// fail before it reaches every model.
const recentBuilds = 20

// addRecentBuilds gives the dbt steps their last records.
func addRecentBuilds(s store.Store, pipelines []models.Pipeline, profiles map[string]engine.LineageProfile) {
	records, ok := s.(interface {
		GetRecentNodeProvenance(pipelineID string, nodeIDs []string, limit int) ([]models.NodeProvenance, error)
	})
	if !ok {
		return
	}
	for _, p := range pipelines {
		var steps []string
		for _, n := range p.Nodes {
			if n.Type == models.NodeTypeDBT {
				steps = append(steps, n.ID)
			}
		}
		if len(steps) == 0 {
			continue
		}
		recent, err := records.GetRecentNodeProvenance(p.ID, steps, recentBuilds)
		if err != nil {
			log.Printf("lineage: read what the dbt steps of pipeline %s built: %v", p.ID, err)
			continue
		}
		for _, record := range recent {
			key := engine.ProfileKey(p.ID, record.NodeID)
			profile := profiles[key]
			profile.Recent = append(profile.Recent, record)
			profiles[key] = profile
		}
	}
}

// lineageHandler handles GET /lineage — returns pipeline lineage graph.
func lineageHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pipelines, err := listPipelinesForRequest(s, r)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		profiles := make(map[string]engine.LineageProfile)
		if profileStore, ok := s.(store.NodeProfileStore); ok {
			pipelineIDs := make([]string, len(pipelines))
			for i, pipeline := range pipelines {
				pipelineIDs[i] = pipeline.ID
			}
			// One batched query for every pipeline's nodes, not one query
			// per node — see GetLatestNodeProfilesForPipelines.
			records, recordsErr := profileStore.GetLatestNodeProfilesForPipelines(pipelineIDs)
			if recordsErr == nil {
				for key, record := range records {
					var profile engine.DataProfile
					if json.Unmarshal([]byte(record.ProfileJSON), &profile) != nil || len(profile.Columns) == 0 {
						continue
					}
					var schema engine.SchemaSnapshot
					_ = json.Unmarshal([]byte(record.SchemaJSON), &schema)
					profiles[key] = engine.LineageProfile{
						Profile:    &profile,
						Schema:     &schema,
						RunID:      record.RunID,
						ObservedAt: &record.ObservedAt,
					}
				}
			}
		}
		// ADR-039: an edge can be attested only against the execution record
		// of the run its profile came from. One batch read covers every run
		// the profiles came from. A store that keeps no provenance attests
		// nothing, and every edge stays declared -- the honest default.
		if provStore, ok := s.(interface {
			GetNodeProvenanceForRuns([]string) (map[string][]models.NodeProvenance, error)
		}); ok && len(profiles) > 0 {
			seenRun := map[string]bool{}
			var runIDs []string
			for _, prof := range profiles {
				if prof.RunID != "" && !seenRun[prof.RunID] {
					seenRun[prof.RunID] = true
					runIDs = append(runIDs, prof.RunID)
				}
			}
			if byRun, err := provStore.GetNodeProvenanceForRuns(runIDs); err == nil {
				// Keys are rebuilt from the pipelines rather than parsed back
				// out of the map, so an id containing the separator cannot
				// attach one node's record to another.
				for _, p := range pipelines {
					for _, n := range p.Nodes {
						key := engine.ProfileKey(p.ID, n.ID)
						prof, ok := profiles[key]
						if !ok {
							continue
						}
						for i := range byRun[prof.RunID] {
							if byRun[prof.RunID][i].NodeID == n.ID {
								rec := byRun[prof.RunID][i]
								prof.Provenance = &rec
								profiles[key] = prof
								break
							}
						}
					}
				}
			}
		}
		addRecentBuilds(s, pipelines, profiles)
		graph := engine.BuildLineageGraphWithProfiles(pipelines, profiles)
		writeJSON(w, http.StatusOK, graph)
	}
}

// schedulerStatusHandler handles GET /scheduler/status: the schedules of
// the pipelines this request lists. The scheduler holds every pipeline on
// the server, and the list was returned whole, so any signed-in person saw
// every organization's schedules (ADR-049). The next to fire is the first, and
// with ?limit=6 there are the next six.
func schedulerStatusHandler(sched *engine.Scheduler, s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sched == nil {
			writeJSON(w, http.StatusOK, []engine.ScheduleInfo{})
			return
		}
		names, err := pipelineNamesForRequest(s, r)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not list pipelines")
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		writeJSON(w, http.StatusOK, sched.Upcoming(limit, func(id string) bool { _, ok := names[id]; return ok }))
	}
}

// connectionUsedByHandler handles GET /connections/{connId}/used-by.
func connectionUsedByHandler(s store.Store) http.HandlerFunc {
	return usedByHandler(s, "connId", engine.NodeUsesConnection)
}

// variableUsedByHandler handles GET /variables/{key}/used-by.
func variableUsedByHandler(s store.Store) http.HandlerFunc {
	return usedByHandler(s, "key", engine.NodeUsesVariable)
}

// usedByHandler lists the nodes, of the pipelines the caller sees, that use
// what the URL parameter names.
func usedByHandler(s store.Store, param string, uses func(models.Node, string) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// An empty list says it is safe to delete, so a failure must not look
		// like one.
		pipelines, err := listPipelinesForRequest(s, r)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		name := chi.URLParam(r, param)
		usedBy := []map[string]string{}
		for _, p := range pipelines {
			for _, n := range p.Nodes {
				if uses(n, name) {
					usedBy = append(usedBy, map[string]string{"pipeline_id": p.ID, "pipeline_name": p.Name, "node_id": n.ID, "node_name": n.Name})
				}
			}
		}
		writeJSON(w, http.StatusOK, usedBy)
	}
}
