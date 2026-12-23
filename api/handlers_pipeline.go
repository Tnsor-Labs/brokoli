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
	"net/url"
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
	// connections drops the change captures a deleted or changed pipeline
	// leaves on its source databases. Nil when there is no engine.
	connections *engine.ConnectionResolver
	// generators keeps who saved each generator and what it made. Nil
	// where the store is not SQL.
	generators *GeneratorStore
}

// releaseCaptures drops the change captures of before that after no longer
// uses; after is nil for a deleted pipeline.
func (h *PipelineHandler) releaseCaptures(r *http.Request, before, after *models.Pipeline) {
	if h.connections != nil {
		h.connections.ReleaseCaptures(r.Context(), before, after)
	}
}

// errNoOrg refuses a pipeline whose creator belongs to no organization.
var errNoOrg = errors.New("cannot create pipeline: user has no organization membership")

// pipelineOrg is the organization a new pipeline belongs to. It fails when
// the server has organizations and the caller is in none: the pipeline would
// be stored with org_id "", which every list leaves out, so nobody could see
// it.
//
// On a server with no organizations (community, no OrgResolverFunc) "" is
// right, and the pipeline is scoped by its workspace.
func pipelineOrg(r *http.Request) (string, error) {
	orgID := GetOrgIDFromRequest(r)
	if orgID == "" && OrgResolverFunc != nil {
		return "", errNoOrg
	}
	return orgID, nil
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
		pipelines, hasNext, err := scopedStore(h.store, r).PipelinesAfter(after, limit)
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
		pipelines, err = scopedStore(h.store, r).ListPipelines()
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
	pipeline, ok := pipelineToRead(w, r, h.store, id)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, pipeline)
}

func (h *PipelineHandler) Create(w http.ResponseWriter, r *http.Request) {
	p, webhook, ok := readPipeline(w, r)
	if !ok {
		return
	}
	if status, msg := h.saveNew(r, p, webhook); status != http.StatusCreated {
		writeError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

// Upsert answers PUT /api/pipelines/by-pipeline-id/{pipeline_id}: it creates
// the pipeline with that pipeline_id in the current workspace (201), or
// replaces the one there is (200). A client that deploys by pipeline_id
// needs no lookup of its own, and two deploys at once cannot both create.
//
// What it needs permission for depends on which of the two it does, so it
// asks gate (the route table's requirePerm) once it knows, as Bulk does.
func (h *PipelineHandler) Upsert(gate func(models.Permission) func(http.Handler) http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pipelineID, err := pathParam(r, "pipeline_id")
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid pipeline_id in the path")
			return
		}
		p, webhook, ok := readPipeline(w, r)
		if !ok {
			return
		}
		if p.PipelineID != "" && p.PipelineID != pipelineID {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("the body's pipeline_id %q is not the path's %q", p.PipelineID, pipelineID))
			return
		}
		p.PipelineID = pipelineID

		update := func(existing *models.Pipeline) {
			gate(models.PermPipelinesEdit)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.replace(w, r, existing, p, webhook)
			})).ServeHTTP(w, r)
		}
		scoped := scopedStore(h.store, r)
		existing, err := scoped.PipelineInWorkspace(pipelineID)
		if err == nil {
			update(existing)
			return
		}
		if !errors.Is(err, store.ErrNotVisible) {
			writePipelineError(w, r, pipelineID, err)
			return
		}
		gate(models.PermPipelinesCreate)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			created := *p
			status, msg := h.saveNew(r, &created, webhook)
			if status == http.StatusConflict {
				// Another request created it since the lookup.
				if existing, err := scoped.PipelineInWorkspace(pipelineID); err == nil {
					update(existing)
					return
				}
			}
			if status != http.StatusCreated {
				writeError(w, status, msg)
				return
			}
			writeJSON(w, http.StatusCreated, created)
		})).ServeHTTP(w, r)
	}
}

// pathParam is a path parameter as the client meant it. chi matches against
// the escaped path when the request has one, and then answers the parameter
// still escaped.
func pathParam(r *http.Request, name string) (string, error) {
	v := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return v, nil
	}
	return url.PathUnescape(v)
}

