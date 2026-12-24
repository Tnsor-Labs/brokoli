package api

// Generators: pipelines that make pipelines (ADR-050 phase 4, #970).
//
// The engine runs a generator like any pipeline and hands what it returned
// to ApplyPipelines, which saves through the same code an edit does. Three
// things decide what it may do:
//
//   - It acts as the person who last saved the generator, with the
//     permissions that person holds at that moment, checked the way their own
//     request would be. A generator does not outlive its author's access.
//   - It acts only for the definition that person saved. One that changed
//     another way, or a run of an older version, is refused.
//   - Everything is checked before anything is saved, so a mistake in one
//     pipeline changes none. A failure while saving can leave some done;
//     running the generator again finishes, since what already matches is
//     left alone.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

// generators serves ApplyPipelines and what the API shows of it.
type generators struct {
	ph    *PipelineHandler
	gs    *GeneratorStore
	users *UserStore
	// changes proposes what is not applied; nil where change requests are
	// unavailable.
	changes *changeRequestsAPI
	gate    func(models.Permission) func(http.Handler) http.Handler

	// applying keeps two applies for one generator in this process apart,
	// and GeneratorStore.lock those of several processes. claimRun decides
	// which of two runs counts.
	applying sync.Map // generator ID -> *sync.Mutex
}

var _ engine.PipelineApplier = (*generators)(nil)

func registerGeneratorRoutes(r chi.Router, g *generators, e *engine.Engine) {
	g.ph.generators = g.gs
	if e != nil {
		e.PipelineApplier, e.Generators = g, g.gs
	}
	r.Get("/pipelines/{id}/generated", g.listGenerated)
	r.Get("/pipelines/{id}/generator", g.getGenerator)
}

// applyTimeout bounds one apply for a worker, which goes on when the worker
// stops waiting for the answer.
const applyTimeout = 10 * time.Minute

// ApplyForWorker answers a worker that sends what the generator of run runID
// returned; engine.ServerApplier is the other end. A distribution whose
// workers run elsewhere serves it, sets extensions.Registry.AppliesForWorkers,
// and must check before calling it that the worker holds the run. e is the
// API server's engine.
//
// 200 carries a reply, which may say that nothing was applied. 400, 409 and
// 413 mean that sending the same again is no use.
func ApplyForWorker(w http.ResponseWriter, r *http.Request, e *engine.Engine, runID string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, engine.MaxGeneratorResult))
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			writeError(w, http.StatusRequestEntityTooLarge, "the generator's result is too large")
			return
		}
		writeError(w, http.StatusBadRequest, "the generator's result could not be read")
		return
	}
	// Stopping halfway because the connection dropped would only leave the
	// rest to the next attempt.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), applyTimeout)
	defer cancel()
	reply, err := e.ApplyForWorker(ctx, runID, body)
	switch {
	case errors.Is(err, engine.ErrBadGeneratorResult):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, engine.ErrNotApplicable):
		writeError(w, http.StatusConflict, err.Error())
	case err != nil:
		log.Printf("apply for a worker, run %q: %v", runID, err) // #nosec G706 -- quoted with %q
		writeError(w, http.StatusInternalServerError, "could not apply the generator's result")
	default:
		writeJSON(w, http.StatusOK, json.RawMessage(reply))
	}
}

// --- who a generator acts as

// noteGenerator records r's caller as the author of generator p, just saved
// over before (nil for a new one). Pausing or resuming one does not make it
// the caller's.
func (h *PipelineHandler) noteGenerator(r *http.Request, before, p *models.Pipeline) {
	if h.generators == nil || !engine.IsGenerator(p) {
		return
	}
	digest, err := definitionDigest(p)
	if err == nil {
		if before != nil && before.Enabled != p.Enabled {
			if was, _ := definitionDigest(before); was == digest {
				return
			}
		}
		id, name, kind, _ := who(r)
		err = h.generators.setAuthor(p.ID, generatorAuthor{UserID: id, Name: name, Kind: kind, Definition: digest})
	}
	if err != nil {
		// Its runs are refused until it is saved again, and say so.
		log.Printf("record who saved generator %q: %v", p.ID, err) // #nosec G706 -- quoted with %q
	}
}

