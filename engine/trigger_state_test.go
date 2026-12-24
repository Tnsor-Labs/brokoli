package engine

import (
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func triggerSummary(state models.DependencyState) *models.PipelineDepSummary {
	return &models.PipelineDepSummary{
		ID: "down", Enabled: true,
		DependencyRules: []models.DependencyRule{
			{PipelineID: "up", Mode: models.DepModeTrigger, State: state},
		},
	}
}

func TestHasTriggerOn_RespectsRuleState(t *testing.T) {
	// A succeeded-state trigger fires only after a successful upstream, not
	// after a failure or cancellation (the #1030 bug fired on all three).
	succ := triggerSummary(models.DepStateSucceeded)
	if !hasTriggerOn(succ, "up", models.RunStatusSuccess) {
		t.Fatalf("succeeded trigger should fire on success")
	}
	if hasTriggerOn(succ, "up", models.RunStatusFailed) {
		t.Fatalf("succeeded trigger must not fire after the upstream fails")
	}
	if hasTriggerOn(succ, "up", models.RunStatusCancelled) {
		t.Fatalf("succeeded trigger must not fire after the upstream is cancelled")
	}

	// A failed-state trigger fires only on failure.
	fail := triggerSummary(models.DepStateFailed)
	if !hasTriggerOn(fail, "up", models.RunStatusFailed) {
		t.Fatalf("failed trigger should fire on failure")
	}
	if hasTriggerOn(fail, "up", models.RunStatusSuccess) {
		t.Fatalf("failed trigger must not fire on success")
	}

	// A completed-state trigger fires on any terminal status.
	comp := triggerSummary(models.DepStateCompleted)
	for _, st := range []models.RunStatus{models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusCancelled} {
		if !hasTriggerOn(comp, "up", st) {
			t.Fatalf("completed trigger should fire on %v", st)
		}
	}

	// A rule on a different upstream is not fired.
	if hasTriggerOn(succ, "other", models.RunStatusSuccess) {
		t.Fatalf("a rule on 'up' must not fire for 'other'")
	}
}