// readPipeline reads a request's pipeline, and whether it asks for a webhook
// token. When it cannot, it has answered the request and ok is false.
func readPipeline(w http.ResponseWriter, r *http.Request) (p *models.Pipeline, webhook, ok bool) {
	limitBody(w, r)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		// Surface the reader's own message: an oversized body reports
		// "request body too large", which callers (and tests) key on.
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false, false
	}
	p, err = decodePipelineStrict(bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false, false
	}
	return p, webhookRequested(body), true
}

// saveNew stores p as a new pipeline of the request's organization and
// workspace, and does what follows (afterCreate). It answers 201, or another
// status and why: 409 when the workspace has a pipeline with its pipeline_id.
func (h *PipelineHandler) saveNew(r *http.Request, p *models.Pipeline, webhook bool) (int, string) {
	if p.Source == models.PipelineSourceGenerated {
		p.Source = models.PipelineSourceUI // only a generator makes those
	}
	return h.saveNewAs(r, p, webhook, "initial version")
}

// saveNewAs is saveNew with the first version's message, and with the
// source the caller chose.
func (h *PipelineHandler) saveNewAs(r *http.Request, p *models.Pipeline, webhook bool, message string) (int, string) {
	// A pipeline built from code arrives without a layout.
	engine.ArrangeStacked(p)
	if p.Nodes == nil {
		p.Nodes = []models.Node{}
	}
	if p.Edges == nil {
		p.Edges = []models.Edge{}
	}
	if p.PipelineID == "" {
		p.PipelineID = slugFromName(p.Name)
	}
	// UI-created pipelines are always source "ui"
	if p.Source == "" {
		p.Source = models.PipelineSourceUI
	}
	if status, msg := h.checkNew(r, p); status != http.StatusOK {
		return status, msg
	}

	// A client arms a webhook by sending webhook_token present and empty
	// ("mint me a secret"); the SDK's Pipeline(webhook=True) sends exactly
	// that (#128). A non-empty token is kept as sent, and an absent field
	// means no webhook.
	tok, err := resolveWebhookToken(p.WebhookToken, "", webhook)
	if err != nil {
		return http.StatusInternalServerError, "could not generate webhook token"
	}
	p.WebhookToken = tok

	p.ID = common.NewID()
	p.CreatedAt = time.Now().UTC()
	p.UpdatedAt = p.CreatedAt
	if err := scopedStore(h.store, r).CreatePipeline(p); err != nil {
		// A pipeline_id that is taken is something the caller can act on,
		// not a server fault.
		if errors.Is(err, store.ErrDuplicatePipelineID) {
			return http.StatusConflict, err.Error()
		}
		return http.StatusInternalServerError, err.Error()
	}
	h.afterCreate(r, p, message)
	return http.StatusCreated, ""
}

// checkNew gives a pipeline about to be stored for the first time its
// owners, which come from the request and never from the document, and checks
// it. It answers 200, or another status and why.
func (h *PipelineHandler) checkNew(r *http.Request, p *models.Pipeline) (int, string) {
	if err := p.Validate(); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	orgID, err := pipelineOrg(r)
	if err != nil {
		return http.StatusBadRequest, err.Error()
	}
	// Set before cycle detection, so its traversal is org-scoped.
	p.OrgID = orgID
	p.WorkspaceID = GetWorkspaceID(r)
	if err := validateDependencyOrgScope(h.store, r, p, nil); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if err := engine.DetectDependencyCycle(h.store, p); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	// A draft is work in progress, so it is persisted without executable
	// validation: that is how a pipeline is started from scratch or left
	// half-built. A draft cannot run by any route, so nothing unvalidated
	// ever executes (#107).
	if !p.Draft {
		if ve := engine.ValidatePipeline(p, h.executors...); ve.HasErrors() {
			return http.StatusBadRequest, ve.Error()
		}
	}
	return http.StatusOK, ""
}

var (
	notSlug = regexp.MustCompile(`[^a-z0-9-]`)
	hyphens = regexp.MustCompile(`-+`)
)

