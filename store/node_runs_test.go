package store

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestNodeRunsOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, testTime, []seededRun{{"p", "r1", 1}, {"p", "r2", 0}})
		run, other := prefix+"r1", prefix+"r2"
		db := sqlStoreOf(t, s)

		started, ready := testTime, testTime.Add(-time.Second)
		first := models.NodeRun{ID: common.NewID(), RunID: run, NodeID: "z", Status: models.RunStatusRunning, StartedAt: &started, ReadyAt: &ready, QueueMs: 1000}
		must(t, s.CreateNodeRun(&first))
		first.Status, first.Error, first.DurationMs = models.RunStatusFailed, "no", 12
		must(t, s.UpdateNodeRun(&first))

		second := models.NodeRun{ID: common.NewID(), RunID: run, NodeID: "z", Status: models.RunStatusRunning, Attempt: 1, TraceID: "t", SpanID: "s"}
		third := models.NodeRun{ID: common.NewID(), RunID: run, NodeID: "a", Status: models.RunStatusSkipped}
		must(t, db.WithTx(func(tx *sql.Tx) error {
			return errors.Join(s.CreateNodeRunTx(tx, &second), s.CreateNodeRunTx(tx, &third))
		}))
		second.Status, second.RowCount, second.RowsPerSec = models.RunStatusSuccess, 7, 1.5
		must(t, db.WithTx(func(tx *sql.Tx) error { return s.UpdateNodeRunTx(tx, &second) }))
		undone := errors.New("undone")
		if err := db.WithTx(func(tx *sql.Tx) error {
			changed := second
			changed.RowCount = 99
			lost := models.NodeRun{ID: common.NewID(), RunID: run, NodeID: "lost", Status: models.RunStatusRunning}
			return errors.Join(s.UpdateNodeRunTx(tx, &changed), s.CreateNodeRunTx(tx, &lost), undone)
		}); !errors.Is(err, undone) {
			t.Fatal(err)
		}
		// A node that waited has two records of one attempt; the later one counts.
		for _, status := range []models.RunStatus{models.RunStatusWaiting, models.RunStatusFailed} {
			must(t, s.CreateNodeRun(&models.NodeRun{ID: common.NewID(), RunID: other, NodeID: "z", Status: status}))
		}

		// text is a node run with its times in one form.
		text := func(nodeRuns ...models.NodeRun) string {
			var out string
			for _, nr := range nodeRuns {
				for _, at := range []**time.Time{&nr.StartedAt, &nr.ReadyAt} {
					if *at != nil {
						out += (*at).UTC().String() + " "
						*at = nil
					}
				}
				out += fmt.Sprintf("%+v\n", nr)
			}
			return out
		}
		got, err := s.ListNodeRunsByRun(run)
		must(t, err)
		if text(got...) != text(first, second, third) {
			t.Errorf("listed\n%swant them as they were made\n%s", text(got...), text(first, second, third))
		}
		grid, err := s.GridNodeRuns([]string{run, other})
		must(t, err)
		if text(grid[run]...) != text(second, third) || len(grid[other]) != 1 || grid[other][0].Status != models.RunStatusFailed || len(grid) != 2 {
			t.Errorf("grid %+v, want the last attempt of each node", grid)
		}

		counts, err := s.CountRunsByStatus()
		must(t, err)
		if n, err := s.CountRunsByPipeline(prefix + "p"); n != 2 || err != nil || counts[string(models.RunStatusSuccess)] < 2 {
			t.Errorf("%d runs of the pipeline (%v), %v by status", n, err, counts)
		}
		if n, err := s.CountPipelines("ws-" + prefix); n != 1 || err != nil {
			t.Errorf("%d pipelines, %v", n, err)
		}
	})
}

func TestNodeProfilesOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, testTime, []seededRun{{"p", "r1", 1}, {"p", "r2", 0}, {"q", "r3", 0}})
		save := func(run, node, profile string) {
			t.Helper()
			must(t, s.SaveNodeProfile(prefix+run, node, profile, profile+"0", "[]"))
			time.Sleep(2 * time.Millisecond)
		}
		want := func(pipeline, node, profile string) {
			t.Helper()
			got, schema, err := s.GetLatestNodeProfile(prefix+pipeline, node)
			if got != profile || schema != profile+"0" || err != nil {
				t.Errorf("the latest of %s:%s is %q, %q (%v), want %q", pipeline, node, got, schema, err, profile)
			}
		}
		save("r1", "a", "1")
		save("r2", "a", "2")
		save("r3", "a", "3")
		want("p", "a", "2")
		// Saved again, the profile of the first run is the latest.
		save("r1", "a", "4")
		want("p", "a", "4")
		if profile, schema, drift, err := s.GetNodeProfile(prefix+"r1", "a"); profile != "4" || schema != "40" || drift != "[]" || err != nil {
			t.Errorf("read back %q, %q, %q, %v", profile, schema, drift, err)
		}
		if _, _, err := s.GetLatestNodeProfile(prefix+"p", "none"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a node without a profile: %v", err)
		}

		latest, err := s.GetLatestNodeProfilesForPipelines([]string{prefix + "q", "", prefix + "p", prefix + "p"})
		must(t, err)
		got := map[string]string{}
		for key, p := range latest {
			if p.ObservedAt.IsZero() || p.SchemaJSON != p.ProfileJSON+"0" {
				t.Errorf("%s: %+v", key, p)
			}
			got[key] = p.ProfileJSON + " " + p.RunID
		}
		if want := map[string]string{prefix + "p:a": "4 " + prefix + "r1", prefix + "q:a": "3 " + prefix + "r3"}; !reflect.DeepEqual(got, want) {
			t.Errorf("latest %v, want %v", got, want)
		}
		if none, err := s.GetLatestNodeProfilesForPipelines([]string{""}); len(none) != 0 || err != nil {
			t.Errorf("no pipelines: %v, %v", none, err)
		}
	})
}

// Lines written in the same instant keep the order they were written in.
func TestLogsOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, testTime, []seededRun{{"p", "r", 0}})
		line := func(message string, at time.Time) *models.LogEntry {
			return &models.LogEntry{RunID: prefix + "r", NodeID: "n", Level: models.LogLevelWarning, Message: message, Timestamp: at, Attempt: 1, TraceID: "t", SpanID: "s"}
		}
		must(t, s.AppendLog(line("last", testTime.Add(time.Second))))
		for i := range 5 {
			must(t, s.AppendLog(line(fmt.Sprint(i), testTime)))
		}
		entry := line("first", testTime.Add(-time.Second))
		entry.Metadata = map[string]string{"k": "v"}
		must(t, s.AppendLog(entry))

		logs, err := s.GetLogs(prefix + "r")
		must(t, err)
		var got string
		for _, l := range logs {
			got += l.Message + " "
		}
		if got != "first 0 1 2 3 4 last " {
			t.Errorf("read in the order %q", got)
		}
		if l := logs[0]; l.Metadata["k"] != "v" || !l.Timestamp.Equal(entry.Timestamp) || l.Level != models.LogLevelWarning || l.Attempt != 1 || l.TraceID != "t" || l.SpanID != "s" || l.NodeID != "n" {
			t.Errorf("read back %+v", l)
		}
		if logs[1].Metadata != nil {
			t.Errorf("a line without metadata has %v", logs[1].Metadata)
		}
	})
}