// SetGeneratorAuthor makes the generator p, as it was just stored, act for the
// person userID. A distribution calls it after saving a pipeline itself, such
// as one deployed from a repository, for whoever answers for that. e is the
// API server's engine. A pipeline that is no generator is left alone.
//
// The person's access is checked on every run, not here.
func SetGeneratorAuthor(e *engine.Engine, p *models.Pipeline, userID string) error {
	if !engine.IsGenerator(p) {
		return nil
	}
	g, ok := e.PipelineApplier.(*generators)
	if !ok {
		return errors.New("this process does not apply generators' results")
	}
	digest, err := definitionDigest(p)
	if err != nil {
		return err
	}
	author := generatorAuthor{UserID: userID, Kind: UserKindPerson, Definition: digest}
	if g.users != nil {
		if user, err := g.users.GetUserByID(userID); err == nil {
			author.Name = user.Username
		}
	}
	return g.gs.setAuthor(p.ID, author)
}

// managedByGenerator says that p is a generator's to change, or "" when it
// is not.
func (h *PipelineHandler) managedByGenerator(p *models.Pipeline) string {
	if p.Source != models.PipelineSourceGenerated || h.generators == nil {
		return ""
	}
	from, err := h.generators.origin(p.ID)
	if err != nil {
		log.Printf("read what generated pipeline %q: %v", p.ID, err) // #nosec G706 -- quoted with %q
		return "This pipeline is made by a generator, which could not be read. Try again."
	}
	if from == nil {
		return ""
	}
	return "This pipeline is made by a generator. Change the generator instead."
}

// actAs is the request the generator's author would make now to change
// pipelines in its workspace.
func (g *generators) actAs(ctx context.Context, gen *models.Pipeline) (*http.Request, error) {
	author, err := g.gs.author(gen.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("nobody has saved this generator through Brokoli, so there is no one it may act for; open it and save it")
	}
	if err != nil {
		return nil, fmt.Errorf("read who saved the generator: %w", err)
	}
	digest, err := definitionDigest(gen)
	if err != nil {
		return nil, err
	}
	if digest != author.Definition {
		return nil, errors.New("the generator is not the one its author last saved: it changed since this run started, or was changed outside Brokoli. " +
			"Run it again, and if that does not help, save it")
	}
	if g.users == nil {
		return nil, errors.New("this server has no user accounts, so there is no one a generator may act for")
	}
	if author.UserID == "" || author.Kind != UserKindPerson {
		return nil, errors.New("a generator acts for the person who last saved it, and it was not saved by a person")
	}
	user, err := g.users.GetUserByID(author.UserID)
	if err != nil || g.users.kindOf(author.UserID) != UserKindPerson {
		name := author.Name
		if name == "" {
			name = author.UserID
		}
		return nil, fmt.Errorf("the generator was last saved by %s, who has no user account here; someone who may change these pipelines must save it", name)
	}
	claims := personClaims(user)
	if gen.OrgID != "" && UserWorkspaceResolverFunc != nil {
		// Someone in several organizations acts here in the generator's.
		// Their workspaces, checked below, decide whether they still may.
		claims["org_id"] = gen.OrgID
	}
	workspace := gen.WorkspaceID
	if workspace == "" {
		workspace = models.DefaultWorkspaceID
	}
	r, refusal := requestWithClaims(ctx, claims, workspace, gen.ID)
	if r == nil {
		return nil, fmt.Errorf("the generator acts for %s: %s", user.Username, refusal)
	}
	if !RequestScope(r).Acts(gen.OrgID, gen.WorkspaceID) {
		return nil, fmt.Errorf("%s, who last saved this generator, no longer belongs to its workspace", user.Username)
	}
	return r, nil
}

// allow asks the route gate whether r's caller holds perm.
func (g *generators) allow(r *http.Request, perm models.Permission) error {
	allowed := false
	answer := &discardResponse{header: http.Header{}}
	g.gate(perm)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { allowed = true })).ServeHTTP(answer, r)
	if allowed {
		return nil
	}
	_, name, _, _ := who(r)
	return fmt.Errorf("%s, who last saved this generator, does not have the permission %s", name, perm)
}

// discardResponse is where a permission gate writes a refusal nobody reads.
type discardResponse struct{ header http.Header }

func (d *discardResponse) Header() http.Header         { return d.header }
func (d *discardResponse) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardResponse) WriteHeader(int)             {}

// --- applying

// plannedPipeline is one returned pipeline, checked and matched with the one
// its key already has.
type plannedPipeline struct {
	key      string
	proposed *models.Pipeline
	webhook  webhookChange
	output   string
	existing *models.Pipeline   // nil when it must be created
	record   *generatedPipeline // nil likewise
}

