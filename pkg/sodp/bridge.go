package sodp

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	// maxLogEntries caps the number of log entries stored per run in state.
	maxLogEntries = 200
	// maxRecentRuns caps the recent_runs list inside dashboard.{org}.
	//
	// Deliberately small. This snapshot exists for liveness — what is
	// happening right now — not for history: completed runs are evicted
	// from state after a short TTL (see StartEviction), so anything read
	// from here is a recent sample, never a complete record. Run history
	// belongs to GET /api/dashboard and the paginated runs endpoints,
	// which read the database. Raising this number buys a slightly longer
	// sample and a longer list for consumers to render, not correctness.
	maxRecentRuns = 12
	// maxTopFailing caps the top_failing list inside dashboard.{org}.
	maxTopFailing = 5
)

// BridgeEvent mirrors models.Event without importing the models package,
// keeping pkg/sodp dependency-free from the rest of the app.
type BridgeEvent struct {
	Type         string
	RunID        string
	PipelineID   string
	PipelineName string
	OrgID        string
	NodeID       string
	Status       string
	RowCount     int
	DurationMs   int64
	Error        string
	Level        string
	Message      string
	Timestamp    time.Time
}

// Bridge converts streaming events from a pipeline engine into SODP state
// mutations. It maintains the following state-key namespace:
//
//	runs.{run_id}                → run-level state (status, pipeline_id, started_at, ...)
//	runs.{run_id}.nodes.{node}   → per-node state
//	runs.{run_id}.logs           → bounded log buffer (append-only via MutateAppend)
//	dashboard.{org}              → aggregated dashboard snapshot the UI watches
//
// The dashboard.{org} key is the per-org snapshot the Dashboard, RunIndicator,
// and similar pages subscribe to. It's recomputed when a run starts or ends, by
// scanning the runs.* state and rolling up the aggregates.
//
// No aggregate depends on a node, so a node event only moves the snapshot's
// updated_at: pages take any change of the key as the sign to fetch what they
// show. A log event does not touch it: they're high-frequency, and the per-run
// detail page watches runs.{run_id}.logs directly.
//
// Bridge forwards events onto the server's state until events is closed.
//
// The returned channel is closed once the last event has been applied, so
// a caller can tell "the bridge has caught up" from "the bridge is still
// working". Ignoring it is fine and is what the server does — it runs for
// the process lifetime.
//
// It exists because there was no way to observe that. Tests fed the
// channel, closed it, slept a fixed 50-100ms and asserted, which held on
// an idle machine and failed under load with results that looked like
// real bugs: 192 of 200 log entries, a dashboard snapshot missing its
// most recent run. Both were the assertion winning the race, not the code
// being wrong (Tnsor-Labs/brokoli#308).
func Bridge(srv *Server, events <-chan BridgeEvent) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range events {
			bridgeEvent(srv, ev)
		}
	}()
	return done
}

// withRunIdentity adds what the event knows about whose run this is. Only
// run.started used to record the organization, so a run whose start this
// replica never saw -- it restarted, or the start went to another one --
// was stored with no organization: invisible to its owner, and readable by
// sessions that accept runs without one.
func withRunIdentity(srv *Server, ev BridgeEvent, fields map[string]any) map[string]any {
	if ev.OrgID != "" {
		fields["org_id"] = ev.OrgID
	}
	if ws := pipelineWorkspace(srv, ev.PipelineID); ws != "" {
		fields["workspace_id"] = ws
	}
	if ev.PipelineID != "" {
		fields["pipeline_id"] = ev.PipelineID
	}
	if ev.PipelineName != "" {
		fields["pipeline_name"] = ev.PipelineName
	}
	return fields
}

