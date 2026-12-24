package cmd

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

func TestOnlyAWorkerSendsGeneratorsToTheServer(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	send := func(context.Context, string, []byte) ([]byte, error) { return nil, nil }
	for _, tc := range []struct {
		mode  string
		ext   *extensions.Registry
		sends bool
	}{
		{"all", nil, false},
		{"worker", &extensions.Registry{}, false},
		{"api", &extensions.Registry{AppliesForWorkers: true, SendGeneratorResult: send}, false},
		{"scheduler", &extensions.Registry{AppliesForWorkers: true, SendGeneratorResult: send}, false},
		{"worker", &extensions.Registry{AppliesForWorkers: true, SendGeneratorResult: send}, true},
	} {
		e := engine.NewEngine(s)
		wireGenerators(e, s, tc.ext, tc.mode)
		if _, sends := e.PipelineApplier.(engine.ServerApplier); sends != tc.sends {
			t.Errorf("%s: applier %T", tc.mode, e.PipelineApplier)
		}
		if sends := slices.Contains(workerCapabilities(e, []string{"driver"}), models.FeatureGenerators); sends != tc.sends {
			t.Errorf("%s: says it can run generators = %v", tc.mode, sends)
		}
		if want := tc.ext != nil && tc.ext.AppliesForWorkers; e.AppliesForWorkers != want {
			t.Errorf("%s: applies for workers = %v", tc.mode, e.AppliesForWorkers)
		}
		if e.Generators == nil {
			t.Errorf("%s: cannot find the generators that watch an input", tc.mode)
		}
		_ = e.Close(context.Background())
	}
}
