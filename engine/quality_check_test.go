package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// A quality check says the same and lets the same rows through whether its
// input is in memory or stored.
func TestAQualityCheckIsTheSameStreamed(t *testing.T) {
	const small = "id,name\n1,ann\n2,\n"
	var large strings.Builder
	large.WriteString("id,name\n")
	for i := range 3000 {
		fmt.Fprintf(&large, "%d,%s\n", i%2990, strings.Repeat("é", 59-i%60))
	}
	check := func(rule, column string, more ...any) map[string]any {
		c := map[string]any{"rule": rule, "column": column}
		for i := 0; i < len(more); i += 2 {
			c[more[i].(string)] = more[i+1]
		}
		return c
	}
	for name, c := range map[string]struct {
		rows   string
		config map[string]any
		says   string // in the log, or in the error of a run that fails
		fails  bool
		not    string // in the log
	}{
		"warnings": {small, map[string]any{"rules": []any{check("not_null", "name"), check("unique", "id"), check("not_null", "gone")}},
			`Check 3/3 FAIL: not_null(gone) [warn]: column "gone": 2 null values found
  Column "gone" not found in data. Available columns: [id, name]`, false, "Sample row"},
		"no rows": {"id,name\n", map[string]any{"rules": []any{check("unique", "id")}}, "Quality summary: 1 passed, 0 failed out of 1 checks on 0 rows", false, "Sample row"},
		"many rows": {large.String(), map[string]any{"checks": []any{check("unique", "id"), check("row_count", "", "params", map[string]any{"min": 3001})}},
			`  Sample row: {id=0, name=` + strings.Repeat("é", 40) + `...}
Check 1/2 FAIL: unique(id) [warn]: column "id": 10 duplicate values found
Check 2/2 FAIL: row_count() [warn]: row count 3000 below minimum 3001`, false, "not found in data"},
		"a check that blocks": {large.String(), map[string]any{"on_failure": "block", "rules": []any{check("max", "id", "params", map[string]any{"max": 2900}), check("not_null", "name", "on_failure", "warn")}},
			"quality check failed: 1/2 checks failed on 3000 rows\n  FAIL: max(id): column \"id\": 89 values above max 2900.00", true, "keys: ["},
		"checks that cannot be read": {small, map[string]any{"rules": "not_null"}, "parse checks config", true, "Check 1/"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs, results [2]string
			for i, threshold := range []int64{-1, 1} {
				eng, s, dir := newBlobReclaimEngine(t)
				eng.SpillThresholdBytes, eng.StreamThresholdBytes = threshold, threshold
				in, out := filepath.Join(dir, "in.csv"), filepath.Join(dir, "out.csv")
				if err := os.WriteFile(in, []byte(c.rows), 0o600); err != nil {
					t.Fatal(err)
				}
				c.config["max_retries"] = 0.0
				pipe := &models.Pipeline{ID: "p", Name: "P", Enabled: true, Nodes: []models.Node{
					{ID: "src", Name: "src", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": in, "format": "csv"}},
					{ID: "check", Name: "check", Type: models.NodeTypeQualityCheck, Config: c.config},
					{ID: "out", Name: "out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": out, "format": "csv"}},
				}, Edges: []models.Edge{{From: "src", To: "check"}, {From: "check", To: "out"}}}
				if err := s.CreatePipeline(pipe); err != nil {
					t.Fatal(err)
				}
				run, _ := eng.RunPipeline(pipe.ID)
				if run == nil || (run.Status == models.RunStatusFailed) != c.fails {
					t.Fatalf("run %+v", run)
				}
				lines, err := s.GetLogs(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, line := range lines {
					if line.NodeID == "check" && !strings.HasPrefix(line.Message, "Node completed") { // which says how long it took
						logs[i] += line.Message + "\n"
					}
				}
				if !strings.Contains(logs[i]+run.Error, c.says) {
					t.Errorf("threshold %d: the log is\n%s\nand the error %q; want %q", threshold, logs[i], run.Error, c.says)
				}
				if strings.Contains(logs[i], c.not) {
					t.Errorf("threshold %d: %q is in the log:\n%s", threshold, c.not, logs[i])
				}
				written, err := os.ReadFile(out)
				if (err != nil) != c.fails {
					t.Fatalf("the file after the check: %v", err)
				}
				results[i] = run.Error + string(written)
			}
			if logs[0] != logs[1] {
				t.Errorf("the log in memory:\n%s\nand streamed:\n%s", logs[0], logs[1])
			}
			if results[0] != results[1] {
				t.Errorf("%d bytes in memory, %d streamed", len(results[0]), len(results[1]))
			}
		})
	}
}