// ApplyPipelines implements engine.PipelineApplier.
func (g *generators) ApplyPipelines(ctx context.Context, req engine.ApplyPipelinesRequest) ([]engine.GeneratedChange, error) {
	gen := req.Generator
	lock, _ := g.applying.LoadOrStore(gen.ID, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	// Each apply on Postgres holds a connection for its lock and needs
	// others to work with.
	select {
	case applySlots <- struct{}{}:
		defer func() { <-applySlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	unlock, err := g.gs.lock(ctx, gen.ID)
	if err != nil {
		return nil, fmt.Errorf("wait for another run of this generator: %w", err)
	}
	defer unlock()

	r, err := g.actAs(ctx, gen)
	if err != nil {
		return nil, err
	}
	request, err := requestDigest(req)
	if err != nil {
		return nil, err
	}
	if changes, ok, err := g.gs.answer(gen.ID, req.RunID, request); err != nil {
		return nil, fmt.Errorf("read what this run applied before: %w", err)
	} else if ok {
		return changes, nil
	}
	made, err := g.gs.madeBy(gen.ID)
	if err != nil {
		return nil, fmt.Errorf("read what the generator made before: %w", err)
	}
	plan, err := g.plan(r, req, made)
	if err != nil {
		return nil, err
	}
	if ok, err := g.gs.claimRun(gen.ID, req.RunID, req.StartedAt); err != nil {
		return nil, fmt.Errorf("record the run: %w", err)
	} else if !ok {
		return nil, errors.New("a run of this generator that started later has already applied its pipelines")
	}

	var changes []engine.GeneratedChange
	returned := make(map[string]bool, len(plan))
	for _, p := range plan {
		returned[p.key] = true
		if err := ctx.Err(); err != nil {
			return changes, err
		}
		change, err := g.applyOne(r, req, p)
		if err != nil {
			return changes, fmt.Errorf("key %q: %w", p.key, err)
		}
		changes = append(changes, change)
	}
	for i := range made {
		if returned[made[i].Key] || made[i].RetiredAt != nil {
			continue
		}
		change, err := g.retire(r, req, &made[i])
		if err != nil {
			return changes, fmt.Errorf("key %q: %w", made[i].Key, err)
		}
		if change != nil {
			changes = append(changes, *change)
		}
	}

	counts := map[string]any{"run": req.RunID}
	for _, c := range changes {
		n, _ := counts[c.Action].(int)
		counts[c.Action] = n + 1
	}
	AuditLog(r, "generate", "pipeline", gen.ID, nil, counts)
	if err := g.gs.saveAnswer(gen.ID, req.RunID, request, changes); err != nil {
		// Asked again, the run would be told that nothing changed.
		log.Printf("record what run %q applied: %v", req.RunID, err) // #nosec G706 -- quoted with %q
	}
	return changes, nil
}

// maxApplies is how many generators apply at once in this process.
const maxApplies = 4

var applySlots = make(chan struct{}, maxApplies)

// requestDigest identifies what a run asked for.
func requestDigest(req engine.ApplyPipelinesRequest) (string, error) {
	data, err := json.Marshal([]any{req.Review, req.MaxNodes, req.InputFingerprint, req.Pipelines})
	if err != nil {
		return "", fmt.Errorf("read the pipelines: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// maxReportedErrors bounds the pipelines a refusal lists.
const maxReportedErrors = 10

// plan reads and checks every returned pipeline. It changes nothing, and
// refuses them all when one is wrong.
func (g *generators) plan(r *http.Request, req engine.ApplyPipelinesRequest, made []generatedPipeline) ([]plannedPipeline, error) {
	records := make(map[string]*generatedPipeline, len(made))
	for i := range made {
		records[made[i].Key] = &made[i]
	}
	var plan []plannedPipeline
	var problems []string
	needs := map[models.Permission]bool{}
	for _, item := range req.Pipelines {
		p, err := g.planOne(r, req, item, records[item.Key])
		if err != nil {
			problems = append(problems, fmt.Sprintf("key %q: %v", item.Key, err))
			continue
		}
		if p.existing == nil {
			needs[models.PermPipelinesCreate] = true
		} else {
			needs[models.PermPipelinesEdit] = true
		}
		plan = append(plan, p)
	}
	if len(problems) > 0 {
		more := ""
		if len(problems) > maxReportedErrors {
			more = fmt.Sprintf("\nand %d more", len(problems)-maxReportedErrors)
			problems = problems[:maxReportedErrors]
		}
		return nil, fmt.Errorf("nothing was applied:\n%s%s", strings.Join(problems, "\n"), more)
	}
	if len(made) > 0 {
		needs[models.PermPipelinesEdit] = true // to retire
	}
	for perm := range needs {
		if err := g.allow(r, perm); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func (g *generators) planOne(r *http.Request, req engine.ApplyPipelinesRequest, item engine.GeneratedPipeline, record *generatedPipeline) (plannedPipeline, error) {
	p := plannedPipeline{key: item.Key, webhook: webhookChangeIn(item.Definition)}
	doc, err := models.DecodePipelineStrict(bytes.NewReader(item.Definition))
	if err != nil {
		return p, err
	}
	switch {
	case doc.Draft:
		return p, errors.New("a generated pipeline cannot be a draft")
	case engine.IsGenerator(doc):
		return p, errors.New("a generated pipeline cannot be a generator")
	case engine.NodeCount(doc) > req.MaxNodes:
		return p, fmt.Errorf("it has %d nodes and 'max_nodes' is %d", engine.NodeCount(doc), req.MaxNodes)
	}
	doc.Source = models.PipelineSourceGenerated
	doc.WebhookToken = "" // a secret: made here when asked for, never by the generator
	engine.ArrangeStacked(doc)

	if record != nil {
		existing, err := scopedStore(g.ph.store, r).PipelineToChange(record.PipelineID)
		switch {
		case err == nil:
			p.existing, p.record = existing, record
			doc = asVersionOf(existing, doc)
		case !errors.Is(err, store.ErrNotVisible):
			return p, err
		}
	}
	if p.existing == nil {
		doc.ID = ""
		doc.PipelineID = generatedPipelineID(req.Generator, item.Key)
	}
	p.proposed = doc
	if v := validateProposed(doc, g.ph.executors); !v.Valid {
		return p, errors.New(strings.Join(v.Errors, "; "))
	}
	p.output, err = definitionDigest(doc)
	return p, err
}

var plainKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// generatedPipelineID is the pipeline_id of a key's pipeline. A key that
// cannot be part of one as it is gets a digest, so two keys never share a
// pipeline_id.
func generatedPipelineID(gen *models.Pipeline, key string) string {
	base := gen.PipelineID
	if base == "" {
		base = slugFromName(gen.Name)
	}
	if plainKey.MatchString(key) {
		return base + "." + key
	}
	sum := sha256.Sum256([]byte(key))
	return strings.TrimSuffix(base+"."+slugFromName(key), ".") + "~" + hex.EncodeToString(sum[:4])
}

func (g *generators) applyOne(r *http.Request, req engine.ApplyPipelinesRequest, p plannedPipeline) (engine.GeneratedChange, error) {
	change := engine.GeneratedChange{Key: p.key, Name: p.proposed.Name}
	message := fmt.Sprintf("generated by %s, run %s", req.Generator.Name, req.RunID)
	record := &generatedPipeline{GeneratorID: req.Generator.ID, Key: p.key}
	if p.record != nil {
		record = p.record
	}
	before := *record
	record.Output, record.InputFingerprint, record.RunID, record.UpdatedAt = p.output, req.InputFingerprint, req.RunID, time.Now().UTC()

	if p.existing == nil {
		if req.Review {
			// There is nothing to compare it with, so it waits paused.
			p.proposed.Enabled = false
			change.Detail = "paused until someone enables it"
		}
		created, err := g.create(r, p, message)
		if err != nil {
			return change, err
		}
		record.PipelineID, record.ChangeRequestID, record.RetiredAt = created.ID, "", nil
		change.PipelineID, change.Action = created.PipelineID, engine.GeneratedCreated
		return change, g.gs.save(record)
	}

	existing := p.existing
	change.PipelineID = existing.PipelineID
	p.proposed.Enabled = existing.Enabled
	if before.RetiredAt != nil {
		// The key is back.
		record.RetiredAt = nil
		if req.Review {
			change.Detail = "no longer retired; paused until someone enables it"
		} else {
			p.proposed.Enabled = before.WasEnabled
			change.Detail = "no longer retired"
		}
	}
	current, err := definitionDigest(existing)
	if err != nil {
		return change, err
	}
	if current == p.output {
		g.withdraw(r, existing, record, "the generator returned the current definition again")
		change.Action = engine.GeneratedUnchanged
		if p.proposed.Enabled != existing.Enabled {
			if err := g.update(r, existing, p, message); err != nil {
				return change, err
			}
			change.Action = engine.GeneratedUpdated
		}
		return change, g.gs.save(record)
	}

	// Held before, for this same definition: the person's answer stands.
	if before.Output == p.output && before.ChangeRequestID != "" && g.changes != nil {
		cr, err := g.changes.cs.get(existing.ID, before.ChangeRequestID)
		if err != nil && !errors.Is(err, ErrChangeNotFound) {
			return change, err
		}
		if err == nil && cr.Status == ChangeDeclined {
			change.Action = engine.GeneratedDeclined
			return change, g.gs.save(record)
		}
		if err == nil && cr.Status == ChangeOpen && cr.BaseVersion == g.changes.currentVersion(existing.ID) {
			change.Action, change.Detail = engine.GeneratedProposed, "change request "+cr.ID+" is still open"
			return change, g.gs.save(record)
		}
	}

	description := ""
	nondeterministic := req.InputFingerprint != "" && before.InputFingerprint == req.InputFingerprint && before.Output != p.output
	switch {
	case nondeterministic:
		description = "The generator returned a different definition for the same input, so it is not deterministic. Check what changed before you apply this."
	case req.Review:
		description = "This generator's changes are reviewed before they are applied."
	}
	if description == "" {
		g.withdraw(r, existing, record, "a newer definition was applied")
		if err := g.update(r, existing, p, message); err != nil {
			return change, err
		}
		change.Action = engine.GeneratedUpdated
		return change, g.gs.save(record)
	}

	if g.changes == nil {
		return change, errors.New("the change must be reviewed, and change requests are unavailable on this server")
	}
	g.withdraw(r, existing, record, "a newer definition was proposed")
	cr, err := g.changes.propose(r, existing, p.proposed, "Generated by "+clip(req.Generator.Name, 150), description)
	if err != nil {
		return change, fmt.Errorf("record the change request: %w", err)
	}
	record.ChangeRequestID = cr.ID
	change.Action, change.Detail = engine.GeneratedProposed, "change request "+cr.ID
	if nondeterministic {
		change.Detail += "; the input did not change, so the generator is not deterministic"
	}
	return change, g.gs.save(record)
}

func clip(s string, n int) string {
	if runes := []rune(s); len(runes) > n {
		return string(runes[:n])
	}
	return s
}

func (g *generators) create(r *http.Request, p plannedPipeline, message string) (*models.Pipeline, error) {
	status, msg := g.ph.saveNewAs(r, p.proposed, p.webhook, message)
	if status == http.StatusCreated {
		return p.proposed, nil
	}
	if status != http.StatusConflict {
		return nil, errors.New(msg)
	}
	// A run that stopped between saving the pipeline and recording it left
	// one that no generator is known to have made. Anything else with this
	// pipeline_id is someone else's.
	taken, err := scopedStore(g.ph.store, r).PipelineInWorkspace(p.proposed.PipelineID)
	if err != nil {
		return nil, errors.New(msg)
	}
	from, err := g.gs.origin(taken.ID)
	if err != nil {
		return nil, err
	}
	if taken.Source != models.PipelineSourceGenerated || from != nil {
		return nil, fmt.Errorf("the pipeline_id %q belongs to another pipeline (%s)", taken.PipelineID, taken.Name)
	}
	enabled := p.proposed.Enabled
	p.proposed = asVersionOf(taken, p.proposed)
	p.proposed.Enabled = enabled
	return taken, g.update(r, taken, p, message)
}

func (g *generators) update(r *http.Request, existing *models.Pipeline, p plannedPipeline, message string) error {
	if _, status, msg := g.ph.saveUpdate(r, existing, p.proposed, message, p.webhook); status != http.StatusOK {
		return errors.New(msg)
	}
	return nil
}

// retire pauses the pipeline of a key the generator no longer returns. Its
// history stays, and it comes back with its key. It answers nil when the
// pipeline is gone already.
func (g *generators) retire(r *http.Request, req engine.ApplyPipelinesRequest, record *generatedPipeline) (*engine.GeneratedChange, error) {
	existing, err := scopedStore(g.ph.store, r).PipelineToChange(record.PipelineID)
	if errors.Is(err, store.ErrNotVisible) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g.withdraw(r, existing, record, "the generator no longer returns this pipeline")
	now := time.Now().UTC()
	record.WasEnabled, record.RetiredAt, record.RunID, record.UpdatedAt = existing.Enabled, &now, req.RunID, now
	if existing.Enabled {
		paused := *existing
		paused.Enabled = false
		message := fmt.Sprintf("retired by %s, run %s", req.Generator.Name, req.RunID)
		if err := g.update(r, existing, plannedPipeline{proposed: &paused}, message); err != nil {
			return nil, err
		}
	}
	return &engine.GeneratedChange{Key: record.Key, PipelineID: existing.PipelineID, Name: existing.Name,
		Action: engine.GeneratedRetired, Detail: "paused; its history is kept"}, g.gs.save(record)
}

// withdraw closes the change request record still has open, which no longer
// says what the generator wants.
func (g *generators) withdraw(r *http.Request, p *models.Pipeline, record *generatedPipeline, reason string) {
	if record.ChangeRequestID == "" || g.changes == nil {
		return
	}
	id, name, _, _ := who(r)
	if _, err := g.changes.cs.decide(record.ChangeRequestID, ChangeDeclined, id, name, reason, 0); err != nil {
		log.Printf("withdraw change request %s of pipeline %q: %v", record.ChangeRequestID, p.ID, err) // #nosec G706 -- our own id, and %q
	}
	record.ChangeRequestID = ""
}

// --- what the API shows

// GeneratedPipelineInfo is one pipeline of a generator.
type GeneratedPipelineInfo struct {
	ID               string     `json:"id"`
	PipelineID       string     `json:"pipeline_id"`
	Name             string     `json:"name"`
	Enabled          bool       `json:"enabled"`
	Key              string     `json:"key"`
	RunID            string     `json:"run_id"`
	InputFingerprint string     `json:"input_fingerprint,omitempty"`
	ChangeRequestID  string     `json:"change_request_id,omitempty"`
	UpdatedAt        time.Time  `json:"updated_at"`
	RetiredAt        *time.Time `json:"retired_at,omitempty"`
}

func (rec *generatedPipeline) info(pipelineID, name string, enabled bool) GeneratedPipelineInfo {
	return GeneratedPipelineInfo{
		ID: rec.PipelineID, PipelineID: pipelineID, Name: name, Enabled: enabled, Key: rec.Key, RunID: rec.RunID,
		InputFingerprint: rec.InputFingerprint, ChangeRequestID: rec.ChangeRequestID, UpdatedAt: rec.UpdatedAt, RetiredAt: rec.RetiredAt,
	}
}

// keepOpenChanges leaves out the change requests a person has decided. The
// generator's next run is what forgets them.
func (g *generators) keepOpenChanges(made []GeneratedPipelineInfo) error {
	if g.changes == nil || !slices.ContainsFunc(made, func(m GeneratedPipelineInfo) bool { return m.ChangeRequestID != "" }) {
		return nil
	}
	ids := make([]string, len(made))
	for i := range made {
		ids[i] = made[i].ChangeRequestID
	}
	open, err := g.changes.cs.openAmong(ids)
	if err != nil {
		return err
	}
	for i := range made {
		if !open[made[i].ChangeRequestID] {
			made[i].ChangeRequestID = ""
		}
	}
	return nil
}

func (g *generators) listGenerated(w http.ResponseWriter, r *http.Request) {
	gen, ok := pipelineToRead(w, r, g.ph.store, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	// Its pipelines are in its own workspace, so whoever may read it may
	// read them.
	made, err := g.gs.describe(gen)
	if err == nil {
		err = g.keepOpenChanges(made)
	}
	if err != nil {
		log.Printf("list generated pipelines: %v", err)
		writeError(w, http.StatusInternalServerError, "could not list the generated pipelines")
		return
	}
	writeJSON(w, http.StatusOK, made)
}

// getGenerator says which generator made a pipeline.
func (g *generators) getGenerator(w http.ResponseWriter, r *http.Request) {
	p, ok := pipelineToRead(w, r, g.ph.store, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	rec, err := g.gs.origin(p.ID)
	if err != nil {
		log.Printf("read a pipeline's generator: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the generator")
		return
	}
	if rec == nil {
		writeError(w, http.StatusNotFound, "no generator made this pipeline")
		return
	}
	gen, err := scopedStore(g.ph.store, r).Pipeline(rec.GeneratorID)
	if err != nil {
		writeError(w, http.StatusNotFound, "no generator made this pipeline")
		return
	}
	info := []GeneratedPipelineInfo{rec.info(p.PipelineID, p.Name, p.Enabled)}
	if err := g.keepOpenChanges(info); err != nil {
		log.Printf("read a generated pipeline's change request: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the generator")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generator": map[string]string{"id": gen.ID, "pipeline_id": gen.PipelineID, "name": gen.Name},
		"generated": info[0],
	})
}