func bridgeEvent(srv *Server, ev BridgeEvent) {
	runKey := "runs." + ev.RunID

	switch ev.Type {
	case "run.started":
		srv.Mutate(runKey, withRunIdentity(srv, ev, map[string]any{
			"status":        "running",
			"pipeline_id":   ev.PipelineID,
			"pipeline_name": ev.PipelineName,
			"org_id":        ev.OrgID,
			"started_at":    ev.Timestamp.Format(time.RFC3339),
		}))

	case "run.completed":
		current, _ := srv.State.Get(runKey)
		merged := mergeValues(current, withRunIdentity(srv, ev, map[string]any{
			"status":      "success",
			"finished_at": ev.Timestamp.Format(time.RFC3339),
		}))
		srv.Mutate(runKey, merged)

	case "run.failed":
		current, _ := srv.State.Get(runKey)
		status := ev.Status
		if status == "" {
			status = "failed"
		}
		merged := mergeValues(current, withRunIdentity(srv, ev, map[string]any{
			"status":      status,
			"error":       ev.Error,
			"finished_at": ev.Timestamp.Format(time.RFC3339),
		}))
		srv.Mutate(runKey, merged)

	case "node.started":
		nodeKey := fmt.Sprintf("%s.nodes.%s", runKey, ev.NodeID)
		state := map[string]any{
			"status":     "running",
			"started_at": ev.Timestamp.Format(time.RFC3339),
		}
		if ev.Status == "retrying" {
			state["status"] = "retrying"
			state["retry_info"] = ev.Error
		}
		srv.Mutate(nodeKey, state)

	case "node.completed":
		nodeKey := fmt.Sprintf("%s.nodes.%s", runKey, ev.NodeID)
		current, _ := srv.State.Get(nodeKey)
		merged := mergeValues(current, map[string]any{
			"status":      "completed",
			"row_count":   ev.RowCount,
			"duration_ms": ev.DurationMs,
			"finished_at": ev.Timestamp.Format(time.RFC3339),
		})
		srv.Mutate(nodeKey, merged)

	case "node.failed":
		nodeKey := fmt.Sprintf("%s.nodes.%s", runKey, ev.NodeID)
		current, _ := srv.State.Get(nodeKey)
		merged := mergeValues(current, map[string]any{
			"status":      "failed",
			"error":       ev.Error,
			"finished_at": ev.Timestamp.Format(time.RFC3339),
		})
		srv.Mutate(nodeKey, merged)

	case "log":
		// Log events go straight to the bounded log buffer for that run.
		// They don't affect any dashboard aggregate, so we skip the
		// dashboard recompute below to keep log throughput cheap.
		logKey := runKey + ".logs"
		entry := map[string]any{
			"node_id":   ev.NodeID,
			"level":     ev.Level,
			"message":   ev.Message,
			"timestamp": ev.Timestamp.Format(time.RFC3339),
		}
		srv.MutateAppend(logKey, entry, maxLogEntries)
		return // skip dashboard recompute
	}

	// Update the dashboard snapshot for the org this event belongs to.
	// We pass the latest event timestamp as a hint for the "today" / "24h"
	// windows so the snapshot uses the engine's clock, not wall-clock — this
	// matters in tests that fix the time.
	update := recomputeDashboard
	if strings.HasPrefix(ev.Type, "node.") {
		update = touchDashboard
	}
	update(srv, ev.OrgID, "", ev.Timestamp)
	if ws := pipelineWorkspace(srv, ev.PipelineID); ws != "" {
		update(srv, ev.OrgID, ws, ev.Timestamp)
	}
}

// pipelineWorkspace is the workspace of a pipeline, when the server can
// tell (Server.PipelineWorkspace), or "".
func pipelineWorkspace(srv *Server, pipelineID string) string {
	if srv.PipelineWorkspace == nil || pipelineID == "" {
		return ""
	}
	return srv.PipelineWorkspace(pipelineID)
}

// dashboardKey returns the per-org dashboard state key. The community / single-
// tenant case uses "dashboard.default".
func dashboardKey(orgID string) string {
	if orgID == "" || orgID == "default" {
		return "dashboard.default"
	}
	return "dashboard." + orgID
}

// workspaceDashboardKey is the key of one workspace's snapshot, or of the
// organization's without a workspace.
func workspaceDashboardKey(orgID, workspaceID string) string {
	if workspaceID == "" {
		return dashboardKey(orgID)
	}
	return dashboardKey(orgID) + "." + workspaceID
}

// touchDashboard gives a snapshot a new time, and computes one where there is
// none.
func touchDashboard(srv *Server, orgID, workspaceID string, asOf time.Time) {
	key := workspaceDashboardKey(orgID, workspaceID)
	value, _ := srv.State.Get(key)
	current, ok := value.(map[string]any)
	if !ok {
		recomputeDashboard(srv, orgID, workspaceID, asOf)
		return
	}
	if asOf.IsZero() {
		asOf = time.Now().UTC()
	}
	touched := maps.Clone(current)
	touched["updated_at"] = asOf.Format(time.RFC3339)
	srv.Mutate(key, touched)
}

