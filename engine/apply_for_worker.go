package engine

// Generators on workers (#1149). A worker that runs another server's
// pipelines cannot save any: that takes a person's permissions, which only
// the server can check. It sends what the generator returned, for the run it
// holds, and the server applies that.
//
// Of the request the server believes only the returned pipelines. Which
// generator ran, its settings, its author and when the run started come from
// the server's own records.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// MaxGeneratorResult is the most bytes a worker may send for one run.
const MaxGeneratorResult = 32 << 20

var (
	// ErrNotApplicable refuses a result for a run that cannot have one: it
	// does not exist, is not running, or is not a generator's.
	ErrNotApplicable = errors.New("this run cannot apply pipelines")
	// ErrBadGeneratorResult refuses a result that cannot be read.
	ErrBadGeneratorResult = errors.New("the generator's result cannot be read")
	// ErrGeneratorsNotOnWorkers refuses to start a generator that would go to
	// a worker, on a server that takes no results from them.
	ErrGeneratorsNotOnWorkers = errors.New("this server hands its runs to workers and does not apply pipelines for them, so a generator cannot run here")
)

// generatorResult is what a worker sends.
type generatorResult struct {
	InputFingerprint string              `json:"input_fingerprint,omitempty"`
	Pipelines        []GeneratedPipeline `json:"pipelines"`
}

// generatorReply answers it. Error says why the apply failed; Changes are
// then those made before it did.
type generatorReply struct {
	Changes []GeneratedChange `json:"changes"`
	Error   string            `json:"error,omitempty"`
}

// GeneratorsSupported reports whether a generator that starts here can save
// its pipelines, where its run executes.
func (e *Engine) GeneratorsSupported() bool {
	return e.PipelineApplier != nil && !e.generatorsRefused()
}

// generatorsRefused reports whether runs go to workers and this deployment
// does not apply for them.
func (e *Engine) generatorsRefused() bool {
	if e.JobQueue == nil || e.AppliesForWorkers {
		return false
	}
	_, local := e.JobQueue.(extensions.ProcessLocalJobQueue)
	return !local
}

// ApplyForWorker applies what a worker sent for runID, and returns the reply
// to send back. A result that was refused or failed is a reply too; an error
// means the worker's message was not one to answer.
//
// The caller must have checked that the worker holds the run.
func (e *Engine) ApplyForWorker(ctx context.Context, runID string, body []byte) ([]byte, error) {
	if e.PipelineApplier == nil {
		return nil, fmt.Errorf("%w: this server cannot save pipelines", ErrNotApplicable)
	}
	if len(body) > MaxGeneratorResult {
		return nil, fmt.Errorf("%w: it is over %d bytes", ErrBadGeneratorResult, MaxGeneratorResult)
	}
	var result generatorResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadGeneratorResult, err)
	}
	req, cfg, err := e.applyRequestFor(runID)
	if err != nil {
		return nil, err
	}
	req.InputFingerprint = result.InputFingerprint

	// The same checks as on the worker, which may not have made them.
	rows := make([]common.DataRow, len(result.Pipelines))
	for i, p := range result.Pipelines {
		rows[i] = common.DataRow{"key": p.Key, "pipeline": string(p.Definition)}
	}
	var reply generatorReply
	req.Pipelines, err = generatedPipelines(&common.DataSet{Rows: rows}, cfg)
	if err == nil {
		reply.Changes, err = e.PipelineApplier.ApplyPipelines(ctx, req)
	}
	if err != nil {
		reply.Error = err.Error()
	}
	return json.Marshal(reply)
}

// applyRequestFor is the request of a run as the server knows it, without
// what the generator returned.
func (e *Engine) applyRequestFor(runID string) (req ApplyPipelinesRequest, cfg applyPipelinesConfig, err error) {
	run, err := e.store.GetRun(runID)
	if errors.Is(err, sql.ErrNoRows) {
		return req, cfg, fmt.Errorf("%w: it does not exist", ErrNotApplicable)
	}
	if err != nil {
		return req, cfg, fmt.Errorf("read the run: %w", err)
	}
	if run.Status != models.RunStatusRunning || run.StartedAt == nil {
		return req, cfg, fmt.Errorf("%w: it is %s", ErrNotApplicable, run.Status)
	}
	gen, err := e.resolvePipelineForRun(run.PipelineID, run.PipelineVersion)
	if err != nil {
		return req, cfg, err
	}
	live, err := e.store.GetPipeline(run.PipelineID)
	if err != nil {
		return req, cfg, fmt.Errorf("read the generator: %w", err)
	}
	// What the run does is its version's; where it belongs is not versioned.
	gen.ID, gen.OrgID, gen.WorkspaceID = live.ID, live.OrgID, live.WorkspaceID

	for _, n := range gen.Nodes {
		if n.Type != models.NodeTypeApplyPipelines {
			continue
		}
		if cfg, err = parseApplyPipelinesConfig(n.Config); err != nil {
			return req, cfg, fmt.Errorf("%w: %v", ErrNotApplicable, err)
		}
		return ApplyPipelinesRequest{
			Generator: gen, RunID: run.ID, StartedAt: *run.StartedAt, Review: cfg.review, MaxNodes: cfg.maxNodes,
		}, cfg, nil
	}
	return req, cfg, fmt.Errorf("%w: its pipeline is not a generator", ErrNotApplicable)
}

// ServerApplier is a worker's PipelineApplier: the server saves.
type ServerApplier struct {
	// Send gives the server the result of a run and returns its reply,
	// ApplyForWorker's. An error that is not extensions.ErrResultRefused is
	// taken for a lost message, and the result is sent again: the server
	// gives a run it has applied the same reply.
	Send extensions.GeneratorResultSender
	// Wait is how long to wait before sending again, by attempt. Nil waits
	// 1, 2, 4, 8 and 16 seconds and then gives up.
	Wait []time.Duration
}

var _ PipelineApplier = ServerApplier{}

// ApplyPipelines implements PipelineApplier.
func (a ServerApplier) ApplyPipelines(ctx context.Context, req ApplyPipelinesRequest) ([]GeneratedChange, error) {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generatorResult{InputFingerprint: req.InputFingerprint, Pipelines: req.Pipelines}); err != nil {
		return nil, fmt.Errorf("encode the pipelines: %w", err)
	}
	if body.Len() > MaxGeneratorResult {
		return nil, fmt.Errorf("the generator returned %d MB of pipelines, and a server takes at most %d MB from a worker; nothing was applied",
			body.Len()>>20, MaxGeneratorResult>>20)
	}
	wait := a.Wait
	if wait == nil {
		wait = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	}
	for attempt := 0; ; attempt++ {
		answer, err := a.Send(ctx, req.RunID, body.Bytes())
		var reply generatorReply
		if err == nil {
			err = json.Unmarshal(answer, &reply)
		}
		switch {
		case err == nil && reply.Error != "":
			return reply.Changes, errors.New(reply.Error)
		case err == nil:
			return reply.Changes, nil
		case errors.Is(err, extensions.ErrResultRefused) || attempt == len(wait):
			return nil, fmt.Errorf("send the pipelines to the server: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait[attempt]):
		}
	}
}