// slugFromName is the pipeline_id of a pipeline sent without one.
func slugFromName(name string) string {
	slug := strings.ReplaceAll(strings.ToLower(name), " ", "-")
	slug = hyphens.ReplaceAllString(notSlug.ReplaceAllString(slug, ""), "-")
	return strings.Trim(slug, "-")
}

// PipelinePostCreateHook is called after a person or agent creates a
// pipeline: from scratch, by import, or by cloning one, where the pipeline
// passed is the clone. The hook receives the stored pipeline, which it must
// not change, and the request, so it can read the caller's claims.
//
// Unlike UserPostCreateHook, an error does not fail the creation: it is
// logged. A user with no organization cannot use the server, but a pipeline
// about which something could not be recorded still runs.
//
// The "brokoli import" command does not call it, having no caller to report.
var PipelinePostCreateHook func(p *models.Pipeline, r *http.Request) error

// afterCreate does what follows storing any new pipeline, however it was
// made: its first version, the audit entry, the hook and the schedule.
func (h *PipelineHandler) afterCreate(r *http.Request, p *models.Pipeline, version string) {
	// A pipeline run before it is ever edited would otherwise have no
	// version, and its history would start at its first run (see
	// resolveRunPipelineVersion) instead of here.
	snapshot, err := json.Marshal(p)
	if err == nil {
		_, err = h.store.SavePipelineVersion(p.ID, string(snapshot), version)
	}
	if err != nil {
		log.Printf("save the first version of pipeline %q: %q", p.ID, err) // #nosec G706 -- quoted with %q, so it cannot forge a line
	}
	AuditLog(r, "create", "pipeline", p.ID, nil, map[string]interface{}{"name": p.Name, "nodes": len(p.Nodes)})
	if hook := PipelinePostCreateHook; hook != nil {
		if err := hook(p, r); err != nil {
			log.Printf("pipeline %q was created, but its post-create hook failed: %q", p.ID, err) // #nosec G706 -- as above
		}
	}
	h.noteGenerator(r, nil, p)
	h.syncSchedule(p)
}

// syncSchedule brings the scheduler in line with a pipeline just saved. A
// draft never runs, so it is not scheduled.
func (h *PipelineHandler) syncSchedule(p *models.Pipeline) {
	if h.sched != nil {
		h.sched.SyncPipeline(p.ID, p.Name, p.Schedule, p.Enabled && !p.Draft, p.ScheduleTimezone)
	}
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
		if after, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			field := after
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

	existing, ok := pipelineToChange(w, r, h.store, id)
	if !ok {
		return
	}

	p, webhook, ok := readPipeline(w, r)
	if !ok {
		return
	}
	h.replace(w, r, existing, p, webhook)
}

// replace answers a request that saves decoded over existing.
func (h *PipelineHandler) replace(w http.ResponseWriter, r *http.Request, existing, decoded *models.Pipeline, webhook bool) {
	if existing.Source == models.PipelineSourceGit {
		writeError(w, http.StatusForbidden, "This pipeline is managed by Git. Push changes to your repository.")
		return
	}
	if msg := h.managedByGenerator(existing); msg != "" {
		// Pausing it is a person's to do: the list's switch saves the whole
		// pipeline with only that changed.
		before, err1 := definitionDigest(existing)
		after, err2 := definitionDigest(decoded)
		if err1 != nil || err2 != nil || before != after {
			writeError(w, http.StatusForbidden, msg)
			return
		}
	}
	p, status, msg := h.saveUpdate(r, existing, decoded, "", webhook)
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

	if err := scopedStore(h.store, r).UpdatePipeline(&p); err != nil {
		return nil, http.StatusInternalServerError, err.Error()
	}

	// Auto-save version snapshot
	snapshot, _ := json.Marshal(p)
	h.store.SavePipelineVersion(p.ID, string(snapshot), message)

	h.noteGenerator(r, existing, &p)
	h.syncSchedule(&p)
	h.releaseCaptures(r, existing, &p)

	AuditLog(r, "update", "pipeline", p.ID, map[string]interface{}{"name": existing.Name}, map[string]interface{}{"name": p.Name, "nodes": len(p.Nodes)})
	return &p, http.StatusOK, ""
}

