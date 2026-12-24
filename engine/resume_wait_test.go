package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// resumeAndWait resumes a run and returns the new one when it has ended,
// with its error if it failed.
func resumeAndWait(t *testing.T, eng *Engine, runID, fromNode string) (*models.Run, error) {
	t.Helper()
	id, err := eng.ResumeRun(runID, ResumeOptions{FromNode: fromNode})
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		run, err := eng.store.GetRun(id)
		if err != nil {
			t.Fatalf("a resumed run must be readable as soon as ResumeRun returns: %v", err)
		}
		if !isTerminalRunStatus(run.Status) || eng.isActive(id) {
			continue
		}
		if run.Status == models.RunStatusFailed {
			return run, errors.New(run.Error)
		}
		return run, nil
	}
	t.Fatalf("run %s did not end", id)
	return nil, nil
}

func (e *Engine) isActive(runID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active[runID] != nil
}
