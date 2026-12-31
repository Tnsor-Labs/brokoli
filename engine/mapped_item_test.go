package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Two runners can have the same run for a moment, when one has lost its lease
// and does not know it yet. Only one of them may run an item.
func TestAnItemIsClaimedOnce(t *testing.T) {
	real := newExpansionTestStore(t, "claimed-once").(*store.SQLiteStore)
	pipeline := &models.Pipeline{ID: "claimed-once", Name: "Claimed once", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}
	for name, remote := range map[string]bool{"here": false, "on a worker": true} {
		t.Run(name, func(t *testing.T) {
			run := &models.Run{ID: name, PipelineID: pipeline.ID, Status: models.RunStatusRunning}
			if err := real.CreateRun(run); err != nil {
				t.Fatal(err)
			}
			item := mappedItem{node: models.Node{ID: "n"}, total: 1, key: "0", remote: remote}
			first := &Runner{store: real, run: run, instanceID: "first"}
			rec, err := first.openItem(item, 30)
			if err != nil {
				t.Fatal(err)
			}
			second := &Runner{store: real, run: run, instanceID: "second"}
			if _, err := second.openItem(item, 30); err == nil || !strings.Contains(err.Error(), "already claimed") {
				t.Errorf("the second claim: %v", err)
			}
			rec.settle(3, nil)
			attempt, err := real.GetExecutionAttempt(run.ID, "n", "0", 0)
			if err != nil || attempt.Status != models.AttemptStatusCompleted || attempt.ClaimedBy != "first" {
				t.Errorf("the attempt: %+v, %v", attempt, err)
			}
			instances, err := real.ListExpansionInstancesByRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, instance := range instances {
				if instance.ID == rec.instance.ID && (instance.Status != models.RunStatusSuccess || instance.RowCount != 3) {
					t.Errorf("the instance: %+v", instance)
				}
			}
		})
	}
}

// The same holds for a step and for one part of it, a page or a partition. A
// step that was not claimed leaves no record that says it runs.
func TestAStepIsClaimedOnce(t *testing.T) {
	st := newExpansionTestStore(t, "step-once").(*store.SQLiteStore)
	pipeline := &models.Pipeline{ID: "step-once", Name: "Step once", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := st.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}
	run := &models.Run{ID: "step-once-run", PipelineID: pipeline.ID, Status: models.RunStatusRunning}
	if err := st.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	first := &Runner{store: st, run: run, instanceID: "first"}
	second := &Runner{store: st, run: run, instanceID: "second"}
	for _, part := range []string{"", "page 1"} {
		if fence, err := first.startAttempt(st, "n", part, 0); err != nil || fence != 1 {
			t.Fatalf("%q: generation %d, %v", part, fence, err)
		}
		if _, err := second.startAttempt(st, "n", part, 0); err == nil {
			t.Errorf("%q was claimed twice", part)
		}
	}

	now := time.Now().UTC()
	late := &nodeAttempt{r: second, record: &models.NodeRun{ID: "late", RunID: run.ID, NodeID: "n", Status: models.RunStatusRunning, StartedAt: &now}}
	late.node.ID = "n"
	if err := late.persistStart(false); err == nil || late.leases != nil {
		t.Errorf("the second runner has the step: %v", err)
	}
	if records, err := st.ListNodeRunsByRun(run.ID); err != nil || len(records) != 0 {
		t.Errorf("records %+v, %v, want none", records, err)
	}
}

// With thousands of failed items the error is still one that can be read.
func TestTheErrorOfManyFailedItemsNamesTen(t *testing.T) {
	r, cfg, node := &Runner{}, &expansionConfig{}, models.Node{ID: "n", Name: "Read"}
	items := make([]mappedItem, 12)
	results := make([]itemResult, 12)
	for i := range items {
		items[i].key = fmt.Sprint("k", i)
		if i != 0 {
			results[i].err = errors.New("refused " + items[i].key)
		}
	}
	want := "node Read (n): 11 of 12 expansion instances failed (k1, k2, k3, k4, k5, k6, k7, k8, k9, k10, and 1 more); first: refused k1"
	if err := r.itemFailures(node, cfg, items, results); err == nil || err.Error() != want {
		t.Errorf("got  %v\nwant %s", err, want)
	}
	results[1].err = nil
	if err := r.itemFailures(node, cfg, items, results); err == nil || strings.Contains(err.Error(), "more") {
		t.Errorf("ten failures: %v", err)
	}
}