// qualityInput makes a runner whose node "check" gets rows that are stored.
func qualityInput(t *testing.T, rows int, rules ...any) (*Runner, *nodeInputs, models.Node, *nodeOutputs) {
	t.Helper()
	outputs := streamOutputs(t)
	outputs.streamThreshold = 1
	node := models.Node{ID: "check", Type: models.NodeTypeQualityCheck, Config: map[string]any{"rules": rules}}
	r := &Runner{ctx: t.Context(), pipe: &models.Pipeline{
		Nodes: []models.Node{{ID: "src", Type: models.NodeTypeSourceDB}, node},
		Edges: []models.Edge{{From: "src", To: "check"}},
	}}
	outputs.PutRef("src", storeRows(t, outputs, "", typedBatch(0, 1).Columns, []*common.DataSet{typedBatch(0, rows)}))
	outputs.PutSchema("src", columnSchema{"id": {Class: dbdialect.TypeInt, Bits: 64}})
	in, err := r.resolveInputs(node, outputs, []edgeResolution{edgeActive})
	if err != nil {
		t.Fatal(err)
	}
	if !in.streamed {
		t.Fatal("the check reads its whole input into memory")
	}
	return r, in, node, outputs
}

// The output of a check is its input, not a copy, and has the same types.
func TestAQualityCheckPassesItsInputOn(t *testing.T) {
	t.Setenv("BROKOLI_DATASET_MEMORY_BUDGET", "30000") // less than the rows take
	r, in, node, outputs := qualityInput(t, 5000, map[string]any{"rule": "min", "column": "amount"})
	result, err := r.runNodeStreamed(t.Context(), node, in.ref, in.schema, outputs, nodeTry{})
	if err != nil {
		t.Fatal(err)
	}
	if result.outputRef != in.ref || in.ref.RowCount != 5000 {
		t.Errorf("the output is %+v, want the input %+v", result.outputRef, in.ref)
	}
	if !reflect.DeepEqual(result.outputSchema, in.schema) || len(in.schema) != 1 {
		t.Errorf("types %v of an input with %v", result.outputSchema, in.schema)
	}

	// Rows that are in memory already are not stored for this.
	if err := newMemoryInput(outputs, typedBatch(0, 1)); err != nil {
		t.Fatal(err)
	}
	if in, err := r.resolveInputs(node, outputs, []edgeResolution{edgeActive}); err != nil || in.streamed {
		t.Errorf("an input in memory: streamed %v, error %v", in.streamed, err)
	}
	inMemory, err := r.runQualityCheck(node, typedBatch(0, 3), in.schema)
	if err != nil || !reflect.DeepEqual(inMemory.outputSchema, in.schema) || len(inMemory.output.Rows) != 3 {
		t.Errorf("in memory: %+v, error %v", inMemory, err)
	}
	if _, err := r.runQualityCheck(node, nil, nil); err == nil {
		t.Error("a check without an input passed")
	}
}

func TestAQualityCheckStops(t *testing.T) {
	r, in, node, outputs := qualityInput(t, 5000, map[string]any{"rule": "unique", "column": "id"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.runNodeStreamed(ctx, node, in.ref, nil, outputs, nodeTry{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: error %v", err)
	}
	t.Setenv("BROKOLI_DATASET_MEMORY_BUDGET", "30000")
	_, err := r.runNodeStreamed(t.Context(), node, in.ref, nil, outputs, nodeTry{})
	if err == nil || !strings.Contains(err.Error(), "unique(id): more than 750 different keys") || !strings.Contains(err.Error(), "BROKOLI_DATASET_MEMORY_BUDGET") {
		t.Errorf("too many values for a unique check: error %v", err)
	}
}

func BenchmarkQualityCheckStreamed(b *testing.B) {
	outputs := newNodeOutputs(artifact.NewLocalDiskStore(b.TempDir()), "bench", 1)
	ref, err := outputs.PutStream(emitBatches(typedBatch(0, 100000)), func() []string { return typedBatch(0, 1).Columns })
	if err != nil {
		b.Fatal(err)
	}
	node := models.Node{ID: "check", Type: models.NodeTypeQualityCheck, Config: map[string]any{"rules": []any{
		map[string]any{"rule": "not_null", "column": "name"}, map[string]any{"rule": "min", "column": "amount"},
	}}}
	r := &Runner{}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.runQualityCheckStreamed(b.Context(), node, ref, nil, outputs); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/100000, "ns/row")
}
