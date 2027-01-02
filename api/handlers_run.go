package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

// sanitizeRunError removes potentially sensitive information from run error messages.
func sanitizeRunError(err string) string {
	if err == "" {
		return ""
	}
	// Remove connection strings (postgres://user:pass@host, mysql://...)
	re := regexp.MustCompile(`(postgres|mysql|sqlite|mongodb|redis)://[^\s]+`)
	err = re.ReplaceAllString(err, "$1://****")
	// Remove file paths outside /data and /tmp
	pathRe := regexp.MustCompile(`/(?:home|etc|usr|var|root)/[^\s:]+`)
	err = pathRe.ReplaceAllString(err, "/****/")
	return err
}

type RunHandler struct {
	store  store.Store
	engine *engine.Engine
}

func NewRunHandler(s store.Store, e *engine.Engine) *RunHandler {
	return &RunHandler{store: s, engine: e}
}

// validateRunAccess checks that the caller may reach a run: its pipeline's
// organization, and a workspace the caller belongs to (ADR-049).
func (h *RunHandler) validateRunAccess(r *http.Request, runID string) bool {
	return scopedStore(h.store, r).Visible("runs", runID)
}

// mayChangeRun checks that the caller may cancel or resume a run: its
// pipeline in the current workspace, whose permissions the request
// carries (ADR-049). Reading a run is open in any workspace the caller
// belongs to; changing one is not, or a viewer there who runs pipelines
// here could stop them.
func (h *RunHandler) mayChangeRun(r *http.Request, runID string) bool {
	return scopedStore(h.store, r).ActsOn("runs", runID)
}

func (h *RunHandler) TriggerRun(w http.ResponseWriter, r *http.Request) {
	// Runs only in the current workspace, whose permissions the request
	// carries (ADR-049).
	pipeline, ok := pipelineToChangeNamed(w, r, h.store, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	pipelineID := pipeline.ID

	// Parse optional params from request body. Params is the legacy untyped
	// override map; Parameters is the typed run-parameter payload validated
	// against the pipeline's declarations (ADR-032 section 3).
	var req struct {
		Params     map[string]string `json:"params"`
		Parameters map[string]any    `json:"parameters"`
	}
	// No body is a run without parameters. One that cannot be read is refused:
	// the pipeline would run with its defaults, not with what was asked for.
	if err := decodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "request body could not be read as JSON: "+err.Error())
		return
	}

	// Async: return immediately with run ID. Pipeline executes in background.
	// This prevents client timeouts from creating duplicate runs.
	runID, err := h.engine.RunPipelineAsyncOpts(pipelineID, engine.RunOptions{
		Params:      req.Params,
		TypedParams: req.Parameters,
		// #241. Who asked, taken from the token rather than the body.
		TriggeredBy: runAttributionFromRequest(r),
	})
	if err != nil {
		writeStartError(w, err)
		return
	}
	AuditLog(r, "run", "pipeline", pipelineID, nil, map[string]any{"run_id": runID})
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id":          runID,
		"pipeline_id": pipelineID,
		"status":      "pending",
	})
}

// writeStartError answers for a run that could not be started. What the
// caller or the pipeline can put right is not a server fault, which is what
// a 500 would look like to anything watching error rates: a draft, a missing
// parameter, or a stored pipeline the validator now refuses.
func writeStartError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, engine.ErrPipelineIsDraft) {
		status = http.StatusConflict
	} else if _, invalid := errors.AsType[*engine.ValidationError](err); invalid || errors.Is(err, engine.ErrParameterResolution) {
		status = http.StatusBadRequest
	}
	writeError(w, status, err.Error())
}

// defaultRunPageSize is what a caller gets when it asks for a listing
// without saying how much it wants. It matches the cap this endpoint used
// to hard-code, so an existing unparameterised caller sees no change.
const defaultRunPageSize = 50

// maxRunPageSize bounds what a caller can ask for in one request, so a
// pipeline with a very long history cannot be turned into an unbounded
// response by a single query parameter.
const maxRunPageSize = 500

// runPageSize reads ?limit=, falling back to the default and clamping to
// the maximum.
func runPageSize(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return defaultRunPageSize
	}
	if n > maxRunPageSize {
		return maxRunPageSize
	}
	return n
}

