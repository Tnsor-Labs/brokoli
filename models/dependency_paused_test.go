package models

import "testing"

func TestTriggersOfAPausedPipeline(t *testing.T) {
	s := PipelineDepSummary{Enabled: true, DependsOn: []string{"gate"}, DependencyRules: []DependencyRule{
		{PipelineID: "a", Mode: DepModeTrigger},
		{PipelineID: "b", Mode: DepModeTrigger, WhenPaused: true},
		{PipelineID: "c"},
	}}
	if got := s.Triggers(); len(got) != 2 || got[0].PipelineID != "a" || got[1].PipelineID != "b" {
		t.Errorf("enabled: %+v", got)
	}
	s.Enabled = false
	if got := s.Triggers(); len(got) != 1 || got[0].PipelineID != "b" {
		t.Errorf("paused: %+v", got)
	}
}

func TestWhenPausedIsForATrigger(t *testing.T) {
	for mode, ok := range map[DependencyMode]bool{DepModeTrigger: true, DepModeGate: false, "": false} {
		rule := DependencyRule{PipelineID: "a", Mode: mode, WhenPaused: true}
		if err := rule.Validate(); (err == nil) != ok {
			t.Errorf("mode %q: %v", mode, err)
		}
	}
}
