package store

import (
	"reflect"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestTheItemsOfARun(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, run := st.(attemptStore), prefix+"run-items"
		seedRunForAttempts(t, s, prefix+"pipe-items", run)
		started := time.Date(2026, 3, 1, 21, 30, 0, 123456000, time.UTC)
		var want []models.ExpansionInstance
		for i, at := range []struct {
			node           string
			attempt, index int
		}{{"a", 0, 0}, {"a", 0, 1}, {"a", 1, 0}, {"b", 0, 0}} {
			want = append(want, models.ExpansionInstance{ID: prefix + "i" + string(rune('9'-i)), RunID: run, NodeID: at.node, NodeAttempt: at.attempt,
				InstanceIndex: at.index, InstanceKey: "key", Status: models.RunStatusRunning})
		}
		for i := len(want) - 1; i >= 0; i-- {
			must(t, s.CreateExpansionInstance(&want[i]))
		}

		want[1].Status, want[1].RowCount, want[1].StartedAt, want[1].DurationMs, want[1].Error = models.RunStatusFailed, 7, &started, 12, "no"
		must(t, s.UpdateExpansionInstance(&want[1]))
		if got, err := s.ListExpansionInstancesByRun(run); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got  %+v, %v\nwant %+v", got, err, want)
		}
		if err := s.UpdateExpansionInstance(&models.ExpansionInstance{ID: prefix + "other", RunID: run}); err == nil {
			t.Error("an item that is not there was updated")
		}
	})
}