// ListByPipeline returns a page of a pipeline's run history.
//
// Three response shapes, chosen by query parameter:
//
//	(none)            a plain array, the newest defaultRunPageSize runs
//	?after= / ?limit= store.CursorResult — keyset, walks the whole history
//	?page=            the offset-paginated envelope, with a true total
//
// The bare form is unchanged so existing callers keep working. The cursor
// form is the one to use for browsing history: it walks by run ID, which is
// a UUIDv7 and therefore already in creation order, so paging costs the
// same whether it is the first page or the ten-thousandth and needs no
// COUNT (Tnsor-Labs/brokoli#79).
func (h *RunHandler) ListByPipeline(w http.ResponseWriter, r *http.Request) {
	pipelineID := chi.URLParam(r, "id")
	scoped := scopedStore(h.store, r)
	if !scoped.Visible("pipelines", pipelineID) {
		DenyOrgAccess(w, r)
		return
	}

	q := r.URL.Query()
	limit := runPageSize(r)

	// Offset pagination, kept for callers that page by number. It used to
	// slice an already-truncated 50 runs in memory, so its total was capped
	// at 50 and any page past the second came back empty however many runs
	// existed. Both the page and the total now come from the database.
	if q.Get("page") != "" {
		pp := ParsePageParams(r)
		runs, total, err := scoped.RunsByPipelinePaged(pipelineID, pp.Limit(), pp.Offset())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		runs = h.decorateRuns(runs)
		writeJSON(w, http.StatusOK, PaginateSlice(runs, total, pp))
		return
	}

	if HasCursorPagination(r) {
		runs, hasNext, err := scoped.RunsByPipelineCursor(pipelineID, CursorParam(r), limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		runs = h.decorateRuns(runs)
		cursor := ""
		if hasNext && len(runs) > 0 {
			cursor = runs[len(runs)-1].ID
		}
		writeJSON(w, http.StatusOK, store.CursorResult{
			Items:   runs,
			HasNext: hasNext,
			Cursor:  cursor,
			Limit:   limit,
		})
		return
	}

	runs, err := scoped.RunsByPipeline(pipelineID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, h.decorateRuns(runs))
}

// populateRunErrors normalises a run listing for the wire: never nil, so
// clients get [] rather than null, each run's structured error filled
// in, and connection strings/filesystem paths scrubbed from the message
// the same way Get already does for a single run -- a listing is not a
// narrower audience than the single-run endpoint, so it shouldn't be a
// wider disclosure surface.
// decorateRuns is populateRunErrors plus who started each run (#241).
//
// One batched read for the page rather than one per run: attribution
// lives in its own table, which is what keeps the seventeen positional
// run SELECTs untouched, and the cost of that choice is this join, paid
// only where attribution is shown.
//
// A failure here loses the attribution and keeps the runs. The page's
// job is to list runs; degrading to "started by: not recorded" is worse
// than an error only if it is silent, so it is logged.
func (h *RunHandler) decorateRuns(runs []models.Run) []models.Run {
	runs = populateRunErrors(runs)
	if len(runs) == 0 {
		return runs
	}
	ids := make([]string, 0, len(runs))
	for i := range runs {
		ids = append(ids, runs[i].ID)
	}
	byRun, err := h.store.GetRunAttribution(ids)
	if err != nil {
		log.Printf("run listing: could not read who started these runs: %v", err)
		return runs
	}
	for i := range runs {
		if a, ok := byRun[runs[i].ID]; ok {
			attribution := a
			runs[i].TriggeredBy = &attribution
		}
	}
	return runs
}

func populateRunErrors(runs []models.Run) []models.Run {
	if runs == nil {
		return []models.Run{}
	}
	for i := range runs {
		runs[i].PopulateError()
		runs[i].Error = sanitizeRunError(runs[i].Error)
	}
	return runs
}

func (h *RunHandler) Get(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// A run the caller may not see is answered as one that does not exist.
	run, err := scopedStore(h.store, r).Run(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	run.PopulateError()
	if run.Error != "" {
		run.Error = sanitizeRunError(run.Error)
	}
	if byRun, err := h.store.GetRunAttribution([]string{run.ID}); err == nil {
		if a, ok := byRun[run.ID]; ok {
			attribution := a
			run.TriggeredBy = &attribution
		}
	} else {
		log.Printf("run %s: could not read who started it: %v", run.ID, err)
	}
	if run.Status == models.RunStatusWaiting {
		if err := h.addWaits(run); err != nil {
			log.Printf("run %s: could not read what it waits for: %v", run.ID, err)
		}
	}
	writeJSON(w, http.StatusOK, run)
}

func (h *RunHandler) addWaits(run *models.Run) error {
	reader, ok := h.store.(store.ParkedWaitReader)
	if !ok {
		return nil
	}
	parked, err := reader.GetParkedWait(run.ID)
	if err != nil || parked == nil {
		return err
	}
	if run.Waits, err = engine.RunWaits(parked); err != nil || run.BlockedByRunID == "" {
		return err
	}
	if turns, ok := h.store.(store.RunTurnStore); ok {
		run.Waits[0].RunID, err = turns.RunAhead(run.PipelineID, run.ID)
	}
	return err
}

// GetPlan returns the physical execution plan that was persisted for a
// run (ADR-015, #90 M2) — the plan as-decided at run time, for audit and
// recovery. Distinct from the pipeline-level GET /pipelines/{id}/plan,
// which recomputes the plan for the current definition.
func (h *RunHandler) GetPlan(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := scopedStore(h.store, r).Run(id); err != nil {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	pp, ok := h.store.(store.PhysicalPlanStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "this server does not persist physical plans")
		return
	}
	planJSON, err := pp.GetRunPlan(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "no physical plan recorded for this run")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// #nosec G705 -- planJSON is the planner's own JSON snapshot read from
	// the store, not request-controlled input.
	_, _ = w.Write([]byte(planJSON))
}

// GetInstances returns the physical instances that executed in a run —
// the runtime counterpart to the pipeline's planned work units (ADR-015
// §8, #90). Projected from the run's existing records: one instance per
// plain node, one per resolved expansion item.
func (h *RunHandler) GetInstances(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := scopedStore(h.store, r).Run(id); err != nil {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	// Prefer the durable per-instance record (#90 M3); fall back to
	// projecting from node_runs for runs that predate it or stores
	// without the capability.
	if pi, ok := h.store.(store.PhysicalInstanceStore); ok {
		if durable, err := pi.ListPhysicalInstances(id); err == nil && len(durable) > 0 {
			writeJSON(w, http.StatusOK, durable)
			return
		}
	}
	instances, err := engine.ProjectRunInstances(h.store, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, instances)
}

func (h *RunHandler) GetLogs(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !h.validateRunAccess(r, id) {
		DenyOrgAccess(w, r)
		return
	}
	logs, err := h.store.GetLogs(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, filterLogs(logs, r))
}

// GetEvents returns a run's durable lifecycle event log in chronological
// order. The run_events table has been written since the crash-recovery
// work but was never readable from outside the process — this is the
// difference between "the run failed" and "it was retried twice with
// backoff, reclaimed after a crash, then failed terminally", which is what
// someone debugging actually needs (Tnsor-Labs/brokoli#74).
func (h *RunHandler) GetEvents(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !h.validateRunAccess(r, id) {
		DenyOrgAccess(w, r)
		return
	}
	events, err := h.store.ListEventsByRun(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if events == nil {
		events = []models.RunEvent{}
	}
	writeJSON(w, http.StatusOK, events)
}

func (h *RunHandler) ExportLogs(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !h.validateRunAccess(r, id) {
		DenyOrgAccess(w, r)
		return
	}
	logs, err := h.store.GetLogs(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	filtered := filterLogs(logs, r)
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Disposition", "attachment; filename=run-"+id[max(0, len(id)-8):]+"-logs.txt")
	for _, l := range filtered {
		line := l.Timestamp.Format("2006-01-02T15:04:05Z") + " [" + string(l.Level) + "]"
		if l.NodeID != "" {
			line += " [" + l.NodeID + "]"
		}
		line += " " + l.Message + "\n"
		w.Write([]byte(line))
	}
}

// filterLogs applies ?node_id= and ?level= query filters to a log slice.
// Input validation: level is checked against the known enum; node_id is an
// opaque string filter (the store already scoped logs to the run, so the
// node_id cannot leak data from another run/pipeline).
func filterLogs(logs []models.LogEntry, r *http.Request) []models.LogEntry {
	nodeID := r.URL.Query().Get("node_id")
	level := models.LogLevel(r.URL.Query().Get("level"))
	if nodeID == "" && level == "" {
		return logs
	}
	if level != "" && !isValidLogLevel(level) {
		return logs
	}
	out := make([]models.LogEntry, 0, len(logs))
	for _, l := range logs {
		if nodeID != "" && l.NodeID != nodeID {
			continue
		}
		if level != "" && l.Level != level {
			continue
		}
		out = append(out, l)
	}
	return out
}

func isValidLogLevel(l models.LogLevel) bool {
	switch l {
	case models.LogLevelDebug, models.LogLevelInfo, models.LogLevelWarning, models.LogLevelError:
		return true
	}
	return false
}

func (h *RunHandler) CancelRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !h.mayChangeRun(r, id) {
		DenyOrgAccess(w, r)
		return
	}
	if err := h.engine.CancelRun(id); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	AuditLog(r, "cancel", "run", id, nil, nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func (h *RunHandler) Backfill(w http.ResponseWriter, r *http.Request) {
	// Verify pipeline belongs to user's org -- Backfill actually executes
	// runs (h.engine.Backfill below), so this is not just a read-scoping
	// check: without it, a caller in a different org could trigger real
	// execution against this pipeline's live connections.
	pipeline, ok := pipelineToChangeNamed(w, r, h.store, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	pipelineID := pipeline.ID

	// Interval-native since ADR-028: start/end as RFC3339, enumerated
	// over the pipeline's own schedule. The pre-ADR date-only fields are
	// still accepted -- a bare date means midnight UTC, and end_date is
	// the inclusive day it always was.
	var req struct {
		Start     string `json:"start"`
		End       string `json:"end"`
		StartDate string `json:"start_date"`
		EndDate   string `json:"end_date"`
		Force     bool   `json:"force"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	parse := func(rfc, date string, endOfDay bool) (time.Time, error) {
		if rfc != "" {
			return time.Parse(time.RFC3339, rfc)
		}
		if date == "" {
			return time.Time{}, fmt.Errorf("start/end (RFC3339) or start_date/end_date (YYYY-MM-DD) required")
		}
		t, err := time.Parse("2006-01-02", date)
		if err == nil && endOfDay {
			t = t.AddDate(0, 0, 1)
		}
		return t, err
	}
	start, err := parse(req.Start, req.StartDate, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	end, err := parse(req.End, req.EndDate, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	plan, err := h.engine.Backfill(pipelineID, engine.BackfillRequest{Start: start, End: end, Force: req.Force})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	AuditLog(r, "backfill", "pipeline", pipelineID, nil, map[string]any{
		"intervals": plan.Intervals, "start": plan.First, "end": plan.Last,
	})
	writeJSON(w, http.StatusAccepted, plan)
}

func (h *RunHandler) DryRun(w http.ResponseWriter, r *http.Request) {
	pipelineID := chi.URLParam(r, "id")
	// DryRun actually executes the pipeline for real (up to 10 rows,
	// unpersisted) -- same reasoning as Backfill above, not just a read
	// check. A pipeline the caller may not reach is answered as missing.
	pipe, err := scopedStore(h.store, r).Pipeline(pipelineID)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}

	AuditLog(r, "dry_run", "pipeline", pipe.ID, nil, nil) // before: it runs the steps, also when one fails
	results, err := h.engine.DryRun(pipe, 10)
	if err != nil {
		// Still return partial results
		writeJSON(w, http.StatusOK, map[string]any{
			"error":   err.Error(),
			"results": results,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
	})
}

func (h *RunHandler) ResumeRun(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "id")
	if !h.mayChangeRun(r, runID) {
		DenyOrgAccess(w, r)
		return
	}
	// Optional body. With no from_node this is exactly what it has always
	// been: resume a failed run from its first failed node. With one, the
	// chosen node and everything downstream of it run again, and the rest
	// of the earlier run's work is reused.
	var req struct {
		FromNode string `json:"from_node"`
	}
	// io.EOF is the empty body, which is the plain resume and is fine.
	// Any other decode error must be refused rather than discarded: a
	// failed decode leaves FromNode empty, which is indistinguishable
	// from "no from_node", so a caller who asked for one node would
	// silently get a plain resume of the whole run instead, doing more
	// work than was asked for with nothing to notice it by.
	if err := decodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "request body could not be read as JSON: "+err.Error())
		return
	}

	id, err := h.engine.ResumeRun(runID, engine.ResumeOptions{
		FromNode:    req.FromNode,
		RequestedBy: runAttributionFromRequest(r),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	AuditLog(r, "resume", "run", runID, nil, map[string]any{"run_id": id, "from_node": req.FromNode})
	run, err := scopedStore(h.store, r).Run(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "run "+id+" started, and could not be read back")
		return
	}
	writeJSON(w, http.StatusAccepted, run)
}

func (h *RunHandler) TestConnection(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URI string `json:"uri"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.URI == "" {
		writeError(w, http.StatusBadRequest, "uri is required")
		return
	}

	// Try to open and ping
	driver, dsn, err := engine.DetectDriver(req.URI)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}

	// A real query, not only a ping (ADR-027's catalog rule). Ping proves
	// a handshake; SELECT 1 proves the server executes SQL for this user
	// against this database, which is what a green test result claims.
	var one int
	if err := db.QueryRow("SELECT 1").Scan(&one); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "driver": driver})
}

func (h *RunHandler) GetNodeProfile(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "id")
	if !h.validateRunAccess(r, runID) {
		DenyOrgAccess(w, r)
		return
	}
	nodeID := chi.URLParam(r, "nodeId")
	profile, schema, drift, err := h.store.GetNodeProfile(runID, nodeID)
	if err != nil {
		writeError(w, http.StatusNotFound, "profile not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profile": json.RawMessage(profile),
		"schema":  json.RawMessage(schema),
		"drift":   json.RawMessage(drift),
	})
}

func (h *RunHandler) GetNodePreview(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "id")
	if !h.validateRunAccess(r, runID) {
		DenyOrgAccess(w, r)
		return
	}
	nodeID := chi.URLParam(r, "nodeId")

	preview, err := h.store.GetNodePreview(runID, nodeID)
	if err != nil {
		writeError(w, http.StatusNotFound, "no preview available")
		return
	}
	writeJSON(w, http.StatusOK, previewBody(preview))
}

// previewBody is a stored preview as the API returns it. A step that names its
// outputs has the name of the first one in "output" and the others in "more".
func previewBody(p store.NodePreview) map[string]any {
	body := map[string]any{
		"columns":   p.Columns,
		"rows":      p.Rows,
		"truncated": p.Truncated,
	}
	if p.TotalRows != nil {
		body["total_rows"] = *p.TotalRows
	}
	if p.Output != "" {
		body["output"] = p.Output
	}
	if len(p.More) > 0 {
		more := make([]map[string]any, len(p.More))
		for i, other := range p.More {
			more[i] = previewBody(other)
		}
		body["more"] = more
	}
	return body
}

// NodeStats returns historical execution durations per node for sparkline charts.
// GET /api/pipelines/{id}/node-stats?runs=10
func (h *RunHandler) NodeStats(w http.ResponseWriter, r *http.Request) {
	pipelineID := chi.URLParam(r, "id")

	numRuns := 10
	if n := r.URL.Query().Get("runs"); n != "" {
		if parsed, err := strconv.Atoi(n); err == nil && parsed > 0 && parsed <= 50 {
			numRuns = parsed
		}
	}

	runs, err := scopedStore(h.store, r).RunsByPipeline(pipelineID, numRuns)
	if errors.Is(err, store.ErrNotVisible) {
		DenyOrgAccess(w, r)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	type nodeStat struct {
		Durations []int64 `json:"durations"`
		Avg       int64   `json:"avg"`
		P95       int64   `json:"p95"`
	}
	nodes := make(map[string]*nodeStat)

	for _, run := range runs {
		nodeRuns, err := h.store.ListNodeRunsByRun(run.ID)
		if err != nil {
			continue
		}
		// For each node, take the final attempt's duration (highest attempt with success)
		best := make(map[string]*models.NodeRun) // nodeID → best attempt
		for i := range nodeRuns {
			nr := &nodeRuns[i]
			if nr.Status != models.RunStatusSuccess {
				continue
			}
			if prev, ok := best[nr.NodeID]; !ok || nr.Attempt > prev.Attempt {
				best[nr.NodeID] = nr
			}
		}
		for nodeID, nr := range best {
			stat, ok := nodes[nodeID]
			if !ok {
				stat = &nodeStat{}
				nodes[nodeID] = stat
			}
			stat.Durations = append(stat.Durations, nr.DurationMs)
		}
	}

	// Compute avg and p95
	for _, stat := range nodes {
		if len(stat.Durations) == 0 {
			continue
		}
		sorted := make([]int64, len(stat.Durations))
		copy(sorted, stat.Durations)
		slices.Sort(sorted)
		var sum int64
		for _, d := range sorted {
			sum += d
		}
		stat.Avg = sum / int64(len(sorted))
		p95idx := int(float64(len(sorted)) * 0.95)
		if p95idx >= len(sorted) {
			p95idx = len(sorted) - 1
		}
		stat.P95 = sorted[p95idx]
	}

	writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes})
}
