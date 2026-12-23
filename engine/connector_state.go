package engine

import (
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// connectorStateStore is the optional store capability behind the cursors
// plugin sources return (Tnsor-Labs/brokoli#993).
type connectorStateStore interface {
	CommitConnectorState(runID string) error
}

// commitConnectorState applies the cursors run's sources returned, once run
// has succeeded and its rows are where the pipeline sends them. A resumed run
// reuses sources that succeeded in the runs before it, so theirs count too.
//
// A cursor that cannot be applied costs the next run a second read of the
// same rows, which is no reason to fail a run that delivered them.
func commitConnectorState(s store.Store, run *models.Run) {
	states, ok := s.(connectorStateStore)
	if !ok {
		return
	}
	for {
		if err := states.CommitConnectorState(run.ID); err != nil {
			common.SLog().Warn("connector state not stored; the next run reads the same rows again", common.RunAttr(run.ID), "error", err)
		}
		if run.ResumedFromRunID == "" {
			return
		}
		before, err := s.GetRun(run.ResumedFromRunID)
		if err != nil {
			common.SLog().Warn("connector state of the run this one resumed not stored", common.RunAttr(run.ID), "error", err)
			return
		}
		run = before
	}
}