// recomputeDashboard scans the runs.* namespace and writes a fresh aggregate
// snapshot to dashboard.{org}. This is the source of truth the UI watches.
//
// We compute everything from the current state store rather than maintaining
// running counters because:
//  1. Snapshots are always correct — no drift from missed events.
//  2. Runs start and end far less often than their nodes do, and the state
//     holds at most maxKeys.
//  3. The state store's diff machinery (StateStore.Apply) sends only the
//     changed fields on the wire, so a snapshot rewrite is cheap to broadcast.
//
// IMPORTANT — what these aggregates are, and are not.
//
// Everything below is derived by scanning live SODP state, and that state is
// deliberately transient: StartEviction (wired at 30 minutes in
// api/server.go) drops any completed run once finished_at passes the TTL. So
// the historical-looking fields — runs_today, runs_yesterday, runs_24h_*,
// success_rate_24h, trends — can only ever account for runs that completed
// inside that window, no matter what period their names imply. A seven-day
// trend computed here cannot show seven days.
//
// They are kept because they are cheap, they update instantly, and they are
// genuinely useful as liveness signals and as deltas (RunIndicator watches
// runs_24h_success/failed purely to detect that *something just finished*).
//
// They are not the source of truth for any number a user reads as history.
// That is GET /api/dashboard, which computes the same aggregates from the
// database. Clients should treat a snapshot write as a tripwire to refetch
// that endpoint rather than rendering these counters directly.
//
// See Tnsor-Labs/brokoli#78 and pkg/sodp/dashboard_eviction_test.go, which
// reproduces the decay without waiting for the TTL.
//
// runs_running / running_run_ids are the exception: eviction only removes
// *completed* runs, so live-run state here is accurate and is the reason
// this snapshot exists.
//
// With a workspace it is that workspace's snapshot, published under
// dashboard.{org}.{workspace}; without one, the organization's.
func recomputeDashboard(srv *Server, orgID, workspaceID string, asOf time.Time) {
	if asOf.IsZero() {
		asOf = time.Now().UTC()
	}
	srv.Mutate(workspaceDashboardKey(orgID, workspaceID), dashboardOf(liveRuns(srv, orgID, workspaceID), asOf))
}

// liveRun is a run as the state holds it.
type liveRun struct {
	RunID        string
	PipelineID   string
	PipelineName string
	Status       string
	StartedAt    string
	FinishedAt   string
	Error        string
}

func (r liveRun) succeeded() bool { return r.Status == "success" || r.Status == "completed" }

// day is the date that the run started on, or "".
func (r liveRun) day() string {
	if len(r.StartedAt) < len(time.DateOnly) {
		return ""
	}
	return r.StartedAt[:len(time.DateOnly)]
}

// liveRuns are the runs of an organization, or of one of its workspaces, the
// newest first.
func liveRuns(srv *Server, orgID, workspaceID string) []liveRun {
	var runs []liveRun
	srv.State.eachChild("runs", func(id string, value any) {
		m, ok := value.(map[string]any)
		if !ok {
			return
		}
		// Per-org filter. Runs without an org_id stamp are visible only to
		// the default snapshot (community mode + legacy data).
		runOrg, _ := m["org_id"].(string)
		if dashboardKey(runOrg) != dashboardKey(orgID) {
			return
		}
		if runWS, _ := m["workspace_id"].(string); workspaceID != "" && runWS != workspaceID {
			return
		}
		run := liveRun{RunID: id}
		run.PipelineID, _ = m["pipeline_id"].(string)
		run.PipelineName, _ = m["pipeline_name"].(string)
		run.Status, _ = m["status"].(string)
		run.StartedAt, _ = m["started_at"].(string)
		run.FinishedAt, _ = m["finished_at"].(string)
		run.Error, _ = m["error"].(string)
		runs = append(runs, run)
	})
	slices.SortFunc(runs, func(a, b liveRun) int {
		return cmp.Or(cmp.Compare(b.StartedAt, a.StartedAt), cmp.Compare(a.RunID, b.RunID))
	})
	return runs
}