func (h *PipelineHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	existing, ok := pipelineToChange(w, r, h.store, id)
	if !ok {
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

	deps, err := dependentsOf(h.store, r, existing)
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

	if err := h.commitDelete(r, existing, resolve, direct, toDelete); err != nil {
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
func dependentsOf(s store.Store, r *http.Request, existing *models.Pipeline) (pipelineDependents, error) {
	summaries, err := s.ListPipelineDepsByOrg(depsScope(r, existing.OrgID))
	if err != nil {
		return pipelineDependents{}, err
	}
	out := pipelineDependents{summaries: summaries, direct: directDependents(summaries, existing.ID)}
	scoped := scopedStore(s, r)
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
func (h *PipelineHandler) commitDelete(r *http.Request, target *models.Pipeline, resolve string, direct, toDelete []models.PipelineDepSummary) error {
	id := target.ID
	// Read while they exist: releasing their captures needs their nodes.
	deleted := []*models.Pipeline{target}
	for _, d := range toDelete {
		p, err := scopedStore(h.store, r).PipelineToChange(d.ID)
		if err != nil {
			return fmt.Errorf("cascade load %s: %w", d.ID, err)
		}
		deleted = append(deleted, p)
	}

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
	for _, p := range deleted {
		h.releaseCaptures(r, p, nil)
		if h.generators != nil {
			if err := h.generators.forget(p.ID); err != nil {
				log.Printf("forget what deleted pipeline %q generated: %v", p.ID, err) // #nosec G706 -- quoted with %q
			}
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
	if _, ok := pipelineToRead(w, r, h.store, id); !ok {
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
	existing, ok := pipelineToChange(w, r, h.store, id)
	if !ok {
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
	if msg := h.managedByGenerator(existing); msg != "" {
		writeError(w, http.StatusForbidden, msg)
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

	if err := scopedStore(h.store, r).UpdatePipeline(&p); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	h.store.SavePipelineVersion(p.ID, snapshot, fmt.Sprintf("rollback to v%d", req.Version))
	h.noteGenerator(r, existing, &p)
	h.syncSchedule(&p)
	h.releaseCaptures(r, existing, &p)

	writeJSON(w, http.StatusOK, p)
}

func (h *PipelineHandler) Validate(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p, ok := pipelineToRead(w, r, h.store, id)
	if !ok {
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
	p, ok := pipelineToRead(w, r, h.store, id)
	if !ok {
		return
	}
	plan, err := engine.PlanPipeline(p, h.executors...)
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

	if status, msg := h.checkNew(r, p); status != http.StatusOK {
		writeError(w, status, msg)
		return
	}

	if err := scopedStore(h.store, r).CreatePipeline(p); err != nil {
		if errors.Is(err, store.ErrDuplicatePipelineID) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		// The store's text names constraints and other rows; it is for
		// the log, not for the caller.
		log.Printf("import pipeline: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save the imported pipeline")
		return
	}
	h.afterCreate(r, p, "imported")
	writeJSON(w, http.StatusCreated, p)
}

func (h *PipelineHandler) Clone(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	orig, ok := pipelineToRead(w, r, h.store, id)
	if !ok {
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

	if status, msg := h.checkNew(r, &clone); status != http.StatusOK {
		writeError(w, status, msg)
		return
	}

	// Retried on the store's own uniqueness check rather than looked up
	// first, so two clones at once cannot take the same slug.
	scoped := scopedStore(h.store, r)
	var err error
	for _, slug := range cloneSlugs(orig.PipelineID) {
		clone.PipelineID = slug
		if err = scoped.CreatePipeline(&clone); !errors.Is(err, store.ErrDuplicatePipelineID) {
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
	h.afterCreate(r, &clone, "cloned from "+orig.Name)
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
	p, ok := pipelineToRead(w, r, h.store, id)
	if !ok {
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
	p, ok := pipelineToRead(w, r, h.store, id)
	if !ok {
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
