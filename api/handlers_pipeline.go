package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

type PipelineHandler struct {
	store     store.Store
	sched     *engine.Scheduler
	executors []extensions.NodeExecutor
}

// requirePipelineOrg returns the caller's org_id for a pipeline create/clone/
// import flow, or writes a 400 and returns ok=false if multi-tenant mode is
// active and the caller has none.
//
// Without this check, users without an org membership could write pipelines
// with org_id="" — which are then invisible to every list/dashboard handler
// (those reject empty-org rows to prevent cross-tenant leaks). The result is
// a pipeline that exists in the database but cannot be seen by anyone: a
// silent data-loss bug. This helper makes the failure loud.
//
// In non-multi-tenant mode (community / self-hosted OSS with no
// OrgResolverFunc set), an empty org_id is legitimate and we let it through
// so the pipeline ends up scoped by workspace instead.
func requirePipelineOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	orgID := GetOrgIDFromRequest(r)
	if orgID != "" {
		return orgID, true
	}
	if OrgResolverFunc != nil {
		writeError(w, http.StatusBadRequest,
			"cannot create pipeline: user has no organization membership")
		return "", false
	}
	return "", true
}

// PipelineSummary is a lean DTO for the pipeline list — no nodes/edges/hooks.
type PipelineSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Schedule    string `json:"schedule"`
	Enabled     bool   `json:"enabled"`
	// Draft is carried on the summary because the list renders from this
	// payload, and a draft has to be visibly not runnable there (#107).
	Draft        bool     `json:"draft,omitempty"`
	Tags         []string `json:"tags"`
	NodeCount    int      `json:"node_count"`
	EdgeCount    int      `json:"edge_count"`
	SLADeadline  string   `json:"sla_deadline,omitempty"`
	SLATimezone  string   `json:"sla_timezone,omitempty"`
	DependsOn    []string `json:"depends_on,omitempty"`
	WebhookToken string   `json:"webhook_token,omitempty"`
	PipelineID   string   `json:"pipeline_id,omitempty"`
	Source       string   `json:"source,omitempty"`
	CreatedAt    string   `json:"created_at"`
	UpdatedAt    string   `json:"updated_at"`
}

func toPipelineSummary(p models.Pipeline) PipelineSummary {
	tags := p.Tags
	if tags == nil {
		tags = []string{}
	}
	deps := p.DependsOn
	if deps == nil {
		deps = []string{}
	}
	return PipelineSummary{
		ID:           p.ID,
		Name:         p.Name,
		Description:  p.Description,
		Schedule:     p.Schedule,
		Enabled:      p.Enabled,
		Draft:        p.Draft,
		Tags:         tags,
		NodeCount:    len(p.Nodes),
		EdgeCount:    len(p.Edges),
		SLADeadline:  p.SLADeadline,
		SLATimezone:  p.SLATimezone,
		DependsOn:    deps,
		WebhookToken: p.WebhookToken,
		PipelineID:   p.PipelineID,
		Source:       p.Source,
		CreatedAt:    p.CreatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
		UpdatedAt:    p.UpdatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
	}
}

func NewPipelineHandler(s store.Store, sched *engine.Scheduler, executors ...extensions.NodeExecutor) *PipelineHandler {
	return &PipelineHandler{store: s, sched: sched, executors: executors}
}