// dashboardOf rolls runs up into a snapshot. Its parts are maps rather than Go
// structs so the msgpack-encoded keys are exactly the lowercase field names the
// JS UI reads: vmihailenco/msgpack uses the Go field name (capitalized) of a
// struct without `msgpack:` tags.
func dashboardOf(runs []liveRun, asOf time.Time) map[string]any {
	today, yesterday := asOf.Format(time.DateOnly), asOf.AddDate(0, 0, -1).Format(time.DateOnly)
	last24h := asOf.Add(-24 * time.Hour)
	var runsToday, runsYesterday, total, succeeded, failed int
	running := make([]string, 0, 4)
	for _, r := range runs {
		switch r.day() {
		case today:
			runsToday++
		case yesterday:
			runsYesterday++
		}
		if r.Status == "running" {
			running = append(running, r.RunID)
		}
		if t, err := time.Parse(time.RFC3339, r.StartedAt); err != nil || t.Before(last24h) {
			continue
		}
		total++
		if r.succeeded() {
			succeeded++
		} else if r.Status == "failed" {
			failed++
		}
	}
	successRate := 100
	if total > 0 {
		successRate = int(float64(succeeded) / float64(total) * 100)
	}
	return map[string]any{
		"updated_at":       asOf.Format(time.RFC3339),
		"runs_today":       runsToday,
		"runs_yesterday":   runsYesterday,
		"runs_running":     len(running),
		"running_run_ids":  running,
		"runs_24h_total":   total,
		"runs_24h_success": succeeded,
		"runs_24h_failed":  failed,
		"success_rate_24h": successRate,
		"recent_runs":      recentRuns(runs),
		"top_failing":      topFailing(runs),
		"trends":           trends(runs, asOf),
	}
}

// recentRuns is the head of the newest-first list.
func recentRuns(runs []liveRun) []map[string]any {
	recent := make([]map[string]any, 0, maxRecentRuns)
	for _, r := range runs[:min(len(runs), maxRecentRuns)] {
		recent = append(recent, map[string]any{
			"run_id":        r.RunID,
			"pipeline_id":   r.PipelineID,
			"pipeline_name": r.PipelineName,
			"status":        r.Status,
			"started_at":    r.StartedAt,
			"finished_at":   r.FinishedAt,
			"error":         r.Error,
		})
	}
	return recent
}

// topFailing are the pipelines with the most failed runs.
func topFailing(runs []liveRun) []map[string]any {
	type pipeline struct {
		id, name string
		failed   int
	}
	byID := make(map[string]*pipeline)
	for _, r := range runs {
		if r.Status != "failed" || r.PipelineID == "" {
			continue
		}
		p := byID[r.PipelineID]
		if p == nil {
			p = &pipeline{id: r.PipelineID}
			byID[r.PipelineID] = p
		}
		p.failed++
		p.name = cmp.Or(p.name, r.PipelineName) // the one of its newest run
	}
	pipelines := slices.SortedFunc(maps.Values(byID), func(a, b *pipeline) int {
		return cmp.Or(cmp.Compare(b.failed, a.failed), cmp.Compare(a.id, b.id))
	})
	top := make([]map[string]any, 0, maxTopFailing)
	for _, p := range pipelines[:min(len(pipelines), maxTopFailing)] {
		top = append(top, map[string]any{"pipeline_id": p.id, "name": p.name, "fail_count": p.failed})
	}
	return top
}

// trends counts the runs of each of the last seven days, the oldest day first.
func trends(runs []liveRun, asOf time.Time) []map[string]any {
	const days = 7
	type count struct{ success, failed, total int }
	byDay := make(map[string]count, days)
	for _, r := range runs {
		c := byDay[r.day()]
		c.total++
		if r.succeeded() {
			c.success++
		} else if r.Status == "failed" {
			c.failed++
		}
		byDay[r.day()] = c
	}
	out := make([]map[string]any, 0, days)
	for ago := days - 1; ago >= 0; ago-- {
		date := asOf.AddDate(0, 0, -ago).Format(time.DateOnly)
		c := byDay[date]
		out = append(out, map[string]any{"date": date, "success": c.success, "failed": c.failed, "total": c.total})
	}
	return out
}
