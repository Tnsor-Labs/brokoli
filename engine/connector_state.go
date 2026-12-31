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
// has succeeded and its rows are where the pipeline sends them. The store counts
// those of the runs it was resumed from too, whose sources it reuses.
//
// A cursor that cannot be applied costs the next run a second read of the
// same rows, which is no reason to fail a run that delivered them.
func commitConnectorState(s store.Store, run *models.Run) {
	states, ok := s.(connectorStateStore)
	if !ok {
		return
	}
	if err := states.CommitConnectorState(run.ID); err != nil {
		common.SLog().Warn("connector state not stored; the next run reads the same rows again", common.RunAttr(run.ID), "error", err)
	}
}