func (h *PipelineHandler) List(w http.ResponseWriter, r *http.Request) {
	orgID := GetOrgIDFromRequest(r)
	after := CursorParam(r)
	limit := 25
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, _ := strconv.Atoi(l); n > 0 && n <= 100 {
			limit = n
		}
	}

	// Cursor-based pagination — no COUNT, uses UUIDv7 ordering
	if orgID != "" {
		// Scoped to the workspace as well as the org. Listing by org alone
		// showed every pipeline in the organization under every workspace,
		// so switching workspaces changed nothing on this page.
		wsID, ok := effectiveWorkspace(r)
		if !ok {
			writeJSON(w, http.StatusOK, store.CursorResult{
				Items: []PipelineSummary{}, HasNext: false, Limit: limit,
			})
			return
		}
		pipelines, hasNext, err := h.store.ListPipelinesByOrgAndWorkspaceCursor(orgID, wsID, after, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		summaries := make([]PipelineSummary, 0, len(pipelines))
		for _, p := range pipelines {
			summaries = append(summaries, toPipelineSummary(p))
		}
		cursor := ""
		if len(pipelines) > 0 {
			cursor = pipelines[len(pipelines)-1].ID
		}
		writeJSON(w, http.StatusOK, store.CursorResult{
			Items: summaries, HasNext: hasNext, Cursor: cursor, Limit: limit,
		})
		return
	}

	// Community mode fallback
	var pipelines []models.Pipeline
	var err error
	if OrgResolverFunc != nil {
		pipelines = []models.Pipeline{}
	} else {
		pipelines, err = h.store.ListPipelinesByWorkspace(GetWorkspaceID(r))
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	summaries := make([]PipelineSummary, 0, len(pipelines))
	for _, p := range pipelines {
		summaries = append(summaries, toPipelineSummary(p))
	}
	writeJSON(w, http.StatusOK, summaries)
}

func (h *PipelineHandler) Get(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	pipeline, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if !pipelineVisible(r, pipeline) {
		DenyOrgAccess(w, r)
		return
	}
	writeJSON(w, http.StatusOK, pipeline)
}

func (h *PipelineHandler) Create(w http.ResponseWriter, r *http.Request) {
	limitBody(w, r)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		// Surface the reader's own message: an oversized body reports
		// "request body too large", which callers (and tests) key on.
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	decoded, err := decodePipelineStrict(bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p := *decoded
	// A pipeline built from code arrives without a layout.
	engine.ArrangeStacked(&p)

	if err := p.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Set org/workspace before cycle detection so traversal is org-scoped.
	p.WorkspaceID = GetWorkspaceID(r)
	orgID, ok := requirePipelineOrg(w, r)
	if !ok {
		return
	}
	p.OrgID = orgID

	if err := validateDependencyOrgScope(h.store, r, &p, nil); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := engine.DetectDependencyCycle(h.store, &p); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	p.ID = common.NewID()
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	if p.Nodes == nil {
		p.Nodes = []models.Node{}
	}
	if p.Edges == nil {
		p.Edges = []models.Edge{}
	}

	// Auto-generate pipeline_id from name if not provided
	if p.PipelineID == "" && p.Name != "" {
		pid := strings.ToLower(p.Name)
		pid = strings.ReplaceAll(pid, " ", "-")
		pid = regexp.MustCompile(`[^a-z0-9-]`).ReplaceAllString(pid, "")
		pid = regexp.MustCompile(`-+`).ReplaceAllString(pid, "-")
		pid = strings.Trim(pid, "-")
		p.PipelineID = pid
	}
	// UI-created pipelines are always source "ui"
	if p.Source == "" {
		p.Source = models.PipelineSourceUI
	}
	// A draft is work in progress, so it is persisted without executable
	// validation. That is the whole point: #106 made persistence
	// fail-closed, which left no way to start a pipeline from scratch or
	// leave one half-built. A draft cannot run by any route, so nothing
	// unvalidated ever executes (#107).
	if !p.Draft {
		if ve := engine.ValidatePipeline(&p, h.executors...); ve.HasErrors() {
			writeError(w, http.StatusBadRequest, ve.Error())
			return
		}
	}

	// A client arms a webhook by sending webhook_token present and empty
	// ("mint me a secret"); the SDK's Pipeline(webhook=True) sends exactly
	// that. GenerateWebhookToken was dead code before (#128), so the flag
	// was a silent no-op. A non-empty token is kept as sent, and an absent
	// field means no webhook.
	tok, err := resolveWebhookToken(p.WebhookToken, "", webhookRequested(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not generate webhook token")
		return
	}
	p.WebhookToken = tok

	if err := h.store.CreatePipeline(&p); err != nil {
		// A pipeline_id collision is the caller asking for something that
		// already exists, not a server fault. It used to surface as a 500
		// with the driver's own text in it, which told a client nothing
		// it could act on and made an ordinary re-run of a deploy script
		// look like an outage. #212 tracks the upsert that would let a
		// caller avoid the collision entirely.
		if errors.Is(err, store.ErrDuplicatePipelineID) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Save the initial version snapshot (version 1) at creation time, same
	// as Update does on every subsequent edit. Without this, a pipeline
	// that is run before it is ever edited has zero rows in
	// pipeline_versions — engine.Engine falls back to auto-snapshotting on
	// first run in that case (see resolveRunPipelineVersion), but doing it
	// here up front means the pipeline's version history starts at
	// creation, as a user browsing version history would expect.
	snapshot, _ := json.Marshal(p)
	h.store.SavePipelineVersion(p.ID, string(snapshot), "initial version")

	AuditLog(r, "create", "pipeline", p.ID, nil, map[string]interface{}{"name": p.Name, "nodes": len(p.Nodes)})

	// Sync scheduler if created with a schedule
	if h.sched != nil && p.Schedule != "" && p.Enabled {
		h.sched.SyncPipeline(p.ID, p.Name, p.Schedule, p.Enabled, p.ScheduleTimezone)
	}

	writeJSON(w, http.StatusCreated, p)
}

// decodePipelineStrict decodes a pipeline payload refusing unknown
// top-level fields (ADR-014 rule 8). Forward-compatible payloads belong
// under the one open namespace, "extensions", which is persisted and
// echoed verbatim without interpretation. Before this, unknown fields
// vanished at decode — the client believed it sent them, the server never
// saw them, and nothing said so.
func decodePipelineStrict(r io.Reader) (*models.Pipeline, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var p models.Pipeline
	if err := dec.Decode(&p); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			field := strings.TrimPrefix(err.Error(), "json: unknown field ")
			return nil, fmt.Errorf(
				"unknown field %s: this server's IR contract is fail-closed; put forward-compatible data under \"extensions\"",
				field,
			)
		}
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return &p, nil
}

// webhookRequested reports whether the raw payload carried an explicit,
// empty webhook_token: the client asking the server to mint a webhook
// secret. Decoding into a string cannot tell this apart from an absent
// field (both land as ""), so it is probed from the raw body with a
// pointer, where nil is "absent" and a pointer to "" is "present, empty".
func webhookRequested(body []byte) bool {
	var probe struct {
		WebhookToken *string `json:"webhook_token"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return false
	}
	return probe.WebhookToken != nil && *probe.WebhookToken == ""
}

// resolveWebhookToken decides the token a pipeline is stored with (#128):
//   - a non-empty token the caller sent is kept as-is;
//   - otherwise an existing stored token is preserved, so a redeploy (whose
//     IR carries no secret) does not silently disarm a configured webhook;
//   - otherwise, only when the caller asked for one, a fresh token is minted.
//
// An absent/empty token on a pipeline that has none, and was not asked for,
// stays empty: no webhook.
func resolveWebhookToken(current, existing string, requested bool) (string, error) {
	if current != "" {
		return current, nil
	}
	if existing != "" {
		return existing, nil
	}
	if requested {
		return engine.GenerateWebhookToken()
	}
	return "", nil
}

// graphUnchanged reports whether an update leaves the executable graph —
// nodes, edges, and IR version — byte-identical to the stored pipeline.
// Node/edge JSON encoding is deterministic (Go sorts map keys), so marshal
// equality is a faithful structural comparison.
func withoutPositions(nodes []models.Node) []models.Node {
	out := make([]models.Node, len(nodes))
	for i, n := range nodes {
		n.Position = models.Position{}
		out[i] = n
	}
	return out
}

func graphUnchanged(existing, updated *models.Pipeline) bool {
	if existing.IRVersion != updated.IRVersion {
		return false
	}
	// Canvas positions are layout, not the graph: a save that only lays
	// nodes out (ArrangeStacked) leaves the graph unchanged.
	existingNodes, err1 := json.Marshal(withoutPositions(existing.Nodes))
	updatedNodes, err2 := json.Marshal(withoutPositions(updated.Nodes))
	existingEdges, err3 := json.Marshal(existing.Edges)
	updatedEdges, err4 := json.Marshal(updated.Edges)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return false
	}
	return bytes.Equal(existingNodes, updatedNodes) && bytes.Equal(existingEdges, updatedEdges)
}

func (h *PipelineHandler) Update(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	existing, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if !pipelineActionable(r, existing) {
		DenyOrgAccess(w, r)
		return
	}

	// Reject UI updates for git-managed pipelines
	if existing.Source == models.PipelineSourceGit {
		writeError(w, http.StatusForbidden, "This pipeline is managed by Git. Push changes to your repository.")
		return
	}

	limitBody(w, r)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	decoded, err := decodePipelineStrict(bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p, status, msg := h.saveUpdate(r, existing, decoded, "", webhookRequested(body))
	if status != http.StatusOK {
		writeError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// saveUpdate replaces existing with decoded, as an edit does: identity
// kept, validated, stored, versioned with message, the scheduler synced and
// the change audited. A change request applied (ADR-046) goes through here
// too, so it is exactly a save. It answers the saved pipeline, or a status
// other than 200 and why.
func (h *PipelineHandler) saveUpdate(r *http.Request, existing, decoded *models.Pipeline, message string, webhookRequested bool) (*models.Pipeline, int, string) {
	p := *decoded

	p.ID = existing.ID
	p.PipelineID = existing.PipelineID
	p.Source = existing.Source
	p.WorkspaceID = existing.WorkspaceID
	p.OrgID = existing.OrgID
	p.CreatedAt = existing.CreatedAt
	p.UpdatedAt = time.Now().UTC()
	// A webhook token is a secret the authoring client does not hold, so an
	// IR deploy carries it empty: preserve the stored one across redeploys
	// rather than wiping it, and mint one if this save is the client arming
	// the webhook (#128). Clearing a webhook is a deliberate action, not an
	// incidental effect of a save.
	tok, err := resolveWebhookToken(p.WebhookToken, existing.WebhookToken, webhookRequested)
	if err != nil {
		return nil, http.StatusInternalServerError, "could not generate webhook token"
	}
	p.WebhookToken = tok
	if p.Nodes == nil {
		p.Nodes = []models.Node{}
	}
	if p.Edges == nil {
		p.Edges = []models.Edge{}
	}
	// A pipeline built from code arrives without a layout.
	engine.ArrangeStacked(&p)

	if err := p.Validate(); err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}

	if err := validateDependencyOrgScope(h.store, r, &p, existing); err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}

	if err := engine.DetectDependencyCycle(h.store, &p); err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	// Executable validation gates graph changes, not operational metadata.
	// A pipeline persisted before validation became fail-closed must remain
	// pausable/renamable from the UI (the row toggle PUTs the whole
	// pipeline back), so an update that leaves the graph byte-identical is
	// exempt — the same contract as the bulk enable/disable path, which
	// never carries a graph at all. Any change to nodes, edges, or IR
	// version revalidates in full.
	// Publishing is the moment a draft becomes real, so it validates in
	// full through the same call Create makes. A pipeline that is still a
	// draft skips validation; one that is leaving draft state does not,
	// whether or not its graph changed in the same request.
	publishing := existing.Draft && !p.Draft
	if publishing || (!p.Draft && !graphUnchanged(existing, &p)) {
		if ve := engine.ValidatePipeline(&p, h.executors...); ve.HasErrors() {
			return nil, http.StatusBadRequest, ve.Error()
		}
	} else if !p.Draft {
		// The full validation above is skipped for a non-draft save whose
		// graph is unchanged, but the schedule is not part of the graph: a
		// PUT that changes only the schedule to an invalid cron would be
		// stored and then fail silently at registration (#1029). Check it
		// here so every non-draft save validates the schedule.
		if err := engine.ValidateSchedule(p.Schedule, p.ScheduleTimezone); err != nil {
			return nil, http.StatusBadRequest, fmt.Sprintf("Invalid schedule %q: %v", p.Schedule, err)
		}
	}

	// A published pipeline cannot be turned back into a draft. Allowing
	// it would mean a scheduled pipeline silently stops running because
	// someone ticked a box; Enabled already exists for "stop running
	// this", and says so on the row.
	if !existing.Draft && p.Draft {
		return nil, http.StatusBadRequest, "a published pipeline cannot be returned to draft; disable it instead"
	}

	if err := h.store.UpdatePipeline(&p); err != nil {
		return nil, http.StatusInternalServerError, err.Error()
	}

	// Auto-save version snapshot
	snapshot, _ := json.Marshal(p)
	h.store.SavePipelineVersion(p.ID, string(snapshot), message)

	// Sync scheduler
	if h.sched != nil {
		h.sched.SyncPipeline(p.ID, p.Name, p.Schedule, p.Enabled, p.ScheduleTimezone)
	}

	AuditLog(r, "update", "pipeline", p.ID, map[string]interface{}{"name": existing.Name}, map[string]interface{}{"name": p.Name, "nodes": len(p.Nodes)})
	return &p, http.StatusOK, ""
}

func (h *PipelineHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	existing, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if !pipelineActionable(r, existing) {
		DenyOrgAccess(w, r)
		return
	}

	resolve := r.URL.Query().Get("resolve")
	if resolve == "" {
		resolve = "abort"
	}
	if resolve != "abort" && resolve != "cascade" && resolve != "decouple" {
		writeError(w, http.StatusBadRequest, "invalid resolve value, use abort|cascade|decouple")
		return
	}

	deps, err := h.dependentsOf(r, existing)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "load dependents: "+err.Error())
		return
	}
	summaries, direct := deps.summaries, deps.direct
	scoped := scopedStore(h.store, r)

	if len(direct) > 0 && resolve == "abort" {
		respDeps := make([]map[string]string, 0, len(deps.visible))
		for _, d := range deps.visible {
			respDeps = append(respDeps, map[string]string{"id": d.ID, "name": d.Name})
		}
		body := map[string]interface{}{
			"error":      "pipeline has dependents",
			"dependents": respDeps,
			"hint":       "retry with ?resolve=cascade to delete dependents, or ?resolve=decouple to strip this dependency from them",
		}
		if deps.hidden > 0 {
			body["dependents_elsewhere"] = deps.hidden
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(body)
		return
	}

	// Compute the transitive closure for cascade, so a->b->c cascade from a wipes all three.
	// Cascade deleted every dependent in the organization, so a member of
	// one workspace could delete pipelines of workspaces they do not
	// belong to. It is refused when any pipeline it would delete is outside
	// the current workspace; decouple still works, since it only removes
	// the reference to the pipeline being deleted.
	var toDelete []models.PipelineDepSummary
	if resolve == "cascade" {
		toDelete = transitiveDependents(summaries, id)
		for _, d := range toDelete {
			if !scoped.ActsOn("pipelines", d.ID) {
				writeError(w, http.StatusConflict, "pipelines in other workspaces depend on this one; retry with ?resolve=decouple, or delete them from their workspace first")
				return
			}
		}
	}

	if err := h.commitDelete(r, id, resolve, direct, toDelete); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// pipelineDependents are the pipelines that depend on one pipeline.
type pipelineDependents struct {
	// summaries is the organization's whole dependency adjacency, from
	// which a cascade computes its transitive closure.
	summaries []models.PipelineDepSummary
	// direct are the pipelines that name it directly, in any workspace.
	direct []models.PipelineDepSummary
	// visible are the direct dependents the caller may see. The rest
	// are in other workspaces of the organization (ADR-049): the caller
	// is told how many (hidden), not which, and cannot delete them.
	visible []models.PipelineDepSummary
	hidden  int
}

// dependentsOf loads the organization's dependency adjacency once and
// finds existing's direct dependents in it.
func (h *PipelineHandler) dependentsOf(r *http.Request, existing *models.Pipeline) (pipelineDependents, error) {
	summaries, err := h.store.ListPipelineDepsByOrg(depsScope(r, existing.OrgID))
	if err != nil {
		return pipelineDependents{}, err
	}
	out := pipelineDependents{summaries: summaries, direct: directDependents(summaries, existing.ID)}
	scoped := scopedStore(h.store, r)
	for _, d := range out.direct {
		if scoped.Visible("pipelines", d.ID) {
			out.visible = append(out.visible, d)
		} else {
			out.hidden++
		}
	}
	return out, nil
}

// commitDelete deletes id, with its dependents resolved as resolve says,
// in one transaction, then unregisters what it deleted from the scheduler
// and audits each change. The caller has already decided the delete may
// happen: access, the dependents check, and the cascade's workspace check.
func (h *PipelineHandler) commitDelete(r *http.Request, id, resolve string, direct, toDelete []models.PipelineDepSummary) error {
	// All mutations happen inside a single transaction using the tx-scoped store methods.
	// If any step fails, the transaction rolls back and nothing is persisted.
	err := h.store.WithTx(func(tx *sql.Tx) error {
		switch resolve {
		case "cascade":
			for _, d := range toDelete {
				if err := h.store.DeletePipelineTx(tx, d.ID); err != nil {
					return fmt.Errorf("cascade delete %s: %w", d.ID, err)
				}
			}
		case "decouple":
			for _, d := range direct {
				stripped, err := h.store.GetPipeline(d.ID)
				if err != nil {
					return fmt.Errorf("decouple load %s: %w", d.ID, err)
				}
				stripDependencyInPlace(stripped, id)
				stripped.UpdatedAt = time.Now().UTC()
				if err := h.store.UpdatePipelineTx(tx, stripped); err != nil {
					return fmt.Errorf("decouple update %s: %w", d.ID, err)
				}
			}
		}
		return h.store.DeletePipelineTx(tx, id)
	})
	if err != nil {
		return err
	}

	// Post-commit side effects: scheduler unregistration + audit logging.
	// These run after the transaction so a partial commit can't leave ghost schedule entries.
	if h.sched != nil {
		h.sched.Unregister(id)
		for _, d := range toDelete {
			h.sched.Unregister(d.ID)
		}
	}
	switch resolve {
	case "cascade":
		for _, d := range toDelete {
			AuditLog(r, "delete", "pipeline", d.ID,
				map[string]interface{}{"name": d.Name},
				map[string]interface{}{"cascade_from": id})
		}
	case "decouple":
		for _, d := range direct {
			AuditLog(r, "update", "pipeline", d.ID,
				map[string]interface{}{"name": d.Name},
				map[string]interface{}{"decoupled_from": id})
		}
	}
	AuditLog(r, "delete", "pipeline", id, nil, map[string]interface{}{
		"resolve":             resolve,
		"direct_dependents":   len(direct),
		"cascaded_dependents": len(toDelete),
	})
	return nil
}

// directDependents returns same-org summaries whose rules reference targetID.
func directDependents(summaries []models.PipelineDepSummary, targetID string) []models.PipelineDepSummary {
	out := make([]models.PipelineDepSummary, 0)
	for _, sum := range summaries {
		for _, rule := range sum.EffectiveDependencies() {
			if rule.PipelineID == targetID {
				out = append(out, sum)
				break
			}
		}
	}
	return out
}

// transitiveDependents returns the full set of pipelines reachable as dependents
// of targetID via the dep graph, in leaf-first order so the caller can delete
// them safely without violating any lingering foreign-key-ish expectations.
func transitiveDependents(summaries []models.PipelineDepSummary, targetID string) []models.PipelineDepSummary {
	// Build reverse adjacency: pipelineID -> summaries that list it as a dep.
	reverse := make(map[string][]models.PipelineDepSummary, len(summaries))
	for _, sum := range summaries {
		for _, rule := range sum.EffectiveDependencies() {
			reverse[rule.PipelineID] = append(reverse[rule.PipelineID], sum)
		}
	}

	visited := make(map[string]bool)
	order := make([]models.PipelineDepSummary, 0)

	var dfs func(id string)
	dfs = func(id string) {
		for _, child := range reverse[id] {
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true
			dfs(child.ID)
			order = append(order, child)
		}
	}
	dfs(targetID)
	return order
}

// validateDependencyOrgScope rejects any dependency rule that references a pipeline
// outside the caller's org. Prevents cross-tenant side channels via trigger-mode auto-firing
// or blocked-run reason leaks. Must be called after p.OrgID has been set.
//
// A dependency the pipeline did not already have (existing is the saved
// pipeline, nil for a new one) must also be on a pipeline the caller may
// see (ADR-049): checking the organization alone let a member of one
// workspace make their pipeline fire on, and report the status of, a
// pipeline in a workspace they do not belong to. Dependencies already
// saved are left alone, so editing a pipeline someone else linked across
// workspaces does not refuse the save.
//
// Uses a single ListPipelineDepsByOrg query for all rules (was N GetPipeline round-trips).
func validateDependencyOrgScope(s store.Store, r *http.Request, p, existing *models.Pipeline) error {
	rules := p.EffectiveDependencies()
	if len(rules) == 0 {
		return nil
	}
	summaries, err := s.ListPipelineDepsByOrg(p.OrgID)
	if err != nil {
		return fmt.Errorf("load org pipelines: %w", err)
	}
	sameOrg := make(map[string]bool, len(summaries))
	for _, sum := range summaries {
		sameOrg[sum.ID] = true
	}
	had := map[string]bool{}
	if existing != nil {
		for _, rule := range existing.EffectiveDependencies() {
			had[rule.PipelineID] = true
		}
	}
	scoped := scopedStore(s, r)
	for _, rule := range rules {
		if rule.PipelineID == p.ID {
			// Self-dep is rejected by Pipeline.Validate(), but guard here too.
			continue
		}
		// Treat missing, cross-org and another workspace's identically --
		// the error message never reveals whether the pipeline ID exists
		// elsewhere.
		if !sameOrg[rule.PipelineID] || (!had[rule.PipelineID] && !scoped.Visible("pipelines", rule.PipelineID)) {
			return fmt.Errorf("dependency pipeline not found: %s", rule.PipelineID)
		}
	}
	return nil
}

// sanitizeFilename strips characters that could cause header injection or path traversal.
func sanitizeFilename(name string) string {
	clean := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			clean = append(clean, c)
		}
	}
	if len(clean) == 0 {
		return "pipeline"
	}
	return string(clean)
}

// stripDependencyInPlace removes all references to depID from DependsOn and DependencyRules.
func stripDependencyInPlace(p *models.Pipeline, depID string) {
	newDeps := p.DependsOn[:0]
	for _, d := range p.DependsOn {
		if d != depID {
			newDeps = append(newDeps, d)
		}
	}
	p.DependsOn = newDeps
	newRules := p.DependencyRules[:0]
	for _, r := range p.DependencyRules {
		if r.PipelineID != depID {
			newRules = append(newRules, r)
		}
	}
	p.DependencyRules = newRules
}

// depsScope is the organization whose pipelines a dependency lookup for
// this pipeline may see. The store reads an empty organization as "every
// pipeline", which is right on a single-tenant server; for a caller acting
// in an organization, a legacy pipeline with no organization of its own is
// looked at within the caller's, or deleting one would list -- and with
// resolve=cascade delete -- dependents from every organization.
func depsScope(r *http.Request, pipelineOrg string) string {
	if pipelineOrg == "" {
		return GetOrgIDFromRequest(r)
	}
	return pipelineOrg
}

func (h *PipelineHandler) ListVersions(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// A failed read is refused like another organization's pipeline: the
	// check used to run only when the read succeeded.
	p, err := h.store.GetPipeline(id)
	if err != nil || !pipelineVisible(r, p) {
		DenyOrgAccess(w, r)
		return
	}
	versions, err := h.store.ListPipelineVersions(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if versions == nil {
		versions = []store.PipelineVersion{}
	}
	writeJSON(w, http.StatusOK, versions)
}

func (h *PipelineHandler) Rollback(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	existing, err := h.store.GetPipeline(id)
	if err == nil {
		if !pipelineActionable(r, existing) {
			DenyOrgAccess(w, r)
			return
		}
	} else {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	// A git-managed pipeline's definition is its repository's. Rolling it
	// back here would leave the running pipeline different from what the
	// repository says, exactly as an edit would (Update refuses those for
	// the same reason), and the next sync would silently undo it.
	if existing.Source == models.PipelineSourceGit {
		writeError(w, http.StatusForbidden, "This pipeline is managed by Git. Revert the change in your repository.")
		return
	}

	var req struct {
		Version int `json:"version"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Version <= 0 {
		writeError(w, http.StatusBadRequest, "version is required")
		return
	}

	snapshot, err := h.store.GetPipelineVersion(id, req.Version)
	if err != nil {
		writeError(w, http.StatusNotFound, "version not found")
		return
	}

	var p models.Pipeline
	if err := json.Unmarshal([]byte(snapshot), &p); err != nil {
		writeError(w, http.StatusInternalServerError, "corrupt snapshot")
		return
	}
	p.ID = existing.ID
	p.PipelineID = existing.PipelineID
	p.Source = existing.Source
	p.WorkspaceID = existing.WorkspaceID
	p.OrgID = existing.OrgID
	p.CreatedAt = existing.CreatedAt
	p.UpdatedAt = time.Now().UTC()
	if err := p.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateDependencyOrgScope(h.store, r, &p, existing); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := engine.DetectDependencyCycle(h.store, &p); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ve := engine.ValidatePipeline(&p, h.executors...); ve.HasErrors() {
		writeError(w, http.StatusBadRequest, ve.Error())
		return
	}

	if err := h.store.UpdatePipeline(&p); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	h.store.SavePipelineVersion(p.ID, snapshot, fmt.Sprintf("rollback to v%d", req.Version))

	writeJSON(w, http.StatusOK, p)
}

func (h *PipelineHandler) Validate(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if !pipelineVisible(r, p) {
		DenyOrgAccess(w, r)
		return
	}

	ve := engine.ValidatePipeline(p, h.executors...)
	if ve.HasErrors() {
		writeJSON(w, http.StatusOK, map[string]interface{}{"valid": false, "errors": ve.Errors})
	} else {
		writeJSON(w, http.StatusOK, map[string]interface{}{"valid": true, "errors": []string{}})
	}
}

// ValidateDocument is the stateless validator (issue #109 M2): full
// structural + executable validation of a request-body IR document,
// persisting nothing. Until now the only way to learn whether a pipeline
// was valid was to persist it first.
func (h *PipelineHandler) ValidateDocument(w http.ResponseWriter, r *http.Request) {
	p, err := decodePipelineStrict(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	errs := []string{}
	if err := p.Validate(); err != nil {
		errs = append(errs, err.Error())
	}
	if ve := engine.ValidatePipeline(p, h.executors...); ve.HasErrors() {
		errs = append(errs, ve.Errors...)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"valid":  len(errs) == 0,
		"errors": errs,
	})
}

// Plan returns the physical execution plan for a stored pipeline —
// planner explanations before execution (ADR-015 §8, #90 M2). It shows
// how the logical graph expands into scheduled stages and work units
// (pagination, dynamic expansion) without running anything.
func (h *PipelineHandler) Plan(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if !pipelineVisible(r, p) {
		DenyOrgAccess(w, r)
		return
	}
	plan, err := engine.PlanPipeline(p)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (h *PipelineHandler) Import(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1MB max
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty import body")
		return
	}

	// A JSON body gets the JSON path, full stop. The old on-any-error
	// fallback to YAML was lossy in the worst way: YAML 1.2 parses JSON,
	// so a mere type mismatch fell through to the YAML struct — which
	// lacks capabilities, params, hooks, SLA and dependency fields — and
	// returned 201 with a silently mutilated pipeline.
	var p *models.Pipeline
	contentType := r.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "application/json") || data[0] == '{' || data[0] == '[' {
		pipeline, jsonErr := decodePipelineStrict(bytes.NewReader(data))
		if jsonErr != nil {
			writeError(w, http.StatusBadRequest, jsonErr.Error())
			return
		}
		p = pipeline
	} else {
		var err error
		p, err = engine.ImportPipelineYAML(data, h.executors...)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// Always a new id, as Create does. Keeping one from the document let
	// an import collide with an existing pipeline anywhere on the server,
	// and the store error that came back said whether that id existed.
	p.ID = common.NewID()
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now

	// Set org/workspace ownership. Import is a create-flow, so it gets
	// the same empty-org gate as Create — an imported YAML with no org
	// context would produce an invisible pipeline.
	orgID, ok := requirePipelineOrg(w, r)
	if !ok {
		return
	}
	p.OrgID = orgID
	// The workspace comes from the request context, never from the body.
	// This used to keep a body-supplied workspace_id, so an import could
	// place a pipeline into a workspace the caller does not work in --
	// invisible to them afterwards, and visible to people who never
	// imported it. Create, a few hundred lines above, has always
	// overwritten it unconditionally; this is the same rule.
	p.WorkspaceID = GetWorkspaceID(r)
	if err := p.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateDependencyOrgScope(h.store, r, p, nil); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := engine.DetectDependencyCycle(h.store, p); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ve := engine.ValidatePipeline(p, h.executors...); ve.HasErrors() {
		writeError(w, http.StatusBadRequest, ve.Error())
		return
	}

	if err := h.store.CreatePipeline(p); err != nil {
		// The store's text names constraints and other rows; it is for
		// the log, not for the caller.
		log.Printf("import pipeline: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save the imported pipeline")
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *PipelineHandler) Clone(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	orig, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}

	// Validate org access
	if !pipelineVisible(r, orig) {
		DenyOrgAccess(w, r)
		return
	}

	// Create a deep copy with new IDs
	clone := *orig
	clone.ID = common.NewID()
	clone.Name = orig.Name + " (copy)"
	now := time.Now().UTC()
	clone.CreatedAt = now
	clone.UpdatedAt = now
	// What identifies or belongs to the original is not copied:
	//   - its webhook token is a secret, and a copy armed with it would be
	//     triggerable by whoever holds the original's;
	//   - a copy lives only here, so it is a UI pipeline even when the
	//     original is managed in Git, where it would refuse every edit;
	//   - its pipeline_id is unique within the workspace, so the copy gets
	//     its own below (#590).
	clone.WebhookToken = ""
	clone.Source = models.PipelineSourceUI

	// Map old node IDs to new ones
	idMap := make(map[string]string, len(orig.Nodes))
	newNodes := make([]models.Node, len(orig.Nodes))
	for i, n := range orig.Nodes {
		newID := common.NewID()
		idMap[n.ID] = newID
		newNodes[i] = n
		newNodes[i].ID = newID
		// Deep copy config
		configJSON, _ := json.Marshal(n.Config)
		var newConfig map[string]interface{}
		json.Unmarshal(configJSON, &newConfig)
		newNodes[i].Config = newConfig
	}
	clone.Nodes = newNodes

	// Remap edge IDs
	newEdges := make([]models.Edge, 0, len(orig.Edges))
	for _, e := range orig.Edges {
		newFrom, ok1 := idMap[e.From]
		newTo, ok2 := idMap[e.To]
		if ok1 && ok2 {
			e.From = newFrom
			e.To = newTo
			newEdges = append(newEdges, e)
		}
	}
	clone.Edges = newEdges

	// Ensure clone belongs to current user's org/workspace. Clone is a
	// create-flow, so it gets the same empty-org gate as Create.
	orgID, ok := requirePipelineOrg(w, r)
	if !ok {
		return
	}
	clone.OrgID = orgID
	if wsID := GetWorkspaceID(r); wsID != "" {
		clone.WorkspaceID = wsID
	}
	if err := clone.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateDependencyOrgScope(h.store, r, &clone, nil); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := engine.DetectDependencyCycle(h.store, &clone); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ve := engine.ValidatePipeline(&clone, h.executors...); ve.HasErrors() {
		writeError(w, http.StatusBadRequest, ve.Error())
		return
	}

	// Retried on the store's own uniqueness check rather than looked up
	// first, so two clones at once cannot take the same slug.
	for _, slug := range cloneSlugs(orig.PipelineID) {
		clone.PipelineID = slug
		if err = h.store.CreatePipeline(&clone); !errors.Is(err, store.ErrDuplicatePipelineID) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, store.ErrDuplicatePipelineID) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, clone)
}

// maxCloneSlugAttempts bounds how many "-copy-N" slugs a clone tries.
const maxCloneSlugAttempts = 50

// cloneSlugs is the pipeline_ids a clone of a pipeline with slug base
// tries, in order: base-copy, base-copy-2, base-copy-3 and so on. A base of
// "" (a pipeline with no slug) gives only "": an empty pipeline_id is never
// unique-checked, so it cannot collide.
func cloneSlugs(base string) []string {
	if base == "" {
		return []string{""}
	}
	slugs := []string{base + "-copy"}
	for n := 2; n <= maxCloneSlugAttempts; n++ {
		slugs = append(slugs, fmt.Sprintf("%s-copy-%d", base, n))
	}
	return slugs
}

func (h *PipelineHandler) ValidateNodes(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if !pipelineVisible(r, p) {
		DenyOrgAccess(w, r)
		return
	}

	results := engine.ValidateNodes(p.Nodes)
	if results == nil {
		results = []engine.NodeValidationResult{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"issues": results,
	})
}

func (h *PipelineHandler) Export(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p, err := h.store.GetPipeline(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if !pipelineVisible(r, p) {
		DenyOrgAccess(w, r)
		return
	}

	yamlData, err := engine.ExportPipelineYAML(p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	safeName := sanitizeFilename(p.Name)
	w.Header().Set("Content-Type", "application/x-yaml")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.yaml"`, safeName))
	w.Write(yamlData) //nolint:errcheck
}
