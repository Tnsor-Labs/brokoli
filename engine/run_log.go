package engine

import (
	"fmt"
	"maps"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

func (r *Runner) emit(e models.Event) {
	e.Timestamp = time.Now().UTC()
	e.Message = r.redact(e.Message)
	e.Error = r.redact(e.Error)
	e.OrgID = r.orgID // tenant isolation
	// Stamp the pipeline's name at emit time so downstream consumers never
	// have to resolve an ID back to a name. That resolution is impossible
	// once a pipeline is deleted — the row is gone, but its historical runs
	// remain and should still say what they ran (Tnsor-Labs/brokoli#75).
	// r.pipe is nil for Runners built without a pipeline (DryRun, and tests
	// that construct a Runner directly), and emit is reached from the
	// logging path in those cases — so this must stay nil-safe.
	if e.PipelineName == "" && r.pipe != nil {
		e.PipelineName = r.pipe.Name
	}
	select {
	case r.eventCh <- e:
	default:
	}
}

// appendEvent appends an event that no record is stored with: storeWithEvent is
// for one that is. A failure is logged, and the run goes on.
func (r *Runner) appendEvent(ev models.RunEvent) {
	ev.Payload.Error = r.redact(ev.Payload.Error)
	if err := r.store.AppendEvent(&ev); err != nil {
		r.metrics.incrEventsAppendFailed()
		r.log(ev.NodeID, models.LogLevelWarning, "append run event %s: %v", ev.EventType, err)
		return
	}
	r.metrics.incrEventsAppended()
}

func (r *Runner) log(nodeID string, level models.LogLevel, format string, args ...any) {
	r.logWithTrace(nodeID, level, "", 0, nil, format, args...)
}

// flushLogs waits until every log line written so far is stored, so a
// reader who sees the run's final status also sees all of its lines.
func (r *Runner) flushLogs() { r.logs.flush() }

func (r *Runner) logWithTrace(nodeID string, level models.LogLevel, spanID string, attempt int, metadata map[string]string, format string, args ...any) {
	if r.store == nil || r.run == nil {
		return
	}
	msg := r.redact(fmt.Sprintf(format, args...))
	// A copy: the caller may use its map for more than one line.
	metadata = maps.Clone(metadata)
	for k, v := range metadata {
		metadata[k] = r.redact(v)
	}
	// AppendLog is called from ~70 sites across engine/*.go for routine
	// informational logging (source/transform/sink node bodies, retries,
	// hooks, etc.). Unlike CreateNodeRun/UpdateNodeRun/SaveNodePreview/
	// AddToDLQ above — each a single call site guarding a specific
	// durability-critical transition — making every one of those ~70 sites
	// check and propagate a log-write failure would mean a transient log
	// persistence error aborts an otherwise-successful pipeline node, a much
	// larger behavior change than this fix warrants. Surface the failure
	// loudly via the process log instead of silently discarding it (the
	// previous behavior) without changing this function's signature or
	// making log persistence load-bearing for node success.
	entry := &models.LogEntry{
		RunID:     r.run.ID,
		NodeID:    nodeID,
		Level:     level,
		Message:   msg,
		Timestamp: time.Now().UTC(),
		TraceID:   r.traceID,
		SpanID:    spanID,
		Attempt:   attempt,
		Metadata:  metadata,
	}
	if batcher, ok := r.store.(store.LogBatchAppender); ok {
		// Stored in the background (logBatcher); flushLogs before the run
		// records its final status.
		r.logs.append(batcher, entry)
	} else if err := r.store.AppendLog(entry); err != nil {
		common.SLog().Warn("append log entry failed",
			common.RunAttr(r.run.ID), common.NodeAttr(nodeID), "error", err)
	}
	r.emit(models.Event{
		Type:    models.EventLog,
		RunID:   r.run.ID,
		NodeID:  nodeID,
		Level:   level,
		Message: msg,
	})
}
