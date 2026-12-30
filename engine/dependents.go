package engine

// Starting what depends on a finished run: the pipelines with a trigger
// dependency on it, and the generators that read what it wrote.

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"log"

	"github.com/google/uuid"

	"github.com/Tnsor-Labs/brokoli/models"
)

// StartDependents starts what depends on a run that another process
// finished, in the background. The host of remote workers calls it when a
// worker reports the end of a run. Calling it again for the same run starts
// nothing more.
//
// finished needs an ID, a PipelineID, a terminal Status and, for a run that
// a call node started, its ParentRunID.
func (e *Engine) StartDependents(finished *models.Run) {
	if finished != nil {
		e.goBG(func() { e.fanOut(finished) })
	}
}

// startDependents is StartDependents for a run that ended in this engine.
// Every path that finishes a run calls it.
func (e *Engine) startDependents(finished *models.Run) {
	if !e.NoFanOut {
		e.StartDependents(finished)
	}
}

// fanOut considers only pipelines in the organization of the finished run's
// pipeline: the last line of defense if save-time validation is bypassed.
func (e *Engine) fanOut(finished *models.Run) {
	switch finished.Status {
	case models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusCancelled:
	default: // nothing can depend on a run that has not run to an end
		return
	}
	upstream, err := e.store.GetPipeline(finished.PipelineID)
	if err != nil {
		log.Printf("trigger-mode: cannot resolve upstream %s: %v", finished.PipelineID, err)
		return
	}
	if upstream.Overlap != "" && upstream.Overlap != models.OverlapAllow {
		defer e.nextTurn(upstream.ID)
	}
	deps, err := e.store.ListPipelineDepsByOrg(upstream.OrgID)
	if err != nil {
		log.Printf("trigger-mode: list deps for org %s: %v", upstream.OrgID, err)
		return
	}
	if finished.Status == models.RunStatusSuccess {
		e.fireInputWatchers(finished, upstream, deps)
	}
	for i := range deps {
		if hasTriggerOn(&deps[i], finished.PipelineID, finished.Status) {
			id := deps[i].ID
			e.goBG(func() { e.startDependent(id, finished.ID) })
		}
	}
}

// startDependent runs a pipeline because the run finishedRunID ended, unless
// it already has.
func (e *Engine) startDependent(pipelineID, finishedRunID string) {
	opts := RunOptions{
		RunID:       dependentRunID(finishedRunID, pipelineID),
		TriggeredBy: &models.RunAttribution{Kind: models.RunTriggerKindDependency},
	}
	if e.runExists(opts.RunID) {
		return
	}
	var err error
	switch {
	case e.StartRun != nil:
		err = e.StartRun(pipelineID, opts)
	case e.JobQueue != nil:
		_, err = e.RunPipelineAsyncOpts(pipelineID, opts)
	default:
		_, err = e.RunPipelineOpts(pipelineID, opts)
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrEngineClosed), errors.Is(err, ErrPipelineIsDraft):
		// Shutting down, or somebody is still building the dependent.
	case e.runExists(opts.RunID):
		// The run failed and says why itself, or another process created
		// it first.
	default:
		log.Printf("trigger-mode: start %s after run %s: %v", pipelineID, finishedRunID, err)
	}
}

func (e *Engine) runExists(id string) bool {
	_, err := e.store.GetRun(id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("trigger-mode: look up run %s: %v", id, err)
	}
	return err == nil
}

// dependentRunID is the ID of the one run of a pipeline that the end of
// another run starts. Run history is ordered by ID, so it keeps the
// timestamp of the finished run's.
func dependentRunID(finishedRunID, pipelineID string) string {
	sum := sha256.Sum256([]byte(finishedRunID + "\x00" + pipelineID))
	id := uuid.UUID(sum[:16])
	if finished, err := uuid.Parse(finishedRunID); err == nil && finished.Version() == 7 {
		copy(id[:6], finished[:6])
	}
	id[6] = 0x70 | id[6]&0x0f // version 7
	id[8] = 0x80 | id[8]&0x3f // RFC 9562 variant
	return id.String()
}
