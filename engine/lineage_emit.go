package engine

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
)

// Emitting run lifecycle events to a lineage catalogue.
//
// Emission is best effort and logged. A catalogue being down must not
// fail a run: the run is the product, and lineage is a report about it.

// Runner.Execute reports, so every way to start a run is covered, and
// endedWithoutRunner reports the runs that end while nothing executes them.
// The events go out in the background: a slow catalogue must not hold up a
// run, nor the slot it runs in.

const (
	// lineageSenders is how many events go to the catalogue at once.
	lineageSenders = 8
	// maxLineageWaiting is how many may wait for that. More are dropped: a
	// catalogue that hangs would otherwise collect them without end.
	maxLineageWaiting = 1000
)

// lineageQueue sends events in the background, a run's end after its start.
type lineageQueue struct {
	slots    chan struct{}
	waiting  atomic.Int64
	starting sync.Map // run ID -> chan struct{}, closed once its start was sent
}

func newLineageQueue() *lineageQueue {
	return &lineageQueue{slots: make(chan struct{}, lineageSenders)}
}

// reportRunStart tells the catalogue that run began, and what it reads and
// writes. A run that never finishes is then still seen as one that started.
func (e *Engine) reportRunStart(pipe *models.Pipeline, run *models.Run) {
	if e.Lineage == nil || pipe == nil {
		return
	}
	runID, sent := run.ID, make(chan struct{})
	e.lineage.starting.Store(runID, sent)
	done := func() {
		e.lineage.starting.CompareAndDelete(runID, sent)
		close(sent)
	}
	if !e.sendLineage(runID, "start", nil, done, func() error {
		inputs, outputs := lineageDatasets(pipe)
		return e.Lineage.EmitRunStart(pipe.ID, pipe.Name, runID, inputs, outputs)
	}) {
		done()
	}
}

// reportRunEnd tells the catalogue how run ended, or nothing when it has
// not. The datasets are sent on a failure too: the run that failed is the
// one somebody is looking for.
func (e *Engine) reportRunEnd(pipe *models.Pipeline, run *models.Run) {
	if e.Lineage == nil || pipe == nil || !isTerminalRunStatus(run.Status) {
		return
	}
	runID, status, reason := run.ID, run.Status, run.Error
	var took time.Duration
	if run.StartedAt != nil && run.FinishedAt != nil {
		took = run.FinishedAt.Sub(*run.StartedAt)
	}
	var started chan struct{}
	if sent, ok := e.lineage.starting.Load(runID); ok {
		started = sent.(chan struct{})
	}
	e.sendLineage(runID, "end", started, nil, func() error {
		inputs, outputs := lineageDatasets(pipe)
		if status == models.RunStatusSuccess {
			return e.Lineage.EmitRunComplete(pipe.ID, pipe.Name, runID, took.Milliseconds(), inputs, outputs)
		}
		return e.Lineage.EmitRunFail(pipe.ID, pipe.Name, runID, reason, inputs, outputs)
	})
}

// sendLineage sends one event once after is closed (nil waits for nothing),
// then calls done. It reports false when it dropped the event.
func (e *Engine) sendLineage(runID, what string, after <-chan struct{}, done func(), send func() error) bool {
	q := e.lineage
	if q.waiting.Add(1) > maxLineageWaiting {
		q.waiting.Add(-1)
		log.Printf("lineage: the catalogue is too slow; the %s of run %s was not reported", what, runID)
		return false
	}
	work := func() {
		defer q.waiting.Add(-1)
		if done != nil {
			defer done()
		}
		if after != nil {
			<-after
		}
		q.slots <- struct{}{}
		defer func() { <-q.slots }()
		if err := send(); err != nil {
			log.Printf("lineage: could not report the %s of run %s: %v", what, runID, err)
		}
	}
	if e.closing() {
		// A run that ends during shutdown: nothing would wait for a
		// goroutine started now.
		work()
	} else {
		e.bg.Go(work)
	}
	return true
}

// endedWithoutRunner is for a run that ended while no Runner executed it:
// cancelled or timed out while it waited, refused, or closed by recovery.
func (e *Engine) endedWithoutRunner(run *models.Run) {
	e.startDependents(run)
	e.goBG(func() {
		if e.Lineage == nil {
			return
		}
		ended, err := e.store.GetRun(run.ID)
		if err != nil {
			log.Printf("lineage: read run %s to report it: %v", run.ID, err)
		} else if ended.StartedAt != nil { // or the catalogue has not heard of it
			e.reportRunEnd(e.pipelineForLineage(ended), ended)
		}
	})
}

// ReportRemoteRun tells the lineage catalogue that a run which another process
// executes has begun or ended, by run.Status. The host of remote workers calls
// it once for each of the two, with the run as it was just stored.
//
// The event is queued when this returns, so that a run which ends right after
// it began is still heard to begin first. Only sending it is left to the
// background.
func (e *Engine) ReportRemoteRun(run *models.Run) {
	if e.Lineage == nil {
		return
	}
	pipe := e.pipelineForLineage(run)
	if run.Status == models.RunStatusRunning {
		e.reportRunStart(pipe, run)
	} else {
		e.reportRunEnd(pipe, run)
	}
}

// pipelineForLineage reads the pipeline that run runs, or answers nil.
func (e *Engine) pipelineForLineage(run *models.Run) *models.Pipeline {
	pipe, err := e.resolvePipelineForRun(run.PipelineID, run.PipelineVersion)
	if err != nil {
		log.Printf("lineage: read the pipeline of run %s to report it: %v", run.ID, err)
		return nil
	}
	return pipe
}

// lineageDatasets converts the pipeline's assets into the wire shape.
func lineageDatasets(pipe *models.Pipeline) (inputs, outputs []extensions.LineageDataset) {
	in, out := PipelineAssets(pipe)
	return toLineageDatasets(in), toLineageDatasets(out)
}

func toLineageDatasets(assets []PipelineAsset) []extensions.LineageDataset {
	if len(assets) == 0 {
		// Empty rather than nil: an emitter marshals these straight into
		// JSON arrays, and a null where a catalogue expects a list is a
		// parse error rather than "no datasets".
		return []extensions.LineageDataset{}
	}
	out := make([]extensions.LineageDataset, 0, len(assets))
	for _, a := range assets {
		out = append(out, extensions.LineageDataset{ID: a.ID, Type: a.Type, Name: a.Name})
	}
	return out
}
